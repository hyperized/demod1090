package sdr

import (
	"errors"
	"fmt"
)

// R820T / R860 primer
// ===================
//
// The R820T (and its rebranded successor the R820T2 / R860) is a
// silicon-tuned superheterodyne receiver chip from Rafael Micro.
// It is the front-end RF stage in most modern RTL-SDR dongles:
// roughly 28 MHz to 1.766 GHz, with on-chip LNA, mixer, IF filter,
// and PLL-driven local oscillator.
//
// The chip lives on the RTL2832U's I2C bus at 7-bit address 0x1a.
// It is not addressable from the host directly — every write or
// read passes through the demodulator's I2C repeater (see i2c.go).
//
// Why it's complicated
// --------------------
//   - No public datasheet. All knowledge of the register map comes
//     from osmocom's reverse-engineered driver. Bit semantics that
//     look arbitrary often are: we transcribe them and trust.
//   - Most registers are write-only. The chip exposes only its
//     ID and a few status bits via reads. Anything else needs a
//     shadow register array on the host to do read-modify-write
//     without losing state.
//   - Tuning is non-trivial. SetFreq is not a single register
//     write — it picks a VCO band, computes integer-N and a 16-bit
//     sigma-delta fractional, then writes ~7 PLL-related
//     registers in the right order. The PLL math lives separately
//     in tuner_r860_pll.go.
//
// What this driver does
// ---------------------
//   - Detects the chip by reading register 0x00, expecting 0x69
//     (the Rafael Micro family marker — same on R820T, R820T2,
//     R860, R828D).
//   - Initialises the chip with a 27-byte seed register table
//     (registers 0x05..0x1f) — the values Realtek's Windows DAB/FM
//     driver uses as a sane baseline.
//   - Tunes via SetFreq (PLL synthesis) and, when the band tables
//     land, configures the right RF/IF/LNA paths via setMux.
//
// Source for register map and init values: osmocom rtl-sdr's
// tuner_r82xx.c (BSD-2). Refresh by re-reading the upstream file:
// https://github.com/osmocom/rtl-sdr/blob/master/src/tuner_r82xx.c

// --- R860 / R820T silicon constants ---
//
// Pulled from osmocom librtlsdr's tuner_r82xx.c plus its header.
// Refresh via the URL above whenever the upstream driver changes.
const (
	// r860I2CAddr is the tuner's 7-bit I2C address. librtlsdr lists
	// it as 0x34 in 8-bit form (with the R/W bit); the chip's I2C
	// engine takes the 7-bit form, so we shift right by one once.
	r860I2CAddr uint8 = 0x1a

	// r860RegCount is the size of the tuner's register file
	// (addresses 0x00..0x1f). The lower five are read-only chip-ID
	// and status; the rest are programmable.
	r860RegCount = 0x20

	// r860ChipIDReg is the read-only register that returns
	// r860ChipIDValue on every Rafael Micro tuner. Reading the
	// expected value confirms the silicon is the family we know
	// how to drive.
	r860ChipIDReg   uint8 = 0x00
	r860ChipIDValue uint8 = 0x69

	// r860InitBaseReg is the lowest writable register. The init
	// seed table writes a contiguous block from here to register
	// 0x1f.
	r860InitBaseReg uint8 = 0x05
)

// r860InitWriteCount is the number of registers written during init
// (0x05..0x1f inclusive).
const r860InitWriteCount = 0x1f - int(r860InitBaseReg) + 1

// r860InitValues mirrors tuner_r82xx_init_array in osmocom
// librtlsdr's tuner_r82xx.c. Each entry programs the corresponding
// register starting at r860InitBaseReg.
//
// The bit-by-bit semantics aren't documented in any public datasheet,
// so the only safe way to refresh this is to re-read the upstream C
// source if it ever changes.
//
//nolint:gochecknoglobals // immutable register table.
var r860InitValues = [r860InitWriteCount]uint8{
	/* 0x05 */ 0x83,
	/* 0x06 */ 0x32,
	/* 0x07 */ 0x75,
	/* 0x08 */ 0xc0,
	/* 0x09 */ 0x40,
	/* 0x0a */ 0xd6,
	/* 0x0b */ 0x6c,
	/* 0x0c */ 0xf5,
	/* 0x0d */ 0x63,
	/* 0x0e */ 0x75,
	/* 0x0f */ 0x68,
	/* 0x10 */ 0x6c,
	/* 0x11 */ 0x83,
	/* 0x12 */ 0x80,
	/* 0x13 */ 0x00,
	/* 0x14 */ 0x0f,
	/* 0x15 */ 0x00,
	/* 0x16 */ 0xc0,
	/* 0x17 */ 0x30,
	/* 0x18 */ 0x48,
	/* 0x19 */ 0xcc,
	/* 0x1a */ 0x60,
	/* 0x1b */ 0x00,
	/* 0x1c */ 0x54,
	/* 0x1d */ 0xae,
	/* 0x1e */ 0x4a,
	/* 0x1f */ 0xc0,
}

// ErrTunerNotPresent is returned when detection at the R820T/R860
// I2C address either times out or yields a value that is not the
// expected Rafael Micro family marker. The error message names the
// dongle-identification commands so the user can confirm the
// hardware before suspecting a software bug.
var ErrTunerNotPresent = errors.New(
	"tuner: no Rafael Micro R820T/R860 detected on the chip's I2C bus " +
		"(run `lsusb -d 0bda:` and check the dongle's marketing material — " +
		"some clones ship E4000/FC0012 tuners, which need a different driver)",
)

// errR860SetFreqNotImplemented is the static placeholder while
// the PLL math lands in a follow-up.
var errR860SetFreqNotImplemented = errors.New(
	"r860: SetFreq is not yet implemented; the tuner is initialised but " +
		"cannot be retuned until the PLL synthesis path lands",
)

// errR860RegRangeOutOfBounds is the static sentinel for a writeRegisters
// call that would walk past the tuner's 32-byte register file. Reaching
// this is a programming error inside the driver — the I2C engine itself
// would silently wrap and clobber registers we do not own.
var errR860RegRangeOutOfBounds = errors.New("r860: register range exceeds device register file")

// R860 drives a Rafael Micro R820T / R820T2 / R860 tuner over the
// chip's I2C bridge. Construct one with NewR860 and pass it to
// rtl2832u.SetCenterFreq.
//
// The shadow register array caches every byte we have written so
// later read-modify-write operations (set_freq's PLL bit-banging
// in particular) can update individual bits without re-fetching
// state — most R860 registers are write-only on real silicon.
type R860 struct {
	i2c    i2cTransport
	shadow [r860RegCount]uint8
}

// NewR860 detects an R820T/R860 on the chip's I2C bus and writes
// the seed register table. The returned tuner is ready for SetFreq.
//
// We treat the entire detect+init flow as a single construction
// step so callers cannot end up holding a half-initialised tuner;
// any error rolls the whole operation back.
func NewR860(transport i2cTransport) (*R860, error) {
	tuner := &R860{i2c: transport}

	if err := tuner.detect(); err != nil {
		return nil, err
	}

	if err := tuner.init(); err != nil {
		return nil, err
	}

	return tuner, nil
}

// Name implements Tuner. The string is used in log lines and error
// messages, so it stays a stable, human-readable label rather than
// something derived from a chip-ID register.
func (*R860) Name() string { return "R860" }

// SetFreq implements Tuner. The PLL synthesis path lands in a
// follow-up; the placeholder error is wrapped as a static sentinel
// so callers can errors.Is against it.
func (*R860) SetFreq(_ uint32) error { return errR860SetFreqNotImplemented }

// detect verifies the tuner identifies as Rafael Micro silicon.
// Wraps the read in withRepeater so the chip's I2C bridge is open
// only for the time the read needs.
func (t *R860) detect() error {
	return t.withRepeater(func() error {
		got, err := t.readRegister(r860ChipIDReg)
		if err != nil {
			return err
		}

		if got != r860ChipIDValue {
			return fmt.Errorf("%w: register %#x = %#x, want %#x",
				ErrTunerNotPresent, r860ChipIDReg, got, r860ChipIDValue)
		}

		return nil
	})
}

// init writes the seed register table in a single I2C transaction.
// The R860's I2C engine auto-increments its register pointer, so
// one (reg-address, byte0..byteN) payload programs the entire
// 0x05..0x1f range at once.
func (t *R860) init() error {
	return t.withRepeater(func() error {
		return t.writeRegisters(r860InitBaseReg, r860InitValues[:])
	})
}

// withRepeater opens the chip's I2C bridge, runs body, and closes it
// again. Closing happens via defer so the bridge always shuts even
// if body panics; the deferred close error only surfaces if body
// otherwise succeeded.
func (t *R860) withRepeater(body func() error) (err error) {
	if openErr := t.i2c.enableI2CRepeater(); openErr != nil {
		return fmt.Errorf("r860: open I2C: %w", openErr)
	}

	defer func() {
		if closeErr := t.i2c.disableI2CRepeater(); err == nil && closeErr != nil {
			err = fmt.Errorf("r860: close I2C: %w", closeErr)
		}
	}()

	return body()
}

// readRegister fetches one byte from the tuner. I2C bus reads do
// not carry the register address, so we first write the pointer in
// a one-byte transaction, then read one byte back.
func (t *R860) readRegister(reg uint8) (uint8, error) {
	if err := t.i2c.i2cWrite(r860I2CAddr, []byte{reg}); err != nil {
		return 0, fmt.Errorf("r860: write read-pointer reg=%#x: %w", reg, err)
	}

	var buf [1]byte
	if err := t.i2c.i2cRead(r860I2CAddr, buf[:]); err != nil {
		return 0, fmt.Errorf("r860: read reg=%#x: %w", reg, err)
	}

	return buf[0], nil
}

// writeRegisters programs a contiguous range of registers in one
// I2C transaction. The R860's auto-increment register pointer makes
// this efficient: one bus transfer for the entire init seed table.
//
// The shadow copy is updated atomically with the wire write so the
// in-memory state matches what the silicon should hold; later
// read-modify-write ops rely on this.
func (t *R860) writeRegisters(start uint8, values []uint8) error {
	if int(start)+len(values) > r860RegCount {
		return fmt.Errorf("%w: start=%#x len=%d, file size %d",
			errR860RegRangeOutOfBounds, start, len(values), r860RegCount)
	}

	payload := make([]byte, 1+len(values))
	payload[0] = start
	copy(payload[1:], values)

	if err := t.i2c.i2cWrite(r860I2CAddr, payload); err != nil {
		return fmt.Errorf("r860: write %d regs starting at %#x: %w", len(values), start, err)
	}

	copy(t.shadow[int(start):int(start)+len(values)], values)

	return nil
}
