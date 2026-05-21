package demod

// Mode S PPM bit demodulation
// ============================
//
// Each Mode S bit is 1 µs long and encoded as Pulse Position
// Modulation:
//
//	bit '1' = HIGH first half, LOW second half  →  ¯|_
//	bit '0' = LOW first half, HIGH second half  →  _|¯
//
// At 2.4 MS/s every bit covers 2.4 samples — the half-bit
// boundary lands at a fractional sample index that drifts by
// 0.4 samples per bit. To keep the decoder's hot loop branchless
// we compute integer sample positions with the exact ratio
// 12/5 (= 2.4):
//
//	floor(n * 12 / 5) = 0, 2, 4, 7, 9, 12, 14, 16, 19, 21, 24, ...
//
// Sample bitFirstSampleOffset[n] gets the "first half" magnitude;
// the next index gets the "second half". Comparing the two
// classifies the bit. This sub-sample drift is what turns the
// decoder from a constant-stride loop into the integer-arithmetic
// formulation below.

// bitSamplesNumerator / bitSamplesDenominator give the exact 2.4
// samples-per-bit ratio in integer form. The decoder uses
// floor(n * num / den) so position arithmetic stays exact
// without a single floating-point multiply.
const (
	bitSamplesNumerator   = 12
	bitSamplesDenominator = 5
)

// BitsPerByte spells out the obvious so call sites read without
// an unnamed 8 floating around.
const BitsPerByte = 8

// BitsShortFrame is the bit length of a Mode S short frame
// (DF 0/4/5/11). 56 = 7 bytes × 8.
const BitsShortFrame = ShortFrameBytes * BitsPerByte

// BitsLongFrame is the bit length of a Mode S long frame
// (DF 16+). 112 = 14 bytes × 8.
const BitsLongFrame = LongFrameBytes * BitsPerByte

// dfMask / dfShift extract the 5-bit Downlink Format from bits
// [7:3] of the frame's first byte.
const (
	dfMask  byte  = 0xf8
	dfShift uint8 = 3
)

// dfLongFrameThreshold is the boundary between short and long
// frames. DF values 0..15 are short (covers 0/4/5/11 — others in
// this range are reserved); 16..31 are long (16/17/18 are the
// air-air / extended-squitter forms; 24..31 all map to DF 24
// Comm-D ELM via the 2-bit DF24 escape).
const dfLongFrameThreshold uint8 = 16

// sampleOffsetForBit returns the index of the first sample whose
// time falls inside bit n's 1 µs window — i.e. ceil(n × 2.4),
// computed in integer form as ceil(12n / 5).
//
// The new max-of-half decoder iterates from this index up to the
// last sample still inside the bit (computed inline as it walks),
// so this is the natural anchor for synth helpers and any caller
// that wants to know where a bit's data lands.
func sampleOffsetForBit(bitIndex int) int {
	const ceilOffset = bitSamplesDenominator - 1

	return (bitIndex*bitSamplesNumerator + ceilOffset) / bitSamplesDenominator
}

// MinSamplesForBits reports how many magnitude samples DecodeBits
// needs to read to decode count bits. The decoder reads every
// sample whose time falls inside bit (count-1)'s window — last
// index = (count × 12 - 1) / 5, length = that + 1.
func MinSamplesForBits(count int) int {
	if count <= 0 {
		return 0
	}

	return (count*bitSamplesNumerator-1)/bitSamplesDenominator + 1
}

// subSampleAlignmentCount is the number of sub-sample phases the
// multi-phase decoder tries per preamble. At 2.4 MS/s the integer
// preamble offset reported by the detector can land 0..1 sample
// past the true preamble start; with dataStartSampleOffset = 20
// this maps to a bit-zero shift in [-1, +4] ticks (1 tick = 1/12 µs).
// Six phases (offset by phaseFloor below) cover every integer
// shift in that range — narrower spacings hit the same integer
// sample classification, so the decoder has nothing to gain from
// finer steps.
const subSampleAlignmentCount = 6

// phaseFloor is the most negative phaseSubTicks value the decoder
// tries. The multi-phase loop iterates phaseSubTicks from
// phaseFloor up by 1 tick per phase. A negative floor is needed
// because the integer preamble offset can land slightly BEFORE
// the true bit-zero start when the preamble's sub-sample
// alignment pushes the data window past the nominal sample 20.
const phaseFloor = -1

// DecodeBits decodes count Mode S PPM bits starting at offset.
// Equivalent to DecodeBitsPhase with phase 0; kept for callers
// that haven't been updated yet (synth tests, single-phase
// integration paths).
//
// For each bit it scans every sample whose time falls inside that
// bit's 1 µs window, partitions them into first-half / second-half
// by sample-time vs the bit's midpoint at 0.5 µs, and compares the
// strongest first-half magnitude against the strongest second-half
// magnitude: first > second → bit "1", else bit "0".
//
// Output is packed MSB-first into bytes — bit 0 is the high bit
// of byte 0, bit 7 is the low bit, bit 8 is the high bit of byte
// 1, and so on. This matches the wire format Mode S frames use,
// so the result is directly usable as input to CRC-24 and DF
// parsing without bit-reordering.
//
// Callers must ensure len(mag)-offset ≥ MinSamplesForBits(count).
func DecodeBits(mag []uint16, offset, count int) []byte {
	return DecodeBitsPhase(mag, offset, count, 0)
}

// DecodeBitsPhase decodes count Mode S PPM bits starting at offset
// using the given sub-sample phase. Phase 0 treats `offset` as the
// exact bit-zero boundary; phases 1..4 shift the bit-start anchor
// backward by 1..4 ticks to compensate for the integer offset
// landing past the true boundary.
//
// At 2.4 MS/s the preamble detector reports an integer sample N
// at which the four pulses best align; the true preamble start
// can land anywhere in [N, N+1) sample units. Bit-zero starts
// 8 µs past that, i.e. (N + 19.2) samples, which lands fractional.
// Picking dataStartSampleOffset = 20 puts `offset` at +0.333 µs
// past bit-zero in the ideal case, and up to +0.75 µs past in the
// worst case — enough to flip every fifth bit's classification at
// phase 0. Trying phases 0..4 covers every sub-sample alignment
// the integer preamble offset can produce; the caller picks the
// phase whose CRC residual is zero.
//
// Why integer arithmetic only: 1 µs = 12 ticks, sample period = 5
// ticks, bit-half boundary = 6 ticks into the bit. The phase
// shift is in those same 1/12-µs ticks, so the loop stays
// branch-free with no float work in the hot path.
func DecodeBitsPhase(mag []uint16, offset, count, phaseSubTicks int) []byte {
	const bitsPerByteMask = BitsPerByte - 1

	bytes := make([]byte, (count+bitsPerByteMask)/BitsPerByte)
	decodeBitsPhaseInto(bytes, mag, offset, count, phaseSubTicks)

	return bytes
}

// decodeBitsPhaseInto is the allocation-free core of DecodeBitsPhase.
// The caller owns dst; it must have len ≥ ceil(count / BitsPerByte),
// and bytes outside [0, ceil(count/8)) are left untouched. Every
// byte that *is* written gets cleared before the bit loop so a
// reused scratch buffer from a prior decode doesn't bleed in.
//
// This split lets tryDecodeFrame run the per-phase 8-bit DF probe
// and the single full-frame decode against demodulator-owned
// buffers instead of allocating one slice per phase.
func decodeBitsPhaseInto(dst []byte, mag []uint16, offset, count, phaseSubTicks int) {
	const bitsPerByteMask = BitsPerByte - 1

	byteCount := (count + bitsPerByteMask) / BitsPerByte
	clear(dst[:byteCount])

	for bitIdx := range count {
		first, second := bitHalfMaxima(mag, offset, bitIdx, phaseSubTicks)

		if first > second {
			byteIdx := bitIdx / BitsPerByte
			bitPosInByte := bitsPerByteMask - (bitIdx & bitsPerByteMask)
			dst[byteIdx] |= 1 << bitPosInByte
		}
	}
}

// sampleTickStep is the sample period expressed in 1/12-µs ticks
// (1 sample = 5 ticks at 2.4 MS/s). Pulled out as a single named
// constant so the decoder, the synth helpers in tests, and any
// future consumer all classify samples against bit midpoints from
// the same source of truth — the original code redeclared it in
// three places and that's exactly the kind of drift a CRC failure
// is hardest to pin on.
const sampleTickStep = bitSamplesDenominator

// bitSampleSpan reports, for bit `bitIdx` decoded at sub-sample
// phase `phaseSubTicks` (1/12-µs ticks), the three values that
// classify magnitude samples into the bit's first / second half:
//
//   - firstSample: index of the earliest sample whose time is
//     inside the bit's 1 µs window (relative to the decode offset).
//   - lastSample: index of the latest such sample (inclusive).
//   - midpointTicks: tick coordinate of the bit's mid-point;
//     pass it (together with sampleIdx) to sampleInFirstHalf to
//     classify a sample.
//
// Sample s's tick coordinate is s × sampleTickStep; bit n's window
// is [n × 12 − phaseSubTicks, (n+1) × 12 − phaseSubTicks). Shared by
// the production decoder (bitHalfMaxima) and the test synth helpers
// — keeping the tick basis in one place ensures synthesised
// waveforms match the decoder's classification.
func bitSampleSpan(bitIdx, phaseSubTicks int) (int, int, int) {
	const (
		bitMidpointOffset = bitSamplesNumerator / 2 // 6 ticks
		bitWidthTicks     = bitSamplesNumerator     // 12 ticks
	)

	bitStartTicks := bitIdx*bitWidthTicks - phaseSubTicks
	bitEndTicks := bitStartTicks + bitWidthTicks
	midpointTicks := bitStartTicks + bitMidpointOffset

	// First sample whose time ≥ bit start: ceil(start / step). A
	// negative start (phase shift can pull bit 0 into negative
	// ticks) gets clamped to 0 — the sample at offset+0 is the
	// earliest we can read.
	firstSample := max((bitStartTicks+sampleTickStep-1)/sampleTickStep, 0)
	// Last sample whose time < bit end: floor((end-1) / step).
	lastSample := (bitEndTicks - 1) / sampleTickStep

	return firstSample, lastSample, midpointTicks
}

// sampleInFirstHalf reports whether the sample at sampleIdx falls
// in the bit's first half given its midpoint tick. The `<=` test
// is load-bearing: every fifth bit lands a sample exactly at the
// midpoint tick, and the Mode S pulse for a "1" bit spans 0.0..0.5
// µs inclusive of its trailing edge — classifying that sample as
// second-half scrambles every CRC. Tests synthesise waveforms
// against the same classifier so the synth and the decoder cannot
// drift apart.
func sampleInFirstHalf(sampleIdx, midpointTicks int) bool {
	return sampleIdx*sampleTickStep <= midpointTicks
}

// bitMaxIdx is the largest bit index the production decoder is
// ever asked for: BitsLongFrame = 112. Anchors the precomputed
// half-partition table at init time so out-of-range bitIdx panics
// at table access rather than producing a silently-wrong decode.
const bitMaxIdx = BitsLongFrame

// bitMaxSamplesPerHalf bounds the fixed-size index arrays inside
// bitHalfPartition. At 2.4 MS/s a bit spans at most 3 samples
// (12 ticks ÷ 5 ticks/sample = 2.4); the half-midpoint partition
// can drop all 3 into one half (e.g. bit 0 at phase 0 has samples
// at ticks 0, 5, 10 with midpoint 6 — first half holds samples 0
// and 1). Three is a safe upper bound across the [phaseFloor,
// phaseFloor+subSampleAlignmentCount) phase range; init() panics
// if a future phase widening violates the bound.
const bitMaxSamplesPerHalf = 3

// bitHalfPartition is the precomputed split of one bit-window's
// magnitude samples into first-half / second-half index lists.
// One entry covers a unique (bitIdx, phaseStep) tuple; the entire
// table lives at package scope and is rebuilt only at init().
//
// The decoder's inner loop replaces the previous per-call
// arithmetic (~4 integer divisions in bitSampleSpan + one
// sampleInFirstHalf branch per sample) with two short array
// walks — typically 1-2 indices per half, all derived from a
// single 16-byte cache-line load.
//
// Indices are sample positions relative to the decoder's offset
// argument, i.e. mag[offset + first[i]] reads sample first[i]'s
// magnitude. int16 is wide enough for the worst case (long-frame
// bit 111 lands around sample 270) and keeps the table in L1.
type bitHalfPartition struct {
	first   [bitMaxSamplesPerHalf]int16
	firstN  uint8
	second  [bitMaxSamplesPerHalf]int16
	secondN uint8
}

// bitHalfPartitionTable resolves (bitIdx, phaseStep) to the
// pre-split sample-index lists the decoder reads.
//
// Pre-init the dimensions explicitly so the table sits in the
// .rodata segment as a constant-shape array — a separate init()
// fills the entries with the values bitSampleSpan and
// sampleInFirstHalf would have computed at runtime. The two
// helpers stay live; tests, synth fixtures and any future caller
// outside the hot path keep using them.
//
//nolint:gochecknoglobals // immutable lookup table built once at init.
var bitHalfPartitionTable [bitMaxIdx][subSampleAlignmentCount]bitHalfPartition

//nolint:gochecknoinits // populate the lookup table once at package init.
func init() {
	for bitIdx := range bitMaxIdx {
		for step := range subSampleAlignmentCount {
			phaseSubTicks := phaseFloor + step

			firstSampleIdx, lastSampleIdx, midpointTicks := bitSampleSpan(bitIdx, phaseSubTicks)

			var entry bitHalfPartition

			for sampleIdx := firstSampleIdx; sampleIdx <= lastSampleIdx; sampleIdx++ {
				if sampleInFirstHalf(sampleIdx, midpointTicks) {
					if int(entry.firstN) >= bitMaxSamplesPerHalf {
						panic("demod: bitMaxSamplesPerHalf overflow in first half")
					}

					//nolint:gosec // sampleIdx fits int16 across all (bitIdx, phase) combinations.
					entry.first[entry.firstN] = int16(sampleIdx)
					entry.firstN++
				} else {
					if int(entry.secondN) >= bitMaxSamplesPerHalf {
						panic("demod: bitMaxSamplesPerHalf overflow in second half")
					}

					//nolint:gosec // sampleIdx fits int16 across all (bitIdx, phase) combinations.
					entry.second[entry.secondN] = int16(sampleIdx)
					entry.secondN++
				}
			}

			bitHalfPartitionTable[bitIdx][step] = entry
		}
	}
}

// bitHalfMaxima returns the strongest magnitude in bit `bitIdx`'s
// first half and second half, using `phaseSubTicks` to shift the
// bit-start anchor by a fractional sub-sample amount (in 1/12-µs
// ticks). At 2.4 MS/s a bit spans 2 or 3 samples; the partition
// of those samples between halves is precomputed in
// bitHalfPartitionTable so the inner loop is two short array
// walks — no integer division, no per-sample classification
// branch.
//
// Precondition: bitIdx < BitsLongFrame and phaseSubTicks ∈
// [phaseFloor, phaseFloor + subSampleAlignmentCount). The
// production callers (tryDecodeFrameWith via decodeBitsPhaseInto)
// already enforce both. Out-of-range inputs panic on the table
// access — preferred over a silent miscalculation.
func bitHalfMaxima(mag []uint16, offset, bitIdx, phaseSubTicks int) (uint16, uint16) {
	partition := &bitHalfPartitionTable[bitIdx][phaseSubTicks-phaseFloor]

	var firstMax, secondMax uint16

	for i := range partition.firstN {
		mval := mag[offset+int(partition.first[i])]
		if mval > firstMax {
			firstMax = mval
		}
	}

	for i := range partition.secondN {
		mval := mag[offset+int(partition.second[i])]
		if mval > secondMax {
			secondMax = mval
		}
	}

	return firstMax, secondMax
}

// ExtractDF returns the 5-bit Downlink Format from the first byte
// of a Mode S frame. DF lives in bits [7:3] of byte 0.
func ExtractDF(firstByte byte) uint8 {
	return (firstByte & dfMask) >> dfShift
}

// FrameBytesFromDF returns the on-wire byte length of a Mode S
// frame with the given Downlink Format. The decision is binary:
// DF 0..15 are 7-byte short frames; DF 16..31 (which includes the
// 16/17/18 extended squitter forms and the DF 24 Comm-D ELM
// sub-encoding) are 14-byte long frames.
func FrameBytesFromDF(df uint8) int {
	if df >= dfLongFrameThreshold {
		return LongFrameBytes
	}

	return ShortFrameBytes
}

// validModeSDFMask is the 32-bit set of DF codes the Mode S spec
// (RTCA DO-181E / Annex 10 Vol IV) assigns to a real downlink
// message family. Bit n is set when DF code n is defined:
//
//	0       short air-air surveillance (ACAS)
//	4       altitude reply
//	5       identity reply
//	11      all-call reply
//	16      long air-air surveillance (ACAS)
//	17      ADS-B extended squitter
//	18      TIS-B / ADS-R extended squitter (non-transponder)
//	19      military extended squitter
//	20      Comm-B altitude reply
//	21      Comm-B identity reply
//	22      military use
//	24..31  Comm-D ELM (the top bit of the DF nibble is the only
//	        significant bit; codes 25..31 alias DF 24)
//
// All other codes (1, 2, 3, 6, 7, 8, 9, 10, 12, 13, 14, 15, 23) are
// reserved or unassigned — real transponders do not emit them, so a
// candidate whose first-byte DF probe falls in this set is noise.
//
//nolint:mnd // bit positions are the documentation.
const validModeSDFMask uint32 = 0xFF7F0831

// IsValidModeSDF reports whether df identifies a Downlink Format
// the Mode S spec assigns to a real message. The matched-filter
// scanner emits ~10× more candidates than CRC-clean frames; most
// of the rejects are noise whose first-byte DF lands in a reserved
// code. Callers that decode the DF probe ahead of the full frame
// (the phase decoder in tryDecodeFrame, primarily) can short-
// circuit on a false return without computing the remaining bits
// or the CRC residual — saving substantial work on the hot path.
//
// Pre-condition: df < 32 (the 5-bit Downlink Format field cannot
// exceed that). ExtractDF guarantees this; do not call with a raw
// byte.
func IsValidModeSDF(df uint8) bool {
	return validModeSDFMask&(uint32(1)<<df) != 0
}
