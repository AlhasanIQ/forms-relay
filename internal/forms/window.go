package forms

import (
	"sync"
	"time"
)

// window is an in-memory sliding-window counter. It reports when a key has
// been seen more than limit times within the window.
type window struct {
	mu    sync.Mutex
	hits  map[string][]time.Time
	span  time.Duration
	limit int
}

func newWindow(span time.Duration, limit int) *window {
	return &window{
		hits:  make(map[string][]time.Time),
		span:  span,
		limit: limit,
	}
}

// exceeded records a hit for key and reports whether it is over the limit
// within the window. An empty key is never over.
func (r *window) exceeded(key string) bool {
	if key == "" {
		return false
	}
	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	recent := make([]time.Time, 0, len(r.hits[key])+1)
	for _, t := range r.hits[key] {
		if now.Sub(t) < r.span {
			recent = append(recent, t)
		}
	}
	if len(recent) >= r.limit {
		r.hits[key] = recent
		return true
	}
	recent = append(recent, now)
	r.hits[key] = recent
	return false
}

// cleanup drops keys whose hits have all aged out. Safe to call periodically.
func (r *window) cleanup() {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, times := range r.hits {
		kept := times[:0]
		for _, t := range times {
			if now.Sub(t) < r.span {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(r.hits, key)
		} else {
			r.hits[key] = kept
		}
	}
}
