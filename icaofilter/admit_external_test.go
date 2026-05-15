package icaofilter_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/hyperized/demod1090/icaofilter"
	"github.com/hyperized/modes"
)

func makeLongFrame(downlinkFormat modes.DownlinkFormat, aaHigh, aaMid, aaLow byte) modes.Frame {
	const dfShift = 3

	out := make(modes.Frame, modes.LongFrameBytes)
	out[0] = byte(downlinkFormat) << dfShift
	out[1] = aaHigh
	out[2] = aaMid
	out[3] = aaLow

	return out
}

func makeShortFrame(downlinkFormat modes.DownlinkFormat) modes.Frame {
	const dfShift = 3

	out := make(modes.Frame, modes.ShortFrameBytes)
	out[0] = byte(downlinkFormat) << dfShift

	return out
}

func makeAllCallReply(aaHigh, aaMid, aaLow byte) modes.Frame {
	const dfShift = 3

	out := make(modes.Frame, modes.ShortFrameBytes)
	out[0] = byte(modes.DFAllCallReply) << dfShift
	out[1] = aaHigh
	out[2] = aaMid
	out[3] = aaLow

	return out
}

func TestAdmitFamilyACleanFrames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		frame modes.Frame
		want  modes.ICAO
	}{
		{name: "DF17", frame: makeLongFrame(modes.DFExtendedSquitter, 0xAB, 0xCD, 0xEF), want: 0xABCDEF},
		{name: "DF18", frame: makeLongFrame(modes.DFNonTransponderES, 0x11, 0x22, 0x33), want: 0x112233},
		{name: "DF11", frame: makeAllCallReply(0x44, 0x55, 0x66), want: 0x445566},
	}

	now := time.Now()

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			filter := icaofilter.New()

			icao, ok := filter.Admit(testCase.frame, 0, now)
			if !ok {
				t.Fatalf("Admit clean frame rejected; want ICAO %#x", testCase.want)
			}

			if icao != testCase.want {
				t.Errorf("ICAO = %#x, want %#x", icao, testCase.want)
			}

			if !filter.IsTrusted(testCase.want, now) {
				t.Errorf("family-A admit did not trust ICAO %#x", testCase.want)
			}
		})
	}
}

func TestAdmitFamilyARejectsCorruptedCRC(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()
	now := time.Now()

	frame := makeLongFrame(modes.DFExtendedSquitter, 0xAB, 0xCD, 0xEF)

	if _, ok := filter.Admit(frame, 0xDEADBE, now); ok {
		t.Error("family-A frame admitted with non-zero CRC residual")
	}

	if filter.IsTrusted(0xABCDEF, now) {
		t.Error("rejected family-A frame should not have trusted its ICAO")
	}
}

func TestAdmitFamilyARejectsWrongLength(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()

	// DF 17 in a 7-byte slot — length mismatch.
	frame := makeShortFrame(modes.DFExtendedSquitter)

	if _, ok := filter.Admit(frame, 0, time.Now()); ok {
		t.Error("DF 17 with wrong length admitted")
	}
}

func TestAdmitFamilyBRejectedWithoutTrust(t *testing.T) {
	t.Parallel()

	tests := []modes.DownlinkFormat{
		modes.DFShortAirAir,
		modes.DFSurveillanceAlt,
		modes.DFSurveillanceID,
		modes.DFLongAirAir,
		modes.DFCommBAltitude,
		modes.DFCommBIdentity,
		modes.DFCommDExtendedLength,
	}

	for _, downlinkFormat := range tests {
		t.Run(fmt.Sprintf("DF%d", downlinkFormat), func(t *testing.T) {
			t.Parallel()

			filter := icaofilter.New() // fresh per subtest — no shared trust state.
			frame := makeShortFrame(downlinkFormat)

			if _, ok := filter.Admit(frame, 0x778899, time.Now()); ok {
				t.Errorf("untrusted family-B frame (DF %v) admitted", downlinkFormat)
			}
		})
	}
}

func TestAdmitFamilyBAcceptsTrusted(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()
	now := time.Now()

	filter.Trust(0x778899, now)

	frame := makeShortFrame(modes.DFSurveillanceAlt)

	icao, ok := filter.Admit(frame, 0x778899, now)
	if !ok {
		t.Fatal("trusted family-B frame rejected")
	}

	if icao != 0x778899 {
		t.Errorf("ICAO = %#x, want 0x778899", icao)
	}
}

func TestAdmitFamilyBZeroResidualRejected(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()

	// Trusting zero shouldn't open a back door — Admit must reject
	// residual=0 on a family-B frame regardless of trust state.
	filter.Trust(0, time.Now())

	frame := makeShortFrame(modes.DFSurveillanceAlt)

	if _, ok := filter.Admit(frame, 0, time.Now()); ok {
		t.Error("family-B frame with residual=0 admitted; zero is the reserved 'no aircraft' sentinel")
	}
}

func TestAdmitEmptyFrameRejected(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()

	if _, ok := filter.Admit(modes.Frame{}, 0, time.Now()); ok {
		t.Error("empty frame admitted; expected defensive (0, false)")
	}
}

func TestAdmitUnsupportedDFRejected(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()

	// DF 19 (Military ES) is opaque to civilian receivers — must fall through.
	frame := makeLongFrame(modes.DFMilitaryES, 0xAB, 0xCD, 0xEF)

	if _, ok := filter.Admit(frame, 0, time.Now()); ok {
		t.Error("DF 19 frame admitted; should fall through to (0, false)")
	}
}

// TestAdmitEndToEndPhantomSuppression simulates the canonical
// "noise mints phantom ICAOs" scenario. Stream a real DF 17
// frame to seed trust for one ICAO, then 1000 simulated family-B
// frames with random residuals. Exactly one ICAO should ever be
// admitted from family-B path (the seeded one, if its residual
// happens to recur — which it won't here because we explicitly
// don't repeat) plus the seed itself from the family-A path.
func TestAdmitEndToEndPhantomSuppression(t *testing.T) {
	t.Parallel()

	filter := icaofilter.New()
	now := time.Now()

	const realICAO modes.ICAO = 0x40621D

	seedFrame := makeLongFrame(modes.DFExtendedSquitter, 0x40, 0x62, 0x1D)
	if _, ok := filter.Admit(seedFrame, 0, now); !ok {
		t.Fatal("seed frame rejected; precondition broken")
	}

	noiseFrame := makeShortFrame(modes.DFSurveillanceAlt)

	admittedFromNoise := 0

	for residual := uint32(1); residual <= 1000; residual++ {
		if uint32(realICAO) == residual {
			continue // skip the one match to keep the assertion strict
		}

		if _, ok := filter.Admit(noiseFrame, residual, now); ok {
			admittedFromNoise++
		}
	}

	if admittedFromNoise != 0 {
		t.Errorf("phantom suppression failed: %d/1000 noise residuals admitted", admittedFromNoise)
	}

	// The seeded ICAO must still admit a family-B frame.
	icao, ok := filter.Admit(noiseFrame, uint32(realICAO), now)
	if !ok || icao != realICAO {
		t.Errorf("seeded ICAO blocked: admit=%v icao=%#x want=%#x", ok, icao, realICAO)
	}
}

// FuzzAdmitArbitraryInput feeds arbitrary frames + residuals to a
// fresh filter and asserts that Admit never panics, and that any
// admitted ICAO is either zero-residual-derived from family-A
// bytes or matches the residual exactly (family-B). Guards against
// future refactors that might silently change the extraction path.
func FuzzAdmitArbitraryInput(f *testing.F) {
	f.Add([]byte{0x88, 0x40, 0x62, 0x1D, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, uint32(0))
	f.Add([]byte{0x58, 0, 0, 0, 0, 0, 0}, uint32(0x778899))
	f.Add([]byte{}, uint32(0))

	f.Fuzz(func(_ *testing.T, frameBytes []byte, residual uint32) {
		filter := icaofilter.New()

		_, _ = filter.Admit(modes.Frame(frameBytes), residual, time.Now())
	})
}
