package sdr

import "fmt"

// --- I2C control values ---
//
// regDemodSoftReset (page 1, addr 0x01) shares duty across three
// distinct chip operations — soft reset, baseline state, and the
// I2C repeater bridge. The init flow uses softResetAsserted /
// softResetReleased; the tuner path uses these two:
//
//	bit 4 = baseline (must stay set)
//	bit 3 = I2C repeater enable — when set, control transfers
//	         addressed to chipBlockI2C reach the tuner over the
//	         chip's I2C bus; when clear, they're ignored.
//
// Tuner code typically pulses the repeater on, talks, and pulses
// it off again to keep the bus quiet during demod activity.
const (
	i2cRepeaterEnabled  uint8 = 0x18
	i2cRepeaterDisabled uint8 = 0x10
)

// Compile-time assertion that rtl2832u still satisfies i2cTransport.
// If a future refactor breaks the contract, the build fails here
// rather than at the tuner-construction site.
var _ i2cTransport = (*rtl2832u)(nil)

// enableI2CRepeater opens the chip's I2C bridge to the tuner.
// Control transfers addressed to chipBlockI2C are forwarded to the
// tuner's I2C address while the bridge is open. Pair with
// disableI2CRepeater after a batch of tuner ops.
func (r *rtl2832u) enableI2CRepeater() error {
	if err := r.demodWriteByte(demodPage1, regDemodSoftReset, i2cRepeaterEnabled); err != nil {
		return fmt.Errorf("rtl2832u: enable i2c repeater: %w", err)
	}

	return nil
}

// disableI2CRepeater closes the chip's I2C bridge. Subsequent
// chipBlockI2C transfers are silently dropped, so accidental tuner
// reads during demod activity can't corrupt anything.
func (r *rtl2832u) disableI2CRepeater() error {
	if err := r.demodWriteByte(demodPage1, regDemodSoftReset, i2cRepeaterDisabled); err != nil {
		return fmt.Errorf("rtl2832u: disable i2c repeater: %w", err)
	}

	return nil
}

// i2cWrite sends data to the I2C device at addr via the chip's
// repeater. Caller must hold the repeater open (setI2CRepeater(true)
// before, false after) — i2cWrite does not toggle on its own
// because most tuner operations bundle multiple writes between a
// single open/close pair to minimise repeater chatter.
//
// On the wire: bmRequestType vendor-OUT, wValue=addr, wIndex=block
// chipBlockI2C with the WRITE flag, payload=data.
func (r *rtl2832u) i2cWrite(addr uint8, data []byte) error {
	_, err := r.ctrl.controlOut(0, uint16(addr),
		encodeBlockIndex(chipBlockI2C, chipDirWrite), data)
	if err != nil {
		return fmt.Errorf("rtl2832u: i2c write addr=%#x len=%d: %w", addr, len(data), err)
	}

	return nil
}

// i2cRead reads len(dst) bytes from the I2C device at addr via the
// chip's repeater. The kernel's USB stack returns the actual byte
// count; we treat anything short of len(dst) as an error so the
// caller doesn't silently get partial data.
func (r *rtl2832u) i2cRead(addr uint8, dst []byte) error {
	count, err := r.ctrl.controlIn(0, uint16(addr),
		encodeBlockIndex(chipBlockI2C, chipDirRead), dst)
	if err != nil {
		return fmt.Errorf("rtl2832u: i2c read addr=%#x len=%d: %w", addr, len(dst), err)
	}

	if count != len(dst) {
		return fmt.Errorf("rtl2832u: i2c read addr=%#x: %w (got %d, want %d)",
			addr, errShortRead, count, len(dst))
	}

	return nil
}

// i2cWriteRegister writes a single register on the I2C device:
// `addr` is the device's 7-bit I2C address, `reg` is the on-device
// register pointer, `val` is the byte to write. The chip's I2C
// engine sends both bytes as one transaction.
func (r *rtl2832u) i2cWriteRegister(addr, reg, val uint8) error {
	return r.i2cWrite(addr, []byte{reg, val})
}

// i2cReadRegister reads a single register on the I2C device: it
// first writes the register pointer (a one-byte transfer to set
// the device's read cursor), then reads one byte back.
//
// Two transfers are required because I2C bus reads do not carry
// the register address — the device stays at whichever pointer was
// last set by a write.
func (r *rtl2832u) i2cReadRegister(addr, reg uint8) (uint8, error) {
	if err := r.i2cWrite(addr, []byte{reg}); err != nil {
		return 0, err
	}

	var buf [1]byte
	if err := r.i2cRead(addr, buf[:]); err != nil {
		return 0, err
	}

	return buf[0], nil
}
