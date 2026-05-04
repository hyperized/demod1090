package demod

import (
	"slices"
	"testing"
)

// makePreambleWindow returns a 16-sample magnitude window with the
// expected pulse / gap pattern. highVal goes at every "pulse"
// index, lowVal at every "gap" index. Useful for synthesising
// preambles of varying signal-to-noise ratios in tests.
func makePreambleWindow(highVal, lowVal uint16) []uint16 {
	window := make([]uint16, preambleWindow)

	for _, idx := range preambleHighIdx {
		window[idx] = highVal
	}

	for _, idx := range preambleLowIdx {
		window[idx] = lowVal
	}

	return window
}

func TestFindPreamblesDetectsCleanPreamble(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000) // 40× ratio — well above threshold

	hits := FindPreambles(mag)
	if len(hits) != 1 || hits[0] != 0 {
		t.Errorf("hits = %v, want [0]", hits)
	}
}

func TestFindPreamblesIgnoresFlatNoise(t *testing.T) {
	t.Parallel()

	// All samples equal — no pulse pattern to lock onto.
	mag := make([]uint16, preambleWindow*4)
	for idx := range mag {
		mag[idx] = 5000
	}

	if hits := FindPreambles(mag); len(hits) != 0 {
		t.Errorf("hits = %v, want empty (flat magnitude must not match)", hits)
	}
}

func TestFindPreamblesRejectsBelowRatio(t *testing.T) {
	t.Parallel()

	// 3× ratio is below the strict 4× threshold.
	mag := makePreambleWindow(3_000, 1_000)

	if hits := FindPreambles(mag); len(hits) != 0 {
		t.Errorf("hits = %v, want empty (ratio %d below threshold)", hits, 3)
	}
}

func TestFindPreamblesRejectsOverlappingPopulations(t *testing.T) {
	t.Parallel()

	// Even with a strong average ratio, a single high-value gap
	// sample (say a noise spike) must veto the match: if
	// minHigh ≤ maxLow the populations overlap and we cannot
	// claim the pulse pattern is intact.
	mag := makePreambleWindow(40_000, 1_000)
	mag[5] = 50_000 // gap sample exceeds every pulse sample

	if hits := FindPreambles(mag); len(hits) != 0 {
		t.Errorf("hits = %v, want empty (overlap must veto detection)", hits)
	}
}

func TestFindPreamblesLocatesEmbeddedPreamble(t *testing.T) {
	t.Parallel()

	const offset = 37

	// Buffer is mostly silence, with a single preamble at the
	// chosen offset. Detector must find exactly that offset.
	mag := make([]uint16, 200)

	preamble := makePreambleWindow(40_000, 500)
	copy(mag[offset:], preamble)

	hits := FindPreambles(mag)
	if !slices.Contains(hits, offset) {
		t.Errorf("hits = %v, missing expected offset %d", hits, offset)
	}
}

func TestFindPreamblesShortBufferReturnsNil(t *testing.T) {
	t.Parallel()

	// Less than one preamble window — nothing to scan.
	if hits := FindPreambles(make([]uint16, preambleWindow-1)); hits != nil {
		t.Errorf("hits = %v, want nil for short buffer", hits)
	}
}

func TestFindPreamblesNilSafe(t *testing.T) {
	t.Parallel()

	if hits := FindPreambles(nil); hits != nil {
		t.Errorf("hits = %v, want nil for nil input", hits)
	}
}

// TestFindPreamblesPermissiveAcceptsCleanPreamble locks in the
// floor of the shape-aware detector: anything strict accepts,
// permissive must also accept. A regression here means the shape
// check is rejecting structurally-perfect preambles, which would
// destroy strict's recall too — the whole point of permissive is
// to admit *more* candidates than strict, never fewer.
func TestFindPreamblesPermissiveAcceptsCleanPreamble(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)

	if hits := FindPreambles(mag); len(hits) != 1 {
		t.Errorf("strict hits = %v, want 1", hits)
	}

	if hits := FindPreamblesPermissive(mag); len(hits) != 1 {
		t.Errorf("permissive hits = %v, want 1", hits)
	}
}

// TestFindPreamblesPermissiveRejectsAdjacentGapSpike checks that
// the shape check vetoes a noise spike in a gap sample directly
// adjacent to a pulse — that geometry is indistinguishable from
// the pulse edge being smeared, which is exactly the case
// shape-awareness exists to catch. A simple "drop the all-pairs
// veto" matcher would have accepted this on average ratio alone.
func TestFindPreamblesPermissiveRejectsAdjacentGapSpike(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)
	mag[2] = 50_000 // gap-adjacent-to-pulse-1 sample exceeds the pulse

	if hits := FindPreamblesPermissive(mag); len(hits) != 0 {
		t.Errorf("permissive hits = %v, want empty (adjacent gap spike must veto shape)", hits)
	}
}

// TestFindPreamblesPermissiveRejectsDimmedPulse exercises the
// other half of the shape contract: each pulse must outshine its
// own adjacent gaps. Dimming a single pulse (here pulse 2 at
// idx 3) below its neighbours fails the shape check even though
// the average ratio is still well above the floor.
func TestFindPreamblesPermissiveRejectsDimmedPulse(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)
	mag[3] = 500 // pulse 2 dimmed below its adjacent gaps (idx 2 and 4)

	if hits := FindPreamblesPermissive(mag); len(hits) != 0 {
		t.Errorf("permissive hits = %v, want empty (dimmed pulse must veto shape)", hits)
	}
}

func TestFindPreamblesPermissiveAcceptsOverlappingPopulations(t *testing.T) {
	t.Parallel()

	// A single noisy gap sample louder than the dimmest pulse —
	// the kind of degradation that comes with a single-bit data
	// error downstream. Strict's minHigh > maxLow check vetoes;
	// permissive accepts because the average ratio is still
	// strong.
	mag := makePreambleWindow(40_000, 1_000)
	mag[5] = 50_000

	if hits := FindPreambles(mag); len(hits) != 0 {
		t.Errorf("strict hits = %v, want empty (population overlap vetoes)", hits)
	}

	if hits := FindPreamblesPermissive(mag); len(hits) != 1 || hits[0] != 0 {
		t.Errorf("permissive hits = %v, want [0]", hits)
	}
}

func TestFindPreamblesPermissiveStillRejectsFlatNoise(t *testing.T) {
	t.Parallel()

	flat := make([]uint16, preambleWindow*4)
	for idx := range flat {
		flat[idx] = 5_000
	}

	if hits := FindPreamblesPermissive(flat); len(hits) != 0 {
		t.Errorf("hits = %v, want empty (flat magnitude must not match even permissively)", hits)
	}
}

func TestFindPreamblesSkipsAheadAfterMatch(t *testing.T) {
	t.Parallel()

	// Two preambles back-to-back, separated by exactly the
	// preamble window. Without skip-ahead the strict matcher
	// could double-detect the same physical preamble at adjacent
	// offsets; with skip-ahead we get exactly one detection per
	// preamble.
	mag := make([]uint16, preambleWindow*4)
	first := makePreambleWindow(40_000, 500)
	second := makePreambleWindow(40_000, 500)

	copy(mag[0:], first)
	copy(mag[preambleWindow:], second)

	hits := FindPreambles(mag)
	if len(hits) != 2 {
		t.Errorf("hits = %v, want exactly 2 (one per preamble, no double-count)", hits)
	}
}
