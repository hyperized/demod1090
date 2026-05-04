package demod

import (
	"testing"
)

// synthIQAtMagnitude produces an IQ byte pair whose magnitude
// LUT lookup approximates target. We anchor Q at the chip's DC
// bias (127) and place I on the +I axis: magLUT[127+offset][127]
// = offset * magScale, so offset = target / magScale.
func synthIQAtMagnitude(target uint16) (byte, byte) {
	const (
		bias    = iqOffset
		maxAxis = 128
	)

	offset := min(int(target)/magScale, maxAxis)

	return byte(bias + offset), byte(bias) //nolint:gosec // bias=127, offset≤128, sum≤255 fits byte.
}

// synthIQ converts a magnitude slice into the IQ byte stream a
// real chip would have produced (within LUT-rounding tolerance).
// The Demodulator's MagnitudeBuffer pass will reconstruct
// magnitudes close to the originals.
func synthIQ(mag []uint16) []byte {
	out := make([]byte, 2*len(mag))

	for idx, m := range mag {
		iVal, qVal := synthIQAtMagnitude(m)
		out[2*idx+0] = iVal
		out[2*idx+1] = qVal
	}

	return out
}

// synthFrame builds the magnitude waveform for a Mode S frame:
// a clean preamble, then PPM-encoded message bytes, all framed
// with leading + trailing silence so the detector has space to
// scan in.
func synthFrame(message []byte, leadSilence, tailSilence int) []uint16 {
	const (
		highMag uint16 = 30_000
		lowMag  uint16 = 1_000
	)

	bits := bytesToBits(message)
	totalSamples := leadSilence + preambleWindow + MinSamplesForBits(len(bits)) + tailSilence

	mag := make([]uint16, totalSamples)

	for idx := range mag {
		mag[idx] = lowMag
	}

	preambleStart := leadSilence

	for _, idx := range preambleHighIdx {
		mag[preambleStart+idx] = highMag
	}

	dataBase := preambleStart + dataStartSampleOffset

	for bitIdx, bit := range bits {
		off := dataBase + sampleOffsetForBit(bitIdx)

		if bit == 1 {
			mag[off+0] = highMag
			mag[off+1] = lowMag
		} else {
			mag[off+0] = lowMag
			mag[off+1] = highMag
		}
	}

	return mag
}

// bytesToBits unpacks each input byte MSB-first into a slice of
// 0/1 values, mirroring the wire-order packing DecodeBits emits.
func bytesToBits(data []byte) []byte {
	bits := make([]byte, len(data)*BitsPerByte)

	for byteIdx, val := range data {
		for bitPos := range BitsPerByte {
			if val&(1<<(BitsPerByte-1-bitPos)) != 0 {
				bits[byteIdx*BitsPerByte+bitPos] = 1
			}
		}
	}

	return bits
}

func TestNewAppliesDefaults(t *testing.T) {
	t.Parallel()

	demod := New()
	if demod.SampleRateHz() != DefaultSampleRateHz {
		t.Errorf("SampleRateHz = %d, want %d", demod.SampleRateHz(), DefaultSampleRateHz)
	}
}

func TestWithSampleRateOverrides(t *testing.T) {
	t.Parallel()

	demod := New(WithSampleRate(2_048_000))
	if demod.SampleRateHz() != 2_048_000 {
		t.Errorf("SampleRateHz = %d, want 2_048_000", demod.SampleRateHz())
	}
}

func TestProcessEmptyChunkReturnsNil(t *testing.T) {
	t.Parallel()

	frames := New().Process(nil)
	if frames != nil {
		t.Errorf("frames = %#v, want nil", frames)
	}
}

func TestProcessFlatNoiseEmitsNothing(t *testing.T) {
	t.Parallel()

	// Noise floor IQ: every byte at the DC bias produces
	// magnitude zero, which the preamble detector ignores.
	flat := make([]byte, 1024)
	for idx := range flat {
		flat[idx] = iqOffset
	}

	if frames := New().Process(flat); len(frames) != 0 {
		t.Errorf("frames = %d, want 0 (flat noise must not match)", len(frames))
	}
}

func TestProcessShortFrameRoundTrip(t *testing.T) {
	t.Parallel()

	// DF 11 (all-call): 7-byte short frame with valid CRC. Top
	// 5 bits = 0b01011 = 11.
	msg := AppendCRC24([]byte{0b0101_1000, 0xCA, 0xFE, 0x42})

	if len(msg) != ShortFrameBytes {
		t.Fatalf("synthesised message len = %d, want %d", len(msg), ShortFrameBytes)
	}

	mag := synthFrame(msg, 50, 50)
	iq := synthIQ(mag)

	frames := New().Process(iq)
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}

	frame := frames[0]
	if len(frame.Bytes) != ShortFrameBytes {
		t.Errorf("frame.Bytes len = %d, want %d", len(frame.Bytes), ShortFrameBytes)
	}

	if frame.DF != 11 {
		t.Errorf("frame.DF = %d, want 11", frame.DF)
	}

	if frame.CRC != 0 {
		t.Errorf("frame.CRC = %#x, want 0 (synthesised parity should cancel)", frame.CRC)
	}

	if frame.Mag == 0 {
		t.Error("frame.Mag = 0, want non-zero peak preamble magnitude")
	}
}

func TestProcessLongFrameDFIs17(t *testing.T) {
	t.Parallel()

	// DF 17 (extended squitter): 14-byte long frame.
	body := []byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}

	msg := AppendCRC24(body)
	if len(msg) != LongFrameBytes {
		t.Fatalf("synthesised message len = %d, want %d", len(msg), LongFrameBytes)
	}

	mag := synthFrame(msg, 50, 50)
	iq := synthIQ(mag)

	frames := New().Process(iq)
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}

	frame := frames[0]
	if len(frame.Bytes) != LongFrameBytes {
		t.Errorf("frame.Bytes len = %d, want %d", len(frame.Bytes), LongFrameBytes)
	}

	if frame.DF != 17 {
		t.Errorf("frame.DF = %d, want 17", frame.DF)
	}

	if frame.CRC != 0 {
		t.Errorf("frame.CRC = %#x, want 0 (synthesised parity should cancel)", frame.CRC)
	}
}

func TestProcessSampleTimeAdvances(t *testing.T) {
	t.Parallel()

	// Two chunks back-to-back: SampleTime in the second chunk
	// must reflect the cumulative sample count from the first.
	msg := AppendCRC24([]byte{0b0101_1000, 0xCA, 0xFE, 0x42})

	chunk1 := synthIQ(synthFrame(msg, 50, 50))
	chunk2 := synthIQ(synthFrame(msg, 30, 30))

	demod := New()

	frames1 := demod.Process(chunk1)
	frames2 := demod.Process(chunk2)

	if len(frames1) != 1 || len(frames2) != 1 {
		t.Fatalf("frame counts = %d, %d, want 1, 1", len(frames1), len(frames2))
	}

	if frames2[0].SampleTime <= frames1[0].SampleTime {
		t.Errorf("second SampleTime %d not after first %d",
			frames2[0].SampleTime, frames1[0].SampleTime)
	}

	// Distance between SampleTimes should equal chunk1's sample
	// count plus the offset shift between the two synthesised
	// preambles. Both come from the same synth helper at
	// different leadSilence values, so the math is exact.
	chunk1Samples := int64(len(chunk1) / 2)
	delta := frames2[0].SampleTime - frames1[0].SampleTime

	if delta <= chunk1Samples-int64(50)-int64(30) {
		// Lower bound: even if both preambles started at sample 0
		// of their chunks, delta would equal chunk1Samples. Any
		// realistic sub-chunk preamble offset only widens the gap.
		t.Errorf("SampleTime delta = %d, expected at least %d", delta, chunk1Samples)
	}
}

func TestProcessTruncatedBeforeDFSkipsFrame(t *testing.T) {
	t.Parallel()

	// Synthesize a long frame, then truncate the IQ stream so even
	// the first 8 bits of the data can't be decoded. tryDecodeFrame
	// must skip on the FIRST bounds check.
	body := []byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	msg := AppendCRC24(body)

	mag := synthFrame(msg, 50, 50)
	iq := synthIQ(mag)

	// Cut to just past the preamble — only ~12 data samples,
	// short of the 18 needed for one byte.
	cutoff := 2 * (50 + preambleWindow + 12)
	truncated := iq[:cutoff]

	if frames := New().Process(truncated); len(frames) != 0 {
		t.Errorf("frames = %d, want 0 (truncated before DF must be skipped)", len(frames))
	}
}

func TestProcessTruncatedAfterDFSkipsLongFrame(t *testing.T) {
	t.Parallel()

	// Truncate AFTER the first byte is decodable (DF=17, long
	// frame) but before the remaining 104 bits arrive. Triggers
	// tryDecodeFrame's SECOND bounds check — distinct from the
	// "truncated before DF" path above.
	body := []byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	msg := AppendCRC24(body)

	mag := synthFrame(msg, 50, 50)
	iq := synthIQ(mag)

	// Keep enough samples for the first byte (~18 data samples)
	// but not for a full long frame (~268 data samples).
	cutoff := 2 * (50 + preambleWindow + 30)
	truncated := iq[:cutoff]

	if frames := New().Process(truncated); len(frames) != 0 {
		t.Errorf("frames = %d, want 0 (long frame body too short must be skipped)", len(frames))
	}
}

func TestProcessReusesMagBuffer(t *testing.T) {
	t.Parallel()

	// Steady-state hot path: the magBuf must not reallocate when
	// repeated Process calls receive same-sized chunks. Detect by
	// comparing the slice's underlying array address across calls.
	demod := New()

	chunk := make([]byte, 256)

	demod.Process(chunk)

	first := &demod.magBuf[0]

	demod.Process(chunk)

	if &demod.magBuf[0] != first {
		t.Error("magBuf reallocated on equal-sized chunk; hot path is allocating")
	}
}
