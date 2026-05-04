package demod

import "fmt"

// Single-bit error correction
// ===========================
//
// Mode S CRC-24 has a property the demod can exploit: for any
// received frame R = T ⊕ E (transmitted frame XOR error pattern),
//
//     CRC(R) = CRC(T) ⊕ CRC(E)
//
// On a clean frame CRC(T) equals the "expected" residual — the
// address-parity overlay the transmitter folded into the parity
// bits. For DF 17/18 (extended squitter) that's the broadcasting
// aircraft's 24-bit ICAO; for DF 11 unsolicited all-call replies
// it's zero; for DF 4/5/16/20/21 it's the addressed aircraft's
// ICAO. Each call site picks its own expected value.
//
// For a single-bit error pattern E_k — one bit set at position k —
// CRC(E_k) is a known constant. Precomputing those constants for
// every bit position in a 56-bit (short) and 112-bit (long) frame
// gives a "single-bit syndrome table". Locating a single-bit error
// is then a syndrome look-up:
//
//     observed   = CRC(frame)
//     residual   = observed ⊕ expected
//     bit_pos, ok = single_bit_syndrome_table[residual]
//
// If `ok` is true, flipping bit `bit_pos` of frame produces a
// transmissible frame whose CRC equals expected. If `ok` is false,
// the frame either has no error at all (residual = 0 stays out of
// the table because the all-zero error pattern is what we exclude)
// or carries a multi-bit error this primitive cannot recover.
//
// The table is precomputed at package init. Mode S's generator
// polynomial 0xFFF409 is primitive over GF(2)[x] with period
// 2^24 − 1, so single-bit errors at every position 0..111 produce
// distinct non-zero syndromes — no collisions, no ambiguity. A
// collision would silently mis-correct, so init asserts uniqueness
// (panic-on-collision) and a parallel test verifies the same.

// errorTable holds the precomputed syndrome → bit-position lookup
// for a single frame length. Hoisted to a struct so the short /
// long initializers share the same code path.
type errorTable struct {
	syndromes []uint32       // index = bit position, value = syndrome
	index     map[uint32]int // value = bit position
}

//nolint:gochecknoglobals // immutable lookup tables built at package init.
var (
	shortFrameErrorTable = buildErrorTable(ShortFrameBytes)
	longFrameErrorTable  = buildErrorTable(LongFrameBytes)
)

// buildErrorTable computes the per-bit-position CRC syndromes for
// a frame of `frameBytes` bytes and returns them alongside a
// reverse-lookup map keyed on the syndrome value. Panics if any
// two bit positions share a syndrome — that would imply the
// generator polynomial is not primitive over the chosen frame
// length, which would silently mis-correct frames at runtime.
func buildErrorTable(frameBytes int) errorTable {
	bitCount := frameBytes * BitsPerByte
	syndromes := make([]uint32, bitCount)
	index := make(map[uint32]int, bitCount)

	for bitPos := range bitCount {
		syndromes[bitPos] = singleBitSyndrome(frameBytes, bitPos)

		if existing, collision := index[syndromes[bitPos]]; collision {
			panic(syndromeCollisionMsg(frameBytes, bitPos, existing, syndromes[bitPos]))
		}

		index[syndromes[bitPos]] = bitPos
	}

	return errorTable{syndromes: syndromes, index: index}
}

// singleBitSyndrome returns CRC24 of an all-zero frame with bit
// `bitPos` set. Bit indexing is MSB-first within each byte, so
// bit 0 is the high bit of byte 0 — matching the wire-order
// numbering Mode S documentation uses.
func singleBitSyndrome(frameBytes, bitPos int) uint32 {
	frame := make([]byte, frameBytes)
	frame[bitPos/BitsPerByte] = bitMaskMSBFirst(bitPos)

	return CRC24(frame)
}

// bitMaskMSBFirst returns the byte mask that selects bit `bitPos`
// of a Mode S frame: bit 0 → 0x80, bit 7 → 0x01, bit 8 → 0x80, etc.
func bitMaskMSBFirst(bitPos int) byte {
	return 1 << (BitsPerByte - 1 - bitPos%BitsPerByte)
}

// syndromeCollisionMsg builds a programmer-error message for the
// init-time collision panic. Hoisted so the panic site stays a
// one-liner.
func syndromeCollisionMsg(frameBytes, newPos, existingPos int, syndrome uint32) string {
	return fmt.Sprintf(
		"demod: single-bit syndrome collision in %d-byte frame: "+
			"bit %d and bit %d both produce syndrome %#06x — generator polynomial "+
			"0xFFF409 is not primitive over this frame length",
		frameBytes, newPos, existingPos, syndrome)
}

// CorrectSingleBitError attempts to recover a single-bit
// transmission error in `frame`. The caller supplies the address-
// parity overlay it expects on a clean frame (`expectedSyndrome`):
// the broadcasting / addressed ICAO for DF 17/18 / DF 4/5/20/21,
// the interrogator ID for DF 11, or zero for DF 11 unsolicited
// replies.
//
// Returns:
//
//   - (corrected, bitPos, true): a single-bit error at `bitPos`
//     produces a frame whose CRC matches expectedSyndrome. The
//     returned slice is a fresh copy of frame with that bit
//     flipped; the caller can keep it.
//   - (nil, -1, false): the residual does not correspond to any
//     single-bit error. Either the frame is clean (caller should
//     accept it without correction) or it has a multi-bit error
//     (caller should reject it). CorrectSingleBitError does not
//     distinguish the two — the caller can by computing CRC24
//     against expectedSyndrome before calling.
//
// Frames whose length is neither ShortFrameBytes nor
// LongFrameBytes are unsupported and return (nil, -1, false).
func CorrectSingleBitError(frame []byte, expectedSyndrome uint32) ([]byte, int, bool) {
	var table errorTable

	switch len(frame) {
	case ShortFrameBytes:
		table = shortFrameErrorTable
	case LongFrameBytes:
		table = longFrameErrorTable
	default:
		return nil, -1, false
	}

	residual := CRC24(frame) ^ expectedSyndrome

	bitPos, found := table.index[residual]
	if !found {
		return nil, -1, false
	}

	corrected := make([]byte, len(frame))
	copy(corrected, frame)
	corrected[bitPos/BitsPerByte] ^= bitMaskMSBFirst(bitPos)

	return corrected, bitPos, true
}
