package demod

import "math"

// Magnitude conversion
// =====================
//
// The RTL2832U streams interleaved unsigned 8-bit IQ samples
// centred at 127 (so a "zero" sample is 127, not 0). The first DSP
// step turns each (I, Q) pair into a magnitude:
//
//	mag = sqrt(I'² + Q'²)   where I' = I - 127, Q' = Q - 127
//
// Square-root is expensive at 2.4 MS/s × 2 bytes = 4.8 M lookups
// per second, so we precompute every (I, Q) outcome once at
// package init and store it in a 256×256 lookup table. Index by
// the raw 8-bit values; no offset arithmetic at the call site.
//
// Scale
// -----
// The natural magnitude range is [0, sqrt(2)*128] ≈ [0, 181].
// Multiplying by 360 spreads the result across the uint16 range
// (max ~65156, comfortably under 65535) so preamble-detection
// thresholds have meaningful headroom — useful for ratio-based
// detectors like dump1090's. The factor 360 follows dump1090
// directly; matching it makes our test vectors interchangeable
// with theirs.

const (
	// iqOffset is the chip's 8-bit DC bias on every IQ sample.
	// Centred bytes range [-127, 128] after subtraction.
	iqOffset = 127

	// magScale spreads the magnitude into the upper portion of
	// uint16. The maximum achievable raw magnitude is
	// sqrt(127² + 128²) ≈ 180.32, so 180 × 360 ≈ 64915 — fits.
	magScale = 360

	// magLUTAxis sizes the lookup table along each dimension. The
	// LUT itself is magLUTAxis*magLUTAxis = 65536 entries.
	magLUTAxis = 256
)

// magLUT maps (I, Q) bytes to a precomputed magnitude.
// The dimensions are [I][Q]; addressing is magLUT[i][q].
//
// Total memory: 256 × 256 × 2 = 128 KiB, paid once at startup.
//
//nolint:gochecknoglobals // immutable lookup table built once at init.
var magLUT [magLUTAxis][magLUTAxis]uint16

// The LUT is a pure function of compile-time constants; building
// it once at package init is the cleanest place. gochecknoinits is
// overzealous here — the alternative (sync.Once at every call site)
// trades a 128 KiB one-time cost for runtime branches in the hot
// path.
//
//nolint:gochecknoinits // builds a static lookup table; runtime cost paid once.
func init() {
	for iSample := range magLUTAxis {
		fi := float64(iSample - iqOffset)

		for qSample := range magLUTAxis {
			fq := float64(qSample - iqOffset)

			scaled := math.Sqrt(fi*fi+fq*fq) * magScale
			magLUT[iSample][qSample] = uint16(math.Round(scaled)) //nolint:gosec // sqrt*360 ≤ 65156, fits uint16.
		}
	}
}

// Magnitude returns the precomputed magnitude for one (I, Q) pair.
// Inline-friendly: a single LUT lookup, no arithmetic at the call
// site beyond the index.
func Magnitude(iSample, qSample byte) uint16 {
	return magLUT[iSample][qSample]
}

// MagnitudeBuffer converts a stream of interleaved IQ bytes into a
// stream of magnitudes. The destination must hold at least
// len(samples)/2 entries; any odd trailing byte is ignored.
//
// Returns the number of magnitudes written.
//
// Allocation-free by construction: the function reads from samples
// and writes to dst, never grows either, and indexes the LUT
// directly. Hot-path code; benchmarks belong in any change that
// touches it.
func MagnitudeBuffer(samples []byte, dst []uint16) int {
	pairs := min(len(samples)/2, len(dst))

	for idx := range pairs {
		dst[idx] = magLUT[samples[2*idx]][samples[2*idx+1]]
	}

	return pairs
}
