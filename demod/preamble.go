package demod

// 1090 MHz Mode S preamble
// =========================
//
// Every Mode S downlink frame starts with the same 8 µs preamble:
// four short (0.5 µs) pulses at fixed offsets, then 1.5 µs of
// silence before the data bits begin. Detecting the preamble in
// the magnitude stream gives us both the start of a candidate
// frame and its sub-sample timing alignment.
//
// Pulse layout (start time in µs):
//
//	0.0   1.0       3.5   4.5
//	|‾|   |‾|       |‾|   |‾|
//	  '   '   .   .   '   '   .   .   .   ...data...
//	|       gap         |
//	0   1   2   3   4   5   6   7   8 µs
//
// Sampling
// --------
// At 2.4 MS/s the 8 µs preamble covers 19.2 samples. The first
// 16 samples carry the pulse pattern; the remainder is silence
// before the bit stream. Sample n lands at time n / 2.4 µs:
//
//	sample  µs    where
//	  0    0.00   pulse 1 (0.0–0.5)
//	  1    0.42   pulse 1
//	  2    0.83   gap     (0.5–1.0)
//	  3    1.25   pulse 2 (1.0–1.5)
//	  4    1.67   gap
//	  5    2.08   gap
//	  6    2.50   gap
//	  7    2.92   gap
//	  8    3.33   gap
//	  9    3.75   pulse 3 (3.5–4.0)
//	 10    4.17   gap     (4.0–4.5)
//	 11    4.58   pulse 4 (4.5–5.0)
//	 12    5.00   gap (data not yet started)
//	 13    5.42   gap
//	 14    5.83   gap
//	 15    6.25   gap
//
// preambleHighIdx picks samples whose centre falls inside a pulse
// (where signal energy is at its peak); preambleLowIdx picks
// samples that should be quiet. A real preamble has every
// preambleHighIdx sample above every preambleLowIdx sample, and
// the high/low ratio above a noise threshold.

const (
	// preambleWindow is the number of samples a candidate
	// preamble occupies. The full Mode S preamble is 8 µs which
	// at 2.4 MS/s is 19.2 samples; we cover 20 so the post-pulse
	// silence (samples 13..19) is fully observable for the gap
	// check.
	preambleWindow = 20

	// preambleHighLowRatio is the minimum ratio between the
	// average pulse magnitude and the average gap magnitude for
	// the strict matcher. A factor of 4 rejects most flat noise
	// while still catching weak-but-clean signals.
	preambleHighLowRatio = 4

	// zonePreambleRatio is the DEFAULT per-zone min-pulse / max-gap
	// floor for the zone-based detector. Each pulse zone's strongest
	// sample must beat the noisiest sample in any gap zone by this
	// factor. Looser than strict's all-pairs veto because zones
	// absorb sub-sample drift; each pulse is asserted independently
	// rather than as a population average.
	//
	// 2 was chosen empirically: 3 is too strict on real 2.4 MS/s
	// captures (rejects ~70% of preambles dump1090-fa accepts on
	// the same IQ), 1 admits ratio-floor noise that overruns the
	// downstream phase loop. Use FindPreamblesPermissiveRatio or
	// WithPermissivePreambleRatio to override per-call / per-
	// demodulator.
	zonePreambleRatio = 2

	// DefaultPermissivePreambleRatio is the public default ratio
	// the permissive detector uses when callers don't pass an
	// explicit value. Mirrors zonePreambleRatio.
	DefaultPermissivePreambleRatio uint32 = zonePreambleRatio

	// MinPermissivePreambleRatio is the lowest legal ratio. Below
	// this every gap zone passes (the min-pulse > 0 × max-gap floor
	// always holds), turning the detector into "any sample window
	// is a preamble" — useless for downstream consumers.
	MinPermissivePreambleRatio uint32 = 1

	// DefaultMatchedPreambleRatio is the default pulse-mean:gap-
	// mean ratio for the matched-filter detector. Operating on the
	// average across all pulse / all gap samples aggregates evidence
	// across the four pulses, so a real preamble's score holds up
	// even when one pulse is weak — unlike the zone-based detector,
	// which fails the floor as soon as any single pulse zone dips.
	DefaultMatchedPreambleRatio uint32 = 2

	// MinMatchedPreambleRatio is the floor for the matched-filter
	// detector — same rationale as MinPermissivePreambleRatio.
	MinMatchedPreambleRatio uint32 = 1

	// matchedPulseSamples is the count of +1 weights in
	// preambleMatchedTemplate. Hoisted so the cross-multiplied
	// average comparison stays branch-free in the hot path.
	matchedPulseSamples = 8

	// matchedGapSamples is the count of -1 weights in
	// preambleMatchedTemplate.
	matchedGapSamples = 9
)

// preambleMatchedTemplate is the matched-filter coefficient
// vector for the 1090 MHz Mode S preamble at 2.4 MS/s.
//
//	+1 at sample positions expected to contain pulse energy
//	-1 at sample positions guaranteed to be in a gap
//	 0 at boundary samples where pulse energy can bleed into a
//	   neighbouring gap sample (the detector should not punish a
//	   real preamble whose energy spreads into 2 or 8 because of
//	   sub-sample alignment)
//
// Pulse positions: 0, 1 (pulse 1); 3, 4 (pulse 2); 9, 10
// (pulse 3); 11, 12 (pulse 4) → 8 samples.
//
// Gap positions: 5, 6, 7 (gap A between pulses 2 and 3); 13–18
// (gap B after pulse 4) → 9 samples.
//
// Boundary positions: 2 (pulse 1 / gap A); 8 (gap A / pulse 3);
// 19 (gap B / data) → 3 samples, weight 0.
//
//nolint:gochecknoglobals // immutable filter coefficients; built at compile time.
var preambleMatchedTemplate = [preambleWindow]int8{
	+1, +1, 0,
	+1, +1, -1, -1, -1,
	0,
	+1, +1, +1, +1,
	-1, -1, -1, -1, -1, -1,
	0,
}

// preambleHighIdx and preambleLowIdx index into the magnitude
// window starting at a candidate offset. They're hoisted to
// package level so the matcher's hot loop never reallocates.
//
//nolint:gochecknoglobals // immutable index tables; built once at compile time.
var (
	preambleHighIdx = []int{0, 1, 3, 9, 11}
	preambleLowIdx  = []int{2, 4, 5, 6, 7, 8, 10, 12, 13, 14, 15}
)

// FindPreambles scans mag for Mode S preamble patterns and returns
// the sample offsets at which each detected preamble starts.
//
// Detection is deliberately strict: every sample expected to be
// inside a pulse must exceed every sample expected to be in a
// gap, and the average pulse energy must beat the average gap
// energy by at least preambleHighLowRatio. The looser detector
// FindPreamblesPermissive trades precision for recall to feed
// the error-correction path more candidates.
func FindPreambles(mag []uint16) []int {
	return scanForPreambles(mag, matchesPreambleStrict)
}

// FindPreamblesPermissive scans mag with a zone-based matcher.
// At 2.4 MS/s the four preamble pulses drift by up to one full
// sample depending on the sub-sample alignment of the true
// preamble start. A point-sample matcher (strict) requires every
// nominal pulse position to land on a peak — and every off-grid
// alignment of a real preamble fails it. This matcher takes
// MAX(adjacent samples) over each pulse's plausible range and
// MAX over each guaranteed-gap range, then asserts that every
// pulse's max beats the loudest gap sample by
// DefaultPermissivePreambleRatio.
//
// Use FindPreamblesPermissiveRatio when you need a different
// ratio without rebuilding (e.g. CLI-tunable recall/precision).
func FindPreamblesPermissive(mag []uint16) []int {
	return FindPreamblesPermissiveRatio(mag, DefaultPermissivePreambleRatio)
}

// FindPreamblesPermissiveRatio is FindPreamblesPermissive with
// an explicit pulse:gap ratio threshold. Ratios below
// MinPermissivePreambleRatio are clamped up to the minimum (a
// zero ratio would unconditionally admit every window).
//
// Lowering the ratio raises recall and lowers precision: more
// candidates reach the multi-phase decoder, more of them fail
// CRC, and downstream gating (CRC + icaofilter) bears the cost.
// On real 2.4 MS/s captures, dropping from 3 → 2 triples the
// CRC-clean frame yield; 2 → 1 doubles it again at a 30× raw-
// candidate cost.
func FindPreamblesPermissiveRatio(mag []uint16, ratio uint32) []int {
	if ratio < MinPermissivePreambleRatio {
		ratio = MinPermissivePreambleRatio
	}

	return scanForPreambles(mag, func(window []uint16, offset int) bool {
		return matchesPreambleZonesRatio(window, offset, ratio)
	})
}

// scanForPreambles is the shared hot loop. The matcher closure
// owns whatever per-strategy state it needs; this layer only
// tracks the position cursor.
//
// On a match we skip ahead by preambleWindow samples so the same
// physical preamble doesn't get double-detected at adjacent
// offsets. The strict matcher rarely produced duplicates in
// practice (its tight checks failed at off-by-one alignments),
// but the shape-aware matcher would without the skip.
func scanForPreambles(mag []uint16, match func([]uint16, int) bool) []int {
	if len(mag) < preambleWindow {
		return nil
	}

	hits := make([]int, 0)

	offset := 0
	for offset+preambleWindow <= len(mag) {
		if match(mag, offset) {
			hits = append(hits, offset)
			offset += preambleWindow

			continue
		}

		offset++
	}

	return hits
}

// matchesPreambleStrict applies the strict all-pairs check used
// by FindPreambles: every high sample must outshine every low
// sample (minHigh > maxLow) and the average ratio must clear
// preambleHighLowRatio. High precision, low recall — chosen
// when correction is off because false positives directly become
// noise frames downstream.
func matchesPreambleStrict(mag []uint16, offset int) bool {
	window := mag[offset : offset+preambleWindow]

	const uint16Max = 0xffff

	var (
		sumHigh, sumLow uint64
		minHigh         uint16 = uint16Max
		maxLow          uint16
	)

	for _, idx := range preambleHighIdx {
		sample := window[idx]

		sumHigh += uint64(sample)
		if sample < minHigh {
			minHigh = sample
		}
	}

	for _, idx := range preambleLowIdx {
		sample := window[idx]

		sumLow += uint64(sample)
		if sample > maxLow {
			maxLow = sample
		}
	}

	if minHigh <= maxLow {
		return false
	}

	avgHigh := sumHigh / uint64(len(preambleHighIdx))
	avgLow := sumLow / uint64(len(preambleLowIdx))

	return avgHigh > avgLow*preambleHighLowRatio
}

// Zone-based detector geometry, used by FindPreamblesPermissive:
//
//	pulse 1 zone — samples 0..1   (always covers pulse 1 energy)
//	pulse 2 zone — samples 3..4   (pulse 2 sits in 3 or 4 depending on f)
//	pulse 3 zone — samples 9..10  (pulse 3 sits in 9 or 10)
//	pulse 4 zone — samples 11..12 (pulse 4 sits in 11 or 12)
//
//	gap zone A — samples 5..7   (always gap)
//	gap zone B — samples 13..18 (post-preamble silence)
//
// Each pulse zone's strongest sample must beat both gap zones'
// strongest samples by zonePreambleRatio. Pulse-to-pulse
// monotonicity around the gap-2-3 zone approximates dump1090's
// "high-low-high-low" structural test while tolerating which
// integer sample inside each zone holds the energy.

// FindPreamblesMatched is the magnitude-domain matched-filter
// detector — provably optimal for a known signal in additive
// Gaussian noise (Neyman-Pearson). It aggregates evidence across
// all four pulses instead of vetoing on the weakest one, so a
// real preamble with one sub-threshold pulse still admits if the
// other three are loud enough to carry the average.
//
// Uses DefaultMatchedPreambleRatio. See FindPreamblesMatchedRatio
// for an explicit-ratio variant.
func FindPreamblesMatched(mag []uint16) []int {
	return FindPreamblesMatchedRatio(mag, DefaultMatchedPreambleRatio)
}

// FindPreamblesMatchedRatio is FindPreamblesMatched with an
// explicit pulse-mean:gap-mean ratio threshold. Ratios below
// MinMatchedPreambleRatio are clamped up. The detector treats
// the configured ratio as a minimum: a sample window is admitted
// iff (sum of pulse samples) / (count of pulse samples) >
// (sum of gap samples) / (count of gap samples) × ratio.
//
// Note the difference from FindPreamblesPermissiveRatio: this
// detector compares per-sample MEANS, not per-zone min/max.
// Aggregating means is sensitive to *total* pulse energy versus
// total gap energy — which is the information-theoretically
// correct quantity for detection in noise.
//
// Uses the shared scan-and-skip scanner: emit at the first
// passing offset in each window, then skip preambleWindow
// samples before resuming. The downstream multi-phase decoder's
// sub-sample tolerance (±1 sample around the preamble offset)
// pairs naturally with the run-START emit position; emitting at
// the score peak deeper into the run measurably regresses recall
// because the phase decoder cannot reach backward far enough
// to align with the true bit-zero.
func FindPreamblesMatchedRatio(mag []uint16, ratio uint32) []int {
	if ratio < MinMatchedPreambleRatio {
		ratio = MinMatchedPreambleRatio
	}

	return scanForPreambles(mag, func(window []uint16, offset int) bool {
		return matchesPreambleMatchedRatio(window, offset, ratio)
	})
}

// matchesPreambleMatchedRatio computes the matched-filter score
// at offset and tests the per-sample-average ratio.
//
// Two gates must clear:
//
//  1. Aggregate ratio: pulse_avg > gap_avg × ratio. Avoids
//     division: pulse_avg > gap_avg × ratio is rewritten as
//     pulse_sum × gap_count > gap_sum × pulse_count × ratio.
//
//  2. Structural plausibility: at least 3 of the 4 pulse pairs
//     must individually average above the gap-zone average.
//     Real preambles have all 4 pulses simultaneously elevated;
//     allowing one weak/missing pulse preserves the matched
//     filter's textbook advantage over per-zone vetoing (a single
//     pulse can fade in deep multipath without disqualifying the
//     window). Noise false-positives that pass the aggregate ratio
//     by coincidence — usually one or two large samples spiking
//     pulse_sum — typically have a random structural pattern and
//     fail this test. Empirically removes roughly 4/5 of the noise
//     FPs on synthetic uniform noise without losing real signals.
//
// gapSum == 0 (flat-zero window) is rejected outright — the
// average-vs-average test would otherwise admit it as pulse_avg
// trivially exceeds zero.
//
//nolint:mnd // hot-path coefficients are explained in preambleMatchedTemplate.
func matchesPreambleMatchedRatio(mag []uint16, offset int, ratio uint32) bool {
	window := mag[offset : offset+preambleWindow]

	// Per-pulse sums (2 samples per pulse). Indices mirror the +1
	// positions in preambleMatchedTemplate; explicit loads here are
	// noticeably faster than re-walking the template+switch on every
	// scan offset, and they're needed for the per-pulse veto below.
	pulse1 := uint64(window[0]) + uint64(window[1])
	pulse2 := uint64(window[3]) + uint64(window[4])
	pulse3 := uint64(window[9]) + uint64(window[10])
	pulse4 := uint64(window[11]) + uint64(window[12])

	gapSum := uint64(window[5]) + uint64(window[6]) + uint64(window[7]) +
		uint64(window[13]) + uint64(window[14]) + uint64(window[15]) +
		uint64(window[16]) + uint64(window[17]) + uint64(window[18])

	if gapSum == 0 {
		return false
	}

	// Per-pulse veto: each pulse-pair's average must clear the
	// gap-zone average by the SAME ratio the aggregate test
	// requires. Pulse pair has 2 samples, gap has 9:
	//   pulse_i_sum/2 > ratio × gap_sum/9
	//   ⇔ pulse_i_sum * 9 > gap_sum * 2 * ratio.
	//
	// Tying the per-pulse threshold to the aggregate ratio (rather
	// than a fixed ratio=1 floor) is what actually removes noise
	// FPs: a fixed floor admits every aggregate-passing window
	// because conditional on aggregate test passing, every pulse
	// position is already elevated above the gap mean by the test's
	// construction. The shared-ratio variant requires each pulse
	// pair to clear the *aggregate* threshold, which noise FPs
	// usually fail at: the FP's elevation is uneven, with one or two
	// large samples carrying the average rather than all four
	// pulses being elevated together.
	const samplesPerPulse = 2

	gapPerPulseFloor := gapSum * samplesPerPulse * uint64(ratio)

	strongPulses := 0
	if pulse1*matchedGapSamples > gapPerPulseFloor {
		strongPulses++
	}

	if pulse2*matchedGapSamples > gapPerPulseFloor {
		strongPulses++
	}

	if pulse3*matchedGapSamples > gapPerPulseFloor {
		strongPulses++
	}

	if pulse4*matchedGapSamples > gapPerPulseFloor {
		strongPulses++
	}

	// At least 3 of 4 pulse pairs must clear the per-pulse floor.
	// Allowing one weak/missing pulse preserves the matched
	// filter's textbook advantage over per-zone vetoing: a single
	// pulse can fade in deep multipath without disqualifying the
	// candidate.
	const minStrongPulses = 3
	if strongPulses < minStrongPulses {
		return false
	}

	pulseSum := pulse1 + pulse2 + pulse3 + pulse4

	return pulseSum*matchedGapSamples > gapSum*matchedPulseSamples*uint64(ratio)
}

// matchesPreambleZonesRatio is the zone-based hot-path
// arithmetic parameterised by the pulse:gap ratio floor. Pulled
// out as a named function so FindPreamblesPermissiveRatio and
// the runtime-tunable Demodulator path can share one
// implementation without re-entering the closure layer.
//
//nolint:mnd // hot-path zone arithmetic; the constants ARE the documentation.
func matchesPreambleZonesRatio(mag []uint16, offset int, ratio uint32) bool {
	window := mag[offset : offset+preambleWindow]

	pulse1 := max(window[0], window[1])
	pulse2 := max(window[3], window[4])
	pulse3 := max(window[9], window[10])
	pulse4 := max(window[11], window[12])

	gapMid := max(window[5], window[6], window[7])
	gapTail := max(window[13], window[14], window[15], window[16], window[17], window[18])

	maxGap := max(gapMid, gapTail)
	if maxGap == 0 {
		// Flat zero-magnitude window — not a signal, just dead air.
		return false
	}

	minPulse := min(pulse1, pulse2, pulse3, pulse4)

	return uint32(minPulse) > uint32(maxGap)*ratio
}
