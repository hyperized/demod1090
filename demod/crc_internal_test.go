package demod

import (
	"reflect"
	"testing"
)

func TestCRC24OfEmptyIsZero(t *testing.T) {
	t.Parallel()

	if got := CRC24(nil); got != 0 {
		t.Errorf("CRC24(nil) = %#x, want 0", got)
	}

	if got := CRC24([]byte{}); got != 0 {
		t.Errorf("CRC24([]) = %#x, want 0", got)
	}
}

func TestCRC24OfAllZerosIsZero(t *testing.T) {
	t.Parallel()

	// A run of zero bytes feeds zero into the shift register at
	// every step; the running remainder stays zero throughout.
	if got := CRC24(make([]byte, 14)); got != 0 {
		t.Errorf("CRC24(zeros, 14) = %#x, want 0", got)
	}
}

func TestCRC24RoundTripCancelsParity(t *testing.T) {
	t.Parallel()

	// The defining property of an attached CRC: appending the
	// computed CRC bytes to the message and re-running CRC over
	// the whole thing yields zero. Verifies AppendCRC24 stays
	// consistent with CRC24's bit ordering.
	tests := [][]byte{
		// DF 17 extended squitter shape (11-byte message, no parity).
		{0x8D, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC},
		// DF 11 all-call shape (4-byte message, no parity).
		{0x5D, 0xAB, 0xCD, 0xEF},
		// Single byte.
		{0x01},
		// All bits set in a 7-byte short frame.
		{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
	}

	for idx, msg := range tests {
		framed := AppendCRC24(msg)
		if got := CRC24(framed); got != 0 {
			t.Errorf("test %d: CRC24(msg||CRC) = %#x, want 0", idx, got)
		}

		if len(framed) != len(msg)+CRCSize {
			t.Errorf("test %d: framed len = %d, want %d", idx, len(framed), len(msg)+CRCSize)
		}
	}
}

// TestCRC24SingleBitChange checks every single-bit corruption of
// a known good frame produces a non-zero CRC. This is the basic
// guarantee a CRC must hold to be useful for error detection.
func TestCRC24SingleBitChange(t *testing.T) {
	t.Parallel()

	good := AppendCRC24([]byte{0x8D, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC})

	if CRC24(good) != 0 {
		t.Fatal("baseline frame must have zero residual CRC")
	}

	for byteIdx := range good {
		for bitIdx := range BitsPerByte {
			corrupted := make([]byte, len(good))
			copy(corrupted, good)

			corrupted[byteIdx] ^= 1 << bitIdx

			if CRC24(corrupted) == 0 {
				t.Errorf("corruption at byte %d bit %d kept residual zero — CRC failed to detect",
					byteIdx, bitIdx)
			}
		}
	}
}

func TestAppendCRC24ParityBytesMatchCRC24(t *testing.T) {
	t.Parallel()

	msg := []byte{0xCA, 0xFE, 0xBA, 0xBE}

	checksum := CRC24(msg)
	framed := AppendCRC24(msg)

	wantParity := []byte{
		byte((checksum >> 16) & 0xff),
		byte((checksum >> 8) & 0xff),
		byte(checksum & 0xff),
	}

	if !reflect.DeepEqual(framed[len(msg):], wantParity) {
		t.Errorf("parity bytes = %#v, want %#v", framed[len(msg):], wantParity)
	}
}
