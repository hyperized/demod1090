package demod

import (
	"math/rand/v2"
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

// makeMatchedPreambleWindow returns a magnitude window with the
// matched-filter template's +1 indices set to pulseVal and -1
// indices set to gapVal. Boundary samples (weight 0) stay zero —
// they don't influence the score. Use this for matched-filter
// tests so the per-sample average maths is predictable
// (makePreambleWindow leaves several matched-template positions
// unset, which skews the average).
//
// gapVal is parameterised for future per-gap-level fixtures; all
// current callers pass 1_000 because that gives a comfortable
// per-sample dynamic range against pulse values in the 500..40k
// band the tests exercise.
//
//nolint:unparam // gapVal is intentionally a parameter — tests added later will vary it.
func makeMatchedPreambleWindow(pulseVal, gapVal uint16) []uint16 {
	window := make([]uint16, preambleWindow)

	for idx, weight := range preambleMatchedTemplate {
		switch weight {
		case +1:
			window[idx] = pulseVal
		case -1:
			window[idx] = gapVal
		default:
			// boundary samples (weight 0) left at zero
		}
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

// TestFindPreamblesMatchedDetectsCleanPreamble pins the baseline:
// any window strict / permissive accept must also be admissible by
// the matched-filter detector. A regression here would mean the
// matched filter is throwing away textbook-clean preambles.
func TestFindPreamblesMatchedDetectsCleanPreamble(t *testing.T) {
	t.Parallel()

	mag := makeMatchedPreambleWindow(40_000, 1_000)

	if hits := FindPreamblesMatched(mag); len(hits) != 1 || hits[0] != 0 {
		t.Errorf("hits = %v, want [0] (clean preamble must admit at offset 0)", hits)
	}
}

// TestFindPreamblesMatchedRejectsFlatNoise locks in the gapSum==0
// fast-path AND the "average pulse > average gap × ratio" floor.
// A flat magnitude window has equal pulse and gap averages — the
// floor rejects.
func TestFindPreamblesMatchedRejectsFlatNoise(t *testing.T) {
	t.Parallel()

	flat := make([]uint16, preambleWindow*4)
	for idx := range flat {
		flat[idx] = 5_000
	}

	if hits := FindPreamblesMatched(flat); len(hits) != 0 {
		t.Errorf("hits = %v, want empty (flat magnitude must not match)", hits)
	}
}

// TestFindPreamblesMatchedSurvivesWeakPulse is the core matched-
// filter advantage over the zone detector. Dimming one pulse zone
// to 1× gap level breaks the zone detector's min-pulse > ratio ×
// max-gap floor; the matched filter aggregates across the *other*
// pulses' strong evidence and still admits the preamble. This
// test would fail on FindPreamblesPermissive — that's the point.
func TestFindPreamblesMatchedSurvivesWeakPulse(t *testing.T) {
	t.Parallel()

	mag := makeMatchedPreambleWindow(40_000, 1_000)
	mag[3] = 800 // pulse 2 nominal — below gap level
	mag[4] = 800 // pulse 2 drift — also below

	if hits := FindPreamblesPermissive(mag); len(hits) != 0 {
		t.Errorf("permissive (control) admitted weak-pulse window: %v (zone detector should reject)", hits)
	}

	if hits := FindPreamblesMatched(mag); len(hits) != 1 || hits[0] != 0 {
		t.Errorf("matched hits = %v, want [0] (3 strong pulses must outweigh 1 weak pulse on average)", hits)
	}
}

// TestFindPreamblesMatchedRatioTunable mirrors the permissive
// ratio test for the matched filter: ratio=4 rejects what ratio=2
// admits when the per-sample average is between the two.
func TestFindPreamblesMatchedRatioTunable(t *testing.T) {
	t.Parallel()

	// pulse_avg = 3000, gap_avg = 1000 → 3× per-sample average.
	// ratio=4 rejects (need > 4× average gap); ratio=2 admits.
	mag := makeMatchedPreambleWindow(3_000, 1_000)

	if hits := FindPreamblesMatchedRatio(mag, 4); len(hits) != 0 {
		t.Errorf("ratio=4 hits = %v, want empty (3× average below 4× floor)", hits)
	}

	if hits := FindPreamblesMatchedRatio(mag, 2); len(hits) != 1 {
		t.Errorf("ratio=2 hits = %v, want 1 (3× average clears 2× floor)", hits)
	}
}

// TestFindPreamblesMatchedRatioClampsBelowMinimum guards the
// MinMatchedPreambleRatio clamp.
func TestFindPreamblesMatchedRatioClampsBelowMinimum(t *testing.T) {
	t.Parallel()

	// pulse_avg = 500, gap_avg = 1000 → pulse < gap.
	// Even ratio=1 (clamp floor) rejects (500 not > 1000 × 1);
	// passing ratio=0 must also reject because it clamps up.
	mag := makeMatchedPreambleWindow(500, 1_000)

	if hits := FindPreamblesMatchedRatio(mag, 0); len(hits) != 0 {
		t.Errorf("ratio=0 hits = %v, want empty (clamps to %d, rejects sub-1× window)",
			hits, MinMatchedPreambleRatio)
	}
}

// TestFindPreamblesMatchedSkipsAfterMatch confirms the
// scan-and-skip behaviour: a clean preamble plus trailing zeros
// emits exactly one hit (the post-match skip suppresses any
// secondary lobes from pulses 9..12 sliding into the template's
// later positions).
func TestFindPreamblesMatchedSkipsAfterMatch(t *testing.T) {
	t.Parallel()

	const trailingZeros = 10

	mag := makeMatchedPreambleWindow(40_000, 1_000)
	mag = append(mag, make([]uint16, trailingZeros)...)

	hits := FindPreamblesMatched(mag)
	if len(hits) != 1 || hits[0] != 0 {
		t.Errorf("hits = %v, want [0] (one hit at the preamble start)", hits)
	}
}

// TestFindPreamblesMatchedLocatesEmbeddedPreamble confirms the
// detector finds preambles at non-zero offsets. The scan-and-
// skip emit position can be one sample before the true preamble
// start because the matched filter's first passing window is
// the one where the later pulses (template positions 11..12)
// begin overlapping the real pulse energy. The downstream
// 6-phase decoder's ±1-sample tolerance absorbs that bias, so
// the test accepts any hit within preambleHitTolerance of the
// real start.
func TestFindPreamblesMatchedLocatesEmbeddedPreamble(t *testing.T) {
	t.Parallel()

	const offset = 37

	mag := make([]uint16, 200)
	source := makeMatchedPreambleWindow(40_000, 1_000)
	copy(mag[offset:], source)

	hits := FindPreamblesMatched(mag)

	matched := false

	for _, hit := range hits {
		delta := hit - offset
		if delta < 0 {
			delta = -delta
		}

		if delta <= preambleHitTolerance {
			matched = true

			break
		}
	}

	if !matched {
		t.Errorf("hits = %v, none within ±%d of expected offset %d", hits, preambleHitTolerance, offset)
	}
}

// TestFindPreamblesMatchedSeparatesDistantPreambles confirms two
// separated preambles yield two hits — gap >= preambleWindow
// puts the second preamble outside the first's post-match skip
// window.
func TestFindPreamblesMatchedSeparatesDistantPreambles(t *testing.T) {
	t.Parallel()

	const gap = preambleWindow * 4

	first := makeMatchedPreambleWindow(40_000, 1_000)
	second := makeMatchedPreambleWindow(40_000, 1_000)

	mag := make([]uint16, 0, preambleWindow+gap+preambleWindow)
	mag = append(mag, first...)
	mag = append(mag, make([]uint16, gap)...)
	mag = append(mag, second...)

	hits := FindPreamblesMatched(mag)
	if len(hits) < 2 {
		t.Fatalf("hits = %v, want at least 2 (one per preamble)", hits)
	}

	// First preamble at offset 0 — pulse positions 0..1 are
	// already pulse-loud, so the scanner emits at exactly 0.
	if hits[0] != 0 {
		t.Errorf("first hit = %d, want 0", hits[0])
	}

	// Second preamble at offset preambleWindow+gap — the matched
	// filter's first passing window can be 1 sample before the
	// true start; accept either.
	const expectedSecond = preambleWindow + gap

	found := false

	for _, hit := range hits {
		if hit == expectedSecond || hit == expectedSecond-1 {
			found = true

			break
		}
	}

	if !found {
		t.Errorf("no hit within 1 sample of expected second preamble at %d; hits = %v", expectedSecond, hits)
	}
}

// TestFindPreamblesMatchedUsesDefaultRatio anchors the wrapper
// vs explicit-ratio equivalence at the documented default.
func TestFindPreamblesMatchedUsesDefaultRatio(t *testing.T) {
	t.Parallel()

	mag := makeMatchedPreambleWindow(40_000, 1_000)

	wrapper := FindPreamblesMatched(mag)
	explicit := FindPreamblesMatchedRatio(mag, DefaultMatchedPreambleRatio)

	if len(wrapper) != len(explicit) {
		t.Fatalf("wrapper len=%d, explicit len=%d", len(wrapper), len(explicit))
	}

	for i := range wrapper {
		if wrapper[i] != explicit[i] {
			t.Errorf("hit %d: wrapper=%d, explicit=%d", i, wrapper[i], explicit[i])
		}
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

// Benchmark fixtures
// ==================
//
// The preamble scanner is the demodulator's per-sample hot loop:
// at 2.4 MS/s every µs of detector work translates to 2.4 µs of
// realtime budget consumed. These benchmarks measure ns/op for
// the three detectors against fixtures that exercise the
// different fast-paths:
//
//   - flat zeros: pure cold-cache pulse-vs-gap arithmetic with
//     no admits. Lower bound on per-sample work.
//   - uniform noise: realistic "no signal" common case — almost
//     every sample window is evaluated and rejected.
//   - sparse preambles in noise: mix of admits and rejects;
//     exercises post-peak suppression and the in-run state
//     machine.

// benchmarkSamples is the buffer size every preamble benchmark
// scans. 1 MiB = ~437 ms of IQ at 2.4 MS/s — big enough that
// per-call setup is amortised across many sample scans, small
// enough that the buffer stays in L2/L3 for a Pi 4.
const benchmarkSamples = 1 << 20

func makeBenchmarkFlat(b *testing.B) []uint16 {
	b.Helper()

	return make([]uint16, benchmarkSamples)
}

func makeBenchmarkNoise(b *testing.B) []uint16 {
	b.Helper()

	//nolint:gosec // determinism is the point here — same seed → same fixture across runs.
	rng := rand.New(rand.NewPCG(0xC0FFEE, 0xBADC0DE))
	mag := make([]uint16, benchmarkSamples)

	for idx := range mag {
		// Uniform-ish noise around a mid-range magnitude. Real
		// noise from an RTL-SDR is closer to Rayleigh-distributed
		// magnitude, but uniform is good enough to exercise the
		// pulse/gap arithmetic and the threshold branch.
		//nolint:gosec // UintN(2000) returns values < 2000, well within uint16.
		mag[idx] = uint16(rng.UintN(2000)) + 500
	}

	return mag
}

func makeBenchmarkPreamblesInNoise(b *testing.B) []uint16 {
	b.Helper()

	mag := makeBenchmarkNoise(b)

	// Splice ~40 preambles into the noise — roughly the density
	// of real ADS-B traffic at a moderate-activity site. Spacing
	// is randomised so the in-run state machine and post-peak
	// suppression both get exercised.
	//nolint:gosec
	rng := rand.New(rand.NewPCG(0xDEC0DE, 0x1090))

	const preambleCount = 40

	for range preambleCount {
		offset := rng.IntN(benchmarkSamples - preambleWindow*2)

		for idx, weight := range preambleMatchedTemplate {
			switch weight {
			case +1:
				mag[offset+idx] = 40_000
			case -1:
				mag[offset+idx] = 1_000
			default:
				// boundary samples left at their noise value.
			}
		}
	}

	return mag
}

// makeBenchmarkWeakPreamblesInNoise — like makeBenchmarkPreamblesInNoise
// but with pulses only marginally above the noise floor and the gap
// positions left at their underlying noise value. Designed to expose
// recall differences between the detectors: per-zone tests (strict,
// permissive) often miss low-SNR preambles because individual zone
// arithmetic crosses the threshold from the wrong side; the matched
// filter recovers them by aggregating evidence across all four pulse
// positions at once. The hit count is the recall signal — throughput
// stays comparable to the strong-preamble fixture.
func makeBenchmarkWeakPreamblesInNoise(b *testing.B) []uint16 {
	b.Helper()

	mag := makeBenchmarkNoise(b)

	//nolint:gosec // determinism is the point here.
	rng := rand.New(rand.NewPCG(0xDEC0DE, 0xBE57))

	const (
		preambleCount = 40
		// weakPulseVal sits at ~2× the underlying noise mean (~1500).
		// Below this the matched filter also misses; above this strict
		// starts to pass. Tuned to differentiate the three detectors
		// without producing a degenerate "everybody zero" or
		// "everybody perfect" benchmark.
		weakPulseVal = 3_000
	)

	for range preambleCount {
		offset := rng.IntN(benchmarkSamples - preambleWindow*2)

		for idx, weight := range preambleMatchedTemplate {
			if weight == +1 {
				mag[offset+idx] = weakPulseVal
			}
			// gap positions (-1) and boundaries (0) stay at the
			// underlying noise value — real preamble gaps are not
			// artificially quiet, just "no signal."
		}
	}

	return mag
}

// preambleHitTolerance is the ±sample window the matched filter's
// first-passing-offset emit may land away from the true preamble
// start. The downstream phase decoder's alignment search covers the
// same ±1 sample window; tightening this would force the scanner to
// adopt peak-detection emit (we tried, it regressed recall — the
// score peak doesn't always align with the decoder's expected start).
const preambleHitTolerance = 1

// plantPreamblesInNoise stamps preambleCount preambles into a fresh
// noise buffer at deterministically-random offsets, recording the
// offsets so caller tests can measure recall directly (not just hit
// counts that mix real detections with noise false-positives). Uses
// the matched-filter template's +1 positions for pulses and -1
// positions for gaps; pulse and gap magnitudes are parameterised so
// the same helper drives both the "easy" strong-signal recall test
// and the "borderline" weak-signal recall test.
//
//nolint:gosec // determinism is the point — same seed across runs.
func plantPreamblesInNoise(
	t *testing.T,
	seedHigh, seedLow uint64,
	preambleCount int,
	pulseVal, gapVal uint16,
) ([]uint16, []int) {
	t.Helper()

	rng := rand.New(rand.NewPCG(0xC0FFEE, 0xBADC0DE))
	mag := make([]uint16, benchmarkSamples)

	for idx := range mag {
		mag[idx] = uint16(rng.UintN(2000)) + 500 //nolint:gosec // bounded by UintN.
	}

	plant := rand.New(rand.NewPCG(seedHigh, seedLow))
	offsets := make([]int, 0, preambleCount)

	for range preambleCount {
		offset := plant.IntN(benchmarkSamples - preambleWindow*2)

		for idx, weight := range preambleMatchedTemplate {
			switch weight {
			case +1:
				mag[offset+idx] = pulseVal
			case -1:
				if gapVal != 0 {
					mag[offset+idx] = gapVal
				}
				// gapVal == 0 means leave at noise (weak-signal mode).
			default:
				// boundary samples untouched.
			}
		}

		offsets = append(offsets, offset)
	}

	return mag, offsets
}

// recallOnOffsets counts how many planted offsets have at least one
// detector hit within preambleHitTolerance samples. The matched
// filter's first-passing-offset emit can land one sample before the
// true start; ±1 mirrors the downstream phase decoder's alignment
// window and matches the existing TestFindPreamblesMatchedLocated*
// fixtures' tolerance.
func recallOnOffsets(planted, detected []int) int {
	matched := 0

	for _, want := range planted {
		for _, got := range detected {
			delta := got - want
			if delta < 0 {
				delta = -delta
			}

			if delta <= preambleHitTolerance {
				matched++

				break
			}
		}
	}

	return matched
}

// TestFindPreamblesMatchedRecallStrong pins recall on the
// strong-preamble fixture: every planted preamble must be detected.
// Mirrors makeBenchmarkPreamblesInNoise so the benchmark's hit-count
// minus this value tells us the noise false-positive count.
func TestFindPreamblesMatchedRecallStrong(t *testing.T) {
	t.Parallel()

	const preambleCount = 40

	mag, planted := plantPreamblesInNoise(t, 0xDEC0DE, 0x1090, preambleCount, 40_000, 1_000)

	detected := FindPreamblesMatched(mag)
	hit := recallOnOffsets(planted, detected)

	if hit != preambleCount {
		t.Errorf("strong-preamble recall = %d/%d; matched filter must detect every clean preamble", hit, preambleCount)
	}
}

// TestFindPreamblesMatchedRecallWeak pins recall on the synthetic
// borderline fixture (pulses set to exactly 2× the uniform-noise
// mean — the matched filter's aggregate ratio=2 threshold).
//
// The fixture is borderline BY CONSTRUCTION: pulse_avg = 2 ×
// gap_avg lands at the default ratio=2 threshold, and uniform-
// noise variance on the gap sum pushes roughly half of the planted
// preambles above the admit line and half below. The empirical
// 17/40 miss count is what the detector PRODUCES at this signal
// level — the aggregate test and the per-pulse-pair structural
// gate both reject the same planted preambles at this threshold
// (every pulse pair is at the same level the aggregate sits on),
// so the structural gate adds zero synthetic recall cost on this
// fixture. The 17 misses are the price of asking the detector to
// find signals planted exactly at its own threshold, not a
// detector regression.
//
// Real-world RF noise is Rayleigh-distributed (not uniform), and
// real weak signals don't sit pinned to the threshold the way this
// synthetic does — a 4-capture Pi A/B at 2026-05-21 showed ±0
// unique ICAOs across all four captures versus the aggregate-only
// scanner. The budget below pins the synthetic floor as a regression
// watch; any future change that pushes more planted preambles below
// the admit line on this fixture fails this test.
func TestFindPreamblesMatchedRecallWeak(t *testing.T) {
	t.Parallel()

	const (
		preambleCount               = 40
		weakRecallMissBudget        = 17
		weakPulseVal         uint16 = 3_000
	)

	mag, planted := plantPreamblesInNoise(t, 0xDEC0DE, 0xBE57, preambleCount, weakPulseVal, 0)

	detected := FindPreamblesMatched(mag)
	hit := recallOnOffsets(planted, detected)

	if hit < preambleCount-weakRecallMissBudget {
		t.Errorf("weak-preamble recall = %d/%d (budget %d misses); matched filter regressed",
			hit, preambleCount, weakRecallMissBudget)
	}

	t.Logf("weak-preamble recall = %d/%d (budget %d misses)", hit, preambleCount, weakRecallMissBudget)
}

// BenchmarkFindPreamblesStrictFlat measures the strict detector
// on a flat-zero buffer — the floor: pulse/gap arithmetic with
// every window rejected on minHigh ≤ maxLow.
func BenchmarkFindPreamblesStrictFlat(b *testing.B) {
	mag := makeBenchmarkFlat(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	for b.Loop() {
		_ = FindPreambles(mag)
	}
}

// BenchmarkFindPreamblesStrictNoise measures the strict detector
// on uniform noise — exercises the average-ratio veto path.
func BenchmarkFindPreamblesStrictNoise(b *testing.B) {
	mag := makeBenchmarkNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	for b.Loop() {
		_ = FindPreambles(mag)
	}
}

// BenchmarkFindPreamblesStrictWithPreambles measures the strict
// detector on noise + spliced preambles. Hit count reported as a
// custom metric so regressions in recall are visible too.
func BenchmarkFindPreamblesStrictWithPreambles(b *testing.B) {
	mag := makeBenchmarkPreamblesInNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	var hits int
	for b.Loop() {
		hits = len(FindPreambles(mag))
	}

	b.ReportMetric(float64(hits), "hits")
}

// BenchmarkFindPreamblesPermissiveFlat — zone-based detector on
// flat zeros. The gapSum == 0 fast-path should make this
// substantially faster than the noise case.
func BenchmarkFindPreamblesPermissiveFlat(b *testing.B) {
	mag := makeBenchmarkFlat(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	for b.Loop() {
		_ = FindPreamblesPermissive(mag)
	}
}

// BenchmarkFindPreamblesPermissiveNoise — zone-based detector on
// realistic noise. Most windows fail the per-pulse-zone floor.
func BenchmarkFindPreamblesPermissiveNoise(b *testing.B) {
	mag := makeBenchmarkNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	for b.Loop() {
		_ = FindPreamblesPermissive(mag)
	}
}

// BenchmarkFindPreamblesPermissiveWithPreambles — zone-based
// detector on noise + spliced preambles.
func BenchmarkFindPreamblesPermissiveWithPreambles(b *testing.B) {
	mag := makeBenchmarkPreamblesInNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	var hits int
	for b.Loop() {
		hits = len(FindPreamblesPermissive(mag))
	}

	b.ReportMetric(float64(hits), "hits")
}

// BenchmarkFindPreamblesMatchedFlat — matched filter on flat
// zeros. Tests the gapSum == 0 short-circuit on the streaming
// peak detector path.
func BenchmarkFindPreamblesMatchedFlat(b *testing.B) {
	mag := makeBenchmarkFlat(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	for b.Loop() {
		_ = FindPreamblesMatched(mag)
	}
}

// BenchmarkFindPreamblesMatchedNoise — matched filter on
// realistic noise. Most windows score below the ratio floor;
// in-run state stays out of the run-management code path.
func BenchmarkFindPreamblesMatchedNoise(b *testing.B) {
	mag := makeBenchmarkNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	for b.Loop() {
		_ = FindPreamblesMatched(mag)
	}
}

// BenchmarkFindPreamblesMatchedWithPreambles — matched filter on
// noise + preambles. Exercises the streaming peak detector's
// passing-run state machine plus post-peak skip suppression.
func BenchmarkFindPreamblesMatchedWithPreambles(b *testing.B) {
	mag := makeBenchmarkPreamblesInNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	var hits int
	for b.Loop() {
		hits = len(FindPreamblesMatched(mag))
	}

	b.ReportMetric(float64(hits), "hits")
}

// BenchmarkFindPreamblesStrictWeak — strict detector on low-SNR
// preambles. Hit count is the recall signal: strict should miss
// most weak preambles because gap-zone noise peaks routinely meet
// or exceed the weak pulse value.
func BenchmarkFindPreamblesStrictWeak(b *testing.B) {
	mag := makeBenchmarkWeakPreamblesInNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	var hits int
	for b.Loop() {
		hits = len(FindPreambles(mag))
	}

	b.ReportMetric(float64(hits), "hits")
}

// BenchmarkFindPreamblesPermissiveWeak — permissive detector on
// low-SNR preambles. Should recover more than strict but still
// misses a fraction because zone-sum arithmetic loses information.
func BenchmarkFindPreamblesPermissiveWeak(b *testing.B) {
	mag := makeBenchmarkWeakPreamblesInNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	var hits int
	for b.Loop() {
		hits = len(FindPreamblesPermissive(mag))
	}

	b.ReportMetric(float64(hits), "hits")
}

// BenchmarkFindPreamblesMatchedWeak — matched filter on low-SNR
// preambles. Should hit the largest fraction by aggregating
// evidence across all four pulse positions; the gap also counts as
// negative evidence so per-window scoring is sharper than the
// per-zone tests' averaging.
func BenchmarkFindPreamblesMatchedWeak(b *testing.B) {
	mag := makeBenchmarkWeakPreamblesInNoise(b)
	b.ReportAllocs()
	b.SetBytes(int64(len(mag) * 2))

	var hits int
	for b.Loop() {
		hits = len(FindPreamblesMatched(mag))
	}

	b.ReportMetric(float64(hits), "hits")
}
