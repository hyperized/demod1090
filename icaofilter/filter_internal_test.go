package icaofilter

import (
	"context"
	"testing"
	"time"

	"github.com/hyperized/modes"
)

func TestFilterDefaults(t *testing.T) {
	t.Parallel()

	filter := New()
	if got := filter.Window(); got != DefaultWindow {
		t.Errorf("Window() = %v, want %v", got, DefaultWindow)
	}

	if got := filter.Size(); got != 0 {
		t.Errorf("Size() = %d, want 0 (fresh filter)", got)
	}
}

func TestWithWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		give time.Duration
		want time.Duration
	}{
		{name: "custom", give: 5 * time.Second, want: 5 * time.Second},
		{name: "zero ignored", give: 0, want: DefaultWindow},
		{name: "negative ignored", give: -1 * time.Second, want: DefaultWindow},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			filter := New(WithWindow(testCase.give))
			if got := filter.Window(); got != testCase.want {
				t.Errorf("Window() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestTrustAndIsTrustedWithinWindow(t *testing.T) {
	t.Parallel()

	filter := New(WithWindow(60 * time.Second))
	now := time.Now()

	filter.Trust(0x40621D, now)

	if !filter.IsTrusted(0x40621D, now) {
		t.Error("freshly trusted ICAO not visible to IsTrusted")
	}

	if filter.IsTrusted(0xDEADBE, now) {
		t.Error("unseen ICAO reported as trusted")
	}
}

func TestIsTrustedExpiresOutsideWindow(t *testing.T) {
	t.Parallel()

	filter := New(WithWindow(60 * time.Second))
	now := time.Now()

	filter.Trust(0x40621D, now)

	// 61s later — past the window.
	later := now.Add(61 * time.Second)
	if filter.IsTrusted(0x40621D, later) {
		t.Error("ICAO still trusted after window elapsed")
	}
}

func TestTrustBumpRefreshesAge(t *testing.T) {
	t.Parallel()

	filter := New(WithWindow(60 * time.Second))
	now := time.Now()

	filter.Trust(0x40621D, now)
	filter.Trust(0x40621D, now.Add(30*time.Second))

	// 50s after initial trust would be expired without refresh.
	// 50s after the bump (= 80s after initial) must still be trusted.
	if !filter.IsTrusted(0x40621D, now.Add(80*time.Second)) {
		t.Error("Trust bump did not refresh age — stale entry expired prematurely")
	}
}

func TestEvictStaleClearsExpired(t *testing.T) {
	t.Parallel()

	filter := New(WithWindow(60 * time.Second))
	now := time.Now()

	filter.Trust(0xAAA001, now)
	filter.Trust(0xBBB002, now.Add(30*time.Second))

	if filter.Size() != 2 { //nolint:mnd // pre-eviction count.
		t.Fatalf("Size() = %d, want 2 pre-eviction", filter.Size())
	}

	// 90s in: AAA001 (planted at 0s) is past window; BBB002 (30s) is not.
	filter.evictStale(now.Add(90 * time.Second))

	if filter.Size() != 1 {
		t.Errorf("Size() = %d, want 1 after eviction", filter.Size())
	}

	if filter.IsTrusted(0xAAA001, now.Add(90*time.Second)) {
		t.Error("AAA001 should have been evicted")
	}

	if !filter.IsTrusted(0xBBB002, now.Add(90*time.Second)) {
		t.Error("BBB002 evicted prematurely")
	}
}

// TestRunCleanupEvictsAndExitsOnContextCancel drives the cleanup
// loop with a tiny window + short interval so a single tick can
// evict, then cancels ctx and asserts the goroutine returns. The
// fake clock isn't worth the complexity for a 100 ms test.
func TestRunCleanupEvictsAndExitsOnContextCancel(t *testing.T) {
	t.Parallel()

	filter := New(WithWindow(20 * time.Millisecond))
	filter.Trust(0xAAA001, time.Now())

	if filter.Size() != 1 {
		t.Fatalf("Size = %d, want 1 before cleanup", filter.Size())
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})

	go func() {
		filter.RunCleanup(ctx, 10*time.Millisecond)

		close(done)
	}()

	// Give the ticker time to fire at least once past the 20 ms
	// window so the entry is stale and gets evicted.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) && filter.Size() != 0 {
		time.Sleep(5 * time.Millisecond)
	}

	if filter.Size() != 0 {
		t.Errorf("Size = %d, want 0 after cleanup window elapsed", filter.Size())
	}

	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunCleanup did not exit on ctx cancel within 1s")
	}
}

// TestRunCleanupDefaultIntervalFallback covers the
// "interval <= 0 → use Window/2" branch. Sleep just long enough
// for a single eviction sweep, then cancel.
func TestRunCleanupDefaultIntervalFallback(t *testing.T) {
	t.Parallel()

	filter := New(WithWindow(20 * time.Millisecond))
	filter.Trust(0xBBB002, time.Now())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan struct{})

	go func() {
		filter.RunCleanup(ctx, 0) // 0 → Window/2 = 10 ms.

		close(done)
	}()

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) && filter.Size() != 0 {
		time.Sleep(5 * time.Millisecond)
	}

	if filter.Size() != 0 {
		t.Errorf("Size = %d, want 0 (default-interval path did not evict)", filter.Size())
	}

	cancel()
	<-done
}

// TestSizeIsLockProtected drives Size, Trust, and IsTrusted from
// parallel goroutines under -race to confirm the lock guards every
// path that touches entries. Pure smoke under the race detector;
// the assertion is just "no panics, no race report".
func TestSizeIsLockProtected(t *testing.T) {
	t.Parallel()

	filter := New()
	done := make(chan struct{})

	go func() {
		now := time.Now()

		for i := range 1000 {
			filter.Trust(modes.ICAO(i), now)
		}

		close(done)
	}()

	for range 1000 {
		_ = filter.Size()
		_ = filter.IsTrusted(modes.ICAO(42), time.Now())
	}

	<-done
}
