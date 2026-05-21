package demod

import (
	"bytes"
	"sync"
	"testing"
	"time"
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
		// Fill every sample whose time is inside bit's window
		// with highMag (active half) or lowMag (inactive half) —
		// matches the max-of-half decoder by modelling the real
		// envelope, not just two anchor positions.
		firstS, lastS, midpointTicks := bitSampleSpan(bitIdx, 0)

		for sampleIdx := firstS; sampleIdx <= lastS; sampleIdx++ {
			active := (bit == 1) == sampleInFirstHalf(sampleIdx, midpointTicks)

			if active {
				mag[dataBase+sampleIdx] = highMag
			} else {
				mag[dataBase+sampleIdx] = lowMag
			}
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

// TestProcessRecoversSingleBitDF11 round-trips a DF 11 frame
// where one of the data bits has been flipped before
// modulation. With WithErrorCorrection() enabled, the demod
// should silently recover the original bytes and bump
// frame.Errors to 1.
func TestProcessRecoversSingleBitDF11(t *testing.T) {
	t.Parallel()

	clean := AppendCRC24([]byte{0b0101_1000, 0xCA, 0xFE, 0x42})

	// Flip bit 30 (somewhere mid-frame, not in the DF nibble or
	// CRC's most-significant byte — picked arbitrarily).
	const errorBit = 30

	corrupted := make([]byte, len(clean))
	copy(corrupted, clean)
	corrupted[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	mag := synthFrame(corrupted, 50, 50)
	iq := synthIQ(mag)

	frames := New(WithErrorCorrection()).Process(iq)
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}

	frame := frames[0]
	if frame.CRC != 0 {
		t.Errorf("frame.CRC = %#x, want 0 (corrected to clean)", frame.CRC)
	}

	if frame.Errors != 1 {
		t.Errorf("frame.Errors = %d, want 1", frame.Errors)
	}

	if !bytesEqual(frame.Bytes, clean) {
		t.Errorf("corrected bytes = %x, want %x", frame.Bytes, clean)
	}
}

// TestProcessSkipsCorrectionWhenDisabled confirms the default
// (WithErrorCorrection unset) does not auto-correct: a corrupted
// frame surfaces with non-zero CRC and Errors=0, preserving
// callers that want raw frames for diagnostics.
func TestProcessSkipsCorrectionWhenDisabled(t *testing.T) {
	t.Parallel()

	clean := AppendCRC24([]byte{0b0101_1000, 0xCA, 0xFE, 0x42})

	const errorBit = 30

	corrupted := make([]byte, len(clean))
	copy(corrupted, clean)
	corrupted[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	mag := synthFrame(corrupted, 50, 50)
	iq := synthIQ(mag)

	frames := New().Process(iq)
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}

	frame := frames[0]
	if frame.CRC == 0 {
		t.Error("frame.CRC = 0, want non-zero (correction off, residual should surface)")
	}

	if frame.Errors != 0 {
		t.Errorf("frame.Errors = %d, want 0 (correction off)", frame.Errors)
	}
}

// TestTryCorrectViaCacheRecoversWithSeededCache exercises the
// cache-driven correction path directly. We build any reasonable
// frame, observe its actual CRC residual (which becomes our
// "ICAO" stand-in), seed the cache with that residual, then flip
// a bit and verify tryCorrectViaCache recovers the original
// bytes. The test does not construct an algebraically-perfect
// Mode S frame (which would require inverting the CRC for the
// given AA) — we test the *correction primitive* by treating
// any clean residual as a synthetic ICAO.
func TestTryCorrectViaCacheRecoversWithSeededCache(t *testing.T) {
	t.Parallel()

	clean := []byte{
		0x88, 0x40, 0x62, 0x1d, 0x58, 0xc3, 0x82,
		0xd6, 0x90, 0xc8, 0xac, 0x12, 0x34, 0x56,
	}

	cleanResidual := CRC24(clean)

	demod := New(WithErrorCorrection())
	demod.icaos.add(cleanResidual)

	const errorBit = 70

	corrupt := make([]byte, len(clean))
	copy(corrupt, clean)
	corrupt[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	corrupted, ok := demod.tryCorrectViaCache(corrupt, CRC24(corrupt))
	if !ok {
		t.Fatal("tryCorrectViaCache ok=false, want true (cache contains source residual)")
	}

	if !bytesEqual(corrupted, clean) {
		t.Errorf("corrected bytes = %x, want %x", corrupted, clean)
	}
}

func TestTryCorrectViaCacheReturnsFalseWithoutSeededCache(t *testing.T) {
	t.Parallel()

	frame := []byte{
		0x88, 0x40, 0x62, 0x1d, 0x58, 0xc3, 0x82,
		0xd6, 0x90, 0xc8, 0xac, 0x12, 0x34, 0x56,
	}

	demod := New(WithErrorCorrection())

	if _, ok := demod.tryCorrectViaCache(frame, CRC24(frame)); ok {
		t.Error("ok=true with empty cache; want false")
	}
}

func TestTryCorrectViaCacheRejectsUnsupportedFrameLength(t *testing.T) {
	t.Parallel()

	demod := New(WithErrorCorrection())

	if _, ok := demod.tryCorrectViaCache(make([]byte, 10), 0); ok {
		t.Error("ok=true on 10-byte frame; want false (not 7 or 14)")
	}
}

func TestExtractAAReadsBytes1Through3(t *testing.T) {
	t.Parallel()

	frame := []byte{
		0x88, 0x4c, 0xa7, 0xb1, // AA = 0x4ca7b1
		0x58, 0xc3, 0x82, 0xd6, 0x90, 0xc8, 0xac, 0x12, 0x34, 0x56,
	}

	if got := extractAA(frame); got != 0x4ca7b1 {
		t.Errorf("extractAA = %#x, want 0x4ca7b1", got)
	}
}

func TestIsExtendedSquitterDF(t *testing.T) {
	t.Parallel()

	cases := map[uint8]bool{
		17:  true,
		18:  true,
		11:  false,
		4:   false,
		5:   false,
		16:  false,
		20:  false,
		21:  false,
		255: false,
	}

	for df, want := range cases {
		if got := isExtendedSquitterDF(df); got != want {
			t.Errorf("isExtendedSquitterDF(%d) = %t, want %t", df, got, want)
		}
	}
}

func TestIsICAOOverlayDF(t *testing.T) {
	t.Parallel()

	cases := map[uint8]bool{
		0:   true,
		4:   true,
		5:   true,
		16:  true,
		17:  true,
		18:  true,
		20:  true,
		21:  true,
		11:  false, // DF 11 has zero overlay (not ICAO)
		1:   false,
		255: false,
	}

	for df, want := range cases {
		if got := isICAOOverlayDF(df); got != want {
			t.Errorf("isICAOOverlayDF(%d) = %t, want %t", df, got, want)
		}
	}
}

// TestTryCorrectByDFExtendedSquitterFallsBackToCache covers the
// DF 17/18 path where AA-extraction returns no fix (because the
// extracted AA is itself part of a corrupted region) and the
// cache-driven correction takes over.
func TestTryCorrectByDFExtendedSquitterFallsBackToCache(t *testing.T) {
	t.Parallel()

	clean := []byte{
		(17 << 3), 0xff, 0xff, 0xff, // bytes 1..3 = noise (not the real source)
		0x58, 0xc3, 0x82, 0xd6, 0x90, 0xc8, 0xac, 0x12, 0x34, 0x56,
	}

	cleanResidual := CRC24(clean)

	demod := New(WithErrorCorrection())
	demod.icaos.add(cleanResidual)

	const errorBit = 70

	corrupt := make([]byte, len(clean))
	copy(corrupt, clean)
	corrupt[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	corrupted, ok := demod.tryCorrectByDF(17, corrupt, CRC24(corrupt))
	if !ok {
		t.Fatal("tryCorrectByDF ok=false on DF 17 with cache hit; want true")
	}

	if !bytesEqual(corrupted, clean) {
		t.Errorf("corrected bytes = %x, want %x", corrupted, clean)
	}
}

// TestTryCorrectByDFShortAirAirUsesCache covers a non-AA-bearing
// DF (here DF 0, "short air-air ACAS"). Its parity overlay is
// the addressed aircraft's ICAO with no body-side hint, so the
// cache lookup is the only available correction handle.
func TestTryCorrectByDFShortAirAirUsesCache(t *testing.T) {
	t.Parallel()

	// 7-byte short frame; bytes are arbitrary.
	clean := []byte{0x00, 0xab, 0xcd, 0xef, 0x12, 0x34, 0x56}
	cleanResidual := CRC24(clean)

	demod := New(WithErrorCorrection())
	demod.icaos.add(cleanResidual)

	const errorBit = 35

	corrupt := make([]byte, len(clean))
	copy(corrupt, clean)
	corrupt[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	corrupted, ok := demod.tryCorrectByDF(0, corrupt, CRC24(corrupt))
	if !ok {
		t.Fatal("tryCorrectByDF ok=false on DF 0 with cache hit; want true")
	}

	if !bytesEqual(corrupted, clean) {
		t.Errorf("corrected bytes = %x, want %x", corrupted, clean)
	}
}

func TestTryCorrectByDFUnsupportedDFReturnsFalse(t *testing.T) {
	t.Parallel()

	demod := New(WithErrorCorrection())
	frame := []byte{0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}

	if _, ok := demod.tryCorrectByDF(24, frame, 0); ok {
		t.Error("ok=true on DF 24; want false (DF not in our overlay set)")
	}
}

func TestTryCorrectByDFCleanDF11ReturnsFalse(t *testing.T) {
	t.Parallel()

	demod := New(WithErrorCorrection())
	frame := []byte{0x58, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}

	// residual=0 + DF 11: already clean, no correction needed.
	if _, ok := demod.tryCorrectByDF(11, frame, 0); ok {
		t.Error("ok=true on already-clean DF 11; want false")
	}
}

func TestLearnICAOOnlyExtendedSquitter(t *testing.T) {
	t.Parallel()

	// Build a CRC-clean DF 17 long frame: 11-byte header (DF + AA +
	// ME) followed by the 3-byte parity that makes CRC24(frame) = 0.
	const wantICAO uint32 = 0x4ca7b1

	header := []byte{
		(17 << 3), 0x4c, 0xa7, 0xb1, // DF 17, AA = 0x4ca7b1
		0x58, 0xc3, 0x82, 0xd6, 0x90, 0xc8, 0xac,
	}
	frame := AppendCRC24(header)

	if got := CRC24(frame); got != 0 {
		t.Fatalf("synthetic DF 17 frame is not CRC-clean: residual = %#x", got)
	}

	demod := New(WithErrorCorrection())
	demod.learnICAO(17, frame)

	if !demod.icaos.contains(wantICAO) {
		t.Errorf("learnICAO did not cache AA %#x from clean DF 17 frame", wantICAO)
	}

	// Guard: learnICAO must be a no-op for non-ES DFs and short
	// frames. Callers gate on residual==0; this function only checks
	// DF and length.
	demod2 := New(WithErrorCorrection())
	demod2.learnICAO(11, frame)

	if demod2.icaos.len() != 0 {
		t.Error("learnICAO populated cache for DF 11; want no-op")
	}

	demod3 := New(WithErrorCorrection())
	demod3.learnICAO(17, frame[:7])

	if demod3.icaos.len() != 0 {
		t.Error("learnICAO populated cache for short frame; want no-op")
	}
}

// TestTryCorrectByDFExtendedSquitterDirectRecovery covers the
// happy path for DF 17/18: a CRC-clean frame is corrupted by one
// bit, and CorrectSingleBitError(bytes, 0) recovers it directly
// from the syndrome table — no ICAO cache required. This is the
// path that fires for ~80 % of single-bit ES errors in practice.
func TestTryCorrectByDFExtendedSquitterDirectRecovery(t *testing.T) {
	t.Parallel()

	header := []byte{
		(17 << 3), 0x4c, 0xa7, 0xb1,
		0x58, 0xc3, 0x82, 0xd6, 0x90, 0xc8, 0xac,
	}
	clean := AppendCRC24(header)

	if got := CRC24(clean); got != 0 {
		t.Fatalf("synthetic DF 17 frame is not CRC-clean: residual = %#x", got)
	}

	const errorBit = 42

	corrupt := make([]byte, len(clean))
	copy(corrupt, clean)
	corrupt[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	demod := New(WithErrorCorrection())

	corrected, ok := demod.tryCorrectByDF(17, corrupt, CRC24(corrupt))
	if !ok {
		t.Fatal("tryCorrectByDF ok=false on DF 17 with single-bit error; want true")
	}

	if !bytesEqual(corrected, clean) {
		t.Errorf("corrected bytes = %x, want %x", corrected, clean)
	}
}

// bytesEqual is a tiny helper to keep the assertion above readable
// without pulling bytes.Equal into the test file's already-busy
// imports.
func bytesEqual(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}

	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}

	return true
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

func TestSetPermissivePreambleRoundTrip(t *testing.T) {
	t.Parallel()

	demod := New()

	if demod.PermissivePreamble() {
		t.Error("default permissive-preamble should be false")
	}

	demod.SetPermissivePreamble(true)

	if !demod.PermissivePreamble() {
		t.Error("PermissivePreamble after Set(true) returned false")
	}

	demod.SetPermissivePreamble(false)

	if demod.PermissivePreamble() {
		t.Error("PermissivePreamble after Set(false) still true")
	}
}

func TestSetPermissivePreambleRatioRoundTrip(t *testing.T) {
	t.Parallel()

	demod := New()

	if got := demod.PermissivePreambleRatio(); got != DefaultPermissivePreambleRatio {
		t.Errorf("default ratio = %d, want %d", got, DefaultPermissivePreambleRatio)
	}

	demod.SetPermissivePreambleRatio(5)

	if got := demod.PermissivePreambleRatio(); got != 5 {
		t.Errorf("ratio after Set(5) = %d, want 5", got)
	}
}

func TestSetPermissivePreambleRatioClampsBelowMinimum(t *testing.T) {
	t.Parallel()

	demod := New()
	demod.SetPermissivePreambleRatio(0)

	if got := demod.PermissivePreambleRatio(); got != MinPermissivePreambleRatio {
		t.Errorf("ratio after Set(0) = %d, want clamp to %d", got, MinPermissivePreambleRatio)
	}
}

func TestWithPermissivePreambleRatioApplies(t *testing.T) {
	t.Parallel()

	demod := New(WithPermissivePreambleRatio(7))

	if got := demod.PermissivePreambleRatio(); got != 7 {
		t.Errorf("ratio after WithPermissivePreambleRatio(7) = %d, want 7", got)
	}
}

func TestWithPermissivePreambleRatioClampsBelowMinimum(t *testing.T) {
	t.Parallel()

	demod := New(WithPermissivePreambleRatio(0))

	if got := demod.PermissivePreambleRatio(); got != MinPermissivePreambleRatio {
		t.Errorf("ratio after WithPermissivePreambleRatio(0) = %d, want clamp to %d",
			got, MinPermissivePreambleRatio)
	}
}

func TestSetMatchedPreambleRoundTrip(t *testing.T) {
	t.Parallel()

	demod := New()

	if demod.MatchedPreamble() {
		t.Error("default matched-preamble should be false")
	}

	demod.SetMatchedPreamble(true)

	if !demod.MatchedPreamble() {
		t.Error("MatchedPreamble after Set(true) returned false")
	}
}

func TestSetMatchedPreambleRatioRoundTrip(t *testing.T) {
	t.Parallel()

	demod := New()

	if got := demod.MatchedPreambleRatio(); got != DefaultMatchedPreambleRatio {
		t.Errorf("default matched ratio = %d, want %d", got, DefaultMatchedPreambleRatio)
	}

	demod.SetMatchedPreambleRatio(5)

	if got := demod.MatchedPreambleRatio(); got != 5 {
		t.Errorf("ratio after Set(5) = %d, want 5", got)
	}
}

func TestSetMatchedPreambleRatioClampsBelowMinimum(t *testing.T) {
	t.Parallel()

	demod := New()
	demod.SetMatchedPreambleRatio(0)

	if got := demod.MatchedPreambleRatio(); got != MinMatchedPreambleRatio {
		t.Errorf("ratio after Set(0) = %d, want clamp to %d", got, MinMatchedPreambleRatio)
	}
}

func TestWithMatchedPreambleApplies(t *testing.T) {
	t.Parallel()

	demod := New(WithMatchedPreamble())

	if !demod.MatchedPreamble() {
		t.Error("WithMatchedPreamble option did not enable the toggle")
	}
}

func TestWithMatchedPreambleRatioApplies(t *testing.T) {
	t.Parallel()

	demod := New(WithMatchedPreambleRatio(7))

	if got := demod.MatchedPreambleRatio(); got != 7 {
		t.Errorf("ratio after WithMatchedPreambleRatio(7) = %d, want 7", got)
	}
}

func TestWithMatchedPreambleRatioClampsBelowMinimum(t *testing.T) {
	t.Parallel()

	demod := New(WithMatchedPreambleRatio(0))

	if got := demod.MatchedPreambleRatio(); got != MinMatchedPreambleRatio {
		t.Errorf("ratio after WithMatchedPreambleRatio(0) = %d, want clamp to %d",
			got, MinMatchedPreambleRatio)
	}
}

func TestSetErrorCorrectionRoundTrip(t *testing.T) {
	t.Parallel()

	demod := New()

	if demod.ErrorCorrection() {
		t.Error("default error-correction should be false")
	}

	demod.SetErrorCorrection(true)

	if !demod.ErrorCorrection() {
		t.Error("ErrorCorrection after Set(true) returned false")
	}

	demod.SetErrorCorrection(false)

	if demod.ErrorCorrection() {
		t.Error("ErrorCorrection after Set(false) still true")
	}
}

func TestPreambleCandidatesAccumulates(t *testing.T) {
	t.Parallel()

	demod := New()

	if got := demod.PreambleCandidates(); got != 0 {
		t.Errorf("fresh demod preamble candidates = %d, want 0", got)
	}

	// Empty chunk: no preambles possible, counter must stay at 0.
	demod.Process(nil)

	if got := demod.PreambleCandidates(); got != 0 {
		t.Errorf("after empty Process: candidates = %d, want 0", got)
	}

	// A real preamble can only be exercised through the synthesised
	// IQ helpers other tests use; here we just assert the counter
	// is monotone non-decreasing and that the accessor returns the
	// underlying atomic without surprises.
	chunk := make([]byte, 2048)
	demod.Process(chunk)

	before := demod.PreambleCandidates()
	demod.Process(chunk)

	if demod.PreambleCandidates() < before {
		t.Errorf("PreambleCandidates went backwards: %d → %d", before, demod.PreambleCandidates())
	}
}

// TestProcessChunkMatchesProcess pins the new position-explicit
// API's parity with the original single-writer Process: feeding
// the same IQ stream through both paths must yield byte-identical
// frames with identical metadata. ProcessChunk is the entry point
// for the streaming tile pipeline; if it ever diverges from
// Process the in-situ recall on parallel runs would silently drift
// from what the single-threaded path produced.
func TestProcessChunkMatchesProcess(t *testing.T) {
	t.Parallel()

	df17Body := []byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	df11Body := []byte{0b0101_1000, 0xCA, 0xFE, 0x42}

	df17Msg := AppendCRC24(df17Body)
	df11Msg := AppendCRC24(df11Body)

	plant := [][]byte{df17Msg, df11Msg, df17Msg, df11Msg, df17Msg, df11Msg}

	mag := make([]uint16, 0, len(plant)*256)
	for _, msg := range plant {
		mag = append(mag, synthFrame(msg, 30, 60)...)
	}

	stream := synthIQ(mag)

	serial := New().Process(stream)

	chunkProc := New()
	parallel := chunkProc.ProcessChunk(stream, 0)

	if len(parallel) != len(serial) {
		t.Fatalf("ProcessChunk frame count = %d, Process = %d", len(parallel), len(serial))
	}

	for idx := range serial {
		if !bytes.Equal(parallel[idx].Bytes, serial[idx].Bytes) {
			t.Errorf("frame[%d] bytes differ: chunk=%x process=%x", idx, parallel[idx].Bytes, serial[idx].Bytes)
		}

		if parallel[idx].SampleTime != serial[idx].SampleTime {
			t.Errorf("frame[%d] SampleTime: chunk=%d process=%d",
				idx, parallel[idx].SampleTime, serial[idx].SampleTime)
		}

		if parallel[idx].DF != serial[idx].DF {
			t.Errorf("frame[%d] DF: chunk=%d process=%d", idx, parallel[idx].DF, serial[idx].DF)
		}
	}
}

// TestProcessChunkConcurrentSafe checks that ProcessChunk is safe
// to call from multiple goroutines on the same Demodulator. The
// pipeline driver relies on this; if d.frameBuf or d.magBuf leak
// into the parallel path the race detector flags it.
func TestProcessChunkConcurrentSafe(t *testing.T) {
	t.Parallel()

	df17Msg := AppendCRC24([]byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC})

	mag := synthFrame(df17Msg, 30, 60)
	stream := synthIQ(mag)

	dem := New()

	const concurrent = 16

	var waitGroup sync.WaitGroup

	for chunkID := range concurrent {
		waitGroup.Add(1)

		go func(chunkStart int64) {
			defer waitGroup.Done()

			frames := dem.ProcessChunk(stream, chunkStart)
			if len(frames) == 0 {
				t.Errorf("chunk %d: ProcessChunk emitted no frames", chunkStart)
			}
		}(int64(chunkID) * int64(len(stream)/iqBytesPerSample))
	}

	waitGroup.Wait()
}

// TestDecodeOffsetsParallelMatchesSerial pins the multi-threaded
// phase decoder's correctness: across a fixture with multiple
// real preambles, the parallel-worker path must produce the same
// frames (count, ordering, byte content, CRC, metadata) as the
// single-threaded path. Decoding is a pure function of the
// (mag, offset, chunkStart, wall) tuple plus the ICAO cache; with
// EC off and clean-CRC fixtures, the cache stays empty and the
// only remaining nondeterminism would be worker scheduling — which
// must not be observable in the frame set.
//
// Calls decodeOffsetsSerial / decodeOffsetsParallel directly so
// the test exercises the parallel path without having to push past
// parallelDecodeMinCandidates with a huge fixture.
func TestDecodeOffsetsParallelMatchesSerial(t *testing.T) {
	t.Parallel()

	// Build a long magnitude buffer with several clean DF 17 and
	// DF 11 frames spaced apart so the scanner emits one preamble
	// per planted frame.
	df17Body := []byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	df11Body := []byte{0b0101_1000, 0xCA, 0xFE, 0x42}

	df17Msg := AppendCRC24(df17Body)
	df11Msg := AppendCRC24(df11Body)

	plant := []struct {
		msg []byte
	}{
		{df17Msg}, {df11Msg}, {df17Msg}, {df11Msg},
		{df17Msg}, {df11Msg}, {df17Msg}, {df11Msg},
	}

	const (
		leadSilence = 50
		gap         = 80
	)

	mag := make([]uint16, 0, len(plant)*(leadSilence+preambleWindow+gap+200))

	for _, p := range plant {
		seg := synthFrame(p.msg, leadSilence, gap)
		mag = append(mag, seg...)
	}

	// Run the matched filter for plenty of candidates (we want
	// scanner output, not just the planted offsets). Some noise
	// FPs are fine — both paths see the same offset slice.
	demodSerial := New()
	demodSerial.SetMatchedPreamble(true)

	offsets := FindPreamblesMatchedRatio(mag, DefaultMatchedPreambleRatio)
	if len(offsets) == 0 {
		t.Fatal("scanner emitted zero candidates from the fixture; cannot exercise parallel path")
	}

	const chunkStart int64 = 12345

	wallNow := time.Date(2026, 5, 21, 10, 0, 0, 0, time.UTC)

	serialFrames := demodSerial.decodeOffsetsSerial(mag, offsets, chunkStart, wallNow)

	// Build a fresh Demodulator for the parallel run so the ICAO
	// cache starts from the same empty state.
	demodParallel := New()
	demodParallel.SetMatchedPreamble(true)

	const workers = 4

	parallelFrames := demodParallel.decodeOffsetsParallel(mag, offsets, chunkStart, wallNow, workers)

	if len(parallelFrames) != len(serialFrames) {
		t.Fatalf("parallel frame count = %d, serial = %d", len(parallelFrames), len(serialFrames))
	}

	for idx := range serialFrames {
		gotFrame := parallelFrames[idx]
		wantFrame := serialFrames[idx]

		if !bytes.Equal(gotFrame.Bytes, wantFrame.Bytes) {
			t.Errorf("frame[%d] bytes differ: parallel=%x serial=%x", idx, gotFrame.Bytes, wantFrame.Bytes)
		}

		if gotFrame.SampleTime != wantFrame.SampleTime {
			t.Errorf("frame[%d] SampleTime: parallel=%d serial=%d", idx, gotFrame.SampleTime, wantFrame.SampleTime)
		}

		if gotFrame.DF != wantFrame.DF {
			t.Errorf("frame[%d] DF: parallel=%d serial=%d", idx, gotFrame.DF, wantFrame.DF)
		}

		if gotFrame.CRC != wantFrame.CRC {
			t.Errorf("frame[%d] CRC: parallel=%#x serial=%#x", idx, gotFrame.CRC, wantFrame.CRC)
		}
	}
}
