package sidekick

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/dustin/go-humanize"
	"go.uber.org/zap"
)

var (
	//go:embed wp-content
	embeddedWPContent embed.FS
)

type Sidekick struct {
	logger       *zap.Logger
	CacheDir     string   `json:"cache_dir,omitempty"`
	PurgePath    string   `json:"purge_path,omitempty"`
	PurgeURL     string   `json:"purge_url,omitempty"`
	PurgeHeader  string   `json:"purge_header,omitempty"`
	PurgeToken   string   `json:"purge_token,omitempty"`
	Metrics      string   `json:"metrics,omitempty"`       // Admin API path to expose metrics (e.g., "/metrics/sidekick")
	NoCache      []string `json:"nocache,omitempty"`       // Path prefixes to bypass
	NoCacheRegex string   `json:"nocache_regex,omitempty"` // Regex pattern to bypass
	NoCacheHome  bool     `json:"nocache_home,omitempty"`  // Whether to skip caching home page
	// NoCacheQuery lists query parameter names whose presence makes a request bypass
	// the cache as private, matched by the name PHP registers (see phpQueryNames). It
	// exists because WordPress serves its REST API on ANY path via ?rest_route=, which a
	// path prefix can never see. A trailing '*' matches by prefix. Nil means the default.
	//
	// No omitempty: the Caddyfile is adapted to JSON before the module is loaded, and
	// omitempty would turn an explicitly empty list into nil, silently restoring the
	// default. Without it, nil round-trips as null and empty as [].
	NoCacheQuery []string `json:"nocache_query"`
	// BypassCacheControl selects how downstream cache headers are chosen:
	//   "preserve" (default) — headers follow the reason a request bypassed, and a
	//     MISS is advertised as cacheable just like a HIT.
	//   "nostore" — legacy blanket "no-cache, no-store, must-revalidate" on every
	//     non-hit path. An escape hatch, not a recommended setting.
	// Cookie-varied responses are forced private under BOTH values.
	BypassCacheControl string `json:"bypass_cache_control,omitempty"`
	// StaticAssetRegex matches paths whose response bytes cannot vary by cookie.
	// Such paths are exempt from the WordPress login-cookie bypass and from
	// cookie-based cache keying, so one shared entry serves every visitor.
	StaticAssetRegex   string   `json:"static_asset_regex,omitempty"`
	CacheResponseCodes []string `json:"cache_response_codes,omitempty"`
	CacheTTL           int      `json:"cache_ttl,omitempty"` // TTL in seconds
	Storage            *Storage

	// WordPress mu-plugin configuration
	WPMuPluginEnabled bool   `json:"wp_mu_plugin_enabled,omitempty"` // Whether to manage mu-plugins
	WPMuPluginDir     string `json:"wp_mu_plugin_dir,omitempty"`     // Directory for mu-plugins

	// Size configurations (stored as int64 for byte values)
	CacheMemoryItemMaxSize      int64 `json:"cache_memory_item_max_size,omitempty"`       // Max size for single item in memory
	CacheMemoryMaxSize          int64 `json:"cache_memory_max_size,omitempty"`            // Total memory cache size limit
	CacheMemoryMaxPercent       int   `json:"cache_memory_max_percent,omitempty"`         // Memory cache as percent of available RAM (1-100)
	CacheMemoryMaxCount         int   `json:"cache_memory_max_count,omitempty"`           // Max number of items in memory
	CacheMemoryStreamToDiskSize int64 `json:"cache_memory_stream_to_disk_size,omitempty"` // Threshold to stream to disk
	CacheDiskItemMaxSize        int64 `json:"cache_disk_item_max_size,omitempty"`         // Max size for any cached item on disk
	CacheDiskMaxSize            int64 `json:"cache_disk_max_size,omitempty"`              // Total disk cache size limit
	CacheDiskMaxPercent         int   `json:"cache_disk_max_percent,omitempty"`           // Disk cache as percent of available space (1-100)
	CacheDiskMaxCount           int   `json:"cache_disk_max_count,omitempty"`             // Max number of items on disk
	CompressMaxSize             int64 `json:"compress_max_size,omitempty"`                // Largest body considered for compression before storing
	// RangeFill controls whether a cache miss carrying a Range header fetches the
	// full representation to populate the cache. Without it, range-requested URLs
	// (video, audio, large downloads) never become cacheable at all.
	//
	// A pointer because this defaults to ENABLED: a plain bool cannot distinguish
	// "not configured" from "explicitly disabled" once it round-trips through JSON
	// with omitempty, so `range_fill false` in a Caddyfile would be silently
	// re-enabled by the default. Read it via rangeFillEnabled().
	RangeFill *bool `json:"range_fill,omitempty"`
	// RangeFillMaxSize abandons a fill whose captured body exceeds this size,
	// relaying the response verbatim instead. 0 means fall back to
	// cache_disk_item_max_size; -1 disables the limit.
	RangeFillMaxSize int64 `json:"range_fill_max_size,omitempty"`
	// RangeFillCollapseWait bounds how long a concurrent request will wait for an
	// in-flight fill of the same key before giving up and going to the origin
	// itself. Kept short: waiting longer than the origin would have taken makes the
	// collapse a pessimization.
	RangeFillCollapseWait caddy.Duration `json:"range_fill_collapse_wait,omitempty"`

	// CacheDiskWriteThrough turns the two tiers into a hierarchy: every entry is
	// persisted to disk (in the background) as well as stored in memory, and disk
	// hits are promoted back into memory. Memory then only decides what is FAST,
	// not what is KEPT, so an LRU eviction or a config reload costs a disk read
	// instead of a full origin render. Off by default (legacy: disk holds only
	// entries too large for memory). Pointer for the same reason as RangeFill.
	CacheDiskWriteThrough *bool `json:"cache_disk_write_through,omitempty"`

	// MissCollapse makes concurrent misses for the same cache key wait for a
	// single origin render instead of each rendering the page. Defaults to
	// enabled; pointer for the same reason as RangeFill.
	MissCollapse *bool `json:"miss_collapse,omitempty"`
	// MissCollapseWait bounds how long a follower waits for the leader's render
	// before going to the origin itself.
	MissCollapseWait caddy.Duration `json:"miss_collapse_wait,omitempty"`
	// MissCollapseMaxWaiters bounds followers per key; beyond it, requests go to
	// the origin rather than queueing without limit.
	MissCollapseMaxWaiters int `json:"miss_collapse_max_waiters,omitempty"`
	// MissCollapsePassTTL is how long a URL whose response the origin made
	// uncacheable (private, no-store, a header Sidekick refuses to store, too large) is
	// exempt from collapsing, so that its concurrent requests are not serialized
	// behind one another ("hit-for-pass").
	MissCollapsePassTTL caddy.Duration `json:"miss_collapse_pass_ttl,omitempty"`
	passMarks           *passMarker

	// Cache key configuration
	CacheKeyHeaders []string `json:"cache_key_headers,omitempty"`
	// CacheKeyQueries lists the query parameters that vary the cache key; a trailing
	// '*' matches by prefix and a bare "*" keys every parameter that is not ignored. A
	// request carrying a parameter that is neither keyed nor ignored is NOT cached:
	// Sidekick cannot know whether it changes the page. See classifyQuery.
	CacheKeyQueries []string `json:"cache_key_queries,omitempty"`
	// CacheIgnoreQueries lists per-click tracking IDs left out of the key, so such a
	// request shares the page's entry. Nil means the default; no omitempty, for the
	// same reason as NoCacheQuery.
	CacheIgnoreQueries []string `json:"cache_ignore_queries"`
	CacheKeyCookies    []string `json:"cache_key_cookies,omitempty"`

	pathRx           *regexp.Regexp
	staticAssetRx    *regexp.Regexp
	bypassDebugQuery string // Internal field for debug query bypass

	// Synchronization handler (initialized during Provision)
	syncHandler *SyncHandler

	// Buffer pool for response buffering
	bufferPool *sync.Pool
}

// SyncHandler manages synchronization for cache operations
type SyncHandler struct {
	// Mutex for cache operations
	cacheMu sync.RWMutex
	// Track in-flight cache operations per key to prevent duplicates
	inFlight   map[string]*inflightFill
	inFlightMu sync.Mutex
}

// inflightFill tracks an upstream fetch that is populating one cache key, so that
// concurrent requests for the same key can wait for it instead of each performing
// their own full fetch.
type inflightFill struct {
	// once dedupes the cache STORE across everyone sharing this key.
	once *sync.Once
	// done is closed when the leader's fetch has completed and its result (if any)
	// has been stored. Followers wait on this.
	done chan struct{}
	// closeOnce guards done against a double close when several requests share the
	// record and each releases it.
	closeOnce sync.Once
	// outcome is what the leader's fetch produced (fillStored, ...). Written
	// before done is closed, read by followers after it is.
	outcome atomic.Int32
	// waiters counts followers currently waiting on this fill.
	waiters atomic.Int32
}

// acquireFill returns the in-flight record for a key, creating it if absent. The
// second return value reports whether this caller created it and is therefore the
// leader responsible for the upstream fetch.
func (h *SyncHandler) acquireFill(key string) (*inflightFill, bool) {
	h.inFlightMu.Lock()
	defer h.inFlightMu.Unlock()

	if f, ok := h.inFlight[key]; ok {
		return f, false
	}

	f := &inflightFill{once: &sync.Once{}, done: make(chan struct{})}
	h.inFlight[key] = f
	return f, true
}

// releaseFill removes the record and wakes any followers waiting on it.
//
// The delete is conditional on the record still being the current one for that key,
// so a late release from a previous generation cannot evict a newer fill.
func (h *SyncHandler) releaseFill(key string, f *inflightFill) {
	h.inFlightMu.Lock()
	if cur, ok := h.inFlight[key]; ok && cur == f {
		delete(h.inFlight, key)
	}
	h.inFlightMu.Unlock()

	f.closeOnce.Do(func() { close(f.done) })
}

func init() {
	caddy.RegisterModule(Sidekick{})
	httpcaddyfile.RegisterHandlerDirective("sidekick", parseCaddyfileHandler)
}

func parseCaddyfileHandler(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler,
	error) {
	s := new(Sidekick)
	if err := s.UnmarshalCaddyfile(h.Dispenser); err != nil {
		return nil, err
	}

	return s, nil
}

// parseSize parses human-readable size strings like "4MB", "1.5GB", etc.
// Returns -1 for unlimited, 0 for disabled, or the size in bytes
func parseSize(value string) (int64, error) {
	value = strings.TrimSpace(value)

	// Check for special values
	if value == "-1" || strings.ToLower(value) == "unlimited" {
		return -1, nil
	}
	if value == "0" || strings.ToLower(value) == "disabled" {
		return 0, nil
	}

	// Try parsing as plain number first (assume bytes)
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return n, nil
	}

	// Parse human-readable format
	bytes, err := humanize.ParseBytes(value)
	if err != nil {
		return 0, fmt.Errorf("invalid size format: %s", value)
	}
	return int64(bytes), nil
}

// parsePercent parses percentage values (0-100, or -1 for unlimited)
func parsePercent(value string) (int, error) {
	value = strings.TrimSpace(value)

	// Check for special values
	if value == "-1" || strings.ToLower(value) == "unlimited" {
		return -1, nil
	}
	if value == "0" || strings.ToLower(value) == "disabled" {
		return 0, nil
	}

	// Remove % suffix if present
	value = strings.TrimSuffix(value, "%")

	// Parse as integer
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid percentage format: %s", value)
	}

	if n < 0 || n > 100 {
		return 0, fmt.Errorf("percentage must be between 0-100 or -1 for unlimited")
	}

	return n, nil
}

func (s *Sidekick) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	// Set defaults for WP mu-plugin options
	s.WPMuPluginEnabled = DefaultWPMuPluginEnabled
	s.WPMuPluginDir = DefaultWPMuPluginDir

	for d.Next() {
		for d.NextBlock(0) {
			key := d.Val()

			if !d.NextArg() {
				return d.ArgErr()
			}
			value := d.Val()

			switch key {
			case "cache_dir":
				s.CacheDir = value

			case "nocache":
				// Can be comma-separated or multiple arguments
				prefixes := strings.Split(value, ",")
				for d.NextArg() {
					prefixes = append(prefixes, strings.Split(d.Val(), ",")...)
				}
				for i := range prefixes {
					prefixes[i] = strings.TrimSpace(prefixes[i])
				}
				s.NoCache = prefixes

			case "nocache_query":
				// Same conventions as cache_key_queries: comma-separated or multiple
				// arguments, and an explicit "" means "no query-based bypass at all".
				names := strings.Split(value, ",")
				for d.NextArg() {
					names = append(names, strings.Split(d.Val(), ",")...)
				}
				s.NoCacheQuery = nonEmptyTrimmed(names)

			case "cache_ignore_queries":
				names := strings.Split(value, ",")
				for d.NextArg() {
					names = append(names, strings.Split(d.Val(), ",")...)
				}
				s.CacheIgnoreQueries = nonEmptyTrimmed(names)

			case "nocache_regex":
				value = strings.TrimSpace(value)
				if len(value) != 0 {
					_, err := regexp.Compile(value)
					if err != nil {
						return err
					}
				}
				s.NoCacheRegex = value

			case "nocache_home":
				b, err := strconv.ParseBool(value)
				if err != nil {
					return d.Errf("nocache_home must be true or false")
				}
				s.NoCacheHome = b

			case "bypass_cache_control":
				value = strings.ToLower(strings.TrimSpace(value))
				if value != bypassCacheControlPreserve && value != bypassCacheControlNoStore {
					return d.Errf("bypass_cache_control must be %q or %q",
						bypassCacheControlPreserve, bypassCacheControlNoStore)
				}
				s.BypassCacheControl = value

			case "static_asset_regex":
				value = strings.TrimSpace(value)
				if len(value) != 0 {
					_, err := regexp.Compile(value)
					if err != nil {
						return err
					}
				}
				s.StaticAssetRegex = value

			case "cache_response_codes":
				codes := strings.Split(value, ",")
				for d.NextArg() {
					codes = append(codes, strings.Split(d.Val(), ",")...)
				}
				s.CacheResponseCodes = make([]string, len(codes))
				for i, code := range codes {
					s.CacheResponseCodes[i] = normalizeResponseCode(code)
				}

			case "cache_ttl":
				ttl, err := strconv.Atoi(value)
				if err != nil {
					return d.Errf("invalid cache_ttl value: %v", err)
				}
				s.CacheTTL = ttl

			case "purge_path":
				// Validate that it's an absolute path with only allowed chars
				if !strings.HasPrefix(value, "/") {
					return d.Errf("purge_path must be an absolute path starting with /")
				}
				purgePathRegex := regexp.MustCompile(`^/[a-z0-9\-/_]*$`)
				if !purgePathRegex.MatchString(value) {
					return d.Errf("purge_path can only contain lowercase letters, numbers, hyphens, underscores, and forward slashes")
				}
				s.PurgePath = value

			case "purge_url":
				// Validate that it's a valid URL
				parsedURL, err := url.Parse(value)
				if err != nil {
					return d.Errf("purge_url must be a valid URL: %v", err)
				}
				if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
					return d.Errf("purge_url must use http or https scheme")
				}
				if parsedURL.Host == "" {
					return d.Errf("purge_url must include a host")
				}
				s.PurgeURL = value

			case "purge_header":
				s.PurgeHeader = strings.TrimSpace(value)

			case "purge_token":
				s.PurgeToken = strings.TrimSpace(value)

			case "cache_memory_item_max_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid cache_memory_item_max_size: %v", err)
				}
				s.CacheMemoryItemMaxSize = size

			case "cache_memory_max_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid cache_memory_max_size: %v", err)
				}
				s.CacheMemoryMaxSize = size

			case "cache_memory_max_percent":
				percent, err := parsePercent(value)
				if err != nil {
					return d.Errf("invalid cache_memory_max_percent: %v", err)
				}
				s.CacheMemoryMaxPercent = percent

			case "cache_memory_max_count":
				count, err := strconv.Atoi(value)
				if err != nil {
					return d.Errf("invalid cache_memory_max_count: %v", err)
				}
				s.CacheMemoryMaxCount = count

			case "cache_disk_item_max_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid cache_disk_item_max_size: %v", err)
				}
				s.CacheDiskItemMaxSize = size

			case "cache_disk_max_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid cache_disk_max_size: %v", err)
				}
				s.CacheDiskMaxSize = size

			case "cache_disk_max_percent":
				percent, err := parsePercent(value)
				if err != nil {
					return d.Errf("invalid cache_disk_max_percent: %v", err)
				}
				s.CacheDiskMaxPercent = percent

			case "cache_disk_max_count":
				count, err := strconv.Atoi(value)
				if err != nil {
					return d.Errf("invalid cache_disk_max_count: %v", err)
				}
				s.CacheDiskMaxCount = count

			case "compress_max_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid compress_max_size: %v", err)
				}
				s.CompressMaxSize = size

			case "range_fill":
				b, err := strconv.ParseBool(value)
				if err != nil {
					return d.Errf("range_fill must be true or false")
				}
				s.RangeFill = &b

			case "range_fill_max_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid range_fill_max_size: %v", err)
				}
				s.RangeFillMaxSize = size

			case "range_fill_collapse_wait":
				dur, err := caddy.ParseDuration(value)
				if err != nil {
					return d.Errf("invalid range_fill_collapse_wait: %v", err)
				}
				if dur < 0 {
					return d.Errf("range_fill_collapse_wait must not be negative")
				}
				s.RangeFillCollapseWait = caddy.Duration(dur)

			case "cache_disk_write_through":
				b, err := strconv.ParseBool(value)
				if err != nil {
					return d.Errf("cache_disk_write_through must be true or false")
				}
				s.CacheDiskWriteThrough = &b

			case "miss_collapse":
				b, err := strconv.ParseBool(value)
				if err != nil {
					return d.Errf("miss_collapse must be true or false")
				}
				s.MissCollapse = &b

			case "miss_collapse_wait":
				dur, err := caddy.ParseDuration(value)
				if err != nil {
					return d.Errf("invalid miss_collapse_wait: %v", err)
				}
				if dur <= 0 {
					return d.Errf("miss_collapse_wait must be positive (use miss_collapse false to disable)")
				}
				s.MissCollapseWait = caddy.Duration(dur)

			case "miss_collapse_max_waiters":
				n, err := strconv.Atoi(value)
				if err != nil || n <= 0 {
					return d.Errf("miss_collapse_max_waiters must be a positive integer")
				}
				s.MissCollapseMaxWaiters = n

			case "miss_collapse_pass_ttl":
				dur, err := caddy.ParseDuration(value)
				if err != nil {
					return d.Errf("invalid miss_collapse_pass_ttl: %v", err)
				}
				if dur < 0 {
					return d.Errf("miss_collapse_pass_ttl must not be negative")
				}
				s.MissCollapsePassTTL = caddy.Duration(dur)

			case "cache_memory_stream_to_disk_size":
				size, err := parseSize(value)
				if err != nil {
					return d.Errf("invalid cache_memory_stream_to_disk_size: %v", err)
				}
				s.CacheMemoryStreamToDiskSize = size

			case "cache_key_headers":
				// Check if value is explicitly empty
				if value == "" {
					// Mark as explicitly empty by setting to empty slice (not nil)
					s.CacheKeyHeaders = []string{}
					// Consume any remaining arguments
					for d.NextArg() {
						// Skip
					}
				} else {
					headers := strings.Split(value, ",")
					for d.NextArg() {
						headers = append(headers, strings.Split(d.Val(), ",")...)
					}
					for i := range headers {
						headers[i] = strings.TrimSpace(headers[i])
					}
					// Filter out empty strings
					var nonEmptyHeaders []string
					for _, h := range headers {
						if h != "" {
							nonEmptyHeaders = append(nonEmptyHeaders, h)
						}
					}
					if len(nonEmptyHeaders) > 0 {
						s.CacheKeyHeaders = nonEmptyHeaders
					} else {
						// All were empty after trimming, treat as explicitly empty
						s.CacheKeyHeaders = []string{}
					}
				}

			case "cache_key_queries":
				// Check if value is explicitly empty
				if value == "" {
					// Mark as explicitly empty by setting to empty slice (not nil)
					s.CacheKeyQueries = []string{}
					// Consume any remaining arguments
					for d.NextArg() {
						// Skip
					}
				} else {
					queries := strings.Split(value, ",")
					for d.NextArg() {
						queries = append(queries, strings.Split(d.Val(), ",")...)
					}
					for i := range queries {
						queries[i] = strings.TrimSpace(queries[i])
					}
					// Filter out empty strings
					var nonEmptyQueries []string
					for _, q := range queries {
						if q != "" {
							nonEmptyQueries = append(nonEmptyQueries, q)
						}
					}
					if len(nonEmptyQueries) > 0 {
						s.CacheKeyQueries = nonEmptyQueries
					} else {
						// All were empty after trimming, treat as explicitly empty
						s.CacheKeyQueries = []string{}
					}
				}

			case "cache_key_cookies":
				// Check if value is explicitly empty
				if value == "" {
					// Mark as explicitly empty by setting to empty slice (not nil)
					s.CacheKeyCookies = []string{}
					// Consume any remaining arguments
					for d.NextArg() {
						// Skip
					}
				} else {
					cookies := strings.Split(value, ",")
					for d.NextArg() {
						cookies = append(cookies, strings.Split(d.Val(), ",")...)
					}
					for i := range cookies {
						cookies[i] = strings.TrimSpace(cookies[i])
					}
					// Filter out empty strings
					var nonEmptyCookies []string
					for _, c := range cookies {
						if c != "" {
							nonEmptyCookies = append(nonEmptyCookies, c)
						}
					}
					if len(nonEmptyCookies) > 0 {
						s.CacheKeyCookies = nonEmptyCookies
					} else {
						// All were empty after trimming, treat as explicitly empty
						s.CacheKeyCookies = []string{}
					}
				}

			case "wp_mu_plugin_enabled":
				b, err := strconv.ParseBool(value)
				if err != nil {
					return d.Errf("wp_mu_plugin_enabled must be true or false")
				}
				s.WPMuPluginEnabled = b

			case "wp_mu_plugin_dir":
				s.WPMuPluginDir = value

			case "metrics":
				// Validate that it's an absolute path with only allowed chars
				if !strings.HasPrefix(value, "/") {
					return d.Errf("metrics path must be an absolute path starting with /")
				}
				metricsURIRegex := regexp.MustCompile(`^/[a-z0-9\-/_]*$`)
				if !metricsURIRegex.MatchString(value) {
					return d.Errf("metrics path can only contain lowercase letters, numbers, hyphens, underscores, and forward slashes")
				}
				s.Metrics = value

			default:
				return d.Errf("unknown subdirective: %s", key)
			}
		}
	}

	return nil
}

// Constants for default values
const (
	DefaultCacheDir            = "/var/www/html/wp-content/cache"
	DefaultMemoryItemMaxSize   = 4 * 1024 * 1024   // 4MB
	DefaultMemoryCacheMaxSize  = 128 * 1024 * 1024 // 128MB
	DefaultMemoryCacheMaxCount = 32 * 1024         // 32K items
	DefaultBypassDebugQuery    = "sidekick-nocache"
	// DefaultNoCache names WordPress's private application areas. /index.php/wp-json is
	// the second form of the REST API path, registered unconditionally by core
	// (rest_api_register_rewrites), and is otherwise cached like any other page.
	DefaultNoCache = "/wp-admin,/wp-json,/index.php/wp-json"
	// DefaultNoCacheQuery lists WordPress CORE query parameters whose responses are
	// specific to the requester: rest_route is the REST API on any path, and
	// unapproved + moderation-hash show a commenter their own comment while it is held
	// for moderation. Plugin parameters are deliberately not included.
	DefaultNoCacheQuery = "rest_route,unapproved,moderation-hash"
	// Defaults for the remaining list options, named so the value applied when an
	// option is unset and the base that +/- adjustments apply to are the same.
	DefaultCacheResponseCodes = "200,404,405"
	DefaultCacheKeyHeaders    = "Accept-Encoding"
	DefaultCacheKeyCookies    = "wordpress_logged_in_*,wordpress_sec_*,wp-settings-*"
	DefaultPurgePath          = "/__sidekick/purge"
	DefaultPurgeHeader        = "X-Sidekick-Purge"
	DefaultPurgeToken         = "dead-beef"
	CacheHeaderName           = "X-Sidekick-Cache" // Not configurable
	DefaultNoCacheRegex       = `\.(jpg|jpeg|png|gif|ico|css|js|svg|woff|woff2|ttf|eot|otf|mp4|webm|mp3|ogg|wav|pdf|zip|tar|gz|7z|exe|doc|docx|xls|xlsx|ppt|pptx)$`
	// DefaultStaticAssetRegex is deliberately conservative. It covers the asset
	// types whose bytes are served straight off disk and cannot vary by cookie,
	// and it deliberately EXCLUDES pdf/zip/archives/office documents and media
	// (mp4, mov, webm, mp3): those are the formats membership and
	// download-protection plugins gate behind a login check, and exempting them
	// would let one visitor's gated copy be shared with everyone. Widen this
	// per-site only when the site has no such plugin.
	DefaultStaticAssetRegex = `\.(css|js|mjs|map|jpg|jpeg|png|gif|webp|avif|svg|ico|woff|woff2|ttf|otf|eot)$`
	DefaultTTL              = 300
	DefaultDiskItemMaxSize  = 100 * 1024 * 1024       // 100MB
	DefaultDiskMaxSize      = 10 * 1024 * 1024 * 1024 // 10GB
	DefaultDiskMaxCount     = 100000                  // 100K items on disk
	DefaultStreamToDiskSize = 10 * 1024 * 1024        // 10MB
	DefaultBufferSize       = 32 * 1024               // 32KB buffer size
	// DefaultCompressMaxSize caps what is considered for compression before storing.
	// Above this, gzip/brotli cost more CPU and transient memory than the disk space
	// they save; for already-compressed payloads they save nothing at all.
	DefaultCompressMaxSize = 1 * 1024 * 1024 // 1MB
	// DefaultRangeFillCollapseWait bounds a follower's wait for an in-flight fill.
	// Short on purpose: a follower that waits longer than the origin would have taken
	// to answer its range directly has been made slower, not faster.
	DefaultRangeFillCollapseWait = 2 * time.Second
	// DefaultMissCollapseWait bounds a follower's wait for an ordinary page render.
	// Longer than the range default on purpose: a follower that gives up early
	// joins the same PHP queue the leader is already waiting in, so under load an
	// early fallback is slower than waiting, and it adds a duplicate render.
	DefaultMissCollapseWait = 15 * time.Second
	// DefaultMissCollapseMaxWaiters bounds followers queued behind one key.
	DefaultMissCollapseMaxWaiters = 256
	// DefaultMissCollapsePassTTL is the hit-for-pass window for uncacheable URLs.
	DefaultMissCollapsePassTTL = 30 * time.Second
	DefaultWPMuPluginEnabled   = true                                  // Enable mu-plugin management by default
	DefaultWPMuPluginDir       = "/var/www/html/wp-content/mu-plugins" // Default mu-plugins directory
)

func (s *Sidekick) Provision(ctx caddy.Context) error {
	s.logger = ctx.Logger(s)
	s.syncHandler = &SyncHandler{
		inFlight: make(map[string]*inflightFill),
	}

	// Validate mutually exclusive options
	if s.CacheMemoryMaxSize != 0 && s.CacheMemoryMaxPercent != 0 {
		return fmt.Errorf("cache_memory_max_size and cache_memory_max_percent are mutually exclusive")
	}
	if s.CacheDiskMaxSize != 0 && s.CacheDiskMaxPercent != 0 {
		return fmt.Errorf("cache_disk_max_size and cache_disk_max_percent are mutually exclusive")
	}

	// Initialize buffer pool
	s.bufferPool = &sync.Pool{
		New: func() interface{} {
			return bytes.NewBuffer(make([]byte, 0, DefaultBufferSize))
		},
	}

	// Load from environment variables with SIDEKICK_ prefix
	if s.Metrics == "" {
		s.Metrics = os.Getenv("SIDEKICK_METRICS")
		// Validate metrics path if provided via environment
		if s.Metrics != "" {
			if !strings.HasPrefix(s.Metrics, "/") {
				return fmt.Errorf("metrics path from SIDEKICK_METRICS must be an absolute path starting with /")
			}
			metricsURIRegex := regexp.MustCompile(`^/[a-z0-9\-/_]*$`)
			if !metricsURIRegex.MatchString(s.Metrics) {
				return fmt.Errorf("metrics path from SIDEKICK_METRICS can only contain lowercase letters, numbers, hyphens, underscores, and forward slashes")
			}
		}
	}

	if s.CacheDir == "" {
		s.CacheDir = os.Getenv("SIDEKICK_CACHE_DIR")
		if s.CacheDir == "" {
			s.CacheDir = DefaultCacheDir
		}
	}

	if s.CacheResponseCodes == nil {
		codes := os.Getenv("SIDEKICK_CACHE_RESPONSE_CODES")
		if codes == "" {
			codes = DefaultCacheResponseCodes
		}
		codeList := strings.Split(codes, ",")
		s.CacheResponseCodes = make([]string, len(codeList))

		for i, code := range codeList {
			s.CacheResponseCodes[i] = normalizeResponseCode(code)
		}
	}

	if s.NoCache == nil {
		prefixes := os.Getenv("SIDEKICK_NOCACHE")
		if prefixes == "" {
			prefixes = DefaultNoCache
		}
		s.NoCache = strings.Split(strings.TrimSpace(prefixes), ",")
		for i := range s.NoCache {
			s.NoCache[i] = strings.TrimSpace(s.NoCache[i])
		}
	}

	if s.NoCacheQuery == nil {
		names := os.Getenv("SIDEKICK_NOCACHE_QUERY")
		if names == "" {
			names = DefaultNoCacheQuery
		}
		s.NoCacheQuery = nonEmptyTrimmed(strings.Split(names, ","))
	} else if len(s.NoCacheQuery) == 0 {
		// Explicitly empty, warn but continue
		s.logger.Warn("nocache_query is explicitly empty, so ?rest_route= REST API requests will be cached")
	}

	if s.NoCacheRegex == "" {
		s.NoCacheRegex = os.Getenv("SIDEKICK_NOCACHE_REGEX")
		if s.NoCacheRegex == "" {
			s.NoCacheRegex = DefaultNoCacheRegex
		}
	}
	if s.NoCacheRegex != "" {
		rx, err := regexp.Compile(s.NoCacheRegex)
		if err != nil {
			return fmt.Errorf("invalid nocache_regex pattern: %v", err)
		}
		s.pathRx = rx
	}

	if s.StaticAssetRegex == "" {
		s.StaticAssetRegex = os.Getenv("SIDEKICK_STATIC_ASSET_REGEX")
		if s.StaticAssetRegex == "" {
			s.StaticAssetRegex = DefaultStaticAssetRegex
		}
	}
	if s.StaticAssetRegex != "" {
		rx, err := regexp.Compile(s.StaticAssetRegex)
		if err != nil {
			return fmt.Errorf("invalid static_asset_regex pattern: %v", err)
		}
		s.staticAssetRx = rx
	}

	if !s.NoCacheHome {
		if strings.ToLower(os.Getenv("SIDEKICK_NOCACHE_HOME")) == "true" {
			s.NoCacheHome = true
		}
	}

	// Internal bypass debug query
	s.bypassDebugQuery = DefaultBypassDebugQuery

	if s.CacheTTL == 0 {
		ttl := os.Getenv("SIDEKICK_CACHE_TTL")
		if ttl != "" {
			if n, err := strconv.Atoi(ttl); err == nil && n > 0 {
				s.CacheTTL = n
			}
		}
		if s.CacheTTL == 0 {
			s.CacheTTL = DefaultTTL
		}
	}

	if s.PurgePath == "" {
		s.PurgePath = os.Getenv("SIDEKICK_PURGE_PATH")
		if s.PurgePath == "" {
			s.PurgePath = DefaultPurgePath
		}
	}
	// Validate PurgePath format
	if !strings.HasPrefix(s.PurgePath, "/") {
		return fmt.Errorf("purge_path must be an absolute path starting with /")
	}
	if matched, _ := regexp.MatchString(`^/[a-z0-9\-/_]*$`, s.PurgePath); !matched {
		return fmt.Errorf("purge_path can only contain lowercase letters, numbers, hyphens, underscores, and forward slashes")
	}

	// Handle PurgeURL if provided
	if s.PurgeURL == "" {
		s.PurgeURL = os.Getenv("SIDEKICK_PURGE_URL")
	}
	if s.PurgeURL != "" {
		// Validate PurgeURL format
		parsedURL, err := url.Parse(s.PurgeURL)
		if err != nil {
			return fmt.Errorf("purge_url must be a valid URL: %v", err)
		}
		if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
			return fmt.Errorf("purge_url must use http or https scheme")
		}
		if parsedURL.Host == "" {
			return fmt.Errorf("purge_url must include a host")
		}
	}

	if s.PurgeHeader == "" {
		s.PurgeHeader = os.Getenv("SIDEKICK_PURGE_HEADER")
		if s.PurgeHeader == "" {
			s.PurgeHeader = DefaultPurgeHeader
		}
	}

	if s.PurgeToken == "" {
		s.PurgeToken = os.Getenv("SIDEKICK_PURGE_TOKEN")
		if s.PurgeToken == "" {
			s.PurgeToken = DefaultPurgeToken
		}
	}

	// Parse size configurations from environment if not set
	if s.CacheMemoryItemMaxSize == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_MEMORY_ITEM_MAX_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.CacheMemoryItemMaxSize = size
				s.logger.Debug("Memory item max size from environment",
					zap.String("env_value", envVal),
					zap.String("size", humanizeBytes(size)),
					zap.Int64("bytes", size))
			}
		}
		if s.CacheMemoryItemMaxSize == 0 {
			s.CacheMemoryItemMaxSize = DefaultMemoryItemMaxSize
			s.logger.Debug("Using default memory item max size",
				zap.String("size", humanizeBytes(DefaultMemoryItemMaxSize)),
				zap.Int64("bytes", DefaultMemoryItemMaxSize))
		}
	} else if s.CacheMemoryItemMaxSize > 0 {
		s.logger.Debug("Memory item max size configured",
			zap.String("size", humanizeBytes(s.CacheMemoryItemMaxSize)),
			zap.Int64("bytes", s.CacheMemoryItemMaxSize))
	}

	if s.CacheMemoryMaxSize == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_MEMORY_MAX_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.CacheMemoryMaxSize = size
			}
		}
		if s.CacheMemoryMaxSize == 0 {
			s.CacheMemoryMaxSize = DefaultMemoryCacheMaxSize
		}
	}

	if s.CacheMemoryMaxPercent == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_MEMORY_MAX_PERCENT"); envVal != "" {
			if percent, err := parsePercent(envVal); err == nil {
				s.CacheMemoryMaxPercent = percent
			}
		}
	}

	// Re-validate after loading from environment
	if s.CacheMemoryMaxSize != 0 && s.CacheMemoryMaxPercent != 0 {
		return fmt.Errorf("SIDEKICK_CACHE_MEMORY_MAX_SIZE and SIDEKICK_CACHE_MEMORY_MAX_PERCENT are mutually exclusive")
	}

	if s.CacheMemoryMaxCount == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_MEMORY_MAX_COUNT"); envVal != "" {
			if n, err := strconv.Atoi(envVal); err == nil {
				s.CacheMemoryMaxCount = n
			}
		}
		if s.CacheMemoryMaxCount == 0 {
			s.CacheMemoryMaxCount = DefaultMemoryCacheMaxCount
		}
	}

	if s.CacheDiskItemMaxSize == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_DISK_ITEM_MAX_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.CacheDiskItemMaxSize = size
			}
		}
		if s.CacheDiskItemMaxSize == 0 {
			s.CacheDiskItemMaxSize = DefaultDiskItemMaxSize
		}
	}

	if s.CacheDiskMaxSize == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_DISK_MAX_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.CacheDiskMaxSize = size
			}
		}
		if s.CacheDiskMaxSize == 0 && s.CacheDiskMaxPercent == 0 {
			s.CacheDiskMaxSize = DefaultDiskMaxSize
		}
	}

	if s.CacheDiskMaxPercent == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_DISK_MAX_PERCENT"); envVal != "" {
			if percent, err := parsePercent(envVal); err == nil {
				s.CacheDiskMaxPercent = percent
			}
		}
	}

	// Re-validate disk options after environment loading
	if s.CacheDiskMaxSize != 0 && s.CacheDiskMaxPercent != 0 {
		return fmt.Errorf("SIDEKICK_CACHE_DISK_MAX_SIZE and SIDEKICK_CACHE_DISK_MAX_PERCENT are mutually exclusive")
	}

	if s.CacheDiskMaxCount == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_DISK_MAX_COUNT"); envVal != "" {
			if n, err := strconv.Atoi(envVal); err == nil {
				s.CacheDiskMaxCount = n
				s.logger.Debug("Disk max count from environment",
					zap.String("env_value", envVal),
					zap.Int("count", n))
			}
		}
		if s.CacheDiskMaxCount == 0 {
			s.CacheDiskMaxCount = DefaultDiskMaxCount
			s.logger.Debug("Using default disk max count", zap.Int("count", DefaultDiskMaxCount))
		}
	} else if s.CacheDiskMaxCount != 0 {
		s.logger.Debug("Disk max count configured", zap.Int("count", s.CacheDiskMaxCount))
	}

	if s.CacheMemoryStreamToDiskSize == 0 {
		if envVal := os.Getenv("SIDEKICK_CACHE_MEMORY_STREAM_TO_DISK_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.CacheMemoryStreamToDiskSize = size
				s.logger.Debug("Memory stream to disk size from environment",
					zap.String("env_value", envVal),
					zap.String("size", humanizeBytes(size)),
					zap.Int64("bytes", size))
			}
		}
		if s.CacheMemoryStreamToDiskSize == 0 {
			s.CacheMemoryStreamToDiskSize = DefaultStreamToDiskSize
			s.logger.Debug("Using default stream to disk size",
				zap.String("size", humanizeBytes(DefaultStreamToDiskSize)),
				zap.Int64("bytes", DefaultStreamToDiskSize))
		}
	} else if s.CacheMemoryStreamToDiskSize > 0 {
		s.logger.Debug("Memory stream to disk size configured",
			zap.String("size", humanizeBytes(s.CacheMemoryStreamToDiskSize)),
			zap.Int64("bytes", s.CacheMemoryStreamToDiskSize))
	}

	// Compression ceiling. -1 (unlimited) disables the guard and restores the old
	// behavior of attempting compression on any body.
	if s.CompressMaxSize == 0 {
		if envVal := os.Getenv("SIDEKICK_COMPRESS_MAX_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.CompressMaxSize = size
			}
		}
		if s.CompressMaxSize == 0 {
			s.CompressMaxSize = DefaultCompressMaxSize
		}
	}

	if s.BypassCacheControl == "" {
		s.BypassCacheControl = strings.ToLower(strings.TrimSpace(os.Getenv("SIDEKICK_BYPASS_CACHE_CONTROL")))
	}
	switch s.BypassCacheControl {
	case "":
		s.BypassCacheControl = bypassCacheControlPreserve
	case bypassCacheControlPreserve, bypassCacheControlNoStore:
		// valid
	default:
		return fmt.Errorf("bypass_cache_control must be %q or %q, got %q",
			bypassCacheControlPreserve, bypassCacheControlNoStore, s.BypassCacheControl)
	}
	s.logger.Debug("Downstream cache header policy configured",
		zap.String("bypass_cache_control", s.BypassCacheControl))

	// Range fill defaults to enabled; nil here means it was never configured.
	if s.RangeFill == nil {
		enabled := true
		if envVal := os.Getenv("SIDEKICK_RANGE_FILL"); envVal != "" {
			if b, err := strconv.ParseBool(envVal); err == nil {
				enabled = b
			}
		}
		s.RangeFill = &enabled
	}

	// A fill larger than what the cache would ever accept is wasted work, so the
	// disk item ceiling is the natural default.
	if s.RangeFillMaxSize == 0 {
		if envVal := os.Getenv("SIDEKICK_RANGE_FILL_MAX_SIZE"); envVal != "" {
			if size, err := parseSize(envVal); err == nil {
				s.RangeFillMaxSize = size
			}
		}
		if s.RangeFillMaxSize == 0 {
			s.RangeFillMaxSize = s.CacheDiskItemMaxSize
		}
	}
	if s.RangeFillCollapseWait == 0 {
		if envVal := os.Getenv("SIDEKICK_RANGE_FILL_COLLAPSE_WAIT"); envVal != "" {
			if dur, err := caddy.ParseDuration(envVal); err == nil && dur >= 0 {
				s.RangeFillCollapseWait = caddy.Duration(dur)
			}
		}
		if s.RangeFillCollapseWait == 0 {
			s.RangeFillCollapseWait = caddy.Duration(DefaultRangeFillCollapseWait)
		}
	}
	s.logger.Debug("Range fill configured",
		zap.Bool("enabled", s.rangeFillEnabled()),
		zap.String("max_size", humanizeBytes(s.RangeFillMaxSize)),
		zap.Duration("collapse_wait", time.Duration(s.RangeFillCollapseWait)))

	// Ordinary miss collapsing: enabled unless explicitly disabled.
	if s.MissCollapse == nil {
		enabled := true
		if envVal := os.Getenv("SIDEKICK_MISS_COLLAPSE"); envVal != "" {
			if b, err := strconv.ParseBool(envVal); err == nil {
				enabled = b
			}
		}
		s.MissCollapse = &enabled
	}
	if s.MissCollapseWait <= 0 {
		s.MissCollapseWait = caddy.Duration(DefaultMissCollapseWait)
	}
	if s.MissCollapseMaxWaiters <= 0 {
		s.MissCollapseMaxWaiters = DefaultMissCollapseMaxWaiters
	}
	if s.MissCollapsePassTTL == 0 {
		s.MissCollapsePassTTL = caddy.Duration(DefaultMissCollapsePassTTL)
	}
	s.passMarks = newPassMarker(DefaultPassMarkerMax)

	// Two-tier write-through: disabled unless explicitly enabled.
	if s.CacheDiskWriteThrough == nil {
		enabled := false
		if envVal := os.Getenv("SIDEKICK_CACHE_DISK_WRITE_THROUGH"); envVal != "" {
			if b, err := strconv.ParseBool(envVal); err == nil {
				enabled = b
			}
		}
		s.CacheDiskWriteThrough = &enabled
	}
	s.logger.Debug("Miss collapse and tiering configured",
		zap.Bool("miss_collapse", s.missCollapseEnabled()),
		zap.Duration("miss_collapse_wait", time.Duration(s.MissCollapseWait)),
		zap.Int("miss_collapse_max_waiters", s.MissCollapseMaxWaiters),
		zap.Duration("miss_collapse_pass_ttl", time.Duration(s.MissCollapsePassTTL)),
		zap.Bool("cache_disk_write_through", *s.CacheDiskWriteThrough))

	// Load WP mu-plugin configuration
	// If not set by Caddyfile (which sets defaults in UnmarshalCaddyfile), set defaults
	if s.WPMuPluginDir == "" {
		s.WPMuPluginDir = DefaultWPMuPluginDir
	}

	// For the boolean, we need to check if it was explicitly set
	// Since Go initializes bools to false, we can't tell if false was set explicitly
	// or is just the zero value. So we'll use a special approach:
	// 1. If UnmarshalCaddyfile was called, it already set the default
	// 2. If not (direct struct creation), we need to set default
	// 3. Environment variable always overrides

	wpEnabledEnv := os.Getenv("SIDEKICK_WP_MU_PLUGIN_ENABLED")
	if wpEnabledEnv != "" {
		// Environment variable takes precedence
		enabled, err := strconv.ParseBool(wpEnabledEnv)
		if err != nil {
			s.logger.Warn("Invalid SIDEKICK_WP_MU_PLUGIN_ENABLED value, using default",
				zap.String("value", wpEnabledEnv),
				zap.Bool("default", DefaultWPMuPluginEnabled))
			s.WPMuPluginEnabled = DefaultWPMuPluginEnabled
		} else {
			s.WPMuPluginEnabled = enabled
		}
	} else if s.WPMuPluginDir == DefaultWPMuPluginDir && !s.WPMuPluginEnabled {
		// If dir is default and enabled is false, this likely means struct was created
		// directly without UnmarshalCaddyfile, so set the default
		s.WPMuPluginEnabled = DefaultWPMuPluginEnabled
	}

	// Load WP mu-plugin directory from environment (overrides if set)
	if wpDir := os.Getenv("SIDEKICK_WP_MU_PLUGIN_DIR"); wpDir != "" {
		s.WPMuPluginDir = wpDir
	}

	// Load cache key configuration from environment
	if s.CacheKeyHeaders == nil {
		if envVal := os.Getenv("SIDEKICK_CACHE_KEY_HEADERS"); envVal != "" {
			headers := strings.Split(envVal, ",")
			var nonEmptyHeaders []string
			for _, h := range headers {
				h = strings.TrimSpace(h)
				if h != "" {
					nonEmptyHeaders = append(nonEmptyHeaders, h)
				}
			}
			if len(nonEmptyHeaders) > 0 {
				s.CacheKeyHeaders = nonEmptyHeaders
			}
		} else {
			// Set default if not provided
			s.CacheKeyHeaders = strings.Split(DefaultCacheKeyHeaders, ",")
			s.logger.Info("Using default cache_key_headers", zap.Strings("headers", s.CacheKeyHeaders))
		}
	} else if len(s.CacheKeyHeaders) == 0 {
		// Explicitly empty, warn but continue
		s.logger.Warn("cache_key_headers is explicitly empty, which is not recommended")
	}

	if s.CacheKeyQueries == nil {
		if envVal := os.Getenv("SIDEKICK_CACHE_KEY_QUERIES"); envVal != "" {
			queries := strings.Split(envVal, ",")
			var nonEmptyQueries []string
			for _, q := range queries {
				q = strings.TrimSpace(q)
				if q != "" {
					nonEmptyQueries = append(nonEmptyQueries, q)
				}
			}
			if len(nonEmptyQueries) > 0 {
				s.CacheKeyQueries = nonEmptyQueries
			}
		} else {
			// Set default if not provided
			s.CacheKeyQueries = strings.Split(DefaultCacheKeyQueries, ",")
			s.logger.Info("Using default cache_key_queries", zap.Strings("queries", s.CacheKeyQueries))
		}
	} else if len(s.CacheKeyQueries) == 0 {
		// Explicitly empty, warn but continue
		s.logger.Warn("cache_key_queries is explicitly empty, so any request with a query parameter that is not ignored will bypass the cache")
	}

	if s.CacheIgnoreQueries == nil {
		names := os.Getenv("SIDEKICK_CACHE_IGNORE_QUERIES")
		if names == "" {
			names = DefaultCacheIgnoreQueries
		}
		s.CacheIgnoreQueries = nonEmptyTrimmed(strings.Split(names, ","))
	}

	if s.CacheKeyCookies == nil {
		if envVal := os.Getenv("SIDEKICK_CACHE_KEY_COOKIES"); envVal != "" {
			cookies := strings.Split(envVal, ",")
			var nonEmptyCookies []string
			for _, c := range cookies {
				c = strings.TrimSpace(c)
				if c != "" {
					nonEmptyCookies = append(nonEmptyCookies, c)
				}
			}
			if len(nonEmptyCookies) > 0 {
				s.CacheKeyCookies = nonEmptyCookies
			}
		} else {
			// Set default if not provided
			s.CacheKeyCookies = strings.Split(DefaultCacheKeyCookies, ",")
			s.logger.Info("Using default cache_key_cookies", zap.Strings("cookies", s.CacheKeyCookies))
		}
	} else if len(s.CacheKeyCookies) == 0 {
		// Explicitly empty, warn but continue
		s.logger.Warn("cache_key_cookies is explicitly empty, which is not recommended")
	}

	// Resolve +/- adjustments in list options against the built-in defaults (see
	// listadjust.go). Plain lists, including the defaults just applied, pass through.
	codeDefaults := strings.Split(DefaultCacheResponseCodes, ",")
	for i := range codeDefaults {
		codeDefaults[i] = normalizeResponseCode(codeDefaults[i])
	}
	for _, opt := range []struct {
		name   string
		values *[]string
		def    []string
	}{
		{"nocache", &s.NoCache, strings.Split(DefaultNoCache, ",")},
		{"nocache_query", &s.NoCacheQuery, strings.Split(DefaultNoCacheQuery, ",")},
		{"cache_key_queries", &s.CacheKeyQueries, strings.Split(DefaultCacheKeyQueries, ",")},
		{"cache_ignore_queries", &s.CacheIgnoreQueries, strings.Split(DefaultCacheIgnoreQueries, ",")},
		{"cache_key_headers", &s.CacheKeyHeaders, strings.Split(DefaultCacheKeyHeaders, ",")},
		{"cache_key_cookies", &s.CacheKeyCookies, strings.Split(DefaultCacheKeyCookies, ",")},
		{"cache_response_codes", &s.CacheResponseCodes, codeDefaults},
	} {
		resolved, err := resolveListAdjustments(opt.name, *opt.values, opt.def)
		if err != nil {
			return err
		}
		*opt.values = resolved
	}

	// Convert size values for storage initialization
	memMaxSize := int(s.CacheMemoryMaxSize)
	if s.CacheMemoryMaxSize < 0 {
		memMaxSize = -1 // Unlimited
		s.logger.Debug("Memory cache size set to unlimited")
	} else if s.CacheMemoryMaxSize == 0 {
		memMaxSize = 0 // Disabled
		s.logger.Debug("Memory cache disabled")
	} else {
		s.logger.Debug("Memory cache size configured",
			zap.String("size", humanizeBytes(s.CacheMemoryMaxSize)),
			zap.Int64("bytes", s.CacheMemoryMaxSize))
	}

	memMaxCount := s.CacheMemoryMaxCount
	if memMaxCount < 0 {
		memMaxCount = -1 // Unlimited
		s.logger.Debug("Memory cache item count set to unlimited")
	} else if memMaxCount == 0 {
		s.logger.Debug("Memory cache item count disabled")
	} else {
		s.logger.Debug("Memory cache item count configured", zap.Int("count", memMaxCount))
	}

	// Calculate actual memory size if percentage is used
	if s.CacheMemoryMaxPercent > 0 {
		totalMem := getTotalMemory()
		availMem := getAvailableMemory()
		memMaxSize = int(totalMem * int64(s.CacheMemoryMaxPercent) / 100)

		s.logger.Debug("Memory cache size calculated from percentage",
			zap.Int("percent", s.CacheMemoryMaxPercent),
			zap.String("total_memory", humanizeBytes(totalMem)),
			zap.String("available_memory", humanizeBytes(availMem)),
			zap.String("cache_size", humanizeBytes(int64(memMaxSize))),
			zap.Int64("cache_size_bytes", int64(memMaxSize)))

		// Warn if cache size exceeds available memory
		if int64(memMaxSize) > availMem {
			s.logger.Warn("Memory cache size exceeds available memory",
				zap.String("cache_size", humanizeBytes(int64(memMaxSize))),
				zap.String("available", humanizeBytes(availMem)),
				zap.String("recommendation", "Consider reducing cache_memory_max_percent"))
		}
	} else if s.CacheMemoryMaxSize > 0 {
		// Check fixed size against available memory
		availMem := getAvailableMemory()
		if s.CacheMemoryMaxSize > availMem {
			s.logger.Warn("Memory cache size exceeds available memory",
				zap.String("cache_size", humanizeBytes(s.CacheMemoryMaxSize)),
				zap.String("available", humanizeBytes(availMem)),
				zap.String("recommendation", "Consider reducing cache_memory_max_size"))
		}
	}

	// Calculate actual disk size if percentage is used
	diskMaxSize := int(s.CacheDiskMaxSize)
	if s.CacheDiskMaxPercent > 0 {
		totalDisk := getTotalDiskSpace(s.CacheDir)
		freeDisk := getFreeDiskSpace(s.CacheDir)
		diskMaxSize = int(totalDisk * int64(s.CacheDiskMaxPercent) / 100)

		s.logger.Debug("Disk cache size calculated from percentage",
			zap.Int("percent", s.CacheDiskMaxPercent),
			zap.String("total_disk", humanizeBytes(totalDisk)),
			zap.String("free_disk", humanizeBytes(freeDisk)),
			zap.String("cache_size", humanizeBytes(int64(diskMaxSize))),
			zap.Int64("cache_size_bytes", int64(diskMaxSize)))

		// Warn if cache size exceeds free disk space
		if int64(diskMaxSize) > freeDisk {
			s.logger.Warn("Disk cache size exceeds available disk space",
				zap.String("cache_size", humanizeBytes(int64(diskMaxSize))),
				zap.String("free_space", humanizeBytes(freeDisk)),
				zap.String("recommendation", "Consider reducing cache_disk_max_percent"))
		}
	} else if s.CacheDiskMaxSize < 0 {
		diskMaxSize = -1 // Unlimited
		s.logger.Debug("Disk cache size set to unlimited")
	} else if s.CacheDiskMaxSize == 0 {
		diskMaxSize = 0 // Disabled
		s.logger.Debug("Disk cache disabled")
	} else {
		// Check fixed size against free disk space
		freeDisk := getFreeDiskSpace(s.CacheDir)
		s.logger.Debug("Disk cache size configured",
			zap.String("size", humanizeBytes(s.CacheDiskMaxSize)),
			zap.Int64("bytes", s.CacheDiskMaxSize),
			zap.String("free_disk", humanizeBytes(freeDisk)))

		if s.CacheDiskMaxSize > freeDisk {
			s.logger.Warn("Disk cache size exceeds available disk space",
				zap.String("cache_size", humanizeBytes(s.CacheDiskMaxSize)),
				zap.String("free_space", humanizeBytes(freeDisk)),
				zap.String("recommendation", "Consider reducing cache_disk_max_size"))
		}
	}

	// Handle disk count limit
	diskMaxCount := s.CacheDiskMaxCount
	if diskMaxCount < 0 {
		diskMaxCount = -1 // Unlimited
		s.logger.Debug("Disk cache item count set to unlimited")
	} else if diskMaxCount == 0 {
		s.logger.Debug("Disk cache item count disabled")
	} else {
		s.logger.Debug("Disk cache item count configured", zap.Int("count", diskMaxCount))
	}

	// Validate that purge configuration is set when cache is enabled
	cacheEnabled := (memMaxSize > 0 && memMaxCount > 0) || (diskMaxSize > 0 && diskMaxCount > 0)
	if cacheEnabled {
		// These fields are required when cache is enabled
		if s.PurgePath == "" {
			return fmt.Errorf("purge_path is required when cache is enabled")
		}
		if s.PurgeHeader == "" {
			return fmt.Errorf("purge_header is required when cache is enabled")
		}
		if s.PurgeToken == "" {
			return fmt.Errorf("purge_token is required when cache is enabled")
		}
	}

	s.Storage = NewStorage(s.CacheDir, s.CacheTTL, int(s.CacheMemoryItemMaxSize), memMaxSize, memMaxCount,
		int(s.CacheDiskItemMaxSize), diskMaxSize, diskMaxCount, s.logger)
	s.Storage.SetCompressMaxSize(int(s.CompressMaxSize))
	if *s.CacheDiskWriteThrough {
		if diskMaxSize == 0 || diskMaxCount == 0 {
			s.logger.Warn("cache_disk_write_through has no effect while the disk tier is disabled")
		} else {
			s.Storage.SetWriteThrough(true, DefaultPersistConcurrency)
		}
	}
	s.logger.Debug("Compression ceiling configured",
		zap.String("compress_max_size", humanizeBytes(s.CompressMaxSize)))

	// Initialize global metrics collector only if metrics path is configured
	if s.Metrics != "" {
		metrics := GetOrCreateGlobalMetrics(s.logger)
		if metrics != nil {
			s.logger.Info("Sidekick cache metrics initialized",
				zap.String("configured_path", s.Metrics),
				zap.String("admin_api_endpoint", "/metrics/sidekick"),
				zap.String("caddy_metrics_endpoint", "/metrics"))
		}
	} else {
		s.logger.Debug("Sidekick metrics disabled - no metrics path configured")
	}

	// Start metrics updater if metrics are enabled
	metricsCollector := GetMetrics()
	if metricsCollector != nil {
		metricsCollector.StartMetricsUpdater(s.Storage, "default")
	}

	// Handle WordPress mu-plugins
	if err := s.manageMuPlugins(); err != nil {
		s.logger.Error("Failed to manage WordPress mu-plugins", zap.Error(err))
		// Non-fatal error, continue
	}

	return nil
}

func (Sidekick) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID: "http.handlers.sidekick",
		New: func() caddy.Module {
			return new(Sidekick)
		},
	}
}

// ServeHTTP implements the caddy.Handler interface.
func (s *Sidekick) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	return s.serve(w, r, next, defaultMissCollapseBudget)
}

// serve handles one request. collapseBudget is how many more times this request may
// wait behind another request's in-flight miss; collapsed followers re-enter here
// with a smaller budget so a chain of waits is always bounded.
func (s *Sidekick) serve(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler, collapseBudget int) error {
	startTime := time.Now()
	s.logger.Debug("HTTP Version", zap.String("Version", r.Proto))

	reqHdr := r.Header
	storage := s.Storage
	metrics := GetMetrics()

	// Handle purge requests
	if strings.HasPrefix(r.URL.Path, s.PurgePath) {
		return s.handlePurgeRequest(w, r, storage)
	}

	// only GET Method can cache
	if r.Method != "GET" {
		return next.ServeHTTP(w, r)
	}

	// Classify the query once: the bypass decision and the cache key both come from it.
	qc := s.classifyQuery(r.URL.RawQuery)

	// Check bypass conditions
	reason := s.bypassReasonFor(r, qc)

	hdr := w.Header()
	if reason != bypassNone {
		return s.serveBypass(w, r, next, s.computeKeyDims(r), bypassState(reason),
			bypassMetricReason(reason), startTime)
	}

	// Check for conditional requests (If-None-Match, If-Modified-Since)
	etag := r.Header.Get("If-None-Match")
	modifiedSince := r.Header.Get("If-Modified-Since")

	// Build cache key with configurable components
	cacheKey, keyDimensions := s.buildCacheKeyFor(r, qc)

	// Parse Accept-Encoding header
	requestEncoding := strings.Split(strings.Join(reqHdr["Accept-Encoding"], ","), ",")

	// Streaming fast path. When the stored bytes can go to the client unchanged,
	// serve them from an open file instead of reading the whole entry into memory —
	// otherwise a cached 34MB video costs 34MB of transient heap per viewer. Falls
	// through to the buffered path below for anything needing a transform.
	if !clientWantsCompression(requestEncoding) {
		served, err := s.tryServeStreamed(w, r, cacheKey, keyDimensions, etag, modifiedSince, metrics, startTime)
		if served {
			return err
		}
	}

	// Try to get from cache with read lock
	s.syncHandler.cacheMu.RLock()
	cacheData, cacheMeta, err := storage.Get(cacheKey)
	s.syncHandler.cacheMu.RUnlock()

	if err == nil {
		// Cache HIT

		// Hoisted above the 304 check because canRange depends on it.
		cachedEncoding := cacheMeta.HeaderValue("Content-Encoding")

		// A Range request can only be satisfied from a full, identity-encoded 200:
		// byte offsets are meaningless against a compressed or partial representation.
		canRange := r.Header.Get("Range") != "" &&
			cacheMeta.StateCode == http.StatusOK &&
			(cachedEncoding == "" || cachedEncoding == "identity")

		// Check for 304 Not Modified.
		//
		// Skipped for range requests: http.ServeContent below implements the full
		// RFC 9110 §13.2.1 ladder including If-Range, and having two independent
		// conditional implementations race means the less complete one can win.
		if !canRange && s.shouldReturn304(cacheMeta, etag, modifiedSince) {
			s.applyDownstreamCacheHeaders(w.Header(), keyDimensions, cacheStateNotModified, cacheMeta)
			w.WriteHeader(http.StatusNotModified)
			metrics.RecordResponseTime("hit", "default", time.Since(startTime))
			return nil
		}

		var selectedEncoding string
		dataToServe := cacheData

		// Debug logging
		s.logger.Debug("Processing cached response",
			zap.String("path", r.URL.Path),
			zap.String("cachedEncoding", cachedEncoding),
			zap.Strings("requestedEncodings", requestEncoding),
			zap.Int("cacheDataSize", len(cacheData)))

		// If cached data already has an encoding
		if cachedEncoding != "" && cachedEncoding != "identity" {
			// Check if client accepts this encoding
			clientAccepts := false
			for _, enc := range requestEncoding {
				enc = strings.TrimSpace(enc)
				if idx := strings.Index(enc, ";"); idx != -1 {
					enc = enc[:idx]
				}
				if enc == cachedEncoding || enc == "*" {
					clientAccepts = true
					break
				}
			}

			if clientAccepts {
				// Client accepts the cached encoding, serve as-is
				selectedEncoding = cachedEncoding
				dataToServe = cacheData
				s.logger.Debug("Serving cached data with existing encoding",
					zap.String("encoding", cachedEncoding))
			} else {
				// Client doesn't accept the cached encoding
				// For now, serve uncompressed (we'd need to decompress first to recompress)
				// This is a rare edge case
				selectedEncoding = ""
				dataToServe = cacheData
				s.logger.Debug("Client doesn't accept cached encoding, serving anyway",
					zap.String("cachedEncoding", cachedEncoding))
			}
		} else if canRange {
			// Serve the identity bytes untouched: the client asked for a byte range,
			// and those offsets only mean anything against the stored representation.
			selectedEncoding = ""
		} else {
			// Cached data is not compressed, compress based on client preference
			for _, enc := range requestEncoding {
				enc = strings.TrimSpace(enc)
				if idx := strings.Index(enc, ";"); idx != -1 {
					enc = enc[:idx]
				}

				switch enc {
				case "br", "gzip", "zstd":
					// Try to compress with this encoding
					if compressed, err := CompressForClient(cacheData, enc); err == nil {
						dataToServe = compressed
						selectedEncoding = enc
						s.logger.Debug("Compressed cached data",
							zap.String("encoding", enc),
							zap.Int("originalSize", len(cacheData)),
							zap.Int("compressedSize", len(compressed)))
						goto serveResponse
					}
				case "identity", "*":
					// Client accepts uncompressed
					selectedEncoding = ""
					goto serveResponse
				}
			}
			// If no encoding matched, serve uncompressed
			selectedEncoding = ""
		}

	serveResponse:
		// Serve from cache. Cache-Control/Age/Vary are applied further down, after
		// the cached metadata headers, so the chokepoint has the final say.
		hdr.Set(CacheHeaderName, "HIT")
		if selectedEncoding != "" {
			hdr.Set("Content-Encoding", selectedEncoding)
		}

		s.logger.Debug("Serving cached response",
			zap.String("path", r.URL.Path),
			zap.String("selectedEncoding", selectedEncoding),
			zap.Int("dataSize", len(dataToServe)),
			zap.Bool("isCompressed", selectedEncoding != ""))

		// Log first few bytes to debug compression
		if len(dataToServe) > 0 {
			preview := dataToServe
			if len(preview) > 20 {
				preview = preview[:20]
			}
			s.logger.Debug("Response data preview",
				zap.String("encoding", selectedEncoding),
				zap.ByteString("first_bytes", preview),
				zap.String("hex", fmt.Sprintf("%x", preview)))
		}

		s.applyCachedHeaders(hdr, cacheMeta, keyDimensions)

		if canRange {
			// ServeContent implements the whole partial-content state machine:
			// range parsing, If-Range, single and multipart ranges, Content-Range,
			// 416 and Accept-Ranges. It sets Content-Length itself from the selected
			// range, so it must not be pre-set here, and it reuses the Content-Type
			// and Etag already staged above rather than sniffing.
			http.ServeContent(w, r, "", cachedModTime(cacheMeta), bytes.NewReader(dataToServe))
			metrics.RecordRangeOperation("hit")
			metrics.RecordResponseTime("hit", "default", time.Since(startTime))
			return nil
		}

		// Set correct Content-Length for the data we're sending
		hdr.Set("Content-Length", strconv.Itoa(len(dataToServe)))

		w.WriteHeader(cacheMeta.StateCode)
		bytesWritten, writeErr := w.Write(dataToServe)
		if writeErr != nil {
			s.logger.Error("Error writing cached response", zap.Error(writeErr))
		} else {
			s.logger.Debug("Wrote response",
				zap.Int("bytesWritten", bytesWritten),
				zap.Int("expectedBytes", len(dataToServe)))
		}

		metrics.RecordResponseTime("hit", "default", time.Since(startTime))
		return nil
	}

	s.logger.Debug("sidekick - cache miss - "+cacheKey, zap.Error(err))

	// A click-ID value outside the safe character set may be served the page's entry
	// (above) but must never fill it: the page is rendered with that value visible to
	// PHP, and the entry is shared with every visitor to the page.
	if qc.ReadOnly {
		s.logger.Debug("sidekick - read-only miss", zap.String("param", qc.Param))
		return s.serveBypass(w, r, next, keyDimensions, cacheStateBypassQuery, "query_readonly", startTime)
	}

	isRangeFill := s.rangeFillEnabled() && r.Header.Get("Range") != ""

	// Ordinary (non-range) misses are collapsed too: for WordPress a miss is a full
	// PHP render, not a cheap file read. See collapse.go.
	collapseMiss := s.missCollapseEnabled() && r.Header.Get("Range") == ""

	// Register (or join) the in-flight fetch for this key.
	var fill *inflightFill
	var isLeader bool
	if collapseMiss && s.passMarks.active(cacheKey) {
		// Hit-for-pass: this URL recently produced an uncacheable response, so
		// do not make concurrent requests for it queue behind each other.
		metrics.RecordMissCollapse("pass_skipped")
		fill, isLeader = newPrivateFill(), true
	} else {
		fill, isLeader = s.syncHandler.acquireFill(cacheKey)
	}

	// Range fills read the WHOLE object upstream, so N concurrent cold requests
	// for one video would otherwise mean N full reads and N temp files.
	if isRangeFill && !isLeader {
		return s.awaitFill(w, r, next, fill, cacheKey, keyDimensions, metrics, startTime)
	}

	if collapseMiss && !isLeader {
		if collapseBudget > 0 {
			return s.awaitMissFill(w, r, next, fill, metrics, collapseBudget)
		}
		// Out of budget: render independently, without sharing the current
		// leader's store-once or waking its followers.
		fill, isLeader = newPrivateFill(), true
	}
	publishOutcome := collapseMiss && isLeader

	// Create custom writer to capture response
	buf := s.bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	nw := NewResponseWriter(w, r, storage, s.logger, s, fill.once, cacheKey, buf, keyDimensions)
	if publishOutcome {
		// Release followers as soon as the response is known not to be stored,
		// instead of when the origin finishes streaming it. publishFillOutcome
		// still runs at the end to maintain the hit-for-pass table.
		nw.onBypass = func() {
			fill.outcome.Store(fillUncacheable)
			s.syncHandler.releaseFill(cacheKey, fill)
		}
	}
	defer func() {
		// A panic in the origin handler leaves a partial body in the capture; it
		// must not be stored or published as a fill. Re-panic after cleanup.
		recovered := recover()
		if recovered != nil {
			nw.abortFill()
		}
		metrics.RecordResponseTime("miss", "default", time.Since(startTime))
		// Close() reads the captured body out of buf, so the buffer must not go back
		// to the pool until after it returns — otherwise another request can check it
		// out and Reset() it from under us.
		if err := nw.Close(); err != nil {
			s.logger.Error("Error closing response writer", zap.Error(err))
		}
		s.bufferPool.Put(buf)
		if publishOutcome {
			s.publishFillOutcome(fill, cacheKey, nw, metrics)
			metrics.RecordMissCollapse("leader")
		}
		// Release only after the store has completed, so a follower woken by this
		// finds the entry actually present. The previous implementation deleted the
		// record immediately in a goroutine, which made it useless for coordination.
		s.syncHandler.releaseFill(cacheKey, fill)
		if recovered != nil {
			panic(recovered)
		}
	}()

	// Range fill: nothing in the request path can cache a partial response, so a
	// range request on a cold key would bypass forever and the entry would never be
	// created. Fetch the FULL representation with Range stripped, capture it for the
	// cache, then serve the client's actual range out of that capture. Every
	// subsequent range request for this URL is then a plain cache hit.
	if s.rangeFillEnabled() && r.Header.Get("Range") != "" {
		return s.serveRangeFill(w, r, next, nw, metrics, startTime)
	}

	if err := next.ServeHTTP(nw, r); err != nil {
		// The origin failed mid-response (upstream error, client gone): whatever
		// was captured is incomplete and must not become a cache entry.
		nw.abortFill()
		return err
	}
	nw.verifyComplete()
	return nil
}

// awaitFill is the follower side of request collapsing. It waits, briefly, for the
// leader's fill to land and then serves the range from cache.
//
// It is best-effort by construction and degrades open: on timeout, on client
// disconnect, or if the leader produced nothing cacheable, the request falls through
// to a plain pass-through of the ORIGINAL range request. The origin answers it
// directly, which is correct and cheap. A follower therefore never blocks
// indefinitely and never fails a request that would otherwise have succeeded — the
// worst case is exactly the behavior we had before collapsing existed.
func (s *Sidekick) awaitFill(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler,
	fill *inflightFill, cacheKey string, dims keyDims,
	metrics *MetricsCollector, startTime time.Time) error {

	wait := time.Duration(s.RangeFillCollapseWait)
	if wait <= 0 {
		wait = DefaultRangeFillCollapseWait
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-fill.done:
		s.syncHandler.cacheMu.RLock()
		cacheData, cacheMeta, err := s.Storage.Get(cacheKey)
		s.syncHandler.cacheMu.RUnlock()

		// Serve the range from what the leader stored, subject to the same
		// preconditions as an ordinary range hit.
		if err == nil && cacheMeta != nil && cacheMeta.StateCode == http.StatusOK {
			enc := cacheMeta.HeaderValue("Content-Encoding")
			if enc == "" || enc == "identity" {
				hdr := w.Header()
				hdr.Set(CacheHeaderName, "HIT")
				s.applyCachedHeaders(hdr, cacheMeta, dims)
				hdr.Del("Content-Length")

				http.ServeContent(w, r, "", cachedModTime(cacheMeta), bytes.NewReader(cacheData))
				metrics.RecordRangeOperation("collapsed")
				metrics.RecordResponseTime("hit", "default", time.Since(startTime))
				return nil
			}
		}

		s.logger.Debug("Collapsed range follower found no usable entry, passing through",
			zap.String("path", r.URL.Path), zap.Error(err))

	case <-r.Context().Done():
		// Client went away; nothing useful left to do.
		return r.Context().Err()

	case <-timer.C:
		s.logger.Debug("Collapsed range follower timed out, passing through",
			zap.String("path", r.URL.Path), zap.Duration("waited", wait))
	}

	// Degrade open: let the origin answer the original range request directly.
	// Policy, not private — this is ordinary public content that Sidekick simply is
	// not serving from cache right now, so the origin's directives should stand.
	bw := newBypassResponseWriter(w, s, dims, cacheStateBypassPolicy)
	metrics.RecordRangeOperation("collapse_fallback")
	err := next.ServeHTTP(bw, r)
	bw.applyHeaders(http.StatusOK)
	metrics.RecordResponseTime("bypass", "default", time.Since(startTime))
	return err
}

// serveRangeFill handles a cache miss for a range request by fetching the whole
// object once, so the cache is populated and the range is answered from it.
func (s *Sidekick) serveRangeFill(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler,
	nw *ResponseWriter, metrics *MetricsCollector, startTime time.Time) error {

	fullReq := r.Clone(r.Context())
	fullReq.Header.Del("Range")
	fullReq.Header.Del("If-Range")

	nw.captureOnly = true

	if err := next.ServeHTTP(nw, fullReq); err != nil {
		nw.abortFill()
		return err
	}
	nw.verifyComplete()

	// The fill was given up mid-flight — not a cacheable 200, or it outgrew the
	// cacheable size — and the full response has already been streamed to the
	// client. Nothing left to do; the client got a complete answer, just not a 206.
	if nw.fillAbandoned {
		s.logger.Debug("Range fill abandoned, response streamed in full",
			zap.Int("status", nw.Status()), zap.String("path", r.URL.Path))
		metrics.RecordResponseTime("miss", "default", time.Since(startTime))
		return nil
	}

	reader, size, err := nw.CapturedReader()
	if err != nil {
		s.logger.Error("Range fill capture unreadable, replaying verbatim", zap.Error(err))
		return nw.ReplayCaptured(w)
	}

	// Oversized objects are relayed whole rather than ranged. maxCacheableSize
	// normally trips first, so this is the backstop for the case where the two
	// limits are configured independently.
	if s.RangeFillMaxSize > 0 && size > s.RangeFillMaxSize {
		s.logger.Debug("Range fill exceeded range_fill_max_size, replaying verbatim",
			zap.Int64("size", size), zap.Int64("limit", s.RangeFillMaxSize))
		return nw.ReplayCaptured(w)
	}

	hdr := w.Header()
	hdr.Del("Content-Length") // ServeContent computes this from the selected range

	http.ServeContent(w, r, "", time.Time{}, reader)
	metrics.RecordRangeOperation("fill")
	metrics.RecordResponseTime("miss", "default", time.Since(startTime))
	return nil
}

func (s *Sidekick) handlePurgeRequest(w http.ResponseWriter, r *http.Request, storage *Storage) error {
	// Only accept POST requests
	if r.Method != "POST" {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return nil
	}

	// Validate purge token
	reqHdr := r.Header
	token := reqHdr.Get(s.PurgeHeader)

	if s.PurgeToken != "" && token != s.PurgeToken {
		s.logger.Warn("sidekick - purge - invalid token", zap.String("path", r.URL.Path))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return nil
	}

	// Parse request body for paths
	var purgeRequest struct {
		Paths []string `json:"paths"`
	}

	// Read body if present
	if r.Body != nil {
		defer func() {
			_ = r.Body.Close()
		}()
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			s.logger.Error("Error reading purge request body", zap.Error(err))
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return nil
		}

		// Only parse if body is not empty
		if len(bodyBytes) > 0 {
			if err := json.Unmarshal(bodyBytes, &purgeRequest); err != nil {
				// Body is not valid JSON, treat as empty request
				purgeRequest.Paths = nil
			}
		}
	}

	// Use write lock for purge operations
	s.syncHandler.cacheMu.Lock()
	defer s.syncHandler.cacheMu.Unlock()

	// "/*" matches every stored entry (each one records a path starting with "/"),
	// so it is a full flush. Doing it as one would otherwise mean a metadata scan
	// and a per-entry delete across the whole cache, under this lock.
	purgeAll := len(purgeRequest.Paths) == 0
	for _, p := range purgeRequest.Paths {
		if strings.TrimSpace(p) == "/*" {
			purgeAll = true
			break
		}
	}

	// If no paths specified or empty body, purge everything
	if purgeAll {
		s.logger.Debug("sidekick - purge all cache")
		err := storage.Flush()
		if err != nil {
			s.logger.Error("Error flushing cache", zap.Error(err))
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return nil
		}
	} else {
		// Purge specific paths by checking metadata
		for _, path := range purgeRequest.Paths {
			s.logger.Debug("sidekick - purge specific path", zap.String("path", path))

			// Get all cache keys. With a write-through disk tier most keys are in
			// both lists, so dedupe before checking each one.
			cacheList := storage.List()
			allKeys := dedupeKeys(cacheList["mem"], cacheList["disk"], cacheList["pending"])

			s.logger.Debug("sidekick - total cache keys",
				zap.Int("memory_keys", len(cacheList["mem"])),
				zap.Int("disk_keys", len(cacheList["disk"])),
				zap.Int("total_keys", len(allKeys)))

			purgedCount := 0
			keysToPurge := []string{}

			// Handle wildcard patterns
			var pathMatcher func(string) bool
			if strings.Contains(path, "*") {
				// Convert wildcard pattern to regex
				pattern := regexp.QuoteMeta(path)
				pattern = strings.ReplaceAll(pattern, "\\*", ".*")
				re, err := regexp.Compile("^" + pattern + "$")
				if err != nil {
					s.logger.Error("Invalid wildcard pattern", zap.String("pattern", path), zap.Error(err))
					continue
				}
				pathMatcher = func(p string) bool {
					return re.MatchString(p)
				}
			} else {
				// Exact path match
				pathMatcher = func(p string) bool {
					return p == path
				}
			}

			// Check each cached item's metadata
			for _, key := range allKeys {
				// Get metadata without loading the full content
				var meta *Metadata

				// Check memory cache first. Peek, not Get: a purge scan must not
				// reorder the LRU and make every entry look recently used.
				memCache := storage.GetMemCache()
				if memCache != nil {
					if cacheItem, ok := memCache.Peek(key); ok && cacheItem != nil && (*cacheItem).Metadata != nil {
						meta = (*cacheItem).Metadata
						s.logger.Debug("sidekick - found metadata in memory",
							zap.String("key", key),
							zap.String("path", meta.Path))
					}
				}

				// Then the disk index, which already holds each entry's path in
				// memory (recorded at store time and by LoadIndex). Reading
				// metadata.json per key is only the fallback for entries without
				// one; doing it for every disk key made a single-path purge read
				// the whole cache from disk.
				// A queued write-through entry that has left memory but is not
				// on disk yet: purging it cancels the queued write.
				if meta == nil {
					meta = storage.PendingMetadata(key)
				}

				if meta == nil {
					if diskCache := storage.GetDiskCache(); diskCache != nil {
						if item, ok := diskCache.Peek(key); ok && item.Metadata != nil && item.Metadata.Path != "" {
							meta = item.Metadata
						}
					}
				}

				if meta == nil {
					diskCache := storage.GetDiskCache()
					if diskCache != nil {
						if item, ok := diskCache.Peek(key); ok {
							// Load just the metadata
							metaPath := filepath.Join(item.Path, "metadata.json")
							tempMeta := &Metadata{}
							if err := tempMeta.LoadFromFile(metaPath); err == nil {
								meta = tempMeta
								s.logger.Debug("sidekick - found metadata on disk",
									zap.String("key", key),
									zap.String("path", meta.Path),
									zap.String("metaPath", metaPath))
							} else {
								s.logger.Debug("sidekick - failed to load metadata from disk",
									zap.String("key", key),
									zap.String("metaPath", metaPath),
									zap.Error(err))
							}
						}
					}
				}

				// Check if this entry's path matches
				if meta != nil {
					s.logger.Debug("sidekick - checking path match",
						zap.String("key", key),
						zap.String("metaPath", meta.Path),
						zap.String("targetPath", path),
						zap.Bool("hasPath", meta.Path != ""),
						zap.Bool("matches", meta.Path != "" && pathMatcher(meta.Path)))

					if meta.Path != "" && pathMatcher(meta.Path) {
						keysToPurge = append(keysToPurge, key)
						s.logger.Debug("sidekick - will purge key", zap.String("key", key))
					}
				} else {
					s.logger.Debug("sidekick - no metadata found for key", zap.String("key", key))
				}
			}

			// Purge all matching keys
			s.logger.Debug("sidekick - keys to purge",
				zap.String("path", path),
				zap.Int("count", len(keysToPurge)),
				zap.Strings("keys", keysToPurge))

			for _, key := range keysToPurge {
				if err := storage.Purge(key); err == nil {
					purgedCount++
					s.logger.Debug("sidekick - successfully purged key", zap.String("key", key))
				} else {
					s.logger.Error("sidekick - failed to purge key",
						zap.String("key", key),
						zap.Error(err))
				}
			}

			s.logger.Debug("sidekick - purge complete",
				zap.String("path", path),
				zap.Int("purged_count", purgedCount),
				zap.Int("target_count", len(keysToPurge)))
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(`{"status":"ok"}`)); err != nil {
		s.logger.Error("Error writing purge response", zap.Error(err))
	}
	return nil
}

// dedupeKeys concatenates key lists, dropping repeats while keeping first-seen order.
func dedupeKeys(lists ...[]string) []string {
	n := 0
	for _, l := range lists {
		n += len(l)
	}
	seen := make(map[string]struct{}, n)
	out := make([]string, 0, n)
	for _, l := range lists {
		for _, k := range l {
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	return out
}

// shouldBypass reports whether a request skips the cache, and WHY.
//
// The reason matters downstream: "Sidekick declines to store this" and "nobody may
// store this" are different statements, and collapsing them is what made every
// bypassed response no-store regardless of whether it was actually private.
func (s *Sidekick) shouldBypass(r *http.Request) bypassReason {
	return s.bypassReasonFor(r, s.classifyQuery(r.URL.RawQuery))
}

// bypassReasonFor is shouldBypass for a query that has already been classified, so
// ServeHTTP parses the query once and keys and bypasses from the same queryClass.
func (s *Sidekick) bypassReasonFor(r *http.Request, qc queryClass) bypassReason {
	// Check debug query parameter
	if s.bypassDebugQuery != "" && r.URL.Query().Has(s.bypassDebugQuery) {
		return bypassDebug
	}

	// Check query parameters that make a request PRIVATE, before every policy rule:
	// nocache_query (WordPress serves the REST API at ANY path when ?rest_route= is
	// present, and the response is whatever that route returns, not the page the path
	// names; a path prefix such as /wp-json can never see this form), and queries Go
	// and PHP would read differently.
	if qc.Reason == bypassPrivate {
		s.logger.Debug("sidekick - bypass query", zap.String("param", qc.Param))
		return bypassPrivate
	}

	// RFC 9111 §3.5: a shared cache must not reuse a response to an authenticated
	// request. The key does not include Authorization, so storing one would hand an
	// authenticated response to anyone requesting the same URL.
	if r.Header.Get("Authorization") != "" {
		return bypassPrivate
	}

	// Check path prefixes. These are treated as PRIVATE: the prefix list names
	// application areas (/wp-admin, /wp-json, /sitepro) whose responses are
	// user-specific, not merely inconvenient to cache.
	for _, prefix := range s.NoCache {
		if prefix != "" && matchesNoCachePrefix(r.URL.Path, prefix) {
			s.logger.Debug("sidekick - bypass prefix", zap.String("prefix", prefix))
			return bypassPrivate
		}
	}

	// Check regex pattern. This is POLICY: the pattern names file types Sidekick
	// chooses not to store. The bytes are ordinary public content, so the browser
	// and any CDN should still be allowed to cache them.
	if s.pathRx != nil && s.pathRx.MatchString(r.URL.Path) {
		s.logger.Debug("sidekick - bypass regex", zap.String("regex", s.NoCacheRegex))
		return bypassPolicy
	}

	// Check home page. Also policy: an anonymous home page is public content that
	// Sidekick simply is not storing. A personalized one is still protected, because
	// a request carrying a configured cookie is forced private by keyDims regardless
	// of how it bypassed.
	if s.NoCacheHome && r.URL.Path == "/" {
		return bypassPolicy
	}

	// Check WordPress per-visitor cookies (privateCookiePrefixes).
	//
	// Static assets are exempt. WordPress scopes wordpress_logged_in_<hash> to "/"
	// (wp-includes/pluggable.php, COOKIEPATH), so a logged-in visitor sends it with
	// EVERY request — including stylesheets, scripts, fonts and images. Without this
	// exemption those requests all bypass the cache and hit the origin, even though
	// their bytes are identical to what an anonymous visitor receives.
	//
	// This is evaluated last on purpose: the nocache prefixes, nocache_regex and
	// nocache_home checks above all take precedence, so an explicitly excluded path
	// stays excluded even if it looks like a static asset.
	if !s.isStaticAsset(r.URL.Path) {
		cookies := r.Cookies()
		for _, cookie := range cookies {
			for _, prefix := range privateCookiePrefixes {
				if strings.HasPrefix(cookie.Name, prefix) {
					return bypassPrivate
				}
			}
		}
	}

	// An unkeyed query parameter. Last on purpose: it advertises the response as
	// cacheable downstream, so every private rule above must have had its say first.
	if qc.Reason == bypassQuery {
		s.logger.Debug("sidekick - bypass unkeyed query parameter", zap.String("param", qc.Param))
		return bypassQuery
	}

	return bypassNone
}

// privateCookiePrefixes name WordPress core cookies that make a page specific to the
// visitor carrying them:
//
//   - wordpress_logged_in_<hash>: a logged-in user.
//   - comment_author_<hash>, comment_author_email_<hash>, comment_author_url_<hash>: a
//     commenter who ticked "Save my name, email…". WordPress renders that visitor's
//     own comments that are still held for moderation into the page
//     (wp_get_unapproved_comment_author_email falls back to these cookies), so their
//     view of the page is theirs alone.
var privateCookiePrefixes = []string{"wordpress_logged_in", "comment_author_"}

// noCacheQueryNames returns the configured nocache_query names. Nil means the module
// was constructed without Provision (as in unit tests); the safe answer there is the
// default, not "nothing", because these are private responses.
func (s *Sidekick) noCacheQueryNames() []string {
	if s.NoCacheQuery == nil {
		return strings.Split(DefaultNoCacheQuery, ",")
	}
	return s.NoCacheQuery
}

// matchNoCacheQuery reports whether the query string carries a nocache_query parameter,
// comparing against the names PHP will register rather than Go's parse, so that
// "?rest.route=/" or "?rest_route[]=/" cannot slip past as something else.
func (s *Sidekick) matchNoCacheQuery(rawQuery string) (string, bool) {
	if rawQuery == "" {
		return "", false
	}
	names := s.noCacheQueryNames()
	if len(names) == 0 {
		return "", false
	}
	for _, got := range phpQueryNames(rawQuery) {
		for _, want := range names {
			if prefix, ok := strings.CutSuffix(want, "*"); ok {
				if strings.HasPrefix(got, prefix) {
					return got, true
				}
			} else if got == want {
				return got, true
			}
		}
	}
	return "", false
}

// matchesNoCachePrefix reports whether path falls under a nocache prefix, either at the
// site root or beneath one leading subsite segment.
//
// The second form exists for WordPress subdirectory multisite, where every subsite's
// system paths live under its own path (/<site>/wp-admin, /<site>/wp-json, ...).
// WordPress itself routes these by stripping one optional leading segment matching
// ([_0-9a-zA-Z-]+/)? (wp-admin/includes/network.php), and this mirrors that rule
// exactly. On a single site the only effect is that a path such as /news/wp-admin
// also bypasses, which can cost a cache hit but never serves wrong content.
func matchesNoCachePrefix(path, prefix string) bool {
	if strings.HasPrefix(path, prefix) {
		return true
	}
	if !strings.HasPrefix(prefix, "/") || len(path) < 2 || path[0] != '/' {
		return false
	}
	end := strings.IndexByte(path[1:], '/')
	if end <= 0 || !isWPSiteSegment(path[1:1+end]) {
		return false
	}
	return strings.HasPrefix(path[1+end:], prefix)
}

// isWPSiteSegment reports whether seg is a valid subdirectory-multisite site path
// segment under WordPress's own rewrite rule, [_0-9a-zA-Z-]+.
func isWPSiteSegment(seg string) bool {
	if seg == "" {
		return false
	}
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; {
		case c == '_', c == '-', '0' <= c && c <= '9', 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		default:
			return false
		}
	}
	return true
}

// nonEmptyTrimmed trims every entry and drops empty ones. It returns a non-nil empty
// slice when nothing remains, because a nil list means "not configured, use the
// default" while an empty one means "explicitly none".
func nonEmptyTrimmed(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// getTotalMemory returns the total system memory in bytes
func getTotalMemory() int64 {
	// Try to read from /proc/meminfo on Linux
	data, err := os.ReadFile("/proc/meminfo")
	if err == nil {
		lines := strings.Split(string(data), "\n")
		for _, line := range lines {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						return kb * 1024 // Convert KB to bytes
					}
				}
			}
		}
	}

	// Default to 1GB if we can't determine
	return 1024 * 1024 * 1024
}

// getAvailableMemory returns the available system memory in bytes
func getAvailableMemory() int64 {
	// Try to read from /proc/meminfo on Linux
	data, err := os.ReadFile("/proc/meminfo")
	if err == nil {
		lines := strings.Split(string(data), "\n")
		for _, line := range lines {
			// Try MemAvailable first (newer kernels)
			if strings.HasPrefix(line, "MemAvailable:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						return kb * 1024 // Convert KB to bytes
					}
				}
			}
			// Fallback to MemFree for older kernels
			if strings.HasPrefix(line, "MemFree:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						return kb * 1024 // Convert KB to bytes
					}
				}
			}
		}
	}

	// Default to 512MB if we can't determine
	return 512 * 1024 * 1024
}

// getTotalDiskSpace returns the total disk space for the given path in bytes
func getTotalDiskSpace(path string) int64 {
	// This is a simplified implementation
	// In production, you'd use syscall.Statfs or similar
	// Default to 100GB if we can't determine
	return 100 * 1024 * 1024 * 1024
}

// getFreeDiskSpace returns the free disk space for the given path in bytes
func getFreeDiskSpace(path string) int64 {
	// This is a simplified implementation
	// In production, you'd use syscall.Statfs or similar
	// Default to 50GB if we can't determine
	return 50 * 1024 * 1024 * 1024
}

// humanizeBytes converts bytes to human-readable format
func humanizeBytes(bytes int64) string {
	if bytes < 0 {
		return "unlimited"
	}
	if bytes == 0 {
		return "0B"
	}

	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%dB", bytes)
	}

	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	return fmt.Sprintf("%.1f%s", float64(bytes)/float64(div), units[exp+1])
}

// keyDims records which request dimensions were folded into the cache key for a
// given request. It exists so that the code deciding what varies the key and the
// code deciding whether the response may be stored by a SHARED cache (CloudFront,
// a corporate proxy, anything downstream) are driven by the same value and cannot
// drift apart.
//
// The invariant: if Cookies is true, the response is specific to whoever sent that
// cookie and must never be advertised as shareable. See applyDownstreamCacheHeaders.
type keyDims struct {
	// Headers lists the configured cache_key_headers actually present on the request.
	Headers []string
	// Cookies reports whether any cache_key_cookies pattern matched a cookie on
	// the request, meaning the cache key — and therefore the response — is
	// specific to that cookie value.
	Cookies bool
}

// rangeFillEnabled reports whether range-fill is active. A nil RangeFill means the
// module was constructed without Provision (as in unit tests), where the safe answer
// is off; Provision always resolves it to an explicit value.
func (s *Sidekick) rangeFillEnabled() bool {
	return s.RangeFill != nil && *s.RangeFill
}

// isStaticAsset reports whether a path's response bytes cannot vary by cookie.
// Such paths are served straight off disk, so one entry can safely be shared by
// logged-in and anonymous visitors alike.
func (s *Sidekick) isStaticAsset(path string) bool {
	return s.staticAssetRx != nil && s.staticAssetRx.MatchString(path)
}

// computeKeyDims determines which request dimensions vary the cache key. It is the
// single source of truth for that question: buildCacheKey uses it to build the key,
// and applyDownstreamCacheHeaders uses it to decide shareability.
func (s *Sidekick) computeKeyDims(r *http.Request) keyDims {
	var dims keyDims

	for _, hdr := range s.CacheKeyHeaders {
		// Host is part of the key unconditionally and is already implied by the
		// request URL, so it never belongs in Vary.
		if strings.EqualFold(hdr, "Host") {
			continue
		}
		if r.Header.Get(hdr) != "" {
			dims.Headers = append(dims.Headers, hdr)
		}
	}

	// Static assets are exempt from cookie keying: their bytes are identical for
	// every visitor, so varying on a session cookie would fragment the cache into
	// per-session copies of the same file and force each copy to be marked private.
	if s.isStaticAsset(r.URL.Path) {
		return dims
	}

	for _, cookiePattern := range s.CacheKeyCookies {
		if strings.Contains(cookiePattern, "*") {
			prefix := strings.TrimSuffix(cookiePattern, "*")
			for _, cookie := range r.Cookies() {
				if strings.HasPrefix(cookie.Name, prefix) {
					dims.Cookies = true
					break
				}
			}
		} else if _, err := r.Cookie(cookiePattern); err == nil {
			dims.Cookies = true
		}
		if dims.Cookies {
			break
		}
	}

	return dims
}

// buildCacheKey builds a cache key based on configured components. It also returns
// the dimensions that varied the key, which the caller MUST pass to
// applyDownstreamCacheHeaders so a cookie-varied response is never marked shareable.
func (s *Sidekick) buildCacheKey(r *http.Request) (string, keyDims) {
	return s.buildCacheKeyFor(r, s.classifyQuery(r.URL.RawQuery))
}

// buildCacheKeyFor is buildCacheKey for a query that has already been classified.
//
// Every component is written length-prefixed. Writing them back to back made the
// boundaries ambiguous: path "/ab=1" hashed like "/a" with query "b=1", and a path
// ending in "Accept-Encoding:gzip" like the bare path with that header.
func (s *Sidekick) buildCacheKeyFor(r *http.Request, qc queryClass) (string, keyDims) {
	dims := s.computeKeyDims(r)
	h := md5.New()
	field := func(v string) {
		_, _ = fmt.Fprintf(h, "%d:%s", len(v), v)
	}

	// Always include hostname to prevent cross-domain cache pollution.
	// In multi-domain setups (e.g., WordPress Multisite with a catch-all
	// Caddyfile block), different domains sharing the same path must have
	// separate cache entries. Note: r.Host is used instead of
	// r.Header.Get("Host") because Go's net/http promotes the Host header
	// to r.Host and removes it from the header map.
	field(r.Host)

	// Always include path
	field(r.URL.Path)

	// The keyed query parameters, canonically encoded (see classifyQuery).
	field(qc.Canonical)

	// Include configured headers.
	// Special case: Go's net/http promotes the Host header to r.Host and
	// removes it from r.Header, so r.Header.Get("Host") returns "".
	// Fall back to r.Host when the header name is "Host".
	for _, hdr := range s.CacheKeyHeaders {
		var val string
		if strings.EqualFold(hdr, "Host") {
			val = r.Host
		} else {
			val = r.Header.Get(hdr)
		}
		if val != "" {
			field(hdr)
			field(val)
		}
	}

	// Include configured cookies (with wildcard support). Skipped entirely for
	// static assets — see computeKeyDims — so those keys are cookie-free and the
	// resulting entry can be shared by every visitor.
	if dims.Cookies {
		for _, cookiePattern := range s.CacheKeyCookies {
			// Check if pattern contains wildcard
			if strings.Contains(cookiePattern, "*") {
				// Convert wildcard to prefix matching
				prefix := strings.TrimSuffix(cookiePattern, "*")
				for _, cookie := range r.Cookies() {
					if strings.HasPrefix(cookie.Name, prefix) {
						field(cookie.Name)
						field(cookie.Value)
					}
				}
			} else {
				// Exact match
				if cookie, err := r.Cookie(cookiePattern); err == nil {
					field(cookiePattern)
					field(cookie.Value)
				}
			}
		}
	}

	return fmt.Sprintf("%x", h.Sum(nil)), dims
}

// serveBypass passes a request to the upstream without touching the cache. The writer
// is wrapped so cache headers are applied AFTER the upstream handler has written its
// own — see bypassResponseWriter.
func (s *Sidekick) serveBypass(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler,
	dims keyDims, state cacheState, metricReason string, startTime time.Time) error {
	metrics := GetMetrics()
	bw := newBypassResponseWriter(w, s, dims, state)
	metrics.RecordCacheOperation("bypass", "true", "default")
	metrics.RecordBypassReason(metricReason)
	err := next.ServeHTTP(bw, r)
	bw.applyHeaders(http.StatusOK) // handlers that wrote nothing still get the headers
	metrics.RecordResponseTime("bypass", "default", time.Since(startTime))
	return err
}

// bypassMetricReason is the bounded label for the bypass counter. Never a parameter
// name: those are request-controlled and would explode the metric's cardinality.
func bypassMetricReason(reason bypassReason) string {
	switch reason {
	case bypassPolicy:
		return "policy"
	case bypassDebug:
		return "debug"
	case bypassQuery:
		return "query"
	default:
		return "private"
	}
}

// shouldReturn304 checks if we should return a 304 Not Modified response
// clientWantsCompression reports whether the buffered HIT path would compress an
// identity-encoded entry on the fly for this client.
//
// It mirrors the negotiation loop in ServeHTTP, including its first-match-wins
// semantics, and exists so the caller can decide whether the stored bytes may be
// streamed straight through before touching the body at all.
func clientWantsCompression(requestEncodings []string) bool {
	for _, enc := range requestEncodings {
		enc = strings.TrimSpace(enc)
		if idx := strings.Index(enc, ";"); idx != -1 {
			enc = enc[:idx]
		}
		switch enc {
		case "br", "gzip", "zstd":
			return true
		case "identity", "*":
			return false
		}
	}
	return false
}

// tryServeStreamed serves a cache hit directly from storage without materializing the
// body. It reports whether it handled the request; false means the caller should fall
// through to the buffered path.
//
// Deliberately narrow: only a full, identity-encoded 200 is served this way. Cached
// redirects and error statuses need their own status code written, and compressed
// entries keep the existing whole-body handling so that Range never applies to
// encoded bytes.
func (s *Sidekick) tryServeStreamed(w http.ResponseWriter, r *http.Request, cacheKey string,
	dims keyDims, etag, modifiedSince string,
	metrics *MetricsCollector, startTime time.Time) (bool, error) {

	s.syncHandler.cacheMu.RLock()
	reader, cacheMeta, size, err := s.Storage.GetReader(cacheKey)
	s.syncHandler.cacheMu.RUnlock()

	if err != nil {
		// Miss, expired, or compressed on disk — the buffered path deals with it.
		return false, nil
	}

	enc := cacheMeta.HeaderValue("Content-Encoding")
	if cacheMeta.StateCode != http.StatusOK || (enc != "" && enc != "identity") {
		_ = reader.Close()
		return false, nil
	}

	defer func() {
		if cerr := reader.Close(); cerr != nil {
			s.logger.Debug("Failed to close streamed cache reader", zap.Error(cerr))
		}
	}()

	canRange := r.Header.Get("Range") != ""

	// Conditional handling matches the buffered path: ServeContent owns it for range
	// requests, the local implementation handles everything else.
	if !canRange && s.shouldReturn304(cacheMeta, etag, modifiedSince) {
		s.applyDownstreamCacheHeaders(w.Header(), dims, cacheStateNotModified, cacheMeta)
		w.WriteHeader(http.StatusNotModified)
		metrics.RecordResponseTime("hit", "default", time.Since(startTime))
		return true, nil
	}

	s.logger.Debug("Serving cached response from storage without buffering",
		zap.String("path", r.URL.Path), zap.Int64("size", size), zap.Bool("range", canRange))

	hdr := w.Header()
	hdr.Set(CacheHeaderName, "HIT")
	s.applyCachedHeaders(hdr, cacheMeta, dims)
	hdr.Del("Content-Length") // ServeContent derives it from what it actually sends

	http.ServeContent(w, r, "", cachedModTime(cacheMeta), reader)

	if canRange {
		metrics.RecordRangeOperation("hit")
	}
	metrics.RecordResponseTime("hit", "default", time.Since(startTime))
	return true, nil
}

// applyCachedHeaders restores the stored response headers onto hdr and then applies
// the downstream cache-header chokepoint.
//
// The chokepoint runs LAST so that Cache-Control, Age, Pragma and Vary always come
// from the shareability decision rather than from whatever the origin happened to
// send when the entry was stored.
func (s *Sidekick) applyCachedHeaders(hdr http.Header, cacheMeta *Metadata, dims keyDims) {
	for _, kv := range cacheMeta.Header {
		if len(kv) != 2 {
			continue
		}
		// Skip headers we manage directly
		if kv[0] == "Content-Encoding" || kv[0] == "Content-Length" ||
			kv[0] == "Cache-Control" || kv[0] == "Age" || kv[0] == "Pragma" ||
			kv[0] == "Vary" || kv[0] == "X-Compression-Type" {
			// X-Compression-Type is the disk tier's internal storage marker,
			// not a response header.
			continue
		}
		hdr.Set(kv[0], kv[1])
	}

	s.applyDownstreamCacheHeaders(hdr, dims, cacheStateHit, cacheMeta)
}

// cachedModTime returns the cached Last-Modified as a time.Time, or the zero time if
// it is absent or unparseable. A zero modtime tells http.ServeContent to skip the
// date-based conditional checks while still honoring the ETag ones.
func cachedModTime(meta *Metadata) time.Time {
	if meta == nil {
		return time.Time{}
	}
	lm := meta.HeaderValue("Last-Modified")
	if lm == "" {
		return time.Time{}
	}
	t, err := http.ParseTime(lm)
	if err != nil {
		return time.Time{}
	}
	return t
}

// etagWeakMatch reports whether a candidate ETag from an If-None-Match list matches
// the stored validator under RFC 9110 §8.8.3.2 weak comparison, where W/"x" and "x"
// are considered equal.
func etagWeakMatch(candidate, stored string) bool {
	return strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(stored, "W/")
}

// shouldReturn304 evaluates the conditional request headers for a cache hit,
// following the RFC 9110 §13.2.1 precedence for steps 3 and 4:
//
//  3. If-None-Match, when present, decides on its own.
//  4. If-Modified-Since is consulted ONLY when If-None-Match is absent.
//
// Range requests do not reach here — http.ServeContent owns conditionals on that
// path so If-Range is handled by a single, complete implementation.
func (s *Sidekick) shouldReturn304(meta *Metadata, ifNoneMatch, ifModifiedSince string) bool {
	if meta == nil {
		return false
	}

	// Step 3: If-None-Match takes precedence and is decisive when present.
	if ifNoneMatch != "" {
		storedETag := meta.HeaderValue("Etag")
		if storedETag == "" {
			return false
		}

		// "*" matches any existing representation.
		if strings.TrimSpace(ifNoneMatch) == "*" {
			return true
		}

		// The header is a comma-separated list of entity tags.
		for _, candidate := range strings.Split(ifNoneMatch, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			if etagWeakMatch(candidate, storedETag) {
				return true
			}
		}
		return false
	}

	// Step 4: only reached when If-None-Match is absent.
	if ifModifiedSince != "" {
		lastModified := cachedModTime(meta)
		if lastModified.IsZero() {
			return false
		}

		since, err := http.ParseTime(ifModifiedSince)
		if err != nil {
			return false
		}

		// 304 when the representation has not been modified since the client's copy.
		// Compared at second granularity, which is all HTTP-date carries.
		return !lastModified.Truncate(time.Second).After(since.Truncate(time.Second))
	}

	return false
}

// bypassReason records WHY a request skipped the cache. It exists because
// "Sidekick declines to store this" and "nobody may store this" are different
// statements with different correct headers.
type bypassReason int

const (
	bypassNone bypassReason = iota
	// bypassPrivate: the response is specific to a user or session and must not be
	// stored by ANY cache.
	bypassPrivate
	// bypassPolicy: Sidekick chooses not to store it, but it is ordinary public
	// content. The origin's own cacheability directives are left alone so the
	// browser and any CDN can still cache it.
	bypassPolicy
	// bypassDebug: a diagnostic request, which must not pollute any cache.
	bypassDebug
	// bypassQuery: the query carries a parameter that is neither keyed nor ignored.
	// Sidekick cannot know whether it changes the page, so it does not store the
	// response; the content itself is ordinary public content, and downstream it is
	// as cacheable as a MISS (cacheStateBypassQuery). Evaluated after every private
	// rule, so a request that reaches it carries no private cookie or credentials.
	bypassQuery
)

// cacheState identifies which path produced a response, for the purpose of
// choosing downstream cache headers.
type cacheState int

const (
	cacheStateBypassPrivate cacheState = iota
	cacheStateBypassPolicy
	cacheStateBypassDebug
	cacheStateMiss
	cacheStateHit
	cacheStateNotModified
	// cacheStateBypassQuery: not stored because of an unkeyed query parameter (or a
	// click-ID value that may not fill the cache). Gets the headers a MISS would, as
	// long as the response is one Sidekick would have stored; see bypassResponseWriter.
	cacheStateBypassQuery
)

// bypassState maps a bypass reason onto the cache state used for header selection.
func bypassState(reason bypassReason) cacheState {
	switch reason {
	case bypassPolicy:
		return cacheStateBypassPolicy
	case bypassDebug:
		return cacheStateBypassDebug
	case bypassQuery:
		return cacheStateBypassQuery
	default:
		// bypassPrivate, and anything unrecognized, take the safe branch.
		return cacheStateBypassPrivate
	}
}

// Values for the bypass_cache_control option.
const (
	bypassCacheControlPreserve = "preserve"
	bypassCacheControlNoStore  = "nostore"
)

// applyDownstreamCacheHeaders is the ONLY place in this package that writes
// Cache-Control, Pragma, Age or Vary on a response. Every serving path routes
// through it so that the shareability decision is made once, from the same keyDims
// value that varied the cache key.
//
// The safety rule it enforces: a response whose cache key was varied by a cookie is
// specific to that visitor's session and must never be stored by a shared cache. It
// is emitted as "private, no-store" with Cookie in Vary. Sidekick's own cache still
// segments such entries correctly by key — the restriction is about what CloudFront,
// proxies and other intermediaries are permitted to do with the response.
//
// Callers MUST pass the keyDims returned by buildCacheKey (or computeKeyDims on
// paths that never build a key). Passing a zero keyDims for a request that did carry
// a matching cookie would reintroduce the leak this function exists to prevent.
func (s *Sidekick) applyDownstreamCacheHeaders(hdr http.Header, dims keyDims, state cacheState, cacheMeta *Metadata) {
	// Vary must be consistent across HIT, MISS and BYPASS for the same URL, or a
	// shared cache can store one variant and serve it for another. It lists every
	// request dimension that varies the cache key.
	vary := make([]string, 0, len(dims.Headers)+2)
	vary = append(vary, "Accept-Encoding")
	for _, h := range dims.Headers {
		if !strings.EqualFold(h, "Accept-Encoding") {
			vary = append(vary, h)
		}
	}
	if dims.Cookies {
		vary = append(vary, "Cookie")
	}
	hdr.Set("Vary", strings.Join(vary, ", "))

	// A cookie-varied response is private to one session, whatever produced it.
	// Vary: Cookie above is defense in depth for intermediaries that honor Vary but
	// mishandle private; this header is the actual guarantee.
	if dims.Cookies {
		hdr.Set("Cache-Control", "private, no-store")
		hdr.Set("Pragma", "no-cache")
		hdr.Del("Age")
		return
	}

	// Legacy escape hatch: restore the old blanket no-store on every non-hit path.
	// Exists so a bad rollout can be neutralized with a config push rather than a
	// redeploy; it should not be needed.
	if s.BypassCacheControl == bypassCacheControlNoStore &&
		state != cacheStateHit && state != cacheStateNotModified {
		hdr.Set("Cache-Control", "no-cache, no-store, must-revalidate")
		hdr.Set("Pragma", "no-cache")
		hdr.Del("Age")
		return
	}

	switch state {
	case cacheStateHit, cacheStateNotModified:
		if s.CacheTTL <= 0 || cacheMeta == nil || cacheMeta.Timestamp <= 0 {
			return
		}

		ageSeconds := time.Now().Unix() - cacheMeta.Timestamp
		if ageSeconds < 0 {
			ageSeconds = 0
		}

		remainingTTL := int64(s.CacheTTL) - ageSeconds
		if remainingTTL < 0 {
			remainingTTL = 0
		}

		hdr.Set("Cache-Control", fmt.Sprintf("public, max-age=%d", remainingTTL))
		hdr.Set("Age", fmt.Sprintf("%d", ageSeconds))

	case cacheStateMiss:
		// A MISS is exactly as cacheable downstream as a HIT — it simply was not in
		// Sidekick's cache yet. Marking it no-store meant the first viewer's copy
		// was discarded everywhere, so CloudFront re-fetched the same object from
		// origin forever. Emitting the same headers a HIT would makes the two
		// indistinguishable to an intermediary, which is the correct contract.
		//
		// Except when it sets a cookie: a shared cache may store the Set-Cookie and
		// replay it to other visitors (a session cookie, a shared cart). Sidekick
		// stores the body WITHOUT the cookie, so the HITs that follow are public;
		// only this one response is kept out of shared caches.
		if len(hdr.Values("Set-Cookie")) > 0 {
			hdr.Set("Cache-Control", "private, no-store")
			hdr.Del("Age")
			return
		}
		if s.CacheTTL <= 0 {
			return
		}
		hdr.Set("Cache-Control", fmt.Sprintf("public, max-age=%d", s.CacheTTL))
		hdr.Set("Age", "0")

	case cacheStateBypassQuery:
		// Not stored only because of the query (classifyQuery). The bypass writer
		// downgrades a response Sidekick would never have stored (status, deny-listed
		// headers) to cacheStateBypassPolicy, so what reaches here is a response that
		// would have been a cacheable MISS — and it gets a MISS's headers. Leaving the
		// origin's silence alone instead let CloudFront apply its own default TTL
		// (an hour, or a day under /wp-content/) to dynamic pages.
		if hdr.Get("Cache-Control") != "" || hdr.Get("Expires") != "" {
			// The origin spoke; its directives stand (including private/no-store).
			hdr.Del("Age")
			return
		}
		if len(hdr.Values("Set-Cookie")) > 0 {
			hdr.Set("Cache-Control", "private, no-store")
			hdr.Del("Age")
			return
		}
		if s.CacheTTL <= 0 {
			hdr.Del("Age")
			return
		}
		hdr.Set("Cache-Control", fmt.Sprintf("public, max-age=%d", s.CacheTTL))
		hdr.Set("Age", "0")

	case cacheStateBypassPrivate:
		hdr.Set("Cache-Control", "private, no-store")
		// Pragma is an HTTP/1.0 REQUEST header with no defined meaning in a
		// response. Kept only here, where the belt-and-braces is worth the noise.
		hdr.Set("Pragma", "no-cache")
		hdr.Del("Age")

	case cacheStateBypassDebug:
		hdr.Set("Cache-Control", "no-cache, no-store, must-revalidate")
		hdr.Del("Age")

	case cacheStateBypassPolicy:
		// Deliberately leaves Cache-Control alone. Sidekick declining to store a
		// response says nothing about whether the browser or a CDN may, so the
		// origin's own directives stand. Any stale Age from the origin is dropped
		// because Sidekick did not serve this from its cache.
		hdr.Del("Age")
	}
}

// Cleanup implements caddy.CleanerUpper
func (s *Sidekick) Cleanup() error {
	// Note: We don't cleanup the global metrics here as they may be shared
	// across multiple instances and should survive config reloads
	// The metrics will be cleaned up when the admin module is unloaded
	if s.logger != nil {
		s.logger.Debug("Sidekick cleanup called")
	}
	return nil
}

// Interface guard
var (
	_ caddy.Provisioner           = (*Sidekick)(nil)
	_ caddyhttp.MiddlewareHandler = (*Sidekick)(nil)
	_ caddyfile.Unmarshaler       = (*Sidekick)(nil)

	_ http.ResponseWriter = (*NopResponseWriter)(nil)
)

type NopResponseWriter map[string][]string

func (nop *NopResponseWriter) WriteHeader(statusCode int) {}

func (nop *NopResponseWriter) Write(buf []byte) (int, error) {
	return len(buf), nil
}

func (nop *NopResponseWriter) Header() http.Header {
	return http.Header(*nop)
}

// manageMuPlugins handles the WordPress mu-plugin deployment/removal
func (s *Sidekick) manageMuPlugins() error {
	// Get list of embedded files
	entries, err := fs.ReadDir(embeddedWPContent, "wp-content/mu-plugins")
	if err != nil {
		return fmt.Errorf("failed to read embedded mu-plugins: %w", err)
	}

	if s.WPMuPluginEnabled {
		// Check if parent directory exists
		parentDir := filepath.Dir(s.WPMuPluginDir)
		if _, err := os.Stat(parentDir); os.IsNotExist(err) {
			s.logger.Error("Cannot deploy mu-plugins: parent directory does not exist",
				zap.String("parent_dir", parentDir),
				zap.String("mu_plugin_dir", s.WPMuPluginDir))
			return nil // Non-fatal
		}

		// Create mu-plugins directory if it doesn't exist
		if _, err := os.Stat(s.WPMuPluginDir); os.IsNotExist(err) {
			s.logger.Warn("Creating mu-plugins directory",
				zap.String("path", s.WPMuPluginDir))
			if err := os.MkdirAll(s.WPMuPluginDir, 0755); err != nil {
				s.logger.Error("Failed to create mu-plugins directory",
					zap.String("path", s.WPMuPluginDir),
					zap.Error(err))
				return nil // Non-fatal
			}
		}

		// Deploy each file
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}

			fileName := entry.Name()
			srcPath := filepath.Join("wp-content/mu-plugins", fileName)
			dstPath := filepath.Join(s.WPMuPluginDir, fileName)

			// Read embedded file
			embeddedData, err := fs.ReadFile(embeddedWPContent, srcPath)
			if err != nil {
				s.logger.Error("Failed to read embedded file",
					zap.String("file", srcPath),
					zap.Error(err))
				continue
			}

			// Calculate embedded file checksum
			embeddedHash := sha256.Sum256(embeddedData)
			embeddedHashStr := hex.EncodeToString(embeddedHash[:])

			// Check if file exists and compare checksums
			shouldCopy := false
			if diskData, err := os.ReadFile(dstPath); err == nil {
				// File exists, check checksum
				diskHash := sha256.Sum256(diskData)
				diskHashStr := hex.EncodeToString(diskHash[:])

				if embeddedHashStr != diskHashStr {
					s.logger.Info("Updating mu-plugin file (checksum mismatch)",
						zap.String("file", fileName),
						zap.String("path", dstPath),
						zap.String("embedded_hash", embeddedHashStr),
						zap.String("disk_hash", diskHashStr))
					shouldCopy = true
				}
			} else if os.IsNotExist(err) {
				// File doesn't exist
				s.logger.Info("Installing mu-plugin file",
					zap.String("file", fileName),
					zap.String("path", dstPath))
				shouldCopy = true
			} else {
				// Other error reading file
				s.logger.Error("Failed to read existing file",
					zap.String("path", dstPath),
					zap.Error(err))
				continue
			}

			// Copy file if needed
			if shouldCopy {
				if err := os.WriteFile(dstPath, embeddedData, 0644); err != nil {
					s.logger.Error("Failed to write mu-plugin file",
						zap.String("path", dstPath),
						zap.Error(err))
					continue
				}
			}
		}
	} else {
		// Option is disabled, check if we should remove files
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}

			fileName := entry.Name()
			srcPath := filepath.Join("wp-content/mu-plugins", fileName)
			dstPath := filepath.Join(s.WPMuPluginDir, fileName)

			// Read embedded file for checksum
			embeddedData, err := fs.ReadFile(embeddedWPContent, srcPath)
			if err != nil {
				continue // Skip if we can't read embedded file
			}

			embeddedHash := sha256.Sum256(embeddedData)
			embeddedHashStr := hex.EncodeToString(embeddedHash[:])

			// Check if file exists on disk
			if diskData, err := os.ReadFile(dstPath); err == nil {
				// File exists, check if it matches our embedded version
				diskHash := sha256.Sum256(diskData)
				diskHashStr := hex.EncodeToString(diskHash[:])

				if embeddedHashStr == diskHashStr {
					// File matches, we created it, so remove it
					s.logger.Warn("Removing mu-plugin file (option disabled)",
						zap.String("file", fileName),
						zap.String("path", dstPath))

					if err := os.Remove(dstPath); err != nil {
						s.logger.Error("Failed to remove mu-plugin file",
							zap.String("path", dstPath),
							zap.Error(err))
					}
				}
			}
		}
	}

	return nil
}
