package sidekick

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// varyTestSidekick is a serving Sidekick with vary support enabled (as Provision
// configures it by default) and CF-IPCountry allowlisted in vary_headers.
func varyTestSidekick(t *testing.T) *Sidekick {
	t.Helper()
	s, _ := rangeTestSidekick(t)
	on := true
	s.RespectVary = &on
	s.VaryHeaders = []string{"Cf-Ipcountry"}
	return s
}

// countryOrigin renders a page whose body depends on CF-IPCountry and a currency
// cookie, and declares whatever it is told to.
type countryOrigin struct {
	calls  atomic.Int32
	vary   string
	cookie string // X-Sidekick-Vary declaration, if any
}

func (o *countryOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) error {
	o.calls.Add(1)
	if o.vary != "" {
		w.Header().Set("Vary", o.vary)
	}
	if o.cookie != "" {
		w.Header().Set(VaryCookieHeader, o.cookie)
	}
	w.Header().Set("Content-Type", "text/html")
	body := "country=" + r.Header.Get("CF-IPCountry")
	for _, c := range r.Cookies() {
		if strings.HasPrefix(c.Name, "aelia_cs_") {
			body += " " + c.Name + "=" + c.Value
		}
	}
	_, _ = io.WriteString(w, body)
	return nil
}

func get(t *testing.T, s *Sidekick, o *countryOrigin, path string, setup func(*http.Request)) *http.Response {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if setup != nil {
		setup(req)
	}
	rec := httptest.NewRecorder()
	require.NoError(t, s.ServeHTTP(rec, req, caddyhttp.HandlerFunc(o.ServeHTTP)))
	s.Storage.WaitForAsyncOps()
	return rec.Result()
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

func country(c string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("CF-IPCountry", c) }
}

func currency(v string) func(*http.Request) {
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "aelia_cs_selected_currency", Value: v})
		r.AddCookie(&http.Cookie{Name: "_ga", Value: "unrelated"})
	}
}

func cacheStatus(r *http.Response) string { return r.Header.Get(CacheHeaderName) }

// baseKeyFor is the key a request's vary marker (or unvaried response) lives under.
func baseKeyFor(s *Sidekick, path string) string {
	key, _ := s.buildCacheKey(httptest.NewRequest("GET", path, nil))
	return key
}

func purge(t *testing.T, s *Sidekick, reqBody string) {
	t.Helper()
	req := httptest.NewRequest("POST", s.PurgePath, strings.NewReader(reqBody))
	req.Header.Set(s.PurgeHeader, s.PurgeToken)
	rec := httptest.NewRecorder()
	require.NoError(t, s.ServeHTTP(rec, req, caddyhttp.HandlerFunc((&countryOrigin{}).ServeHTTP)))
	require.Equal(t, http.StatusOK, rec.Code)
	s.Storage.WaitForAsyncOps()
}

func storedKeys(s *Sidekick) int {
	l := s.Storage.List()
	return len(l["mem"]) + len(l["disk"])
}

func TestVary_AllowlistedHeaderSplitsVariantsAndNeverCrossServes(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "Accept-Encoding, CF-IPCountry"}

	us := get(t, s, o, "/pricing/", country("US"))
	assert.Equal(t, "MISS", cacheStatus(us))
	assert.Equal(t, "country=US", body(t, us))

	de := get(t, s, o, "/pricing/", country("DE"))
	assert.Equal(t, "MISS", cacheStatus(de), "a new country is a new variant")
	assert.Equal(t, "country=DE", body(t, de))

	us2 := get(t, s, o, "/pricing/", country("US"))
	assert.Equal(t, "HIT", cacheStatus(us2))
	assert.Equal(t, "country=US", body(t, us2))

	de2 := get(t, s, o, "/pricing/", country("DE"))
	assert.Equal(t, "HIT", cacheStatus(de2))
	assert.Equal(t, "country=DE", body(t, de2))

	none := get(t, s, o, "/pricing/", nil)
	assert.Equal(t, "MISS", cacheStatus(none), "an absent header is its own variant")
	assert.Equal(t, int32(3), o.calls.Load())

	for _, r := range []*http.Response{us, us2, de2} {
		assert.Contains(t, r.Header.Get("Vary"), "Cf-Ipcountry")
		assert.Equal(t, "no-store", r.Header.Get("Cloudflare-CDN-Cache-Control"),
			"CDNs that ignore Vary must not store a varied page")
		assert.Contains(t, r.Header.Get("Cache-Control"), "public")
	}

	// The spec lives in storage as a marker under the base key, never as a response.
	md, err := s.Storage.GetMetadata(baseKeyFor(s, "/pricing/"))
	require.NoError(t, err)
	require.True(t, md.isVaryMarker())
	assert.Equal(t, []string{"Cf-Ipcountry"}, md.Vary.Headers)
	assert.Equal(t, "/pricing/", md.Path, "markers carry the path so purge by path finds them")
}

func TestVary_UnlistedHeadersKeepLegacyBehavior(t *testing.T) {
	for _, v := range []string{"CF-IPCountry", "User-Agent", "Accept-Language", "Cookie", "*"} {
		t.Run(v, func(t *testing.T) {
			s, _ := rangeTestSidekick(t)
			on := true
			s.RespectVary = &on // vary_headers empty: the default
			o := &countryOrigin{vary: v}

			get(t, s, o, "/about/", func(r *http.Request) {
				country("US")(r)
				r.Header.Set("User-Agent", "a")
			})
			hit := get(t, s, o, "/about/", func(r *http.Request) {
				country("DE")(r)
				r.Header.Set("User-Agent", "b")
			})
			assert.Equal(t, "HIT", cacheStatus(hit), "an unlisted Vary token neither splits nor bypasses")
			assert.Equal(t, int32(1), o.calls.Load())
			assert.Equal(t, "Accept-Encoding", hit.Header.Get("Vary"))
			assert.Empty(t, hit.Header.Get("Cloudflare-CDN-Cache-Control"))
		})
	}
}

func TestVary_CookieDeclarationVariesOnValueAndIsStripped(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{cookie: "cookie=aelia_cs_selected_currency"}

	first := get(t, s, o, "/", nil)
	assert.Empty(t, first.Header.Get(VaryCookieHeader), "the declaration is never sent downstream")
	gbp := get(t, s, o, "/", currency("GBP"))
	assert.Equal(t, "MISS", cacheStatus(gbp))
	assert.Equal(t, "country= aelia_cs_selected_currency=GBP", body(t, gbp))

	gbp2 := get(t, s, o, "/", currency("GBP"))
	assert.Equal(t, "HIT", cacheStatus(gbp2))
	assert.Equal(t, "country= aelia_cs_selected_currency=GBP", body(t, gbp2))
	assert.Contains(t, gbp2.Header.Get("Vary"), "Cookie")
	assert.Contains(t, gbp2.Header.Get("Cache-Control"), "public",
		"a shared preference cookie is not private, unlike cache_key_cookies")
	assert.Empty(t, gbp2.Header.Get(VaryCookieHeader))

	anon := get(t, s, o, "/", nil)
	assert.Equal(t, "HIT", cacheStatus(anon))
	assert.Equal(t, "country=", body(t, anon), "visitors without the cookie share the default variant")
	assert.Equal(t, int32(2), o.calls.Load())
}

func TestVary_CookiePrefixPatternMatchesLikeCacheKeyCookies(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{cookie: "cookie=aelia_cs_*"}
	both := func(cur, country string) func(*http.Request) {
		return func(r *http.Request) {
			// Order on the request must not matter.
			r.AddCookie(&http.Cookie{Name: "aelia_cs_selected_country", Value: country})
			r.AddCookie(&http.Cookie{Name: "aelia_cs_selected_currency", Value: cur})
		}
	}
	swapped := func(cur, country string) func(*http.Request) {
		return func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "aelia_cs_selected_currency", Value: cur})
			r.AddCookie(&http.Cookie{Name: "aelia_cs_selected_country", Value: country})
		}
	}

	assert.Equal(t, "MISS", cacheStatus(get(t, s, o, "/shop/", both("EUR", "DE"))))
	assert.Equal(t, "HIT", cacheStatus(get(t, s, o, "/shop/", swapped("EUR", "DE"))))
	assert.Equal(t, "MISS", cacheStatus(get(t, s, o, "/shop/", both("EUR", "FR"))),
		"every cookie matching the prefix is part of the variant")
	assert.Equal(t, int32(2), o.calls.Load())
}

func TestVary_SpecChangeIsFollowed(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/p/", country("US"))

	// The site stops varying (plugin removed): the next miss is stored unvaried,
	// replacing the marker, and is then shared.
	o.vary = ""
	get(t, s, o, "/p/", country("DE"))
	hit := get(t, s, o, "/p/", country("FR"))
	assert.Equal(t, "HIT", cacheStatus(hit))
	assert.Equal(t, int32(2), o.calls.Load())

	md, err := s.Storage.GetMetadata(baseKeyFor(s, "/p/"))
	require.NoError(t, err)
	assert.False(t, md.isVaryMarker(), "a base key holds the response or the marker, never both")
}

func TestVary_MarkerEvictedBeforeVariantsIsRelearned(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/p/", country("US"))

	require.NoError(t, s.Storage.Purge(baseKeyFor(s, "/p/")))

	miss := get(t, s, o, "/p/", country("US"))
	assert.Equal(t, "MISS", cacheStatus(miss), "without its marker a variant cannot be found")
	assert.Equal(t, "country=US", body(t, miss))
	hit := get(t, s, o, "/p/", country("US"))
	assert.Equal(t, "HIT", cacheStatus(hit), "the next response relearns the marker")
	assert.Equal(t, "country=US", body(t, hit))
	assert.Equal(t, int32(2), o.calls.Load())
}

func TestVary_MarkerExpiringBeforeVariantsIsRelearned(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/p/", country("US"))

	md, err := s.Storage.GetMetadata(baseKeyFor(s, "/p/"))
	require.NoError(t, err)
	require.True(t, md.isVaryMarker())
	md.Timestamp = time.Now().Add(-2 * time.Duration(s.CacheTTL) * time.Second).Unix()

	assert.Equal(t, "MISS", cacheStatus(get(t, s, o, "/p/", country("US"))))
	hit := get(t, s, o, "/p/", country("US"))
	assert.Equal(t, "HIT", cacheStatus(hit))
	assert.Equal(t, "country=US", body(t, hit))
}

func TestVary_MarkerSurvivesRestart(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/p/", country("US"))

	// A new Storage over the same directory is what a restart sees.
	s.Storage = NewStorage(s.CacheDir, s.CacheTTL, 1024, 0, 0, 100*1024*1024, 500*1024*1024, 1000, s.logger)
	s.Storage.WaitForAsyncOps()

	hit := get(t, s, o, "/p/", country("US"))
	assert.Equal(t, "HIT", cacheStatus(hit), "the spec persists with the entries it describes")
	assert.Equal(t, "country=US", body(t, hit))
	assert.Equal(t, int32(1), o.calls.Load())
}

func TestVary_PurgeByPathRemovesMarkerAndEveryVariant(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/pricing/", country("US"))
	get(t, s, o, "/pricing/", country("DE"))
	require.Equal(t, 3, storedKeys(s), "one marker and two variants")

	purge(t, s, `{"paths":["/pricing/"]}`)

	assert.Equal(t, 0, storedKeys(s))
	_, err := s.Storage.GetMetadata(baseKeyFor(s, "/pricing/"))
	assert.ErrorIs(t, err, ErrCacheNotFound)
	assert.Equal(t, "MISS", cacheStatus(get(t, s, o, "/pricing/", country("US"))))
	assert.Equal(t, "MISS", cacheStatus(get(t, s, o, "/pricing/", country("DE"))))
}

func TestVary_FlushRemovesMarkers(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/pricing/", country("US"))

	purge(t, s, "")

	assert.Equal(t, 0, storedKeys(s))
	_, err := s.Storage.GetMetadata(baseKeyFor(s, "/pricing/"))
	assert.ErrorIs(t, err, ErrCacheNotFound)
}

func TestVary_MemoryMarkerReplacedByLargeUnvariedResponse(t *testing.T) {
	s := varyTestSidekick(t)
	// Memory tier on: the marker lands in memory, a large response on disk.
	s.Storage = NewStorage(s.CacheDir, s.CacheTTL, 64, 1024*1024, 100, 100*1024*1024, 500*1024*1024, 1000, s.logger)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/p/", country("US"))

	large := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		o.calls.Add(1)
		_, _ = io.WriteString(w, strings.Repeat("x", 4096))
		return nil
	})
	serve := func() *http.Response {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/p/", nil)
		country("DE")(req)
		require.NoError(t, s.ServeHTTP(rec, req, large))
		s.Storage.WaitForAsyncOps()
		return rec.Result()
	}
	assert.Equal(t, "MISS", cacheStatus(serve()))
	assert.Equal(t, "HIT", cacheStatus(serve()), "the old memory marker must not shadow the new disk entry")
}

func TestVary_BypassedResponseDescribesItsVary(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry, User-Agent", cookie: "cookie=aelia_cs_selected_currency"}

	// An unkeyed query parameter bypasses the cache.
	resp := get(t, s, o, "/p/?unlisted_param=1", country("US"))
	require.Equal(t, "BYPASS", cacheStatus(resp))
	vary := resp.Header.Get("Vary")
	assert.Contains(t, vary, "Cf-Ipcountry")
	assert.Contains(t, vary, "Cookie")
	assert.NotContains(t, vary, "User-Agent", "unlisted tokens keep the legacy rewrite")
	assert.Empty(t, resp.Header.Get(VaryCookieHeader))
	assert.Equal(t, "no-store", resp.Header.Get("CDN-Cache-Control"))

	off := false
	s.RespectVary = &off
	resp = get(t, s, o, "/p/?unlisted_param=1", country("US"))
	assert.Equal(t, "Accept-Encoding", resp.Header.Get("Vary"))
	assert.Empty(t, resp.Header.Get(VaryCookieHeader), "stripped even when vary support is off")
	assert.Empty(t, resp.Header.Get("CDN-Cache-Control"))
}

func TestVary_DisabledKeepsLegacyBehavior(t *testing.T) {
	s := varyTestSidekick(t)
	off := false
	s.RespectVary = &off
	o := &countryOrigin{vary: "CF-IPCountry", cookie: "cookie=aelia_cs_selected_currency"}
	first := get(t, s, o, "/p/", country("US"))
	assert.Empty(t, first.Header.Get(VaryCookieHeader))
	hit := get(t, s, o, "/p/", country("DE"))
	assert.Equal(t, "HIT", cacheStatus(hit))
	assert.Equal(t, "Accept-Encoding", hit.Header.Get("Vary"))
}

func TestVary_MarkerLeftWhileDisabledIsNeverServed(t *testing.T) {
	s := varyTestSidekick(t)
	o := &countryOrigin{vary: "CF-IPCountry"}
	get(t, s, o, "/p/", country("US"))

	off := false
	s.RespectVary = &off
	miss := get(t, s, o, "/p/", country("US"))
	assert.Equal(t, "MISS", cacheStatus(miss))
	assert.Equal(t, "country=US", body(t, miss))
	assert.Equal(t, "HIT", cacheStatus(get(t, s, o, "/p/", country("DE"))))
}

func TestParseResponseVary(t *testing.T) {
	h := http.Header{}
	h.Add("Vary", "accept-encoding, cf-ipcountry, cookie, *")
	h.Add("Vary", "X-Lang, cf-ipcountry, User-Agent")
	h.Set(VaryCookieHeader, "cookie=b, cookie=a ,value=ismobile, cookie=bad;name, cookie=*, cookie=a*b, cookie=pre_*")

	v := parseResponseVary(h, []string{"Cf-Ipcountry", "X-Lang"})
	assert.Equal(t, []string{"Cf-Ipcountry", "X-Lang"}, v.Headers)
	assert.Equal(t, []string{"a", "b", "pre_*"}, v.Cookies)

	v = parseResponseVary(h, nil)
	assert.Empty(t, v.Headers, "standard Vary is honored only for allowlisted headers")
	assert.Equal(t, []string{"a", "b", "pre_*"}, v.Cookies, "X-Sidekick-Vary needs no allowlist")
}

func TestNormalizeVaryHeaders(t *testing.T) {
	got, err := normalizeVaryHeaders([]string{" cf-ipcountry", "X-Lang", "CF-IPCountry", ""})
	require.NoError(t, err)
	assert.Equal(t, []string{"Cf-Ipcountry", "X-Lang"}, got)

	for _, bad := range []string{"Cookie", "*", "Accept-Encoding", "bad header"} {
		_, err := normalizeVaryHeaders([]string{bad})
		assert.Error(t, err, bad)
	}
}

func TestCookieMatches(t *testing.T) {
	assert.True(t, cookieMatches("wordpress_logged_in_*", "wordpress_logged_in_abc"))
	assert.True(t, cookieMatches("currency", "currency"))
	assert.False(t, cookieMatches("currency", "currency_x"))
	assert.False(t, cookieMatches("pre_*", "other"))
}

func TestProvision_VaryOptions(t *testing.T) {
	t.Setenv("SIDEKICK_CACHE_DIR", t.TempDir())

	t.Run("defaults", func(t *testing.T) {
		s := &Sidekick{WPMuPluginEnabled: false}
		require.NoError(t, s.Provision(caddy.Context{}))
		assert.True(t, s.respectVaryEnabled(), "X-Sidekick-Vary is on by default")
		assert.Empty(t, s.VaryHeaders, "standard Vary is opt-in per header")
		assert.True(t, s.varyCDNNoStoreEnabled())
	})

	t.Run("caddyfile", func(t *testing.T) {
		s := &Sidekick{}
		require.NoError(t, s.UnmarshalCaddyfile(caddyfile.NewTestDispenser(`sidekick {
			respect_vary false
			vary_headers cf-ipcountry,X-Lang X-Region
			vary_cdn_no_store false
		}`)))
		s.WPMuPluginEnabled = false
		require.NoError(t, s.Provision(caddy.Context{}))
		assert.False(t, s.respectVaryEnabled())
		assert.Equal(t, []string{"Cf-Ipcountry", "X-Lang", "X-Region"}, s.VaryHeaders)
		assert.False(t, s.varyCDNNoStoreEnabled())
	})

	t.Run("caddyfile rejects unkeyable headers", func(t *testing.T) {
		s := &Sidekick{}
		err := s.UnmarshalCaddyfile(caddyfile.NewTestDispenser(`sidekick {
			vary_headers Cookie
		}`))
		assert.ErrorContains(t, err, "vary_headers")
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("SIDEKICK_RESPECT_VARY", "false")
		t.Setenv("SIDEKICK_VARY_HEADERS", "CF-IPCountry, x-lang")
		t.Setenv("SIDEKICK_VARY_CDN_NO_STORE", "false")
		s := &Sidekick{WPMuPluginEnabled: false}
		require.NoError(t, s.Provision(caddy.Context{}))
		assert.False(t, s.respectVaryEnabled())
		assert.Equal(t, []string{"Cf-Ipcountry", "X-Lang"}, s.VaryHeaders)
		assert.False(t, s.varyCDNNoStoreEnabled())
	})

	t.Run("env rejects unkeyable headers", func(t *testing.T) {
		t.Setenv("SIDEKICK_VARY_HEADERS", "*")
		s := &Sidekick{WPMuPluginEnabled: false}
		assert.ErrorContains(t, s.Provision(caddy.Context{}), "vary_headers")
	})
}
