package sdr

import (
	"errors"
	"reflect"
	"testing"
)

// op kind names used by fakeI2C.ops. Hoisted to constants so
// goconst stays satisfied and so tests cannot drift on the
// spelling.
const (
	opEnable  = "enable"
	opDisable = "disable"
	opWrite   = "write"
	opRead    = "read"
)

// fakeI2C implements i2cTransport for tuner-side tests. It records
// every operation in order so assertions can verify the bracketed
// open / write / close discipline tuner code is supposed to follow.
type fakeI2C struct {
	ops []fakeI2COp

	// readResponses is a FIFO queue: the next i2cRead pops one and
	// copies its bytes into dst. Empty queue → empty response (the
	// caller's short-read handling kicks in).
	readResponses [][]byte

	// Per-operation error injection. A non-nil entry causes the
	// corresponding op to fail before any state is captured.
	enableErr  error
	disableErr error
	writeErr   error
	readErr    error
}

type fakeI2COp struct {
	kind string // "enable", "disable", "write", "read"
	addr uint8  // for write/read
	data []byte // for write: payload; for read: the bytes returned
}

func (f *fakeI2C) enableI2CRepeater() error {
	if f.enableErr != nil {
		return f.enableErr
	}

	f.ops = append(f.ops, fakeI2COp{kind: opEnable})

	return nil
}

func (f *fakeI2C) disableI2CRepeater() error {
	if f.disableErr != nil {
		return f.disableErr
	}

	f.ops = append(f.ops, fakeI2COp{kind: opDisable})

	return nil
}

func (f *fakeI2C) i2cWrite(addr uint8, data []byte) error {
	if f.writeErr != nil {
		return f.writeErr
	}

	f.ops = append(f.ops, fakeI2COp{kind: opWrite, addr: addr, data: append([]byte(nil), data...)})

	return nil
}

func (f *fakeI2C) i2cRead(addr uint8, dst []byte) error {
	if f.readErr != nil {
		return f.readErr
	}

	var resp []byte
	if len(f.readResponses) > 0 {
		resp = f.readResponses[0]
		f.readResponses = f.readResponses[1:]
	}

	count := copy(dst, resp)
	if count != len(dst) {
		// Caller handles short-read; mock just copies what it has.
		_ = count
	}

	f.ops = append(f.ops, fakeI2COp{kind: opRead, addr: addr, data: append([]byte(nil), dst...)})

	return nil
}

// chipIDOK + initFlush gives detect a passing reading. Since
// readRegister issues two ops (write pointer, read), the response
// queue needs one entry to feed the read.
func chipIDOK() *fakeI2C { return &fakeI2C{readResponses: [][]byte{{r860ChipIDValue}}} }

func TestNewR860DetectsAndInits(t *testing.T) {
	t.Parallel()

	bus := chipIDOK()

	tuner, err := NewR860(bus)
	if err != nil {
		t.Fatalf("NewR860: %v", err)
	}

	if tuner.Name() != "R860" {
		t.Errorf("Name = %q, want R860", tuner.Name())
	}

	// Expected I2C op sequence:
	// detect:
	//   enable, write [chipIDReg], read 1 byte, disable
	// init:
	//   enable, write [r860InitBaseReg, ...27 bytes], disable
	if got, want := len(bus.ops), 7; got != want {
		t.Fatalf("ops count = %d, want %d (detect 4 + init 3)", got, want)
	}

	wantKinds := []string{opEnable, opWrite, opRead, opDisable, opEnable, opWrite, opDisable}
	for i, kind := range wantKinds {
		if bus.ops[i].kind != kind {
			t.Errorf("ops[%d].kind = %q, want %q", i, bus.ops[i].kind, kind)
		}
	}

	// Detect's read-pointer write must be a single-byte transaction
	// addressing the chip-ID register.
	if got := bus.ops[1].data; !reflect.DeepEqual(got, []byte{r860ChipIDReg}) {
		t.Errorf("detect read-pointer payload = %#v, want [%#x]", got, r860ChipIDReg)
	}

	// Init writes the entire seed table prefixed by the start
	// register address.
	wantInit := append([]byte{r860InitBaseReg}, r860InitValues[:]...)
	if got := bus.ops[5].data; !reflect.DeepEqual(got, wantInit) {
		t.Errorf("init payload mismatch:\n got %#v\nwant %#v", got, wantInit)
	}
}

func TestNewR860RejectsWrongChipID(t *testing.T) {
	t.Parallel()

	bus := &fakeI2C{readResponses: [][]byte{{0xAA}}}

	_, err := NewR860(bus)
	if !errors.Is(err, ErrTunerNotPresent) {
		t.Fatalf("err = %v, want ErrTunerNotPresent", err)
	}

	// Detection still ran enable + write + read + disable, even on
	// the rejecting path (deferred close must always fire).
	if got, want := len(bus.ops), 4; got != want {
		t.Errorf("ops count = %d, want %d (enable + write + read + disable)", got, want)
	}

	if bus.ops[len(bus.ops)-1].kind != opDisable {
		t.Errorf("last op = %q, want %q (deferred close did not fire)",
			bus.ops[len(bus.ops)-1].kind, opDisable)
	}
}

func TestNewR860DetectReadFailureSurfaces(t *testing.T) {
	t.Parallel()

	bus := &fakeI2C{readErr: errFakeControlIn}

	if _, err := NewR860(bus); !errors.Is(err, errFakeControlIn) {
		t.Errorf("err = %v, want wrapping errFakeControlIn", err)
	}
}

func TestNewR860InitWriteFailureSurfaces(t *testing.T) {
	t.Parallel()

	// Detection succeeds (the chip-ID read works); the subsequent
	// init write fails.
	bus := chipIDOK()
	bus.writeErr = errFakeControlOut

	// We didn't fail the detect-time write because the writeErr
	// applies to ALL writes; rearrange: set writeErr only after
	// detect would have completed. Simpler: split into two probes.
	bus = &fakeI2C{
		readResponses: [][]byte{{r860ChipIDValue}},
	}

	tuner := &R860{i2c: bus}
	if err := tuner.detect(); err != nil {
		t.Fatalf("detect: %v", err)
	}

	bus.writeErr = errFakeControlOut

	err := tuner.init()
	if !errors.Is(err, errFakeControlOut) {
		t.Errorf("err = %v, want wrapping errFakeControlOut", err)
	}
}

func TestR860ShadowMatchesInit(t *testing.T) {
	t.Parallel()

	bus := chipIDOK()

	tuner, err := NewR860(bus)
	if err != nil {
		t.Fatalf("NewR860: %v", err)
	}

	// Every init register's shadow value should match what we
	// programmed; this is the source of truth for later
	// read-modify-write operations.
	for offset, want := range r860InitValues {
		addr := int(r860InitBaseReg) + offset
		if got := tuner.shadow[addr]; got != want {
			t.Errorf("shadow[%#x] = %#x, want %#x", addr, got, want)
		}
	}

	// Lower-five (read-only chip ID + status) shadow entries are
	// untouched and stay zero.
	for addr := range int(r860InitBaseReg) {
		if tuner.shadow[addr] != 0 {
			t.Errorf("shadow[%#x] = %#x, want 0 (read-only registers untouched)",
				addr, tuner.shadow[addr])
		}
	}
}

func TestR860SetFreqStubReturnsSentinel(t *testing.T) {
	t.Parallel()

	bus := chipIDOK()

	tuner, err := NewR860(bus)
	if err != nil {
		t.Fatalf("NewR860: %v", err)
	}

	if err := tuner.SetFreq(1_090_000_000); !errors.Is(err, errR860SetFreqNotImplemented) {
		t.Errorf("err = %v, want errR860SetFreqNotImplemented", err)
	}
}

func TestR860SatisfiesTunerInterface(t *testing.T) {
	t.Parallel()

	// Compile-time assertion via dynamic check; the var declaration
	// would force the test binary to fail to link, but checking via
	// a runtime cast surfaces the failure as a test diagnostic.
	bus := chipIDOK()

	tuner, err := NewR860(bus)
	if err != nil {
		t.Fatalf("NewR860: %v", err)
	}

	var _ Tuner = tuner
}

func TestR860WriteRegistersRangeCheck(t *testing.T) {
	t.Parallel()

	bus := chipIDOK()

	tuner, err := NewR860(bus)
	if err != nil {
		t.Fatalf("NewR860: %v", err)
	}

	// 0x1f + 2 bytes would walk past the register file end (0x20).
	err = tuner.writeRegisters(0x1f, []uint8{0xAA, 0xBB})
	if err == nil {
		t.Fatal("expected range error, got nil")
	}
}
