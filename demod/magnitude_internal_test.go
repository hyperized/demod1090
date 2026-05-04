package demod

import (
	"math"
	"testing"
)

// TestMagnitudeAtCenter pins the LUT at the DC-centre point. Both
// channels parked at the chip's 127 bias means zero signal; the
// magnitude must be exactly 0, not just small.
func TestMagnitudeAtCenter(t *testing.T) {
	t.Parallel()

	if got := Magnitude(127, 127); got != 0 {
		t.Errorf("Magnitude(127, 127) = %d, want 0", got)
	}
}

// TestMagnitudeOnAxes verifies pure-I and pure-Q signals: only one
// channel offset from centre, the other at the bias. The magnitude
// equals |offset| * magScale (no sqrt expansion needed).
func TestMagnitudeOnAxes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		i, q byte
		want uint16
	}{
		{"+I full", 255, 127, 128 * magScale},
		{"-I full", 0, 127, 127 * magScale},
		{"+Q full", 127, 255, 128 * magScale},
		{"-Q full", 127, 0, 127 * magScale},
	}

	for _, axis := range tests {
		t.Run(axis.name, func(t *testing.T) {
			t.Parallel()

			if got := Magnitude(axis.i, axis.q); got != axis.want {
				t.Errorf("Magnitude(%d, %d) = %d, want %d", axis.i, axis.q, got, axis.want)
			}
		})
	}
}

// TestMagnitudeAtCorners confirms the high-magnitude entries near
// the LUT corners against an explicit sqrt computation. Catches
// rounding drift if the init formula ever changes.
func TestMagnitudeAtCorners(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		i, q   byte
		fi, fq float64
	}{
		{"+I+Q max", 255, 255, 128, 128},
		{"-I-Q min", 0, 0, -127, -127},
		{"+I-Q", 255, 0, 128, -127},
	}

	for _, corner := range tests {
		t.Run(corner.name, func(t *testing.T) {
			t.Parallel()

			want := uint16(math.Round(math.Sqrt(corner.fi*corner.fi+corner.fq*corner.fq) * magScale))
			if got := Magnitude(corner.i, corner.q); got != want {
				t.Errorf("Magnitude(%d, %d) = %d, want %d", corner.i, corner.q, got, want)
			}
		})
	}
}

// TestMagnitudeUnderUint16 catches an overflow regression in case
// magScale is ever bumped. The largest entry must remain below
// the uint16 ceiling.
func TestMagnitudeUnderUint16(t *testing.T) {
	t.Parallel()

	const want = math.MaxUint16

	for i := range magLUTAxis {
		for q := range magLUTAxis {
			if magLUT[i][q] >= want {
				t.Errorf("magLUT[%d][%d] = %d overflows uint16 headroom (>= %d)",
					i, q, magLUT[i][q], want)
			}
		}
	}
}

// TestMagnitudeBufferDecodesPairs checks the bulk converter: feeds
// a known IQ stream and verifies each output magnitude matches the
// LUT lookup for the corresponding pair.
func TestMagnitudeBufferDecodesPairs(t *testing.T) {
	t.Parallel()

	samples := []byte{
		127, 127, // centre
		255, 127, // +I full
		127, 0, // -Q full
		200, 50, // arbitrary
	}

	dst := make([]uint16, len(samples)/2)

	count := MagnitudeBuffer(samples, dst)
	if count != len(samples)/2 {
		t.Fatalf("count = %d, want %d", count, len(samples)/2)
	}

	wants := []uint16{
		Magnitude(127, 127),
		Magnitude(255, 127),
		Magnitude(127, 0),
		Magnitude(200, 50),
	}

	for idx, want := range wants {
		if dst[idx] != want {
			t.Errorf("dst[%d] = %d, want %d", idx, dst[idx], want)
		}
	}
}

// TestMagnitudeBufferTruncatesTrailingByte: an odd byte at the end
// of the IQ stream isn't a valid sample pair; the converter should
// stop one short instead of reading past the end.
func TestMagnitudeBufferTruncatesTrailingByte(t *testing.T) {
	t.Parallel()

	samples := []byte{127, 127, 200, 50, 0xff} // 5 bytes — last byte has no Q partner
	dst := make([]uint16, 3)                   // generous

	count := MagnitudeBuffer(samples, dst)
	if count != 2 {
		t.Errorf("count = %d, want 2 (the trailing byte must be ignored)", count)
	}
}

// TestMagnitudeBufferRespectsDstCapacity: when dst is smaller than
// the IQ stream's pair count, the converter writes only as many
// magnitudes as fit.
func TestMagnitudeBufferRespectsDstCapacity(t *testing.T) {
	t.Parallel()

	samples := make([]byte, 10) // 5 pairs available
	dst := make([]uint16, 2)

	count := MagnitudeBuffer(samples, dst)
	if count != 2 {
		t.Errorf("count = %d, want 2 (dst is the bottleneck)", count)
	}
}
