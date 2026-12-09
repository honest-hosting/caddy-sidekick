package sidekick

import (
	"crypto/md5"
	"fmt"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
)

// VaryCookieHeader is the response header an application uses to declare that a
// response varies on the VALUE of named cookies: "cookie=name1,cookie=prefix_*".
// Standard Vary can only name the whole Cookie header, which would split the cache
// per session. The syntax follows LiteSpeed's X-LiteSpeed-Vary, but only the
// cookie= form is supported; server-computed values (value=ismobile) are ignored.
//
// The header is consumed here and never sent downstream.
const VaryCookieHeader = "X-Sidekick-Vary"

// varySpec is what an origin response declared it varies on, beyond the
// dimensions Sidekick always keys on (host, path, configured query/headers/cookies)
// and Accept-Encoding, which Sidekick negotiates itself.
//
// A non-empty spec is persisted as a vary marker: an entry stored under the URL's
// base key in place of a response (see Metadata.Vary). Lookups that find a marker
// re-key to the request's variant, so the spec shares the TTL, eviction, purge,
// flush and persistence of every other entry.
type varySpec struct {
	// Headers holds canonical request header names from vary_headers, sorted.
	Headers []string `json:"h,omitempty"`
	// Cookies holds cookie names or "prefix*" patterns, sorted.
	Cookies []string `json:"c,omitempty"`
}

func (v varySpec) empty() bool { return len(v.Headers) == 0 && len(v.Cookies) == 0 }

// variantKey derives the storage key of this request's variant from the base key.
// Names are hashed with their values, and an absent header or cookie is encoded
// distinctly from an empty value.
func (v varySpec) variantKey(base string, r *http.Request) string {
	h := md5.New()
	field := func(tag byte, s string) {
		_, _ = fmt.Fprintf(h, "%c%d:%s", tag, len(s), s)
	}
	field('b', base)
	for _, name := range v.Headers {
		field('h', name)
		if values, ok := r.Header[name]; ok {
			field('=', strings.TrimSpace(strings.Join(values, ",")))
		}
	}
	if len(v.Cookies) > 0 {
		cookies := r.Cookies()
		for _, pattern := range v.Cookies {
			field('c', pattern)
			// Every matching cookie, in a stable order, so header order on the
			// request cannot split the variant.
			matched := make([][2]string, 0, 1)
			for _, c := range cookies {
				if cookieMatches(pattern, c.Name) {
					matched = append(matched, [2]string{c.Name, c.Value})
				}
			}
			slices.SortFunc(matched, func(a, b [2]string) int {
				if c := strings.Compare(a[0], b[0]); c != 0 {
					return c
				}
				return strings.Compare(a[1], b[1])
			})
			for _, m := range matched {
				field('n', m[0])
				field('=', m[1])
			}
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// cookieMatches applies the cookie name matching shared by cache_key_cookies and
// X-Sidekick-Vary: a trailing "*" matches by prefix, anything else exactly.
func cookieMatches(pattern, name string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, prefix)
	}
	return pattern == name
}

// parseResponseVary reads the vary declarations of an origin response.
//
// Standard Vary tokens are honored only for headers in allowed (vary_headers).
// Everything else keeps the pre-Vary behavior: it does not split the key and the
// downstream Vary is rewritten by applyDownstreamCacheHeaders. Accept-Encoding,
// Cookie and * are never keyed, even if listed.
//
// X-Sidekick-Vary cookie declarations are always honored: nothing emits that header
// by accident.
func parseResponseVary(hdr http.Header, allowed []string) varySpec {
	var v varySpec
	if len(allowed) > 0 {
		for _, line := range hdr.Values("Vary") {
			for _, tok := range strings.Split(line, ",") {
				token := tok
				token = strings.TrimSpace(token)
				if !validToken(token) {
					continue
				}
				name := textproto.CanonicalMIMEHeaderKey(token)
				if slices.Contains(allowed, name) && !unkeyableVaryHeader(name) {
					v.Headers = appendUnique(v.Headers, name)
				}
			}
		}
	}
	for _, line := range hdr.Values(VaryCookieHeader) {
		for _, item := range strings.Split(line, ",") {
			key, value, ok := strings.Cut(strings.TrimSpace(item), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "cookie") {
				continue
			}
			if value = strings.TrimSpace(value); validCookiePattern(value) {
				v.Cookies = appendUnique(v.Cookies, value)
			}
		}
	}
	slices.Sort(v.Headers)
	slices.Sort(v.Cookies)
	return v
}

// unkeyableVaryHeader reports Vary tokens Sidekick never keys on: Accept-Encoding is
// negotiated by Sidekick itself (it stores one representation and encodes per
// client), and Cookie / * would mean one entry per session.
func unkeyableVaryHeader(name string) bool {
	return name == "Accept-Encoding" || name == "Cookie" || name == "*"
}

// normalizeVaryHeaders canonicalizes the vary_headers option and rejects entries
// that can never be keyed.
func normalizeVaryHeaders(names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if n == "*" || !validToken(n) {
			return nil, fmt.Errorf("vary_headers: %q is not a header name", n)
		}
		name := textproto.CanonicalMIMEHeaderKey(n)
		if unkeyableVaryHeader(name) {
			return nil, fmt.Errorf("vary_headers: %s cannot be listed (Accept-Encoding is negotiated by Sidekick; use cache_key_cookies or X-Sidekick-Vary for cookies)", name)
		}
		out = appendUnique(out, name)
	}
	return out, nil
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

// validToken accepts an RFC 9110 token (header names, cookie names).
func validToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte("\"(),/:;<=>?@[\\]{}", c) >= 0 {
			return false
		}
	}
	return true
}

// validCookiePattern accepts a cookie name, or a non-empty prefix followed by a
// single trailing "*". A bare "*" would key on every cookie, i.e. per session.
func validCookiePattern(s string) bool {
	if !validToken(s) {
		return false
	}
	prefix, wildcard := strings.CutSuffix(s, "*")
	if strings.Contains(prefix, "*") {
		return false
	}
	return !wildcard || prefix != ""
}

// respectVaryEnabled reports whether origin vary declarations split the cache. A nil
// RespectVary means the module was built without Provision (unit tests): off.
func (s *Sidekick) respectVaryEnabled() bool {
	return s.RespectVary != nil && *s.RespectVary
}

// varyCDNNoStoreEnabled reports whether varied responses are withheld from shared
// CDNs that cannot key on the varied dimension.
func (s *Sidekick) varyCDNNoStoreEnabled() bool {
	return s.VaryCDNNoStore == nil || *s.VaryCDNNoStore
}

// responseVarySpec is what an origin response declares it varies on, as far as this
// configuration honors it.
func (s *Sidekick) responseVarySpec(hdr http.Header) varySpec {
	if !s.respectVaryEnabled() {
		return varySpec{}
	}
	return parseResponseVary(hdr, s.VaryHeaders)
}

// lookupKey returns the key a request should be served from. When the base key holds
// a vary marker, that is the request's variant key, and the marker's spec is added to
// dims so the downstream headers describe it.
//
// Every failure is a plain miss: a marker that was evicted, expired or purged before
// its variants is relearned from the next origin response, and orphaned variants age
// out like any other entry.
func (s *Sidekick) lookupKey(base string, r *http.Request, dims keyDims) (string, keyDims) {
	if !s.respectVaryEnabled() {
		return base, dims
	}
	s.syncHandler.cacheMu.RLock()
	md, err := s.Storage.GetMetadata(base)
	s.syncHandler.cacheMu.RUnlock()
	if err != nil || !md.isVaryMarker() {
		return base, dims
	}
	dims.Vary = *md.Vary
	return md.Vary.variantKey(base, r), dims
}

// newVaryMarker builds the entry stored under a base key to record its vary spec.
func newVaryMarker(path string, spec varySpec) *Metadata {
	return &Metadata{Path: path, Vary: &spec}
}
