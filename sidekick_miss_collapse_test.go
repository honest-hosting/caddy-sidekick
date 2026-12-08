package sidekick

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowPageOrigin renders an HTML page slowly, like a cold WordPress request.
type slowPageOrigin struct {
	delay        time.Duration
	cacheControl string
	calls        atomic.Int32
}

func (o *slowPageOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) error {
	o.calls.Add(1)
	time.Sleep(o.delay)
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	if o.cacheControl != "" {
		w.Header().Set("Cache-Control", o.cacheControl)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("<html>" + strings.Repeat("x", 2048) + "</html>"))
	return nil
}

func missCollapseSidekick(t *testing.T) *Sidekick {
	t.Helper()
	s, _ := rangeTestSidekick(t)
	enabled := true
	s.MissCollapse = &enabled
	s.MissCollapseWait = caddy.Duration(5 * time.Second)
	s.MissCollapseMaxWaiters = DefaultMissCollapseMaxWaiters
	s.MissCollapsePassTTL = caddy.Duration(DefaultMissCollapsePassTTL)
	s.passMarks = newPassMarker(DefaultPassMarkerMax)
	return s
}

func fireConcurrent(t *testing.T, s *Sidekick, origin caddyhttp.Handler, path string, n int) []*httptest.ResponseRecorder {
	t.Helper()
	recs := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("Accept-Encoding", "gzip, br")
			recs[i] = httptest.NewRecorder()
			require.NoError(t, s.ServeHTTP(recs[i], req, origin))
		}(i)
	}
	wg.Wait()
	return recs
}

// 50 concurrent requests for one cold page must cost exactly one render.
func TestConcurrentMissCollapse_ColdPageRendersOnce(t *testing.T) {
	s := missCollapseSidekick(t)
	origin := &slowPageOrigin{delay: 200 * time.Millisecond}

	recs := fireConcurrent(t, s, caddyhttp.HandlerFunc(origin.ServeHTTP), "/product/cold/", 50)

	assert.Equal(t, int32(1), origin.calls.Load(), "a cold page must be rendered exactly once")
	hits := 0
	for i, rec := range recs {
		assert.Equal(t, http.StatusOK, rec.Code, "client %d", i)
		if rec.Header().Get(CacheHeaderName) == "HIT" {
			hits++
		}
	}
	assert.Equal(t, 49, hits, "every follower is served from the leader's fill")
}

// A leader whose response is private must release followers immediately, and the
// URL must then stop collapsing (hit-for-pass) so requests are not serialized.
func TestConcurrentMissCollapse_UncacheableLeaderReleasesFollowers(t *testing.T) {
	s := missCollapseSidekick(t)
	s.MissCollapseWait = caddy.Duration(10 * time.Second)
	origin := &slowPageOrigin{delay: 100 * time.Millisecond, cacheControl: "private, no-store"}

	start := time.Now()
	recs := fireConcurrent(t, s, caddyhttp.HandlerFunc(origin.ServeHTTP), "/my-account/", 10)
	elapsed := time.Since(start)

	for _, rec := range recs {
		assert.Equal(t, http.StatusOK, rec.Code)
	}
	assert.Less(t, elapsed, 2*time.Second, "followers must not wait for the collapse timeout")
	assert.Equal(t, int32(10), origin.calls.Load(), "an uncacheable page is rendered per request")

	// Marked hit-for-pass: the next burst runs in parallel (~1 render time), not
	// leader-then-followers (~2 render times).
	start = time.Now()
	fireConcurrent(t, s, caddyhttp.HandlerFunc(origin.ServeHTTP), "/my-account/", 10)
	assert.Less(t, time.Since(start), 190*time.Millisecond, "hit-for-pass URLs are not collapsed")
}

// A follower whose leader is slower than miss_collapse_wait still gets a response.
func TestConcurrentMissCollapse_FollowerTimeoutDegradesOpen(t *testing.T) {
	s := missCollapseSidekick(t)
	s.MissCollapseWait = caddy.Duration(50 * time.Millisecond)
	origin := &slowPageOrigin{delay: 300 * time.Millisecond}

	recs := fireConcurrent(t, s, caddyhttp.HandlerFunc(origin.ServeHTTP), "/slow/", 5)
	for _, rec := range recs {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "<html>")
	}
	assert.Greater(t, origin.calls.Load(), int32(1), "timed-out followers go to the origin")
}

// The waiter bound sends excess followers to the origin instead of queueing them.
func TestConcurrentMissCollapse_WaiterBound(t *testing.T) {
	s := missCollapseSidekick(t)
	s.MissCollapseMaxWaiters = 2
	origin := &slowPageOrigin{delay: 200 * time.Millisecond}

	recs := fireConcurrent(t, s, caddyhttp.HandlerFunc(origin.ServeHTTP), "/bounded/", 10)
	for _, rec := range recs {
		assert.Equal(t, http.StatusOK, rec.Code)
	}
	calls := origin.calls.Load()
	assert.Greater(t, calls, int32(1), "followers beyond the bound go to the origin")
	assert.Less(t, calls, int32(10), "followers within the bound are collapsed")
}

// Disabled collapsing keeps the legacy behavior: every concurrent miss renders.
func TestConcurrentMissCollapse_Disabled(t *testing.T) {
	s := missCollapseSidekick(t)
	disabled := false
	s.MissCollapse = &disabled
	origin := &slowPageOrigin{delay: 100 * time.Millisecond}

	fireConcurrent(t, s, caddyhttp.HandlerFunc(origin.ServeHTTP), "/legacy/", 5)
	assert.Equal(t, int32(5), origin.calls.Load())
}
