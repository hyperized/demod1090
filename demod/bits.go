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

// sampleOffsetForBit returns the relative sample index where bit
// n's first half begins, anchored to whatever sample marks the
// start of the data. Equivalent to floor(n * 2.4) but uses
// integer arithmetic so the result stays exact for any bit count.
func sampleOffsetForBit(bitIndex int) int {
	return (bitIndex * bitSamplesNumerator) / bitSamplesDenominator
}

// MinSamplesForBits reports how many magnitude samples
// DecodeBits needs to read to decode count bits. Useful for
// callers preparing buffers or bounds-checking.
func MinSamplesForBits(count int) int {
	if count <= 0 {
		return 0
	}

	return sampleOffsetForBit(count-1) + 2
}

// DecodeBits decodes count Mode S PPM bits starting at the given
// offset in mag. The bit at index n compares the magnitude of its
// first-half sample (mag[offset+sampleOffsetForBit(n)]) against
// its second-half sample (the next index): first > second is a 1,
// otherwise a 0.
//
// Output is packed MSB-first into bytes — bit 0 is the high bit
// of byte 0, bit 7 is the low bit of byte 0, bit 8 is the high
// bit of byte 1, and so on. This matches the wire format Mode S
// frames use, so the result is directly usable as the input to
// CRC-24 and DF parsing without bit-reordering.
//
// The function does not bounds-check mag against the requested
// bit count; callers should ensure len(mag)-offset is at least
// MinSamplesForBits(count) before calling.
func DecodeBits(mag []uint16, offset, count int) []byte {
	const bitsPerByteMask = BitsPerByte - 1

	bytes := make([]byte, (count+bitsPerByteMask)/BitsPerByte)

	for bitIdx := range count {
		sampleAt := offset + sampleOffsetForBit(bitIdx)
		first := mag[sampleAt]
		second := mag[sampleAt+1]

		if first > second {
			byteIdx := bitIdx / BitsPerByte
			bitPosInByte := bitsPerByteMask - (bitIdx & bitsPerByteMask)
			bytes[byteIdx] |= 1 << bitPosInByte
		}
	}

	return bytes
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
