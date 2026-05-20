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

// TestFindPreamblesPermissiveAcceptsAdjacentGapSpike checks that
// the zone detector tolerates a noise spike at a gap sample the
// detector does not include in any zone (sample 2 sits between
// pulse 1 and pulse 2 zones; pulse-energy bleed from a real pulse
// edge can deposit energy there without the surrounding gap zones
// caring). The zone formulation deliberately ignores these
// boundary samples — the OLD shape detector vetoed them because
// it conflated "spike near pulse" with "no preamble"; on real
// 2.4 MS/s captures that veto removed too many true preambles.
func TestFindPreamblesPermissiveAcceptsAdjacentGapSpike(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)
	mag[2] = 50_000 // gap-adjacent-to-pulse-1 sample; not in any zone

	if hits := FindPreamblesPermissive(mag); len(hits) != 1 || hits[0] != 0 {
		t.Errorf("permissive hits = %v, want [0] (boundary spike is not a zone disqualifier)", hits)
	}
}

// TestFindPreamblesPermissiveRejectsDimmedPulse exercises the
// zone detector's per-pulse minimum: each pulse zone must beat the
// loudest gap-zone sample by zonePreambleRatio. Dimming a whole
// pulse zone (samples 3 AND 4 — pulse 2 sits in either, depending
// on sub-sample alignment) fails the floor.
func TestFindPreamblesPermissiveRejectsDimmedPulse(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)
	mag[3] = 500 // pulse 2's nominal sample dimmed
	mag[4] = 500 // pulse 2's drift sample also dimmed → zone min is 500

	if hits := FindPreamblesPermissive(mag); len(hits) != 0 {
		t.Errorf("permissive hits = %v, want empty (dimmed pulse zone must fail floor)", hits)
	}
}

// TestFindPreamblesPermissiveRejectsLoudGapZone checks that the
// zone detector rejects windows where a gap-zone sample exceeds
// any pulse-zone sample. With the spike inside the inter-pulse
// gap zone (samples 5..7), maxGap = 50 000 dwarfs the 40 000
// pulses, so the min-pulse > 3 × max-gap floor cannot hold.
// Strict already vetoes the same window via its all-pairs check.
func TestFindPreamblesPermissiveRejectsLoudGapZone(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)
	mag[5] = 50_000 // gap-zone sample louder than every pulse-zone sample

	if hits := FindPreambles(mag); len(hits) != 0 {
		t.Errorf("strict hits = %v, want empty (loud gap vetoes)", hits)
	}

	if hits := FindPreamblesPermissive(mag); len(hits) != 0 {
		t.Errorf("permissive hits = %v, want empty (loud gap zone fails floor)", hits)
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

// TestFindPreamblesPermissiveRatioTunableRecallPrecision pins the
// monotonic recall behaviour: a window with a 3× ratio (pulse 3k
// vs gap 1k) is rejected at ratio=4, admitted at ratio=2. The
// admit-on-loosen / reject-on-tighten direction is the contract
// callers rely on when dialling the knob from the CLI.
func TestFindPreamblesPermissiveRatioTunableRecallPrecision(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(3_000, 1_000) // 3× pulse:gap ratio

	if hits := FindPreamblesPermissiveRatio(mag, 4); len(hits) != 0 {
		t.Errorf("ratio=4 hits = %v, want empty (3× pulse:gap below threshold)", hits)
	}

	if hits := FindPreamblesPermissiveRatio(mag, 2); len(hits) != 1 {
		t.Errorf("ratio=2 hits = %v, want 1 (3× pulse:gap clears 2× floor)", hits)
	}
}

// TestFindPreamblesPermissiveRatioClampsBelowMinimum guards the
// clamp: ratio=0 would otherwise admit every window
// (uint16Max > 0 is always true). The clamp to MinPermissivePreambleRatio
// keeps a sane floor; documented behaviour, not implementation
// detail.
func TestFindPreamblesPermissiveRatioClampsBelowMinimum(t *testing.T) {
	t.Parallel()

	// Pulse < gap — even ratio=1 (the clamp floor) rejects;
	// passing ratio=0 must also reject because it clamps up.
	mag := makePreambleWindow(500, 1_000)

	if hits := FindPreamblesPermissiveRatio(mag, 0); len(hits) != 0 {
		t.Errorf("ratio=0 hits = %v, want empty (clamps to %d, rejects sub-1× window)",
			hits, MinPermissivePreambleRatio)
	}
}

// TestFindPreamblesPermissiveUsesDefaultRatio anchors the default
// constant by checking the wrapper-vs-explicit equivalence at the
// documented default. If someone bumps DefaultPermissivePreambleRatio
// in preamble.go this test still passes — it's the *relationship*
// that's locked in, not the magnitude.
func TestFindPreamblesPermissiveUsesDefaultRatio(t *testing.T) {
	t.Parallel()

	mag := makePreambleWindow(40_000, 1_000)

	wrapper := FindPreamblesPermissive(mag)
	explicit := FindPreamblesPermissiveRatio(mag, DefaultPermissivePreambleRatio)

	if len(wrapper) != len(explicit) {
		t.Fatalf("wrapper len=%d, explicit len=%d", len(wrapper), len(explicit))
	}

	for i := range wrapper {
		if wrapper[i] != explicit[i] {
			t.Errorf("hit %d: wrapper=%d, explicit=%d", i, wrapper[i], explicit[i])
		}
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
