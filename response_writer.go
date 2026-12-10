package sidekick

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
)

func NewResponseWriter(rw http.ResponseWriter, r *http.Request, storage *Storage, logger *zap.Logger, s *Sidekick, once *sync.Once, cacheKey string, buf *bytes.Buffer, dims keyDims) *ResponseWriter {
	nw := ResponseWriter{
		ResponseWriter: rw,
		Request:        r,
		Storage:        storage,
		Logger:         logger,
		keyDims:        dims,

		// keep original request info
		origUrl: *r.URL,

		cacheMaxSize:       int(s.CacheMemoryItemMaxSize),
		maxCacheableSize:   int(s.CacheDiskItemMaxSize),
		streamToDiskSize:   int(s.CacheMemoryStreamToDiskSize),
		cacheResponseCodes: s.CacheResponseCodes,
		cacheHeaderName:    CacheHeaderName,
		status:             -1,
		once:               once,
		cacheKey:           cacheKey,
		cacheMu:            &s.syncHandler.cacheMu,
		buffer:             buf,
		sidekick:           s,
	}
	return &nw
}

var _ http.ResponseWriter = (*ResponseWriter)(nil)

// bypassResponseWriter re-applies Sidekick's downstream cache headers after the
// upstream handler has written its own.
//
// On the bypass path Sidekick does not wrap the body at all, so it used to set
// Cache-Control before invoking the upstream and the upstream was then free to
// overwrite it. That made the "private, no-store" guarantee advisory: a handler
// emitting its own `public, max-age=...` silently won. Deferring the write until
// WriteHeader means Sidekick's decision is applied last and actually holds.
type bypassResponseWriter struct {
	http.ResponseWriter
	sidekick *Sidekick
	dims     keyDims
	state    cacheState
	applied  bool
}

func newBypassResponseWriter(w http.ResponseWriter, s *Sidekick, dims keyDims, state cacheState) *bypassResponseWriter {
	return &bypassResponseWriter{ResponseWriter: w, sidekick: s, dims: dims, state: state}
}

// applyHeaders stamps the cache headers exactly once, for the final response status.
// Safe to call after the handler returns, for handlers that never wrote anything.
func (w *bypassResponseWriter) applyHeaders(status int) {
	if w.applied {
		return
	}
	w.applied = true

	hdr := w.Header()
	state := w.state
	// A query bypass advertises the response as a MISS would, which is only true of
	// a response Sidekick would actually have stored. Anything else (an error status,
	// a 206, a rate-limit response) keeps the origin's headers, as any policy bypass.
	if state == cacheStateBypassQuery &&
		(!isCacheableStatus(w.sidekick.CacheResponseCodes, status) || hasUncacheableHeader(hdr)) {
		state = cacheStateBypassPolicy
	}

	hdr.Set(CacheHeaderName, "BYPASS")
	w.sidekick.applyDownstreamCacheHeaders(hdr, w.dims, state, nil)
}

func (w *bypassResponseWriter) WriteHeader(status int) {
	// 1xx responses (103 Early Hints) are not the final response; decide on the real one.
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.applyHeaders(status)
	w.ResponseWriter.WriteHeader(status)
}

func (w *bypassResponseWriter) Write(b []byte) (int, error) {
	w.applyHeaders(http.StatusOK)
	return w.ResponseWriter.Write(b)
}

func (w *bypassResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *bypassResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *bypassResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("hijacking not supported")
}

func (w *bypassResponseWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return fmt.Errorf("push not supported")
}

// ResponseWriter handles the response and provide the way to cache the value
type ResponseWriter struct {
	http.ResponseWriter
	*http.Request
	*Storage
	*zap.Logger
	cacheResponseCodes []string
	cacheHeaderName    string
	cacheMaxSize       int
	maxCacheableSize   int
	streamToDiskSize   int

	origUrl url.URL

	// -1 means header not send yet
	status int32

	// flag response data need to be cached
	needCache int32

	// Buffer from pool
	buffer *bytes.Buffer

	// For streaming to disk
	tempFile     *os.File
	tempFilePath string
	isStreaming  bool
	totalSize    int64

	// Concurrency control
	once     *sync.Once
	cacheKey string
	cacheMu  *sync.RWMutex
	bufMu    sync.Mutex

	// keyDims records which request dimensions varied the cache key, and drives
	// whether this response may be stored by a shared cache. See
	// Sidekick.applyDownstreamCacheHeaders.
	keyDims keyDims

	// captureOnly suppresses pass-through to the client while still capturing the
	// body for the cache. Used by the range-fill path, which fetches the full
	// representation and then serves only the requested range from the capture.
	captureOnly bool

	// fillAbandoned records that a capture-only fill was given up and the response
	// was streamed to the client normally instead. The caller must not try to serve
	// a range afterwards: the client has already received a complete response.
	fillAbandoned bool

	// stored records that Close stored this response in the cache. Read by the
	// request goroutine after Close returns.
	stored bool

	// originUncacheable records that the origin itself made this response
	// uncacheable (private/no-store, a header we refuse to store,
	// or a declared size over the limit), as opposed to a transient reason such as
	// an error status. Such URLs are exempted from miss collapsing for a while.
	originUncacheable bool

	// aborted records that the origin handler failed (error or panic) after the
	// response started; nothing captured may be stored.
	aborted bool

	// onBypass, when set, is called once when WriteHeader decides the response
	// will not be stored. Miss collapsing uses it to release followers early.
	onBypass func()

	// Reference to parent
	sidekick *Sidekick
}

// verifyComplete must be called when the origin handler has returned successfully,
// before anything else rewrites the response headers. A body shorter or longer than
// the origin's Content-Length was cut off somewhere; storing it would serve a broken
// page to everyone.
func (r *ResponseWriter) verifyComplete() {
	if atomic.LoadInt32(&r.needCache) != 1 {
		return
	}
	cl := r.ResponseWriter.Header().Get("Content-Length")
	if cl == "" {
		return
	}
	r.bufMu.Lock()
	captured := r.totalSize
	r.bufMu.Unlock()
	if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n != captured {
		r.Debug("Not caching: body length differs from Content-Length",
			zap.Int64("content_length", n), zap.Int64("captured", captured))
		r.abortFill()
	}
}

// abortFill marks the response as interrupted: the capture is incomplete and must
// not be stored.
func (r *ResponseWriter) abortFill() {
	r.aborted = true
	atomic.StoreInt32(&r.needCache, 0)
}

func (r *ResponseWriter) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// Close sets cache on response end
func (r *ResponseWriter) Close() error {
	// Clean up temp file if streaming
	if r.isStreaming && r.tempFile != nil {
		defer func() {
			if err := r.tempFile.Close(); err != nil {
				r.Error("Failed to close temp file", zap.Error(err))
			}
		}()
		if r.tempFilePath != "" {
			defer func() {
				if err := os.Remove(r.tempFilePath); err != nil {
					r.Debug("Failed to remove temp file", zap.String("path", r.tempFilePath), zap.Error(err))
				}
			}()
		}
	}

	if atomic.LoadInt32(&r.needCache) == 1 {
		// Use sync.Once to ensure caching happens only once for this key
		var cacheErr error
		r.once.Do(func() {
			r.cacheMu.Lock()
			defer r.cacheMu.Unlock()

			hdr := r.ResponseWriter.Header()
			meta := NewMetadataWithPath(int(atomic.LoadInt32(&r.status)), hdr, r.origUrl.Path)
			if meta == nil {
				return
			}

			// Debug logging for caching
			contentEncoding := hdr.Get("Content-Encoding")
			r.Debug("Preparing to cache response",
				zap.String("path", r.origUrl.Path),
				zap.String("contentEncoding", contentEncoding),
				zap.Int("status", int(atomic.LoadInt32(&r.status))))

			// Get the data to cache
			var dataToCache []byte
			if r.isStreaming && r.tempFile != nil {
				// Read from temp file
				if _, err := r.tempFile.Seek(0, 0); err != nil {
					r.Error("Failed to seek temp file", zap.Error(err))
					return
				}
				dataToCache = make([]byte, r.totalSize)
				_, err := io.ReadFull(r.tempFile, dataToCache)
				if err != nil {
					r.Error("Failed to read temp file", zap.Error(err))
					return
				}
			} else {
				// Get data from buffer
				r.bufMu.Lock()
				dataToCache = make([]byte, r.buffer.Len())
				copy(dataToCache, r.buffer.Bytes())
				r.bufMu.Unlock()
			}

			// Debug what we're caching
			r.Debug("Storing data in cache",
				zap.String("key", r.cacheKey),
				zap.Int("dataSize", len(dataToCache)),
				zap.Bool("isStreaming", r.isStreaming))

			// Store in cache using the cache key we built
			cacheErr = r.SetWithKey(r.cacheKey, meta, dataToCache)
			if cacheErr != nil {
				r.Error("Failed to cache response", zap.Error(cacheErr))
			} else {
				r.stored = true
			}
		})
		return cacheErr
	}
	return nil
}

func (r *ResponseWriter) Header() http.Header {
	return r.ResponseWriter.Header()
}

func (r *ResponseWriter) WriteHeader(status int) {
	r.Debug("Setting header", zap.Int("status", status))
	atomic.StoreInt32(&r.status, int32(status))

	r.Debug("Writing response", zap.String("path", r.origUrl.Path))

	// check if the response code is in the cache response codes
	bypass := !isCacheableStatus(r.cacheResponseCodes, status)

	hdr := r.Header()

	// Whether the status alone allows caching. If it does and the response is
	// still bypassed below, the reason is the origin's response itself, which is
	// stable enough to exempt the URL from miss collapsing for a while.
	statusCacheable := !bypass

	// check if response should not be cached
	if hasUncacheableHeader(hdr) {
		bypass = true
		r.originUncacheable = statusCacheable
	}

	// Check Content-Length if available
	if contentLength := hdr.Get("Content-Length"); contentLength != "" {
		if size, err := strconv.ParseInt(contentLength, 10, 64); err == nil {
			// Check if disk caching is disabled (0) or if size exceeds limit
			if r.maxCacheableSize == 0 || (r.maxCacheableSize > 0 && size > int64(r.maxCacheableSize)) {
				bypass = true
				r.originUncacheable = statusCacheable
				r.Debug("Bypass caching due to Content-Length exceeding disk limit", zap.Int64("size", size), zap.Int("limit", r.maxCacheableSize))
			}
		}
	}

	// Respect the origin's own cacheability directives.
	//
	// Nothing previously looked at these, so a response the application explicitly
	// marked no-store or private — a checkout page, an account page, anything a
	// plugin protects — was stored by Sidekick anyway. That was already wrong; it
	// becomes materially worse now that a MISS is advertised as publicly cacheable,
	// because the response would also be offered to shared caches.
	originPrivate := false
	if cc := strings.ToLower(hdr.Get("Cache-Control")); cc != "" {
		if strings.Contains(cc, "no-store") || strings.Contains(cc, "private") {
			bypass = true
			originPrivate = true
			r.originUncacheable = statusCacheable
			r.Debug("Bypass caching because the origin marked the response uncacheable",
				zap.String("cache_control", cc))
		}
	}

	if bypass {
		// A response the origin called private stays private. Everything else here
		// is Sidekick policy — too large, an uncacheable status, a header we refuse
		// to store — which says nothing about whether others may cache it.
		state := cacheStateBypassPolicy
		if originPrivate {
			state = cacheStateBypassPrivate
		}

		hdr.Set(r.cacheHeaderName, "BYPASS")
		r.sidekick.applyDownstreamCacheHeaders(hdr, r.keyDims, state, nil)
		if r.onBypass != nil {
			r.onBypass()
			r.onBypass = nil
		}
		// Nothing will be cached, so there is no reason to hold the body back.
		// Abandon the fill before any bytes are written and stream normally.
		r.abandonCaptureBeforeBody()
		r.ResponseWriter.WriteHeader(status)
		return
	}

	atomic.StoreInt32(&r.needCache, 1)

	hdr.Set(r.cacheHeaderName, "MISS")
	r.sidekick.applyDownstreamCacheHeaders(hdr, r.keyDims, cacheStateMiss, nil)

	// Only a complete 200 can have a range taken out of it. Anything else (206 from
	// an origin that ignored the stripped Range, 3xx, 404) is served straight through.
	if r.captureOnly && status != http.StatusOK {
		r.abandonCaptureBeforeBody()
	}

	if !r.captureOnly {
		r.ResponseWriter.WriteHeader(status)
	}
}

// abandonCaptureBeforeBody gives up a capture-only fill while no body bytes have been
// written yet. The caller writes the status line itself immediately afterwards.
func (r *ResponseWriter) abandonCaptureBeforeBody() {
	if !r.captureOnly {
		return
	}
	r.captureOnly = false
	r.fillAbandoned = true
}

// releaseCapture gives up a capture-only fill after some body has already been
// buffered. It writes the status line, flushes everything captured so far to the
// client, and reverts to pass-through for the remainder.
//
// This exists so that abandoning a fill mid-stream still produces a complete, correct
// response. Without it the held-back bytes would simply be dropped and the client
// would receive a truncated body.
//
// Caller must hold bufMu.
func (r *ResponseWriter) releaseCaptureLocked() error {
	r.captureOnly = false
	r.fillAbandoned = true

	status := int(atomic.LoadInt32(&r.status))
	if status < 0 {
		status = http.StatusOK
	}
	r.ResponseWriter.WriteHeader(status)

	if r.isStreaming && r.tempFile != nil {
		if _, err := r.tempFile.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("failed to rewind capture while abandoning fill: %w", err)
		}
		if _, err := io.Copy(r.ResponseWriter, r.tempFile); err != nil {
			return fmt.Errorf("failed to flush capture while abandoning fill: %w", err)
		}
		return nil
	}

	if r.buffer.Len() > 0 {
		if _, err := r.ResponseWriter.Write(r.buffer.Bytes()); err != nil {
			return fmt.Errorf("failed to flush capture while abandoning fill: %w", err)
		}
	}
	return nil
}

// Write will write the response body
func (r *ResponseWriter) Write(b []byte) (int, error) {
	// check header has been written or not
	if atomic.CompareAndSwapInt32(&r.status, -1, 200) {
		r.WriteHeader(200)
	}

	// Always write to the actual response writer first, unless we are capturing the
	// body without serving it (range fill), in which case the caller serves the
	// requested range from the capture once the upstream response is complete.
	var n int
	var err error
	if r.captureOnly {
		n = len(b)
	} else {
		n, err = r.ResponseWriter.Write(b)
	}

	// save response data for caching
	if atomic.LoadInt32(&r.needCache) == 1 {
		r.bufMu.Lock()
		defer r.bufMu.Unlock()

		newSize := r.totalSize + int64(len(b))

		// Check if we exceed max disk cacheable size (0 = disabled, -1 = unlimited)
		if r.maxCacheableSize == 0 || (r.maxCacheableSize > 0 && newSize > int64(r.maxCacheableSize)) {
			// Too large to cache on disk or disk caching disabled
			atomic.StoreInt32(&r.needCache, 0)

			// A capture-only fill must not silently swallow the body it was holding:
			// flush it and revert to pass-through before discarding the capture.
			if r.captureOnly {
				if relErr := r.releaseCaptureLocked(); relErr != nil {
					r.Error("Failed to release capture", zap.Error(relErr))
					return n, relErr
				}
				if _, wErr := r.ResponseWriter.Write(b); wErr != nil {
					return n, wErr
				}
			}

			if r.tempFile != nil {
				if err := r.tempFile.Close(); err != nil {
					r.Error("Failed to close temp file", zap.Error(err))
				}
				if err := os.Remove(r.tempFilePath); err != nil {
					r.Debug("Failed to remove temp file", zap.String("path", r.tempFilePath), zap.Error(err))
				}
				r.tempFile = nil
				r.tempFilePath = ""
			}
			r.isStreaming = false
			r.buffer.Reset()
			r.Debug("Bypass caching because data size exceeds disk limit", zap.Int64("size", newSize), zap.Int("limit", r.maxCacheableSize))
			return n, err
		}

		// Check if we should switch to streaming to disk (0 = disabled, -1 = unlimited/never stream)
		if !r.isStreaming && r.streamToDiskSize > 0 && newSize > int64(r.streamToDiskSize) {
			// Switch to streaming to disk
			if err := r.switchToStreaming(); err != nil {
				r.Error("Failed to switch to streaming", zap.Error(err))
				atomic.StoreInt32(&r.needCache, 0)
				return n, err
			}
		}

		// Write to buffer or temp file
		if r.isStreaming {
			if _, writeErr := r.tempFile.Write(b); writeErr != nil {
				r.Error("Failed to write to temp file", zap.Error(writeErr))
				atomic.StoreInt32(&r.needCache, 0)
				return n, err
			}
		} else {
			r.buffer.Write(b)
		}

		r.totalSize = newSize
	}

	return n, err
}

// Status returns the status code the upstream produced, or 0 if it never wrote one.
func (r *ResponseWriter) Status() int {
	s := atomic.LoadInt32(&r.status)
	if s < 0 {
		return 0
	}
	return int(s)
}

// CapturedReader returns a seekable reader over the captured body along with its
// length. When the body was spooled to disk the temp file is returned directly — it
// is already an io.ReadSeeker, so the range is served straight off disk with no
// additional copy in memory.
//
// Only valid in captureOnly mode, after the upstream handler has returned. The
// returned reader stays owned by the ResponseWriter; Close() cleans it up.
func (r *ResponseWriter) CapturedReader() (io.ReadSeeker, int64, error) {
	r.bufMu.Lock()
	defer r.bufMu.Unlock()

	if r.isStreaming {
		if r.tempFile == nil {
			return nil, 0, fmt.Errorf("streaming capture has no temp file")
		}
		if _, err := r.tempFile.Seek(0, io.SeekStart); err != nil {
			return nil, 0, fmt.Errorf("failed to rewind capture: %w", err)
		}
		return r.tempFile, r.totalSize, nil
	}

	return bytes.NewReader(r.buffer.Bytes()), int64(r.buffer.Len()), nil
}

// ReplayCaptured writes the captured status and body through to the client verbatim.
// Used when a range fill cannot be completed — a non-200 upstream, or a capture that
// could not be read back — so the client still receives a correct response.
func (r *ResponseWriter) ReplayCaptured(w http.ResponseWriter) error {
	reader, size, err := r.CapturedReader()
	if err != nil {
		return err
	}

	status := r.Status()
	if status == 0 {
		status = http.StatusOK
	}

	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(status)
	_, err = io.Copy(w, reader)
	return err
}

// switchToStreaming switches from memory buffering to disk streaming
func (r *ResponseWriter) switchToStreaming() error {
	// Create temp file
	tempDir := path.Join(r.loc, "temp")
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}

	tempFile, err := os.CreateTemp(tempDir, "sidekick-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}

	// Write existing buffer content to temp file
	if r.buffer.Len() > 0 {
		if _, err := tempFile.Write(r.buffer.Bytes()); err != nil {
			closeErr := tempFile.Close()
			removeErr := os.Remove(tempFile.Name())
			if closeErr != nil {
				r.Error("Failed to close temp file after write error", zap.Error(closeErr))
			}
			if removeErr != nil {
				r.Debug("Failed to remove temp file after write error", zap.String("name", tempFile.Name()), zap.Error(removeErr))
			}
			return fmt.Errorf("failed to write buffer to temp file: %w", err)
		}
	}

	r.tempFile = tempFile
	r.tempFilePath = tempFile.Name()
	r.isStreaming = true
	r.buffer.Reset() // Clear the buffer to free memory

	r.Debug("Switched to streaming to disk", zap.String("tempFile", r.tempFilePath))
	return nil
}

// Implement http.Flusher interface if the underlying ResponseWriter supports it
func (r *ResponseWriter) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Implement http.Hijacker interface if the underlying ResponseWriter supports it
func (r *ResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := r.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	}
	return nil, nil, fmt.Errorf("hijacking not supported")
}

// Implement http.Pusher interface if the underlying ResponseWriter supports it
func (r *ResponseWriter) Push(target string, opts *http.PushOptions) error {
	if pusher, ok := r.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, opts)
	}
	return fmt.Errorf("push not supported")
}

// isCacheableStatus reports whether status is in cache_response_codes. An entry may be a
// single digit, which is how a "2XX"-style wildcard is stored after config parsing.
func isCacheableStatus(codes []string, status int) bool {
	statusStr := strconv.Itoa(status)
	for _, code := range codes {
		if code == statusStr || (len(code) == 1 && code == statusStr[0:1]) {
			return true
		}
	}
	return false
}

// hasUncacheableHeader reports whether the response carries a header that rules out
// storing it (hdrResNotCacheList: Content-Range, Www-Authenticate, Retry-After, ...).
func hasUncacheableHeader(hdr http.Header) bool {
	for h := range hdr {
		if slices.Contains(hdrResNotCacheList, h) {
			return true
		}
	}
	return false
}
