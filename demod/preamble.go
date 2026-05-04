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

	// permissivePreambleRatio is the average ratio for the
	// looser detector. We keep the strict 4× and only drop the
	// minHigh > maxLow veto — the difference vs the strict path
	// is purely in the veto, not the headline ratio. Empirical
	// from a 60 s passive-antenna capture: 2× + no veto produced
	// 1.7 M matches (99.99 % noise); 3× + no veto produced 58 k
	// matches (still mostly noise, zero recoveries). Keeping the
	// 4× ratio limits the permissive-only delta to "preambles
	// where one pulse is dimmed below the loudest gap sample" —
	// the actual class our error-correction code targets.
	permissivePreambleRatio = preambleHighLowRatio
)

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
	const strictMinMax = true

	return scanForPreambles(mag, preambleHighLowRatio, strictMinMax)
}

// FindPreamblesPermissive scans mag with a relaxed matcher: it
// drops the "every high sample brighter than every low sample"
// veto and halves the required average ratio. Many more
// candidates pass; downstream CRC + (when enabled) single-bit
// error correction filter out the bogus ones. Pairs with
// WithErrorCorrection on the Demodulator.
func FindPreamblesPermissive(mag []uint16) []int {
	const strictMinMax = false

	return scanForPreambles(mag, permissivePreambleRatio, strictMinMax)
}

// findPreambles is the shared loop body. ratio is the required
// avgHigh / avgLow multiplier; strictMinMax adds the additional
// "min high > max low" veto.
//
// On a match we skip ahead by preambleWindow samples so the same
// physical preamble doesn't get double-detected at adjacent
// offsets. The strict matcher rarely produced duplicates in
// practice (its tight checks failed at off-by-one alignments),
// but the permissive matcher would without the skip.
//
//nolint:revive // strictMinMax names a configuration knob, not a control flag.
func scanForPreambles(mag []uint16, ratio uint64, strictMinMax bool) []int {
	if len(mag) < preambleWindow {
		return nil
	}

	hits := make([]int, 0)

	offset := 0
	for offset+preambleWindow <= len(mag) {
		if matchesPreambleAt(mag, offset, ratio, strictMinMax) {
			hits = append(hits, offset)
			offset += preambleWindow

			continue
		}

		offset++
	}

	return hits
}

// matchesPreambleAt reports whether the magnitude window starting
// at offset matches the Mode S pulse pattern. ratio is the
// minimum avgHigh / avgLow multiplier; strictMinMax adds a
// secondary veto requiring every high sample to outshine every
// low sample. The strict path uses both for high precision; the
// permissive path uses only the ratio for higher recall.
//
//nolint:revive // strictMinMax names a configuration knob, not a control flag.
func matchesPreambleAt(mag []uint16, offset int, ratio uint64, strictMinMax bool) bool {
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

	if strictMinMax && minHigh <= maxLow {
		return false
	}

	avgHigh := sumHigh / uint64(len(preambleHighIdx))
	avgLow := sumLow / uint64(len(preambleLowIdx))

	return avgHigh > avgLow*ratio
}
