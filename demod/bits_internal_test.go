package demod

import (
	"reflect"
	"testing"
)

// synthBits emits a magnitude buffer that DecodeBits will resolve
// to the requested bit pattern. For each bit it fills *every*
// sample inside the bit's window with synthHighVal (in the active
// half) or synthLowVal (in the inactive half) — modelling the
// real Mode S envelope rather than just two anchor positions.
//
// The decoder iterates over every sample in each bit's window and
// takes the max of each half, so a sparse two-anchor synth would
// leave most samples at zero and bias the max toward whichever
// anchor sat in which half — different behaviour from real signal.
const (
	synthHighVal uint16 = 30_000
	synthLowVal  uint16 = 1_000
)

func synthBits(bits []byte) []uint16 {
	buf := make([]uint16, MinSamplesForBits(len(bits)))

	for idx, val := range bits {
		firstS, lastS, midpointTicks := bitSampleSpan(idx, 0)

		for sampleIdx := firstS; sampleIdx <= lastS; sampleIdx++ {
			active := (val == 1) == sampleInFirstHalf(sampleIdx, midpointTicks)

			if active {
				buf[sampleIdx] = synthHighVal
			} else {
				buf[sampleIdx] = synthLowVal
			}
		}
	}

	return buf
}

func TestSampleOffsetForBitMatchesIntegerRatio(t *testing.T) {
	t.Parallel()

	// ceil(n × 2.4) for n = 0..10 — the index of the first sample
	// whose time falls inside bit n's window. Used by the
	// max-of-half decoder as its iterator's lower bound.
	wants := []int{0, 3, 5, 8, 10, 12, 15, 17, 20, 22, 24}

	for idx, want := range wants {
		if got := sampleOffsetForBit(idx); got != want {
			t.Errorf("sampleOffsetForBit(%d) = %d, want %d", idx, got, want)
		}
	}
}

func TestMinSamplesForBitsBoundary(t *testing.T) {
	t.Parallel()

	// New decoder reads every sample whose time is inside bit
	// (count-1)'s window. Last index = (count*12 - 1) / 5,
	// length = that + 1.
	wantFor := func(count int) int {
		if count <= 0 {
			return 0
		}

		return (count*12-1)/5 + 1
	}

	tests := []struct {
		bits int
		want int
	}{
		{0, 0},
		{1, wantFor(1)}, // 3 — samples [0, 1, 2]
		{8, wantFor(8)}, // 20 — samples [0..19]
		{BitsShortFrame, wantFor(BitsShortFrame)},
		{BitsLongFrame, wantFor(BitsLongFrame)},
	}

	for _, tc := range tests {
		if got := MinSamplesForBits(tc.bits); got != tc.want {
			t.Errorf("MinSamplesForBits(%d) = %d, want %d", tc.bits, got, tc.want)
		}
	}
}

func TestDecodeBitsAlternating(t *testing.T) {
	t.Parallel()

	// 16 bits alternating 1, 0, 1, 0, ...  → expected bytes 0xAA 0xAA.
	pattern := []byte{1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0}
	mag := synthBits(pattern)

	got := DecodeBits(mag, 0, len(pattern))
	want := []byte{0xAA, 0xAA}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestDecodeBitsAllOnes(t *testing.T) {
	t.Parallel()

	pattern := make([]byte, 8)
	for idx := range pattern {
		pattern[idx] = 1
	}

	mag := synthBits(pattern)

	got := DecodeBits(mag, 0, 8)
	if !reflect.DeepEqual(got, []byte{0xFF}) {
		t.Errorf("got %#v, want [0xFF]", got)
	}
}

func TestDecodeBitsAllZeros(t *testing.T) {
	t.Parallel()

	pattern := make([]byte, 8) // all zero
	mag := synthBits(pattern)

	got := DecodeBits(mag, 0, 8)
	if !reflect.DeepEqual(got, []byte{0x00}) {
		t.Errorf("got %#v, want [0x00]", got)
	}
}

func TestDecodeBitsRespectsOffset(t *testing.T) {
	t.Parallel()

	// Decode at a non-zero offset; the leading samples must not
	// influence the output.
	pattern := []byte{1, 0, 1, 1, 0, 1, 0, 0}
	mag := synthBits(pattern)

	const leadingSamples = 17

	prefixed := make([]uint16, leadingSamples+len(mag))
	copy(prefixed[leadingSamples:], mag)

	got := DecodeBits(prefixed, leadingSamples, len(pattern))
	want := []byte{0b1011_0100}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestExtractDFCovers5Bits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		firstByte byte
		want      uint8
	}{
		{"DF 0 (short surveillance)", 0b0000_0000, 0},
		{"DF 4 (altitude reply)", 0b0010_0000, 4},
		{"DF 5 (ID reply)", 0b0010_1000, 5},
		{"DF 11 (all-call)", 0b0101_1000, 11},
		{"DF 17 (extended squitter)", 0b1000_1000, 17},
		{"DF 18 (TIS-B)", 0b1001_0000, 18},
		{"DF 24 (Comm-D)", 0b1100_0000, 24},
		// Lower 3 bits ignored — they're parity continuation:
		{"DF top bits set, low bits noise", 0b1111_1111, 31},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := ExtractDF(tc.firstByte); got != tc.want {
				t.Errorf("ExtractDF(%#08b) = %d, want %d", tc.firstByte, got, tc.want)
			}
		})
	}
}

func TestFrameBytesFromDFShortVsLong(t *testing.T) {
	t.Parallel()

	tests := []struct {
		df   uint8
		want int
	}{
		{0, ShortFrameBytes},
		{4, ShortFrameBytes},
		{5, ShortFrameBytes},
		{11, ShortFrameBytes},
		{15, ShortFrameBytes},
		{16, LongFrameBytes},
		{17, LongFrameBytes},
		{18, LongFrameBytes},
		{20, LongFrameBytes},
		{24, LongFrameBytes},
		{31, LongFrameBytes},
	}

	for _, tc := range tests {
		if got := FrameBytesFromDF(tc.df); got != tc.want {
			t.Errorf("FrameBytesFromDF(%d) = %d, want %d", tc.df, got, tc.want)
		}
	}
}

// TestIsValidModeSDFSpecAssigned pins the spec-assigned DF set so
// phase-decode bail-out never starts dropping real downlink formats
// silently. Update this table only when adding genuine spec-defined
// codes (military or new ICAO assignments); never to "fix" a test
// for an experiment that started rejecting valid frames.
func TestIsValidModeSDFSpecAssigned(t *testing.T) {
	t.Parallel()

	const commDELMAlias = "Comm-D ELM (DF 24 alias)"

	validDFs := map[uint8]string{
		0:  "short air-air surveillance (ACAS)",
		4:  "altitude reply",
		5:  "identity reply",
		11: "all-call reply",
		16: "long air-air surveillance (ACAS)",
		17: "ADS-B extended squitter",
		18: "TIS-B / ADS-R extended squitter",
		19: "military extended squitter",
		20: "Comm-B altitude reply",
		21: "Comm-B identity reply",
		22: "military use",
		24: "Comm-D ELM (base code)",
		25: commDELMAlias,
		26: commDELMAlias,
		27: commDELMAlias,
		28: commDELMAlias,
		29: commDELMAlias,
		30: commDELMAlias,
		31: commDELMAlias,
	}

	const dfFieldCodes = 32 // 5-bit DF field

	for df := range uint8(dfFieldCodes) {
		got := IsValidModeSDF(df)

		_, want := validDFs[df]
		if got != want {
			t.Errorf("IsValidModeSDF(%d) = %v, want %v (%s)", df, got, want, validDFs[df])
		}
	}
}

// TestBitHalfPartitionTableMatchesLiveMath pins the precomputed
// half-partition lookup against the bitSampleSpan +
// sampleInFirstHalf path it replaces. Any future change that
// edits one branch and forgets the other lights up here instead
// of silently corrupting decoded bits.
//
// Iterates every (bitIdx, phaseStep) the production decoder is
// allowed to feed into the table — the full long-frame width
// (BitsLongFrame) across the documented phase window
// [phaseFloor, phaseFloor + subSampleAlignmentCount). Compares
// the recorded first/second index lists element-by-element.
func TestBitHalfPartitionTableMatchesLiveMath(t *testing.T) {
	t.Parallel()

	for bitIdx := range bitMaxIdx {
		for step := range subSampleAlignmentCount {
			verifyBitHalfPartitionEntry(t, bitIdx, step)
		}
	}
}

// verifyBitHalfPartitionEntry compares one precomputed table cell
// against what bitSampleSpan + sampleInFirstHalf would have
// produced inline. Split out of the test loop so the outer pair-
// iteration doesn't exceed the cognitive-complexity budget.
func verifyBitHalfPartitionEntry(t *testing.T, bitIdx, step int) {
	t.Helper()

	phaseSubTicks := phaseFloor + step

	firstSampleIdx, lastSampleIdx, midpointTicks := bitSampleSpan(bitIdx, phaseSubTicks)

	var wantFirst, wantSecond []int

	for sampleIdx := firstSampleIdx; sampleIdx <= lastSampleIdx; sampleIdx++ {
		if sampleInFirstHalf(sampleIdx, midpointTicks) {
			wantFirst = append(wantFirst, sampleIdx)
		} else {
			wantSecond = append(wantSecond, sampleIdx)
		}
	}

	got := &bitHalfPartitionTable[bitIdx][step]

	if int(got.firstN) != len(wantFirst) {
		t.Fatalf("bit %d step %d: firstN = %d, want %d", bitIdx, step, got.firstN, len(wantFirst))
	}

	if int(got.secondN) != len(wantSecond) {
		t.Fatalf("bit %d step %d: secondN = %d, want %d", bitIdx, step, got.secondN, len(wantSecond))
	}

	for i, sampleIdx := range wantFirst {
		if int(got.first[i]) != sampleIdx {
			t.Errorf("bit %d step %d first[%d] = %d, want %d",
				bitIdx, step, i, got.first[i], sampleIdx)
		}
	}

	for i, sampleIdx := range wantSecond {
		if int(got.second[i]) != sampleIdx {
			t.Errorf("bit %d step %d second[%d] = %d, want %d",
				bitIdx, step, i, got.second[i], sampleIdx)
		}
	}
}

// FuzzDecodeBitsPhase pushes arbitrary magnitude buffers, sample
// offsets, bit counts, and sub-sample phase shifts through the
// PPM decoder. The invariants checked: no panic, no out-of-bounds
// indexing, and the returned slice length matches ceil(count / 8).
// The decoder is purely a magnitude classifier — the *values* of
// the output bits depend on the input pattern — but its shape and
// safety guarantees must hold for every input the fuzzer can build.
//
// Phase is constrained to the production window
// [phaseFloor, phaseFloor + subSampleAlignmentCount - 1]; that's the
// range tryDecodeFrame actually drives the decoder with, and
// MinSamplesForBits is sized for phase=0. A more negative phase
// shifts the last-sample bound past the documented buffer floor,
// which the caller is responsible for handling — not the decoder.
func FuzzDecodeBitsPhase(f *testing.F) {
	// Seed with the shapes Process actually emits: 8-bit DF probes
	// and full-length frames at each supported phase.
	f.Add(make([]byte, MinSamplesForBits(BitsPerByte)*2), 0, BitsPerByte, 0)
	f.Add(make([]byte, MinSamplesForBits(BitsShortFrame)*2), 0, BitsShortFrame, -1)
	f.Add(make([]byte, MinSamplesForBits(BitsLongFrame)*2), 0, BitsLongFrame, 4)

	const maxCount = BitsLongFrame

	f.Fuzz(func(t *testing.T, magBytes []byte, offset, count, phase int) {
		// The decoder takes []uint16; reinterpret the fuzzed bytes
		// into a magnitude slice (truncating any odd trailing byte).
		mag := make([]uint16, len(magBytes)/2)
		for idx := range mag {
			mag[idx] = uint16(magBytes[2*idx])<<8 | uint16(magBytes[2*idx+1])
		}

		// Constrain the search space to the contract DecodeBitsPhase
		// documents: caller-guaranteed bounds, sensible counts, and
		// the phase window the demodulator actually drives.
		if count <= 0 || count > maxCount {
			return
		}

		if offset < 0 {
			return
		}

		if phase < phaseFloor || phase >= phaseFloor+subSampleAlignmentCount {
			return
		}

		// A positive phase pulls the last-sample bound past the
		// phase-0 buffer floor; oversize by one sample so any
		// in-range phase still indexes in-bounds.
		needed := MinSamplesForBits(count) + 1
		if offset+needed > len(mag) {
			return
		}

		got := DecodeBitsPhase(mag, offset, count, phase)

		const bitsPerByteMask = BitsPerByte - 1

		wantLen := (count + bitsPerByteMask) / BitsPerByte
		if len(got) != wantLen {
			t.Fatalf("DecodeBitsPhase len = %d, want %d (count=%d)", len(got), wantLen, count)
		}
	})
}
