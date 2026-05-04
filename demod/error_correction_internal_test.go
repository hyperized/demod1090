package demod

import (
	"bytes"
	"strings"
	"testing"
)

// TestSyndromeTablesUniquenessProperty asserts the property the
// algorithm depends on: every single-bit-error position in a 56-
// or 112-bit frame produces a distinct non-zero CRC syndrome
// under generator polynomial 0xFFF409. A collision would silently
// mis-correct a frame at runtime, so we want this to scream
// loudly if the polynomial ever changes.
func TestSyndromeTablesUniquenessProperty(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		frameBits int
		table     errorTable
	}{
		{"short", ShortFrameBytes * BitsPerByte, shortFrameErrorTable},
		{"long", LongFrameBytes * BitsPerByte, longFrameErrorTable},
	}

	for _, tableCase := range cases {
		t.Run(tableCase.name, func(t *testing.T) {
			t.Parallel()

			if got := len(tableCase.table.index); got != tableCase.frameBits {
				t.Errorf("syndrome index size = %d, want %d (one entry per bit)",
					got, tableCase.frameBits)
			}

			seen := make(map[uint32]int, tableCase.frameBits)
			for bit, syndrome := range tableCase.table.syndromes {
				if syndrome == 0 {
					t.Errorf("bit %d: syndrome=0 — would mask 'no error'", bit)
				}

				if existing, dup := seen[syndrome]; dup {
					t.Errorf("collision: bit %d and bit %d both produce %#06x",
						bit, existing, syndrome)
				}

				seen[syndrome] = bit
			}
		})
	}
}

// TestCorrectSingleBitErrorRecoversInjectedFlip walks every bit
// position in both frame lengths, injects a single-bit error,
// and verifies the corrector recovers the original frame.
func TestCorrectSingleBitErrorRecoversInjectedFlip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		frameBytes int
	}{
		{"short", ShortFrameBytes},
		{"long", LongFrameBytes},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runRecoverFlipSweep(t, tc.frameBytes)
		})
	}
}

// runRecoverFlipSweep is the per-frame-length body of
// TestCorrectSingleBitErrorRecoversInjectedFlip. Hoisted out of
// the table loop to keep cognitive complexity below revive's
// threshold; the table runner stays a thin dispatcher.
func runRecoverFlipSweep(t *testing.T, frameBytes int) {
	t.Helper()

	body := make([]byte, frameBytes-CRCSize)
	for i := range body {
		body[i] = byte(0xa0 ^ i*7) //nolint:gosec // bit pattern; truncation to byte is intentional.
	}

	clean := AppendCRC24(body)
	if CRC24(clean) != 0 {
		t.Fatalf("test setup: clean frame residual = %#x, want 0", CRC24(clean))
	}

	for bit := range frameBytes * BitsPerByte {
		corrupt := bytes.Clone(clean)
		corrupt[bit/BitsPerByte] ^= bitMaskMSBFirst(bit)

		corrected, gotBit, ok := CorrectSingleBitError(corrupt, 0)
		if !ok {
			t.Fatalf("bit %d: ok=false, want true", bit)
		}

		if gotBit != bit {
			t.Errorf("bit %d: corrector returned bit %d", bit, gotBit)
		}

		if !bytes.Equal(corrected, clean) {
			t.Errorf("bit %d: corrected = %x, want %x", bit, corrected, clean)
		}
	}
}

// TestCorrectSingleBitErrorOnCleanFrameReturnsFalse checks the
// "frame already correct" path: the residual matches expected, so
// nothing to correct.
func TestCorrectSingleBitErrorOnCleanFrameReturnsFalse(t *testing.T) {
	t.Parallel()

	body := []byte{0b1000_1000, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	clean := AppendCRC24(body)

	corrected, bitPos, ok := CorrectSingleBitError(clean, 0)
	if ok {
		t.Errorf("ok = true (corrected to bit %d), want false on a clean frame", bitPos)
	}

	if corrected != nil {
		t.Errorf("corrected = %x, want nil on a clean frame", corrected)
	}

	if bitPos != -1 {
		t.Errorf("bitPos = %d, want -1 on a clean frame", bitPos)
	}
}

// TestCorrectSingleBitErrorMultiBitFails injects two errors and
// verifies the corrector reports failure rather than mis-fixing
// to a single-bit position whose syndrome happens to match.
func TestCorrectSingleBitErrorMultiBitFails(t *testing.T) {
	t.Parallel()

	body := []byte{0x88, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	clean := AppendCRC24(body)

	// Flip two arbitrary bits (3 and 75 — far apart, different bytes).
	corrupt := bytes.Clone(clean)
	corrupt[0/BitsPerByte] ^= bitMaskMSBFirst(3)
	corrupt[75/BitsPerByte] ^= bitMaskMSBFirst(75)

	corrected, _, ok := CorrectSingleBitError(corrupt, 0)
	if ok {
		// A two-bit XOR could in principle hit the same syndrome
		// as some single bit — that's the "false positive" the
		// algorithm cannot avoid. We verify here that the *specific*
		// pair we injected does not produce such a coincidence; if
		// this test ever flakes, pick a different pair.
		t.Errorf("multi-bit error produced ok=true (corrected = %x); "+
			"the injected pair {3, 75} masquerades as a single-bit error",
			corrected)
	}
}

func TestSyndromeCollisionMessage(t *testing.T) {
	t.Parallel()

	// The collision message is the user-facing diagnostic if the
	// generator polynomial ever stops being primitive over a
	// supported frame length. Verify it identifies the frame
	// length, both colliding bit positions, and the syndrome
	// value — that's the actionable triage information.
	got := syndromeCollisionMsg(14, 42, 7, 0xabcdef)

	for _, fragment := range []string{"14-byte frame", "bit 42", "bit 7", "0xabcdef"} {
		if !strings.Contains(got, fragment) {
			t.Errorf("collision message missing %q: %q", fragment, got)
		}
	}
}

func TestCorrectSingleBitErrorRejectsUnsupportedFrameLength(t *testing.T) {
	t.Parallel()

	// Mode S frames are 7 or 14 bytes; a 10-byte frame is not a
	// thing we should ever try to correct.
	bogus := make([]byte, 10)

	corrected, bitPos, ok := CorrectSingleBitError(bogus, 0)
	if ok || corrected != nil || bitPos != -1 {
		t.Errorf("unsupported length: got (%v, %d, %t), want (nil, -1, false)",
			corrected, bitPos, ok)
	}
}

func TestCorrectSingleBitErrorWithNonZeroExpectedSyndrome(t *testing.T) {
	t.Parallel()

	// DF 17/18 frames produce a non-zero CRC residual (the
	// receiver-side correlate of the ICAO address overlay). We
	// don't try to construct a frame whose residual is exactly a
	// chosen ICAO — that requires inverting the CRC, which we
	// don't need for testing the corrector. Instead we synthesise
	// a frame with arbitrary parity bytes, observe whatever
	// non-zero residual results, and use *that* value as the
	// "expectedSyndrome" the corrector should match against.
	body := []byte{0x88, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC}
	clean := append(append([]byte(nil), body...), 0x12, 0x34, 0x56)

	expectedSyndrome := CRC24(clean)
	if expectedSyndrome == 0 {
		t.Fatal("test setup needs a non-zero residual; got 0 (pick different parity bytes)")
	}

	const errorBit = 50

	corrupt := bytes.Clone(clean)
	corrupt[errorBit/BitsPerByte] ^= bitMaskMSBFirst(errorBit)

	corrected, gotBit, ok := CorrectSingleBitError(corrupt, expectedSyndrome)
	if !ok {
		t.Fatal("ok=false on a frame with non-zero expected syndrome; want true")
	}

	if gotBit != errorBit {
		t.Errorf("corrector flagged bit %d, want %d", gotBit, errorBit)
	}

	if !bytes.Equal(corrected, clean) {
		t.Errorf("corrected = %x, want %x", corrected, clean)
	}
}
