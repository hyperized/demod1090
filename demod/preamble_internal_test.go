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
