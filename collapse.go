package sidekick

import (
	"net/http"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
)

// Ordinary miss collapsing.
//
// A cold WordPress page costs a full PHP render (1-2 s unloaded, minutes when the
// PHP pool is queued). Without collapsing, N concurrent requests for the same cold
// URL start N renders, and every one of them joins the queue that made the page slow
// in the first place. With it, the first request (the leader) renders and stores the
// page while the others (followers) wait for that fill and are then served from the
// cache.
//
// The contract is degrade-open: a follower never fails a request that would have
// succeeded without collapsing. It falls through to the origin when the leader
// produced nothing usable, when it has waited miss_collapse_wait, when too many
// followers are already queued on the key, or when the URL is known to produce
// uncacheable responses (hit-for-pass, below).

// Fill outcomes, published by the leader before it closes the fill's done channel.
const (
	// The zero value: no outcome published yet.
	_ int32 = iota
	// fillStored: the response was stored; followers re-run the lookup.
	fillStored
	// fillUncacheable: the origin answered but nothing was stored (private,
	// no-store, uncacheable status, too large). Followers go to the origin now.
	fillUncacheable
	// fillAborted: the leader produced no response (client gone, upstream error).
	// Followers retry, and one of them becomes the next leader.
	fillAborted
)

// defaultMissCollapseBudget is how many times one request may wait behind a
// leader. Normally one wait is enough; the second covers a leader that aborted or
// was replaced or evicted before this request could read it.
const defaultMissCollapseBudget = 2

// DefaultPassMarkerMax bounds the hit-for-pass table.
const DefaultPassMarkerMax = 10000

// missCollapseEnabled reports whether ordinary misses are collapsed. A nil
// MissCollapse means the module was built without Provision (unit tests): off.
func (s *Sidekick) missCollapseEnabled() bool {
	return s.MissCollapse != nil && *s.MissCollapse
}

// newPrivateFill returns a fill record that is not registered in the in-flight
// table. Used by requests that must render on their own (hit-for-pass, exhausted
// budget) so that they neither share a store-once with the current leader nor
// wake its followers.
func newPrivateFill() *inflightFill {
	return &inflightFill{once: &sync.Once{}, done: make(chan struct{})}
}

// awaitMissFill is the follower side of ordinary miss collapsing.
func (s *Sidekick) awaitMissFill(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler,
	fill *inflightFill, metrics *MetricsCollector, budget int) error {

	if int(fill.waiters.Add(1)) > s.MissCollapseMaxWaiters {
		fill.waiters.Add(-1)
		metrics.RecordMissCollapse("fallback_waiters")
		return s.serve(w, r, next, 0)
	}
	defer fill.waiters.Add(-1)

	wait := time.Duration(s.MissCollapseWait)
	if wait <= 0 {
		wait = DefaultMissCollapseWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-fill.done:
		switch fill.outcome.Load() {
		case fillStored:
			// Re-run the whole lookup rather than reading the leader's key
			// directly, so this request gets every check an ordinary hit gets
			// (conditional requests, encoding, streaming).
			metrics.RecordMissCollapse("collapsed")
			return s.serve(w, r, next, budget-1)
		case fillUncacheable:
			metrics.RecordMissCollapse("fallback_uncacheable")
			return s.serve(w, r, next, 0)
		default:
			metrics.RecordMissCollapse("fallback_retry")
			return s.serve(w, r, next, budget-1)
		}

	case <-r.Context().Done():
		return r.Context().Err()

	case <-timer.C:
		s.logger.Debug("Collapsed miss follower timed out, going to origin",
			zap.String("path", r.URL.Path), zap.Duration("waited", wait))
		metrics.RecordMissCollapse("fallback_timeout")
		return s.serve(w, r, next, 0)
	}
}

// publishFillOutcome records what the leader's fetch produced and maintains the
// hit-for-pass table. Must run before the fill is released.
func (s *Sidekick) publishFillOutcome(fill *inflightFill, cacheKey string, nw *ResponseWriter, metrics *MetricsCollector) {
	switch {
	case nw.aborted:
		fill.outcome.Store(fillAborted)
	case nw.stored:
		fill.outcome.Store(fillStored)
		s.passMarks.clear(cacheKey)
	case nw.originUncacheable:
		fill.outcome.Store(fillUncacheable)
		if ttl := time.Duration(s.MissCollapsePassTTL); ttl > 0 && s.passMarks.mark(cacheKey, ttl) {
			metrics.RecordMissCollapse("pass_marked")
		}
	case nw.Status() == 0:
		fill.outcome.Store(fillAborted)
	default:
		// The origin answered with something we did not store for a transient
		// reason (an error status, a body that outgrew the limit mid-stream).
		// Followers go to the origin, but the URL is not marked.
		fill.outcome.Store(fillUncacheable)
	}
}

// passMarker remembers, for a short time, cache keys whose responses the origin
// made uncacheable. Requests for those keys skip collapsing: otherwise every
// concurrent request for, say, a page that always sets a cookie would wait for the
// previous one to finish before going to the origin anyway.
type passMarker struct {
	mu      sync.Mutex
	max     int
	entries map[string]time.Time
}

func newPassMarker(max int) *passMarker {
	if max <= 0 {
		max = DefaultPassMarkerMax
	}
	return &passMarker{max: max, entries: make(map[string]time.Time)}
}

// active reports whether key is currently marked hit-for-pass.
func (p *passMarker) active(key string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.entries[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(p.entries, key)
		return false
	}
	return true
}

// mark records key as hit-for-pass for ttl. Returns false if the table is full of
// live entries; the request then simply collapses as usual.
func (p *passMarker) mark(key string, ttl time.Duration) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if _, exists := p.entries[key]; !exists && len(p.entries) >= p.max {
		for k, until := range p.entries {
			if now.After(until) {
				delete(p.entries, k)
			}
		}
		if len(p.entries) >= p.max {
			return false
		}
	}
	p.entries[key] = now.Add(ttl)
	return true
}

// clear removes a mark, used once the URL produces a cacheable response again.
func (p *passMarker) clear(key string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.entries, key)
	p.mu.Unlock()
}
