package icaofilter

import (
	"context"
	"sync"
	"time"

	"github.com/hyperized/modes"
)

// DefaultWindow is the time a Trust call keeps an ICAO on the
// admit list before RunCleanup evicts it. 60 seconds matches
// dump1090 / readsb's icao_filter default and lines up with the
// typical 1-minute "this plane is still active" horizon downstream
// trackers use.
const DefaultWindow = 60 * time.Second

// Filter holds the ICAO whitelist. The zero value is unusable;
// construct via New. Safe for concurrent use by one or more
// producers (Trust) and any number of readers (IsTrusted).
type Filter struct {
	mu      sync.RWMutex
	window  time.Duration
	entries map[modes.ICAO]time.Time
}

// Option configures a Filter at construction.
type Option func(*Filter)

// WithWindow overrides DefaultWindow. Values ≤ 0 are ignored —
// the default stays in place.
func WithWindow(window time.Duration) Option {
	return func(f *Filter) {
		if window > 0 {
			f.window = window
		}
	}
}

// New returns an empty Filter with the supplied options applied.
func New(opts ...Option) *Filter {
	filter := &Filter{
		window:  DefaultWindow,
		entries: make(map[modes.ICAO]time.Time),
	}

	for _, opt := range opts {
		opt(filter)
	}

	return filter
}

// Window reports the trust window the filter was constructed with.
func (f *Filter) Window() time.Duration {
	return f.window
}

// Trust records icao as a verified sighting at now. Subsequent
// IsTrusted calls within Window of now return true.
//
// Bumping an existing entry resets its age, so a plane in continuous
// reception never drops out of the trust list.
func (f *Filter) Trust(icao modes.ICAO, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.entries[icao] = now
}

// IsTrusted reports whether icao is currently trusted relative to
// now. Read-locked so concurrent Trust + IsTrusted hot paths don't
// serialise.
func (f *Filter) IsTrusted(icao modes.ICAO, now time.Time) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()

	seen, ok := f.entries[icao]
	if !ok {
		return false
	}

	return now.Sub(seen) <= f.window
}

// Size returns the current number of entries. Useful for stats /
// "how many planes does the receiver currently trust" diagnostics.
// Snapshot only: the value may already be stale by the time the
// caller reads it.
func (f *Filter) Size() int {
	f.mu.RLock()
	defer f.mu.RUnlock()

	return len(f.entries)
}

// RunCleanup periodically evicts entries older than the configured
// window. Blocks until ctx is cancelled; typically run in a
// goroutine. interval is the sweep cadence — values ≤ 0 fall back
// to one sweep every Window/2.
func (f *Filter) RunCleanup(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		const halve = 2

		interval = f.window / halve
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			f.evictStale(now)
		}
	}
}

// evictStale removes entries whose last-trust timestamp is older
// than Window relative to now. Separate method so RunCleanup stays
// inside revive's cognitive-complexity gate.
func (f *Filter) evictStale(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for icao, seen := range f.entries {
		if now.Sub(seen) > f.window {
			delete(f.entries, icao)
		}
	}
}
