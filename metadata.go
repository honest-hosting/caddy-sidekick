package sidekick

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

var (
	hdrResCacheList = []string{
		"Accept-Ranges",
		"Cache-Control",
		"Content-Encoding",
		"Content-Length",
		"Content-Type",
		"Location",
		"Etag",
		"Last-Modified",

		"Access-Control-Allow-Origin",
		"Access-Control-Max-Age",
		"Access-Control-Allow-Headers",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Credentials",
		"Access-Control-Expose-Headers",

		"Referrer-Policy",
		"Strict-Transport-Security",
		"Content-Security-Policy",
		"X-Content-Type-Options",
		"X-Frame-Options",
		"X-Robots-Tag",

		// wordpress
		"X-Pingback",

		"Server-Timing", // ?

		// should put in remove?
		"Server",
		"X-Powered-By",

		// TODO:
		"Vary",
		"Link",
		"Expires",
		"Age",
		// "Via",

		"Refresh",

		// deprecated
		"Pragma", // TODO: ?
		"X-Xss-Protection",
		"Warning",

		// not sure
		"X-UA-Compatible",
	}

	// bypass if response has any of these header
	hdrResNotCacheList = []string{
		"Content-Range",
		"Www-Authenticate",

		"Connection",
		"Proxy-Connection", // non-standard but still sent by libcurl and rejected by e.g. google
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Te",      // canonicalized version of "TE"
		"Trailer", // not Trailers per URL above; https://www.rfc-editor.org/errata_search.php?eid=4522
		"Upgrade",

		// mostly some rate limit control
		"Retry-After",

		// "Keep-Alive",
		// "Transfer-Encoding",
	}
)

type Metadata struct {
	StateCode int        `json:"c,omitempty"`
	Header    [][]string `json:"h,omitempty"`
	Timestamp int64      `json:"t,omitempty"`
	Path      string     `json:"p,omitempty"` // Original request path

	contentEncoding string
}

func NewMetadata(stateCode int, hdr http.Header) *Metadata {
	// content encoding
	ce := hdr.Get("Content-Encoding")
	if ce == "" {
		ce = "none"
	}
	// skip if Content-Encoding not in list
	if !slices.Contains(CachedContentEncoding, ce) {
		return nil
	}

	meta := &Metadata{
		StateCode: stateCode,
		Header:    make([][]string, 0, 8),
		Timestamp: time.Now().Unix(),

		contentEncoding: ce,
	}
	meta.SetHeader(hdr)
	return meta
}

// NewMetadataWithPath creates metadata with path information
func NewMetadataWithPath(stateCode int, hdr http.Header, path string) *Metadata {
	meta := NewMetadata(stateCode, hdr)
	if meta != nil {
		meta.Path = path
	}
	return meta
}

// HeaderValue returns the stored value for a canonical header name, or "" if the
// header was not among those retained by SetHeader.
func (m *Metadata) HeaderValue(name string) string {
	for _, kv := range m.Header {
		if len(kv) == 2 && kv[0] == name {
			return kv[1]
		}
	}
	return ""
}

// clone returns a copy whose header list can be appended to without affecting m.
// The inner key/value pairs are never mutated in place, so they are shared.
func (m *Metadata) clone() *Metadata {
	if m == nil {
		return nil
	}
	c := *m
	c.Header = append(make([][]string, 0, len(m.Header)+1), m.Header...)
	return &c
}

// withoutHeader returns a copy of m with every entry for name removed. Used to
// strip storage-internal markers before an entry is served or promoted.
func (m *Metadata) withoutHeader(name string) *Metadata {
	c := m.clone()
	if c == nil {
		return nil
	}
	kept := c.Header[:0]
	for _, kv := range c.Header {
		if len(kv) == 2 && kv[0] == name {
			continue
		}
		kept = append(kept, kv)
	}
	c.Header = kept
	return c
}

func (m *Metadata) SetHeader(hdr http.Header) {
	for key := range hdr {
		ok := slices.Contains(hdrResCacheList, key)
		if ok {
			m.Header = append(m.Header, []string{key, strings.Join(hdr[key], ",")})
		}
	}
}

// WriteToFile writes the metadata atomically (temp file + rename), so a reader or
// an index rebuild after a crash never sees a truncated metadata file.
func (m *Metadata) WriteToFile(fp string) error {
	tmp := fp + ".tmp"
	fd, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}

	if err := json.NewEncoder(fd).Encode(m); err != nil {
		_ = fd.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fd.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, fp)
}

func (m *Metadata) LoadFromFile(fp string) error {
	fd, err := os.Open(fp)
	if err != nil {
		return err
	}
	defer fd.Close() //nolint:errcheck

	dec := json.NewDecoder(fd)
	return dec.Decode(m)
}
