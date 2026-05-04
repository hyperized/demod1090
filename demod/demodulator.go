package demod

import "time"

// dataStartSampleOffset is the relative sample index where the
// first data bit's first half lands inside a chunk that starts
// with a preamble. preamble = 8 µs = 19.2 samples at 2.4 MS/s; we
// take floor(8 * 12 / 5) = 19 to keep all arithmetic integer.
// Equivalent to sampleOffsetForBit(8) — the eighth-bit position
// in our continuous bit numbering, where bits 0..7 of the
// preamble give way to bits 0+ of the data.
const dataStartSampleOffset = 19

// Frame holds one demodulated Mode S downlink frame plus the
// metadata an upstream consumer (a Beast emitter, a frame
// decoder library, a logger) needs to interpret it.
//
// Bytes is the raw on-the-wire frame (7 bytes for short DFs,
// 14 bytes for long). It includes the 24-bit parity tail; CRC
// has the residual already, so callers don't need to recompute.
type Frame struct {
	// Bytes is the demodulated frame in wire order. Length is
	// either ShortFrameBytes (7) or LongFrameBytes (14).
	Bytes []byte

	// Mag is the peak magnitude observed inside the preamble
	// pulses — a proxy for received signal level. Useful for
	// triage when sorting frames by signal strength or when
	// computing per-frame SNR estimates.
	Mag uint16

	// SampleTime is the sample-counter offset (in IQ pairs from
	// the Demodulator's first Process call) where the preamble
	// began. Monotonically increases across calls.
	SampleTime int64

	// WallTime is the host's clock reading at the moment the
	// chunk that contained this frame was passed to Process.
	WallTime time.Time

	// DF is the Downlink Format extracted from the first 5 bits
	// of Bytes — useful as a filter key without re-parsing.
	DF uint8

	// CRC is the 24-bit CRC residual over the entire frame
	// (message + parity). For DF 17/18 it equals the
	// broadcasting aircraft's ICAO; for DF 11 it should equal
	// the interrogator ID (zero for unsolicited replies); for
	// DF 0/4/5/16/20/21 it equals the addressed aircraft's
	// ICAO. The demod does not validate against any roster —
	// downstream decides whether a given residual is plausible.
	CRC uint32

	// Errors counts the number of single-bit corrections the
	// demod applied to recover this frame. 0 means the frame
	// arrived with a valid CRC (no correction needed); 1 means
	// the demod's CorrectSingleBitError flipped one bit. Higher
	// values are reserved for future multi-bit recovery and
	// always 0 today.
	Errors uint8
}

// Option configures the Demodulator returned by New.
type Option func(*Demodulator)

// DefaultSampleRateHz is 2.4 MS/s — the rate the SDR layer
// configures by default and the rate every helper in this
// package was tuned for. Override only if you understand that
// preamble timing tables, bit-position math, and the magnitude
// LUT scale assume this rate.
const DefaultSampleRateHz uint32 = 2_400_000

// WithSampleRate overrides the IQ sample rate the demodulator
// expects. The current implementation is hard-coded to 2.4 MS/s
// in its constants; passing a different rate is recorded for
// later use but does not retune the math today.
func WithSampleRate(hz uint32) Option {
	return func(d *Demodulator) { d.sampleRateHz = hz }
}

// WithPermissivePreamble switches the preamble detector from the
// strict default to a shape-aware variant: instead of the strict
// "every pulse sample brighter than every gap sample" all-pairs
// veto, each pulse position must outshine its directly adjacent
// gap positions, and a 2× average-ratio floor rejects flat
// noise. More frames make it past the front-end gate, raising
// the candidate count single-bit error correction can act on.
// Pair with WithErrorCorrection — naked permissive detection
// admits more random-CRC candidates that are only useful when
// downstream filters reject them.
func WithPermissivePreamble() Option {
	return func(d *Demodulator) { d.permissivePreamble = true }
}

// WithErrorCorrection enables single-bit Mode S error correction
// inside Process. When a decoded frame has a non-zero CRC residual
// and a DF whose address-parity overlay we can resolve (DF 11
// unsolicited → zero), the demod runs CorrectSingleBitError; on
// success the frame's Bytes are replaced with the corrected
// version, CRC is cleared, and Errors is bumped to 1.
//
// Default is off — current behaviour is preserved unless a caller
// opts in. DF 17/18 and other DFs whose overlay is the addressed
// aircraft's ICAO need an ICAO cache before correction can run;
// that lands in a follow-up iteration.
func WithErrorCorrection() Option {
	return func(d *Demodulator) { d.errorCorrection = true }
}

// Demodulator is the DSP pipeline: feed it interleaved IQ bytes
// via Process, receive validated Mode S frames in return. One
// Demodulator per consumer; not safe to use concurrently.
//
// magBuf is reused across Process calls to avoid per-call
// allocation; a long-running session ends up with a buffer
// roughly the size of the largest IQ chunk it ever sees.
type Demodulator struct {
	sampleRateHz  uint32
	sampleCounter int64

	magBuf []uint16

	errorCorrection    bool
	permissivePreamble bool
	icaos              *icaoCache
}

// New builds a Demodulator with the given options. Defaults:
// sample rate 2.4 MS/s (DefaultSampleRateHz).
func New(opts ...Option) *Demodulator {
	demod := &Demodulator{
		sampleRateHz: DefaultSampleRateHz,
		icaos:        newICAOCache(icaoCacheCapacity),
	}

	for _, opt := range opts {
		opt(demod)
	}

	return demod
}

// SampleRateHz reports the configured sample rate. Useful for
// callers that need to compute timing relative to the chip's
// clock without recomputing it themselves.
func (d *Demodulator) SampleRateHz() uint32 { return d.sampleRateHz }

// Process consumes a chunk of IQ samples and returns every
// Mode S frame whose preamble landed inside this chunk and
// whose data bits also fit. Frames straddling chunk boundaries
// are skipped — that's a rare loss; tightening it requires a
// rolling tail buffer between calls and is left as a follow-up.
//
// The returned slice is freshly allocated; callers may retain
// it. The Frame.Bytes slices are also fresh — safe to keep
// across subsequent Process calls.
func (d *Demodulator) Process(samples []byte) []Frame {
	mag := d.magnitudeChunk(samples)

	chunkStart := d.sampleCounter
	d.sampleCounter += int64(len(mag))

	wallNow := time.Now()

	preambleOffsets := d.findPreambleOffsets(mag)
	if len(preambleOffsets) == 0 {
		return nil
	}

	frames := make([]Frame, 0, len(preambleOffsets))

	for _, preambleOffset := range preambleOffsets {
		frame, ok := d.tryDecodeFrame(mag, preambleOffset, chunkStart, wallNow)
		if !ok {
			continue
		}

		frames = append(frames, frame)
	}

	return frames
}

// findPreambleOffsets dispatches to the strict or permissive
// preamble detector based on the demodulator's configuration.
func (d *Demodulator) findPreambleOffsets(mag []uint16) []int {
	if d.permissivePreamble {
		return FindPreamblesPermissive(mag)
	}

	return FindPreambles(mag)
}

// magnitudeChunk converts the interleaved IQ stream into a
// magnitude slice using the package-level LUT. Reuses magBuf
// across calls so steady-state Processing allocates nothing on
// the hot path.
func (d *Demodulator) magnitudeChunk(samples []byte) []uint16 {
	pairs := len(samples) / 2

	if cap(d.magBuf) < pairs {
		d.magBuf = make([]uint16, pairs)
	} else {
		d.magBuf = d.magBuf[:pairs]
	}

	written := MagnitudeBuffer(samples, d.magBuf)

	return d.magBuf[:written]
}

// tryDecodeFrame turns a preamble candidate into a Frame, or
// returns ok=false when the chunk doesn't carry enough samples
// to recover the data. The decision sequence:
//
//  1. Decode 8 data bits to get DF, then derive frame length.
//  2. Bounds-check that the chunk holds the full frame.
//  3. Decode the full frame; compute CRC and peak preamble
//     magnitude for diagnostics.
func (d *Demodulator) tryDecodeFrame(mag []uint16, preambleOffset int, chunkStart int64, wall time.Time) (Frame, bool) {
	dataStart := preambleOffset + dataStartSampleOffset

	if dataStart+MinSamplesForBits(BitsPerByte) > len(mag) {
		return Frame{}, false
	}

	format := ExtractDF(DecodeBits(mag, dataStart, BitsPerByte)[0])
	frameBytes := FrameBytesFromDF(format)
	frameBits := frameBytes * BitsPerByte

	if dataStart+MinSamplesForBits(frameBits) > len(mag) {
		return Frame{}, false
	}

	bytes := DecodeBits(mag, dataStart, frameBits)
	residual := CRC24(bytes)

	d.learnICAO(format, bytes, residual)

	var errors uint8

	if d.errorCorrection {
		if corrected, ok := d.tryCorrectByDF(format, bytes, residual); ok {
			bytes = corrected
			residual = CRC24(bytes)
			errors = 1
		}
	}

	return Frame{
		Bytes:      bytes,
		Mag:        peakPreambleMag(mag, preambleOffset),
		SampleTime: chunkStart + int64(preambleOffset),
		WallTime:   wall,
		DF:         format,
		CRC:        residual,
		Errors:     errors,
	}, true
}

// learnICAO opportunistically populates the cache. For DF 17 / 18
// the AA (announced-address) field in bytes 1-3 *is* the
// broadcasting aircraft's ICAO; on a clean frame the CRC residual
// also equals AA (per the Mode S address-parity overlay). The two
// matching is a strong signal that AA is real and not part of a
// corrupt payload, so we only cache when both sides agree.
func (d *Demodulator) learnICAO(df uint8, bytes []byte, residual uint32) {
	if !isExtendedSquitterDF(df) || len(bytes) != LongFrameBytes {
		return
	}

	aa := extractAA(bytes)
	if aa == residual {
		d.icaos.add(aa)
	}
}

// tryCorrectByDF dispatches to per-DF correction strategies:
//
//   - DF 11 (all-call reply): zero address overlay; pass 0 as the
//     expected syndrome to CorrectSingleBitError.
//   - DF 17/18 (extended squitter): the AA field in bytes 1-3
//     names the broadcasting aircraft's ICAO directly. Try that
//     first — it covers the ~80 % of single-bit errors that don't
//     land inside AA itself. If it fails, walk the cache for a
//     fix targeting an AA-field bit error.
//   - DF 0/4/5/16/20/21 (surveillance / Comm-A/B/D): the address
//     overlay is the *addressed* aircraft's ICAO, never present
//     in the message body. Cache lookup is the only handle.
func (d *Demodulator) tryCorrectByDF(downlinkFormat uint8, bytes []byte, residual uint32) ([]byte, bool) {
	if downlinkFormat == dfAllCallReply {
		if residual == 0 {
			return nil, false // already a clean unsolicited DF 11
		}

		corrected, _, ok := CorrectSingleBitError(bytes, 0)

		return corrected, ok
	}

	if isExtendedSquitterDF(downlinkFormat) && len(bytes) == LongFrameBytes {
		aa := extractAA(bytes)
		if aa == residual {
			return nil, false // already a clean DF 17/18
		}

		if corrected, _, ok := CorrectSingleBitError(bytes, aa); ok {
			return corrected, true
		}
	}

	if isICAOOverlayDF(downlinkFormat) {
		return d.tryCorrectViaCache(bytes, residual)
	}

	return nil, false
}

// tryCorrectViaCache walks every bit position k and asks: "would
// flipping bit k yield a CRC residual matching some cached ICAO?"
// If yes, that ICAO is the source aircraft and bit k is the error.
// O(112) syndrome XORs × O(1) cache lookup per bit; cheap enough
// to run on every CRC failure.
func (d *Demodulator) tryCorrectViaCache(bytes []byte, residual uint32) ([]byte, bool) {
	var syndromes []uint32

	switch len(bytes) {
	case ShortFrameBytes:
		syndromes = shortFrameErrorTable.syndromes
	case LongFrameBytes:
		syndromes = longFrameErrorTable.syndromes
	default:
		return nil, false
	}

	for bitPos, syndrome := range syndromes {
		candidate := residual ^ syndrome
		if d.icaos.contains(candidate) {
			corrected := make([]byte, len(bytes))
			copy(corrected, bytes)
			corrected[bitPos/BitsPerByte] ^= bitMaskMSBFirst(bitPos)

			return corrected, true
		}
	}

	return nil, false
}

// extractAA returns the announced-address field from a DF 17/18
// long frame. The AA occupies bytes 1-3 in MSB-first order; on a
// clean frame this is also the ICAO the parity overlay used.
func extractAA(bytes []byte) uint32 {
	const (
		highShift = 16
		midShift  = 8
	)

	return uint32(bytes[1])<<highShift | uint32(bytes[2])<<midShift | uint32(bytes[3])
}

// isExtendedSquitterDF reports whether df is one of the extended
// squitter formats (DF 17 = Mode S transponder, DF 18 = non-
// transponder ADS-B emitter). The AA field in bytes 1-3 is
// authoritative for both.
func isExtendedSquitterDF(df uint8) bool {
	return df == dfExtendedSquitter || df == dfNonTransponderES
}

// isICAOOverlayDF reports whether df uses the addressed
// aircraft's ICAO as its parity overlay. Cache-driven correction
// applies to all of these.
func isICAOOverlayDF(df uint8) bool {
	switch df {
	case dfShortAirAir, dfSurveillanceAlt, dfSurveillanceID,
		dfLongAirAir, dfExtendedSquitter, dfNonTransponderES,
		dfCommBAlt, dfCommBID:
		return true
	}

	return false
}

// Mode S Downlink Format constants used by the per-DF correction
// dispatcher above. Numeric values match Annex 10 / the Mode S
// spec; mnemonics are chosen to read naturally at call sites.
const (
	dfShortAirAir      uint8 = 0  // air-to-air ACAS short
	dfSurveillanceAlt  uint8 = 4  // altitude reply
	dfSurveillanceID   uint8 = 5  // identity reply (squawk)
	dfAllCallReply     uint8 = 11 // all-call reply (zero overlay for unsolicited)
	dfLongAirAir       uint8 = 16 // air-to-air ACAS long
	dfExtendedSquitter uint8 = 17 // Mode S transponder ES (ADS-B)
	dfNonTransponderES uint8 = 18 // non-transponder ES
	dfCommBAlt         uint8 = 20 // Comm-B altitude reply
	dfCommBID          uint8 = 21 // Comm-B identity reply
)

// peakPreambleMag returns the largest magnitude inside the
// preamble's pulse positions — a quick signal-strength proxy
// that doesn't try to be a calibrated dBFS value.
func peakPreambleMag(mag []uint16, preambleOffset int) uint16 {
	var peak uint16

	for _, idx := range preambleHighIdx {
		if val := mag[preambleOffset+idx]; val > peak {
			peak = val
		}
	}

	return peak
}
