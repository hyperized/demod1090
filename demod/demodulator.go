package demod

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// dataStartSampleOffset is the sample index, relative to the
// detected preamble start, where the first data bit's window
// begins. The 8 µs preamble covers 19.2 samples at 2.4 MS/s; we
// round up to 20 (ceil(96 / 5) in tick arithmetic — 96 = 8 µs × 12
// ticks/µs, 5 ticks/sample) so the integer offset never lands
// before the true bit-zero boundary. The multi-phase decoder
// compensates for the residual fractional drift by trying every
// sub-sample alignment in turn.
const dataStartSampleOffset = 20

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
// strict default to a zone-aware variant: instead of the strict
// "every pulse sample brighter than every gap sample" all-pairs
// veto, the detector takes MAX(adjacent samples) over each pulse's
// plausible range and asserts every pulse's zone-max strictly beats
// every gap zone's max by the configured ratio (zonePreambleRatio,
// currently 3×). The zone span absorbs sub-sample drift so a
// preamble whose true start lands between two integer sample
// indices still passes — strict misses those because every pulse
// has to align with a single nominal index.
//
// Pair with WithErrorCorrection: naked permissive detection admits
// more candidates with random CRCs that only become useful once
// the correction path can either recover or reject them.
func WithPermissivePreamble() Option {
	return func(d *Demodulator) { d.permissivePreamble.Store(true) }
}

// WithPermissivePreambleRatio sets the pulse:gap ratio floor the
// permissive detector enforces when the toggle is on. Ratios
// below MinPermissivePreambleRatio are silently clamped up to
// the minimum — a zero ratio would unconditionally admit every
// sample window.
//
// Has no effect when WithPermissivePreamble is not also set:
// the strict detector uses preambleHighLowRatio, which is not
// tunable.
func WithPermissivePreambleRatio(ratio uint32) Option {
	if ratio < MinPermissivePreambleRatio {
		ratio = MinPermissivePreambleRatio
	}

	return func(d *Demodulator) { d.permissivePreambleRatio.Store(ratio) }
}

// WithMatchedPreamble switches the preamble detector to the
// magnitude-domain matched filter. Aggregates evidence across
// all four pulses instead of vetoing on the weakest pulse zone
// (the permissive detector's failure mode). Overrides
// WithPermissivePreamble when both are set: matched filter takes
// priority because it's the more sensitive detector.
//
// Pair with WithErrorCorrection: the matched filter admits more
// marginal preambles than the zone detector, raising the share
// of frames that arrive with a recoverable single-bit error
// rather than a clean CRC.
func WithMatchedPreamble() Option {
	return func(d *Demodulator) { d.matchedPreamble.Store(true) }
}

// WithMatchedPreambleRatio sets the per-sample-average pulse:gap
// ratio for the matched-filter detector. Same clamp behaviour as
// WithPermissivePreambleRatio.
func WithMatchedPreambleRatio(ratio uint32) Option {
	if ratio < MinMatchedPreambleRatio {
		ratio = MinMatchedPreambleRatio
	}

	return func(d *Demodulator) { d.matchedPreambleRatio.Store(ratio) }
}

// WithPhaseDecodeWorkers sets the number of goroutines that share
// the per-chunk phase-decode workload inside Process. Values < 2
// keep the historical single-threaded path (zero goroutine
// overhead). Values ≥ 2 split the chunk's preamble candidates into
// equal-sized batches, each handled by a worker with its own
// scratch buffer; the workers contend only on the ICAO cache
// (locked) and atomic counters.
//
// Defaults to runtime.NumCPU() at construction time. Sensible
// override on a contended host is the number of physical cores
// dedicated to demod (e.g. set to 3 on a Pi 4 when one core is
// reserved for the BEAST server and downstream filter).
//
// At low candidate densities (light traffic, strict detector) the
// chunk has fewer preamble offsets than workers; Process falls
// back to a single-threaded path automatically so the goroutine
// fan-out doesn't make small chunks slower.
func WithPhaseDecodeWorkers(workers int) Option {
	if workers < 1 {
		workers = 1
	}

	//nolint:gosec // workers clamped to ≥1; callers pass NumCPU-sized counts well within int32.
	return func(d *Demodulator) {
		d.phaseDecodeWorkers.Store(int32(workers))
	}
}

// WithErrorCorrection enables single-bit Mode S error correction
// inside Process. When a decoded frame has a non-zero CRC residual,
// the demod runs the syndrome-table lookup from CorrectSingleBitError
// to attempt recovery. On success the frame's Bytes are replaced
// with the corrected version, CRC is recomputed, and Errors is
// bumped to 1.
//
// Coverage by DF:
//
//   - DF 11 unsolicited (zero overlay) and DF 17 / DF 18 (plain CRC):
//     recovered directly via the syndrome table.
//   - DF 0/4/5/16/20/21 (address-overlay DFs whose CRC residual
//     equals the addressed aircraft's ICAO): recovered when the
//     candidate ICAO produced by every single-bit flip is present
//     in the per-Demodulator ICAO cache. The cache is populated
//     opportunistically from clean DF 17 / DF 18 frames (FIFO,
//     capped — see icaoCacheCapacity for the limit).
//
// Default is off: a frame decoder behind a Demodulator without this
// option observes only frames that arrived with a clean CRC, so
// existing pipelines keep their previous false-positive rate.
func WithErrorCorrection() Option {
	return func(d *Demodulator) { d.errorCorrection.Store(true) }
}

// Demodulator is the DSP pipeline: feed it interleaved IQ bytes
// via Process, receive validated Mode S frames in return. One
// Demodulator per consumer; not safe to use concurrently for
// Process calls.
//
// The behaviour-toggle fields (errorCorrection, permissivePreamble)
// and the preambleCandidates counter are atomic, so an operator
// goroutine can flip flags or read the counter while another
// goroutine is in Process — this is exactly the cmd/demod1090
// TUI's pattern (input goroutine drives toggles; sampler
// goroutine drives Process). Doc-stable invariant: Process
// itself remains single-writer.
//
// magBuf is reused across Process calls to avoid per-call
// allocation; a long-running session ends up with a buffer
// roughly the size of the largest IQ chunk it ever sees.
// frameBuf is a scratch buffer the multi-phase decoder writes
// into per phase — sized for a long frame so short frames also
// fit, and never escapes Process (callers receive a freshly
// allocated copy in Frame.Bytes).
type Demodulator struct {
	sampleRateHz  uint32
	sampleCounter int64

	magBuf   []uint16
	frameBuf [LongFrameBytes]byte

	errorCorrection         atomic.Bool
	permissivePreamble      atomic.Bool
	permissivePreambleRatio atomic.Uint32
	matchedPreamble         atomic.Bool
	matchedPreambleRatio    atomic.Uint32
	phaseDecodeWorkers      atomic.Int32
	preambleCandidates      atomic.Uint64
	icaos                   *icaoCache
}

// New builds a Demodulator with the given options. Defaults:
// sample rate 2.4 MS/s (DefaultSampleRateHz), permissive-preamble
// ratio DefaultPermissivePreambleRatio (used only when the toggle
// is on), phase-decode workers = runtime.NumCPU().
func New(opts ...Option) *Demodulator {
	demod := &Demodulator{
		sampleRateHz: DefaultSampleRateHz,
		icaos:        newICAOCache(icaoCacheCapacity),
	}
	demod.permissivePreambleRatio.Store(DefaultPermissivePreambleRatio)
	demod.matchedPreambleRatio.Store(DefaultMatchedPreambleRatio)
	//nolint:gosec // NumCPU returns a positive int well below int32 max.
	demod.phaseDecodeWorkers.Store(int32(runtime.NumCPU()))

	for _, opt := range opts {
		opt(demod)
	}

	return demod
}

// SetPermissivePreamble flips the permissive-preamble toggle at
// runtime. Safe to call from any goroutine concurrently with
// Process — the underlying field is atomic. Useful for TUIs that
// want to A/B the detector against the same incoming signal.
func (d *Demodulator) SetPermissivePreamble(enable bool) {
	d.permissivePreamble.Store(enable)
}

// PermissivePreamble reports the current state of the toggle.
// Reads are atomic; safe to call from any goroutine.
func (d *Demodulator) PermissivePreamble() bool {
	return d.permissivePreamble.Load()
}

// SetPermissivePreambleRatio updates the ratio floor at runtime.
// Same atomic-safe pattern as SetPermissivePreamble. Clamps to
// MinPermissivePreambleRatio on under-flow.
func (d *Demodulator) SetPermissivePreambleRatio(ratio uint32) {
	if ratio < MinPermissivePreambleRatio {
		ratio = MinPermissivePreambleRatio
	}

	d.permissivePreambleRatio.Store(ratio)
}

// PermissivePreambleRatio reports the current ratio.
// Reads are atomic.
func (d *Demodulator) PermissivePreambleRatio() uint32 {
	return d.permissivePreambleRatio.Load()
}

// SetMatchedPreamble flips the matched-filter toggle at runtime.
// Same atomic-safe contract as SetPermissivePreamble.
func (d *Demodulator) SetMatchedPreamble(enable bool) {
	d.matchedPreamble.Store(enable)
}

// MatchedPreamble reports whether the matched-filter detector
// is active. Reads are atomic.
func (d *Demodulator) MatchedPreamble() bool {
	return d.matchedPreamble.Load()
}

// SetMatchedPreambleRatio updates the matched-filter ratio at
// runtime. Clamps to MinMatchedPreambleRatio on under-flow.
func (d *Demodulator) SetMatchedPreambleRatio(ratio uint32) {
	if ratio < MinMatchedPreambleRatio {
		ratio = MinMatchedPreambleRatio
	}

	d.matchedPreambleRatio.Store(ratio)
}

// MatchedPreambleRatio reports the current matched-filter ratio.
// Reads are atomic.
func (d *Demodulator) MatchedPreambleRatio() uint32 {
	return d.matchedPreambleRatio.Load()
}

// SetErrorCorrection flips the single-bit error-correction
// toggle at runtime. Same atomic-safe pattern as
// SetPermissivePreamble.
func (d *Demodulator) SetErrorCorrection(enable bool) {
	d.errorCorrection.Store(enable)
}

// ErrorCorrection reports the current state of the toggle.
// Reads are atomic.
func (d *Demodulator) ErrorCorrection() bool {
	return d.errorCorrection.Load()
}

// PreambleCandidates returns the cumulative count of preamble
// candidates the detector has emitted since the Demodulator was
// constructed. Each candidate is a position where the strict or
// permissive detector accepted the preamble shape — *before* the
// data-decoding stage runs (some candidates are subsequently
// dropped because the chunk doesn't carry enough samples for the
// data bits, or because every phase failed to decode cleanly).
//
// The ratio of frames-returned to PreambleCandidates is the
// detector's downstream yield — the main lever a TUI surfaces
// when the operator A/Bs --permissive-preamble.
//
// Atomic read; safe from any goroutine.
func (d *Demodulator) PreambleCandidates() uint64 {
	return d.preambleCandidates.Load()
}

// SampleRateHz reports the configured sample rate. Useful for
// callers that need to compute timing relative to the chip's
// clock without recomputing it themselves.
func (d *Demodulator) SampleRateHz() uint32 { return d.sampleRateHz }

// parallelDecodeMinCandidates is the candidate-count threshold
// below which Process stays single-threaded. Spinning up workers
// costs goroutine creation + WaitGroup overhead; for light traffic
// (strict detector, low chunk density) the serial path is faster.
// 64 candidates is roughly one preamble per ms of IQ at 2.4 MS/s
// — well above any real-world ADS-B density, so any chunk that
// crosses this is matched-filter-style heavy.
const parallelDecodeMinCandidates = 64

// Process consumes a chunk of IQ samples and returns every
// Mode S frame whose preamble landed inside this chunk and
// whose data bits also fit. Frames straddling chunk boundaries
// are skipped — that's a rare loss; tightening it requires a
// rolling tail buffer between calls and is left as a follow-up.
//
// When phaseDecodeWorkers ≥ 2 AND the chunk has at least
// parallelDecodeMinCandidates preambles, the per-candidate phase-
// decode work is split into worker-count batches and run in
// parallel; each worker carries its own scratch buffer so they
// don't race on d.frameBuf. The returned slice is in scan order
// (ascending SampleTime) because the workers consume contiguous
// slices of preambleOffsets — concatenating their results in
// worker order preserves the order.
//
// The returned slice is freshly allocated; callers may retain
// it. The Frame.Bytes slices are also fresh — safe to keep
// across subsequent Process calls.
func (d *Demodulator) Process(samples []byte) []Frame {
	chunkStart := d.sampleCounter
	d.sampleCounter += int64(len(samples) / iqBytesPerSample)

	return d.processChunkInto(samples, chunkStart, &d.magBuf, d.frameBuf[:])
}

// ProcessChunk is the position-explicit variant of Process. The
// caller passes the sample-counter value the chunk should be
// stamped with instead of reading and mutating the Demodulator's
// internal counter; nothing in this call path touches d.magBuf or
// d.frameBuf, so multiple goroutines may invoke it on the same
// Demodulator concurrently (subject only to the icaoCache's
// internal lock, which is RWMutex-protected).
//
// Use ProcessChunk for ad-hoc position-explicit calls (tests,
// single-shot decoding). Steady-state streaming callers should
// prefer ProcessChunkWith — it reuses the caller's scratch
// buffers across calls so per-chunk allocations drop to zero.
//
// Per-call scratch is freshly allocated; the hot-path reuse
// Process gets out of d.magBuf is intentionally absent here so
// the buffers stay on the call frame and not on the receiver.
func (d *Demodulator) ProcessChunk(samples []byte, chunkStart int64) []Frame {
	var scratch ChunkScratch

	return d.ProcessChunkWith(samples, chunkStart, 0, &scratch)
}

// ChunkScratch holds the per-call scratch buffers ProcessChunkWith
// uses. Long-running callers (e.g. streaming tile pipeline workers)
// allocate one ChunkScratch up front and reuse it across calls so
// steady-state per-chunk allocations are zero; ad-hoc callers can
// also use ProcessChunk, which constructs a one-shot ChunkScratch
// internally.
//
// Not safe for concurrent use — one ChunkScratch per goroutine.
type ChunkScratch struct {
	magBuf   []uint16
	frameBuf [LongFrameBytes]byte
}

// ProcessChunkWith is the position-explicit, scratch-reusing,
// single-threaded variant of Process. The streaming tile pipeline
// uses this from N parallel goroutines, each holding its own
// ChunkScratch; no two goroutines share scratch state, and the
// per-call phase-decoder fan-out (the within-chunk MT path) is
// bypassed since the caller is already parallelising at a higher
// level — running two layers of worker pools would just fight
// over the same cores.
//
// scanSamples bounds the preamble scanner: only preambles whose
// start offset is < scanSamples are emitted, even when the full
// `samples` buffer extends past that. Pass 0 to scan the entire
// buffer (the default, used by ProcessChunk callers that have no
// look-ahead). The streaming pipeline passes the per-tile sample
// count so the look-ahead bytes are decode-only and not re-
// scanned by the next tile.
//
// Concurrent calls on the same Demodulator are safe — every
// shared mutable field (icaoCache, atomic counters) is either
// lock-protected or atomic.
func (d *Demodulator) ProcessChunkWith(
	samples []byte,
	chunkStart int64,
	scanSamples int,
	scratch *ChunkScratch,
) []Frame {
	mag := d.magnitudeChunkInto(samples, &scratch.magBuf)

	scanMag := mag
	if scanSamples > 0 && scanSamples < len(mag) {
		scanMag = mag[:scanSamples]
	}

	preambleOffsets := d.findPreambleOffsets(scanMag)
	if len(preambleOffsets) == 0 {
		return nil
	}

	wallNow := time.Now()

	return d.decodeOffsetsSerialWith(mag, preambleOffsets, chunkStart, wallNow, scratch.frameBuf[:])
}

// processChunkInto is the shared body of Process and ProcessChunk.
// magBufPtr is the address of the caller's reusable magnitude
// slice — Process points it at d.magBuf so the steady-state hot
// path stays allocation-free; ProcessChunk points it at a local
// variable so concurrent callers don't race. frameBuf is the
// per-call scratch for the phase decoder's single-threaded path;
// the parallel path allocates one frame buffer per worker.
func (d *Demodulator) processChunkInto(
	samples []byte,
	chunkStart int64,
	magBufPtr *[]uint16,
	frameBuf []byte,
) []Frame {
	mag := d.magnitudeChunkInto(samples, magBufPtr)

	wallNow := time.Now()

	preambleOffsets := d.findPreambleOffsets(mag)
	if len(preambleOffsets) == 0 {
		return nil
	}

	workers := int(d.phaseDecodeWorkers.Load())
	if workers < 2 || len(preambleOffsets) < parallelDecodeMinCandidates {
		return d.decodeOffsetsSerialWith(mag, preambleOffsets, chunkStart, wallNow, frameBuf)
	}

	return d.decodeOffsetsParallel(mag, preambleOffsets, chunkStart, wallNow, workers)
}

// iqBytesPerSample is the wire size of one IQ sample (one I byte
// plus one Q byte) on the UC8 / interleaved-uint8 input stream.
const iqBytesPerSample = 2

// decodeOffsetsSerial is the single-threaded phase-decode path,
// used when the worker count is 1 or the chunk has too few
// candidates to amortise goroutine overhead. Uses d.frameBuf for
// scratch — only safe when Process is the caller (single writer);
// concurrent paths must go through decodeOffsetsSerialWith with
// their own buffer.
func (d *Demodulator) decodeOffsetsSerial(
	mag []uint16,
	preambleOffsets []int,
	chunkStart int64,
	wallNow time.Time,
) []Frame {
	return d.decodeOffsetsSerialWith(mag, preambleOffsets, chunkStart, wallNow, d.frameBuf[:])
}

// decodeOffsetsSerialWith is the position-explicit variant of
// decodeOffsetsSerial that takes a caller-owned scratch buffer.
// ProcessChunk and any future concurrent caller pass their own
// buffer here so no two callers share d.frameBuf.
func (d *Demodulator) decodeOffsetsSerialWith(
	mag []uint16,
	preambleOffsets []int,
	chunkStart int64,
	wallNow time.Time,
	frameBuf []byte,
) []Frame {
	frames := make([]Frame, 0, len(preambleOffsets))

	for _, preambleOffset := range preambleOffsets {
		frame, ok := d.tryDecodeFrameWith(mag, preambleOffset, chunkStart, wallNow, frameBuf)
		if !ok {
			continue
		}

		frames = append(frames, frame)
	}

	return frames
}

// decodeOffsetsParallel splits preambleOffsets across `workers`
// goroutines, each handling a contiguous slice with its own scratch
// buffer. Concatenating per-worker results preserves the natural
// scan-order (ascending preamble offset → ascending SampleTime).
func (d *Demodulator) decodeOffsetsParallel(
	mag []uint16,
	preambleOffsets []int,
	chunkStart int64,
	wallNow time.Time,
	workers int,
) []Frame {
	if workers > len(preambleOffsets) {
		workers = len(preambleOffsets)
	}

	results := make([][]Frame, workers)
	batchSize := (len(preambleOffsets) + workers - 1) / workers

	var waitGroup sync.WaitGroup

	for workerID := range workers {
		batchStart := workerID * batchSize

		batchEnd := min(batchStart+batchSize, len(preambleOffsets))
		if batchStart >= batchEnd {
			break
		}

		waitGroup.Add(1)

		go func(workerID, batchStart, batchEnd int) {
			defer waitGroup.Done()

			frameBuf := make([]byte, LongFrameBytes)
			local := make([]Frame, 0, batchEnd-batchStart)

			for _, preambleOffset := range preambleOffsets[batchStart:batchEnd] {
				frame, ok := d.tryDecodeFrameWith(mag, preambleOffset, chunkStart, wallNow, frameBuf)
				if !ok {
					continue
				}

				local = append(local, frame)
			}

			results[workerID] = local
		}(workerID, batchStart, batchEnd)
	}

	waitGroup.Wait()

	total := 0
	for _, batch := range results {
		total += len(batch)
	}

	frames := make([]Frame, 0, total)
	for _, batch := range results {
		frames = append(frames, batch...)
	}

	return frames
}

// findPreambleOffsets dispatches to the strict or permissive
// preamble detector based on the demodulator's configuration.
func (d *Demodulator) findPreambleOffsets(mag []uint16) []int {
	var offsets []int

	switch {
	case d.matchedPreamble.Load():
		offsets = FindPreamblesMatchedRatio(mag, d.matchedPreambleRatio.Load())
	case d.permissivePreamble.Load():
		offsets = FindPreamblesPermissiveRatio(mag, d.permissivePreambleRatio.Load())
	default:
		offsets = FindPreambles(mag)
	}

	d.preambleCandidates.Add(uint64(len(offsets))) //nolint:gosec // len is non-negative.

	return offsets
}

// magnitudeChunkInto converts the interleaved IQ stream into a
// magnitude slice using the package-level LUT. The caller passes
// the address of its reusable magnitude buffer; the buffer is
// grown in place when the chunk is bigger than its current capacity.
// Process points buf at d.magBuf to amortise allocations across
// the steady-state hot path; ProcessChunk points buf at a stack-
// local slice so concurrent calls don't race on the receiver field.
func (*Demodulator) magnitudeChunkInto(samples []byte, buf *[]uint16) []uint16 {
	pairs := len(samples) / iqBytesPerSample

	if cap(*buf) < pairs {
		*buf = make([]uint16, pairs)
	} else {
		*buf = (*buf)[:pairs]
	}

	written := MagnitudeBuffer(samples, *buf)

	return (*buf)[:written]
}

// tryDecodeFrameWith turns a preamble candidate into a Frame, or
// returns ok=false when the chunk doesn't carry enough samples
// to recover the data.
//
// At 2.4 MS/s the preamble detector returns an integer sample
// index but the true preamble start can land anywhere in that
// sample's [0, 1) sub-sample window — a 0..5-tick fractional
// misalignment that flips every fifth bit's first/second-half
// partition. To recover, we try all subSampleAlignmentCount phases
// per preamble and prefer the one whose CRC residual is zero;
// when no phase decodes cleanly (every Mode S frame whose CRC has
// the addressed-aircraft ICAO overlay falls in this bucket), we
// fall back to phase 0 as a best-effort default.
//
// The phase loop is allocation-free: per-phase work reuses the
// caller-provided frameBuf. Only the chosen result allocates a
// fresh Bytes slice for the returned Frame. frameBuf must have
// length >= LongFrameBytes (14); the Process-side call sites pass
// either d.frameBuf (single-threaded) or a per-worker buffer
// (parallel) so concurrent decodes don't race.
func (d *Demodulator) tryDecodeFrameWith(
	mag []uint16,
	preambleOffset int,
	chunkStart int64,
	wall time.Time,
	frameBuf []byte,
) (Frame, bool) {
	dataStart := preambleOffset + dataStartSampleOffset

	if dataStart+MinSamplesForBits(BitsPerByte) > len(mag) {
		return Frame{}, false
	}

	// Phase-independent: compute once before the loop. Peak magnitude
	// is a function of the preamble window alone; SampleTime is a
	// function of preambleOffset and the chunk's base counter.
	peakMag := peakPreambleMag(mag, preambleOffset)
	sampleTime := chunkStart + int64(preambleOffset)

	// Fall back to phaseSubTicks = 0 — the historical decode path
	// — when no phase produces a clean CRC. Phase 0 is what every
	// existing test fixture targets (synth data is generated with
	// no sub-sample shift), and it preserves the input that
	// single-bit error correction was tuned against. Real signals
	// land at a random sub-sample phase, but if their CRC is
	// already non-zero we have no oracle to tell us which phase is
	// "real" anyway — picking 0 keeps behaviour predictable.
	const fallbackPhaseSubTicks = 0

	var (
		fallback   Frame
		fallbackOK bool
		dfProbe    [1]byte
	)

	for step := range subSampleAlignmentCount {
		phaseSubTicks := phaseFloor + step

		decodeBitsPhaseInto(dfProbe[:], mag, dataStart, BitsPerByte, phaseSubTicks)

		format := ExtractDF(dfProbe[0])

		// Bail early on Mode S Downlink Format codes the spec
		// leaves reserved (1, 2, 3, 6, 7, 8, 9, 10, 12, 13, 14,
		// 15, 23). Real transponders cannot emit these; a probe
		// landing here is noise. Skipping the remaining bit decode
		// + CRC24 + correction round is a sizable wall-time win —
		// the phase decoder is ~66 % of Pi CPU on the matched-
		// filter pipeline per the May 2026 pprof, and ~40 % of
		// noise candidates' first-byte probes fall in this set
		// (13 of 32 codes).
		if !IsValidModeSDF(format) {
			continue
		}

		frameBytes := FrameBytesFromDF(format)
		frameBits := frameBytes * BitsPerByte

		if dataStart+MinSamplesForBits(frameBits) > len(mag) {
			continue
		}

		scratch := frameBuf[:frameBytes]
		decodeBitsPhaseInto(scratch, mag, dataStart, frameBits, phaseSubTicks)

		residual := CRC24(scratch)

		if residual == 0 {
			frame := newFrame(scratch, peakMag, sampleTime, wall, format, residual)
			d.learnICAO(format, frame.Bytes)

			return d.applyCorrection(frame), true
		}

		if phaseSubTicks == fallbackPhaseSubTicks {
			fallback = newFrame(scratch, peakMag, sampleTime, wall, format, residual)
			fallbackOK = true
		}
	}

	if !fallbackOK {
		return Frame{}, false
	}

	return d.applyCorrection(fallback), true
}

// newFrame copies the scratch bytes into a freshly-allocated slice
// and packs the frame metadata. The copy is the only allocation
// per accepted frame; the caller can retain Bytes safely across
// subsequent Process calls.
func newFrame(
	scratch []byte,
	peakMag uint16,
	sampleTime int64,
	wall time.Time,
	downlinkFormat uint8,
	residual uint32,
) Frame {
	bytes := make([]byte, len(scratch))
	copy(bytes, scratch)

	return Frame{
		Bytes:      bytes,
		Mag:        peakMag,
		SampleTime: sampleTime,
		WallTime:   wall,
		DF:         downlinkFormat,
		CRC:        residual,
	}
}

// applyCorrection runs single-bit error correction on a frame when
// the demodulator was built with WithErrorCorrection. The bytes,
// CRC, and Errors fields are updated in place when correction
// succeeds; the frame is returned unchanged otherwise.
func (d *Demodulator) applyCorrection(frame Frame) Frame {
	if !d.errorCorrection.Load() {
		return frame
	}

	corrected, ok := d.tryCorrectByDF(frame.DF, frame.Bytes, frame.CRC)
	if !ok {
		return frame
	}

	frame.Bytes = corrected
	frame.CRC = CRC24(corrected)
	frame.Errors = 1

	return frame
}

// learnICAO opportunistically populates the cache. For DF 17 / 18
// the AA (announced-address) field in bytes 1-3 *is* the
// broadcasting aircraft's ICAO. Extended squitter uses plain CRC
// (no address-parity overlay), so a clean frame has the AA field
// trustworthy and we admit it to the cache. Callers must invoke
// this only on the clean-CRC path; the function does not re-check
// the residual.
func (d *Demodulator) learnICAO(df uint8, bytes []byte) {
	if !isExtendedSquitterDF(df) || len(bytes) != LongFrameBytes {
		return
	}

	d.icaos.add(extractAA(bytes))
}

// tryCorrectByDF dispatches to per-DF correction strategies:
//
//   - DF 11 (all-call reply): zero interrogator overlay on the
//     unsolicited squitter; pass 0 as the expected syndrome to
//     CorrectSingleBitError.
//   - DF 17/18 (extended squitter): plain CRC, no overlay — a
//     clean frame has residual == 0. Pass 0 as the expected
//     syndrome; the syndrome table tells us which single bit
//     flipped (including bits inside the AA field, since the
//     check is independent of AA's value).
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
		if residual == 0 {
			return nil, false // already a clean DF 17/18
		}

		if corrected, _, ok := CorrectSingleBitError(bytes, 0); ok {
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
