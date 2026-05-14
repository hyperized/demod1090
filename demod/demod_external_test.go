package demod_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/hyperized/demod1090/demod"
)

// TestCRC24CanonicalReferenceFrames anchors the implementation
// against authoritative published Mode S frames. Each plain-CRC
// (DF 11 unsolicited / DF 17 / DF 18) frame must produce
// residual 0; address-overlay frames produce the addressed
// aircraft's ICAO. Sourced from Junzi Sun's "1090 MHz Riddle"
// textbook and the pyModeS test corpus (same author). A failure
// here means the polynomial, bit ordering, or feedback form
// regressed.
//
// External (black-box) by design: this is the public CRC24 contract
// verified against an external corpus, so the test belongs outside
// the package boundary.
func TestCRC24CanonicalReferenceFrames(t *testing.T) {
	t.Parallel()

	cases := []struct {
		hexFrame     string
		wantResidual uint32
		source       string
	}{
		// DF 17 plain CRC — all should have residual 0.
		{"8D4840D6202CC371C32CE0576098", 0, "JS-§4.1 KLM1023"},
		{"8D406B902015A678D4D220AA4BDA", 0, "JS-§9.1 EZY85MH (residual=0 worked example)"},
		{"8C4841753A9A153237AEF0F275BE", 0, "JS Schiphol surface (DF 17 TC 7)"},
		{"8D40058B58C901375147EFD09357", 0, "JS Luxembourg even half"},
		{"8D40058B58C904A87F402D3B8C59", 0, "JS Luxembourg odd half"},
		{"8D06A15358BF17FF7D4A84B47B95", 0, "JS high-lat/lon edge"},
		{"8D485020994409940838175B284F", 0, "JS real-flight velocity 1"},
		{"8DA05F219B06B6AF189400CBC33F", 0, "JS real-flight velocity 2"},
		{"8DA2C1B6E112B600000000760759", 0, "pyModeS TC 28 emergency"},
		{"8DA05629EA21485CBF3F8CADAEEB", 0, "pyModeS TC 29 target state"},

		// DF 18 plain CRC (CF=0/1/6 broadcasts).
		{"903a23ff426a4e65f7487a775d17", 0, "pyModeS DF 18 surface (Toulouse)"},
		{"903a33ff40100858d34ff3cce976", 0, "pyModeS DF 18 surface BDS06"},
	}

	for _, fixture := range cases {
		t.Run(fixture.source, func(t *testing.T) {
			t.Parallel()

			frame, err := hex.DecodeString(strings.ToUpper(fixture.hexFrame))
			if err != nil {
				t.Fatalf("hex.DecodeString(%q): %v", fixture.hexFrame, err)
			}

			got := demod.CRC24(frame)
			if got != fixture.wantResidual {
				t.Errorf(
					"CRC24(%s) = %#06x, want %#06x — polynomial / bit-order regression?",
					strings.ToUpper(fixture.hexFrame), got, fixture.wantResidual,
				)
			}
		})
	}
}

// TestProcessNilInputReturnsNoFrames pins the public Process
// contract on the empty-input boundary: nil IQ → no frames, no
// panic. The internal suite exercises noise, frame round-trips,
// truncation, and buffer reuse; this external test exists to keep
// the no-input case visible from outside the package.
func TestProcessNilInputReturnsNoFrames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		samples []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
	}

	for _, fixture := range tests {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()

			if frames := demod.New().Process(fixture.samples); len(frames) != 0 {
				t.Errorf("Process(%s) returned %d frames, want 0", fixture.name, len(frames))
			}
		})
	}
}

// TestFindPreamblesBlackBoxRejectsFlatBuffers locks in the public
// contract on the failure side: short buffers, nil buffers, and
// flat buffers all return no hits. The internal preamble suite
// covers the positive-detection cases (which need access to
// internal pulse-index tables to synth a clean pattern).
func TestFindPreamblesBlackBoxRejectsFlatBuffers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		mag  []uint16
	}{
		{"nil", nil},
		{"empty", []uint16{}},
		{"too-short", make([]uint16, 4)},
		{"flat-low", flatMag(64, 1_000)},
		{"flat-high", flatMag(64, 50_000)},
	}

	for _, fixture := range tests {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()

			if hits := demod.FindPreambles(fixture.mag); len(hits) != 0 {
				t.Errorf("FindPreambles(%s) hits = %v, want empty", fixture.name, hits)
			}

			if hits := demod.FindPreamblesPermissive(fixture.mag); len(hits) != 0 {
				t.Errorf("FindPreamblesPermissive(%s) hits = %v, want empty", fixture.name, hits)
			}
		})
	}
}

// flatMag returns a magnitude slice of size n filled with val.
// Used to build degenerate inputs for preamble-detection tests
// without reaching into the package's internal pulse-index tables.
func flatMag(size int, val uint16) []uint16 {
	mag := make([]uint16, size)
	for idx := range mag {
		mag[idx] = val
	}

	return mag
}

// FuzzCRC24 feeds arbitrary byte slices to CRC24 and asserts the
// fundamental invariants: it never panics, the result fits in 24
// bits, and the append/verify round-trip cancels parity exactly.
// The latter is the property every receiver relies on — any input
// X must satisfy CRC24(X || AppendCRC24-parity(X)) == 0.
func FuzzCRC24(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x00})
	f.Add([]byte{0x8D, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82, 0xD6, 0x90, 0xC8, 0xAC})
	f.Add(make([]byte, 14))

	f.Fuzz(func(t *testing.T, data []byte) {
		const crc24Max uint32 = 0xFFFFFF

		got := demod.CRC24(data)
		if got > crc24Max {
			t.Fatalf("CRC24(%x) = %#x, exceeds 24-bit ceiling %#x", data, got, crc24Max)
		}

		framed := demod.AppendCRC24(data)
		if residual := demod.CRC24(framed); residual != 0 {
			t.Fatalf("CRC24(append(X, CRC24(X))) = %#x, want 0", residual)
		}
	})
}
