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
	// preamble occupies. Anything beyond this is data we will
	// demodulate later.
	preambleWindow = 16

	// preambleHighLowRatio is the minimum ratio between the
	// average pulse magnitude and the average gap magnitude for
	// the strict matcher. A factor of 4 rejects most flat noise
	// while still catching weak-but-clean signals.
	preambleHighLowRatio = 4

	// shapePreambleRatio is the average-ratio gate the
	// shape-aware detector applies on top of its per-edge check.
	// We keep the same 4× as strict: a real preamble has a
	// strong average ratio AND the per-edge structure; loosening
	// the ratio lets random noise sneak past on per-edge wins
	// alone (8 edges × ~50 % chance per edge ≈ 0.4 % survival
	// rate, which over a multi-million-sample capture floods the
	// candidate stream). Empirical on a 60 s 2.4 MS/s capture:
	// shape + 2× emitted ~400 k candidates (≥99.99 % noise);
	// shape + 4× sits in the same band as the older
	// drop-the-all-pairs-veto permissive variant while keeping
	// the structural precision shape provides.
	shapePreambleRatio = preambleHighLowRatio
)

// preambleHighIdx and preambleLowIdx index into the magnitude
// window starting at a candidate offset. They're hoisted to
// package level so the matcher's hot loop never reallocates.
//
//nolint:gochecknoglobals // immutable index tables; built once at compile time.
var (
	preambleHighIdx = []int{0, 1, 3, 9, 11}
	preambleLowIdx  = []int{2, 4, 5, 6, 7, 8, 10, 12, 13, 14, 15}

	// preamblePulseEdges enforces that each pulse sample
	// outshines its adjacent gap sample — the structural test
	// the shape-aware detector uses in place of strict's
	// all-pairs minHigh > maxLow veto. Mirrors dump1090's
	// per-edge approach: real preambles have sharp leading and
	// trailing edges at every pulse, while average-ratio matches
	// can come from broad humps that share the high population's
	// mean without preserving the pulse shape.
	//
	//	pulse 1 (idx 0,1): no leading gap inside the window;
	//	                   trailing 0>2, 1>2.
	//	pulse 2 (idx 3):   leading 3>2, trailing 3>4.
	//	pulse 3 (idx 9):   leading 9>8, trailing 9>10.
	//	pulse 4 (idx 11):  leading 11>10, trailing 11>12.
	//
	//nolint:mnd // sample indices into the 16-sample preamble window — the table itself is the documentation.
	preamblePulseEdges = []struct{ high, low int }{
		{high: 0, low: 2}, {high: 1, low: 2},
		{high: 3, low: 2}, {high: 3, low: 4},
		{high: 9, low: 8}, {high: 9, low: 10},
		{high: 11, low: 10}, {high: 11, low: 12},
	}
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

// FindPreamblesPermissive scans mag with a shape-aware matcher.
// Instead of strict's "every high sample brighter than every low
// sample" all-pairs veto, it asserts a tighter local constraint:
// each pulse position outshines its directly adjacent gap
// positions (preamblePulseEdges). That keeps the structural
// shape of a Mode S preamble intact while admitting candidates
// where a single non-adjacent gap sample happens to overshoot
// the dimmest pulse — the failure mode error correction can
// recover from. Pairs with WithErrorCorrection on the
// Demodulator.
func FindPreamblesPermissive(mag []uint16) []int {
	return scanForPreambles(mag, matchesPreambleShape)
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

// matchesPreambleShape applies the shape-aware test used by
// FindPreamblesPermissive. Each pulse-edge pair (preamblePulseEdges)
// must show the pulse sample strictly above its adjacent gap
// sample, and the average ratio must clear shapePreambleRatio.
// Higher recall than strict on preambles where one non-adjacent
// gap noise spike defeats minHigh > maxLow without disturbing
// the pulse-edge structure.
func matchesPreambleShape(mag []uint16, offset int) bool {
	window := mag[offset : offset+preambleWindow]

	for _, edge := range preamblePulseEdges {
		if window[edge.high] <= window[edge.low] {
			return false
		}
	}

	var sumHigh, sumLow uint64

	for _, idx := range preambleHighIdx {
		sumHigh += uint64(window[idx])
	}

	for _, idx := range preambleLowIdx {
		sumLow += uint64(window[idx])
	}

	avgHigh := sumHigh / uint64(len(preambleHighIdx))
	avgLow := sumLow / uint64(len(preambleLowIdx))

	return avgHigh > avgLow*shapePreambleRatio
}
