package demod

import (
	"reflect"
	"testing"
)

// synthBits emits a magnitude buffer that DecodeBits will resolve
// to the requested bit pattern. Each '1' bit places synthHighVal
// in the first half-sample slot and synthLowVal in the second;
// '0' bits reverse it.
const (
	synthHighVal uint16 = 30_000
	synthLowVal  uint16 = 1_000
)

func synthBits(bits []byte) []uint16 {
	buf := make([]uint16, MinSamplesForBits(len(bits)))

	for idx, val := range bits {
		off := sampleOffsetForBit(idx)
		if val == 1 {
			buf[off] = synthHighVal
			buf[off+1] = synthLowVal
		} else {
			buf[off] = synthLowVal
			buf[off+1] = synthHighVal
		}
	}

	return buf
}

func TestSampleOffsetForBitMatchesIntegerRatio(t *testing.T) {
	t.Parallel()

	// Hand-traced values: floor(n * 2.4) for n = 0..10.
	wants := []int{0, 2, 4, 7, 9, 12, 14, 16, 19, 21, 24}

	for idx, want := range wants {
		if got := sampleOffsetForBit(idx); got != want {
			t.Errorf("sampleOffsetForBit(%d) = %d, want %d", idx, got, want)
		}
	}
}

func TestMinSamplesForBitsBoundary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		bits int
		want int
	}{
		{0, 0},
		{1, 2},                         // bit 0 needs samples [0, 1]
		{8, sampleOffsetForBit(7) + 2}, // 16 + 2 = 18
		{BitsShortFrame, sampleOffsetForBit(BitsShortFrame-1) + 2},
		{BitsLongFrame, sampleOffsetForBit(BitsLongFrame-1) + 2},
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
