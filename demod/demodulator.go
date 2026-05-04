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
}

// New builds a Demodulator with the given options. Defaults:
// sample rate 2.4 MS/s (DefaultSampleRateHz).
func New(opts ...Option) *Demodulator {
	demod := &Demodulator{sampleRateHz: DefaultSampleRateHz}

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

	preambleOffsets := FindPreambles(mag)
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
func (*Demodulator) tryDecodeFrame(mag []uint16, preambleOffset int, chunkStart int64, wall time.Time) (Frame, bool) {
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

	return Frame{
		Bytes:      bytes,
		Mag:        peakPreambleMag(mag, preambleOffset),
		SampleTime: chunkStart + int64(preambleOffset),
		WallTime:   wall,
		DF:         format,
		CRC:        CRC24(bytes),
	}, true
}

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
