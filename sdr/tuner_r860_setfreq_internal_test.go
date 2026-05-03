package sdr

import (
	"errors"
	"reflect"
	"testing"
)

// readVCOFineTuneOK returns the 5-byte response a passing
// SetFreq read needs. Wire byte at index 4 = 0x04, which
// bit-reverses to 0x20 — bits [5:4] = 0b10 = vcoFineTune of 2,
// matching r860VCOPowerRef so divNum is left as picked.
func readVCOFineTuneOK() []byte {
	return []byte{0x00, 0x00, 0x00, 0x00, 0x04}
}

// newR860ForSetFreq constructs a tuner that has already passed
// detect+init. The fake's read queue is seeded with the chip-ID
// response then a placeholder for SetFreq's own probe; the test
// drains both before asserting.
func newR860ForSetFreq(t *testing.T) (*R860, *fakeI2C) {
	t.Helper()

	bus := chipIDOK()

	tuner, err := NewR860(bus, r860TestXtalHz)
	if err != nil {
		t.Fatalf("NewR860: %v", err)
	}

	// Reset the captured ops so the SetFreq test sees a clean
	// timeline starting at the open-repeater call.
	bus.ops = nil

	return tuner, bus
}

func TestSetFreq1090MHzWires(t *testing.T) {
	t.Parallel()

	tuner, bus := newR860ForSetFreq(t)

	// SetFreq does its own 5-byte read for vcoFineTune; queue the
	// passing response.
	bus.readResponses = append(bus.readResponses, readVCOFineTuneOK())

	if err := tuner.SetFreq(1_090_000_000); err != nil {
		t.Fatalf("SetFreq: %v", err)
	}

	// Expected I2C op sequence. Repeater open, the autotune-slow
	// + vco-current preamble, the 5-byte fineTune probe, the PLL
	// settings written register-by-register, the autotune-fast
	// finalisation, repeater close.
	//
	// Shadow values come from r860InitValues at construction:
	//   0x10 = 0x6c, 0x12 = 0x80, 0x14 = 0x0f, 0x15 = 0x00,
	//   0x16 = 0xc0, 0x1a = 0x60. The masked-write helper computes
	//   the new full byte against those shadows.
	want := []fakeI2COp{
		{kind: opEnable},
		// autotune slow: shadow=0x60, mask=0x0c, value=0 → 0x60.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860Autotune, 0x60}},
		// VCO current: shadow=0x80, mask=0xe0, value=0x80 → 0x80.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860VCOCurrent, 0x80}},
		// fineTune probe: write read-pointer, then 5-byte read.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860ProbeStart}},
		// The mock captures bytes BEFORE readRegisters bit-reverses
		// them in place, so opRead sees the wire form (0x04 at
		// index 4 → bitrevs to 0x20 → vcoFineTune = 2).
		{kind: opRead, addr: r860I2CAddr, data: []byte{0x00, 0x00, 0x00, 0x00, 0x04}},
		// divNum=0 << 5: shadow=0x6c, mask=0xe0, value=0 → 0x0c.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860DivNum, 0x0c}},
		// ni=6, si=0 → full byte 0x06.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860NiSi, 0x06}},
		// pwSDM: sdm != 0 so value=0; shadow=0x80, mask=0x08 → 0x80.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860VCOCurrent, 0x80}},
		// SDM high = 0xD8 (full byte).
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860SDMHigh, 0xD8}},
		// SDM low = 0xE4 (full byte).
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860SDMLow, 0xE4}},
		// autotune fast: shadow=0x60, mask=0x08, value=0x08 → 0x68.
		{kind: opWrite, addr: r860I2CAddr, data: []byte{regR860Autotune, 0x68}},
		{kind: opDisable},
	}

	if !reflect.DeepEqual(bus.ops, want) {
		t.Errorf("ops:\n got %#v\nwant %#v", bus.ops, want)
	}
}

func TestSetFreqIntegerNTunesPwSDMBit(t *testing.T) {
	t.Parallel()

	// At an integer-N tuning point (sdm==0) the pwSDM bit must be
	// SET, not cleared. Pick rfHz so the residual is zero: a
	// frequency where rfHz * mixDiv is an exact multiple of 2*xtal.
	//
	// 2 * 28.8 MHz = 57.6 MHz. With mixDiv=2, rfHz must be a
	// multiple of 28.8 MHz (so vco = rfHz * 2 = N * 57.6 MHz). The
	// VCO must also fall in [1.77, 3.54) GHz, so N ∈ [31, 61].
	// Pick N=37 → vco = 2.1312 GHz → rfHz = 1.0656 GHz.
	const rfHz uint32 = 1_065_600_000

	tuner, bus := newR860ForSetFreq(t)
	bus.readResponses = append(bus.readResponses, readVCOFineTuneOK())

	if err := tuner.SetFreq(rfHz); err != nil {
		t.Fatalf("SetFreq: %v", err)
	}

	// Find the SECOND write to regR860VCOCurrent (the pwSDM toggle).
	// The first is the VCO-current preamble; the second carries the
	// pwSDM bit.
	var pwSDMByte uint8

	hits := 0

	for _, entry := range bus.ops {
		if entry.kind != opWrite || len(entry.data) != 2 || entry.data[0] != regR860VCOCurrent {
			continue
		}

		hits++
		if hits == 2 {
			pwSDMByte = entry.data[1]

			break
		}
	}

	if hits < 2 {
		t.Fatalf("expected two writes to regR860VCOCurrent, got %d", hits)
	}

	if pwSDMByte&maskR860PwSDM == 0 {
		t.Errorf("pwSDM toggle = %#x; bit %#x should be SET for integer-N tuning",
			pwSDMByte, maskR860PwSDM)
	}
}

func TestSetFreqRejectsOutOfRange(t *testing.T) {
	t.Parallel()

	tuner, bus := newR860ForSetFreq(t)
	bus.readResponses = append(bus.readResponses, readVCOFineTuneOK())

	if err := tuner.SetFreq(3_000_000_000); !errors.Is(err, errR860FreqOutOfRange) {
		t.Errorf("err = %v, want wrapping errR860FreqOutOfRange", err)
	}

	// The repeater must still be closed — withRepeater's defer
	// fires on every error path.
	if last := bus.ops[len(bus.ops)-1]; last.kind != opDisable {
		t.Errorf("last op = %q, want %q (deferred close did not fire)", last.kind, opDisable)
	}
}

func TestSetFreqWrapsControllerError(t *testing.T) {
	t.Parallel()

	tuner, bus := newR860ForSetFreq(t)
	bus.readResponses = append(bus.readResponses, readVCOFineTuneOK())
	bus.writeErr = errFakeControlOut

	if err := tuner.SetFreq(1_090_000_000); !errors.Is(err, errFakeControlOut) {
		t.Errorf("err = %v, want wrapping errFakeControlOut", err)
	}
}

func TestSetFreqShadowReflectsWrites(t *testing.T) {
	t.Parallel()

	tuner, bus := newR860ForSetFreq(t)
	bus.readResponses = append(bus.readResponses, readVCOFineTuneOK())

	if err := tuner.SetFreq(1_090_000_000); err != nil {
		t.Fatalf("SetFreq: %v", err)
	}

	// Spot-check the shadow values match the new computed bytes,
	// confirming writeRegister and writeRegisterMasked maintain
	// the in-memory mirror.
	checks := []struct {
		reg  uint8
		want uint8
	}{
		{regR860DivNum, 0x0c},
		{regR860NiSi, 0x06},
		{regR860SDMHigh, 0xD8},
		{regR860SDMLow, 0xE4},
		{regR860Autotune, 0x68},
	}

	for _, c := range checks {
		if got := tuner.shadow[c.reg]; got != c.want {
			t.Errorf("shadow[%#x] = %#x, want %#x", c.reg, got, c.want)
		}
	}
}

func TestR860BitRevRoundTrips(t *testing.T) {
	t.Parallel()

	for _, val := range []uint8{0x00, 0x69, 0x96, 0xff, 0x55, 0xAA, 0x12, 0x34} {
		if got := r860BitRev(r860BitRev(val)); got != val {
			t.Errorf("r860BitRev(r860BitRev(%#x)) = %#x, want %#x", val, got, val)
		}
	}
}

func TestR860BitRevKnownValues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   uint8
		want uint8
	}{
		{"chipID 0x69", 0x69, 0x96},
		{"all bits set", 0xff, 0xff},
		{"all bits clear", 0x00, 0x00},
		{"low nibble", 0x0f, 0xf0},
		{"high nibble", 0xf0, 0x0f},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			if got := r860BitRev(c.in); got != c.want {
				t.Errorf("r860BitRev(%#x) = %#x, want %#x", c.in, got, c.want)
			}
		})
	}
}
