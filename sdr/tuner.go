package sdr

// Tuner is the front-end RF chip attached to the RTL2832U over its
// I2C bus. The interface stays minimal so adding implementations
// (R820T, R860, E4000, ...) is a single file.
//
// The chip driver calls Tuner during SetCenterFreq; tuner
// implementations talk back to the chip via the chip's I2C
// repeater. That plumbing lives in the tuner files themselves so
// the rtl2832u type stays unaware of which silicon it's tuning.
type Tuner interface {
	// Name returns a short human-readable identifier — "R820T",
	// "R860", "E4000". Used in log lines and error messages.
	Name() string

	// SetFreq retunes to the given centre frequency in Hz. The chip's
	// IF is normally Zero-IF (en_bbin=1 from Init), so the tuner is
	// programmed to mix the requested RF down to baseband. Range
	// and step depend on the implementation; most R820T-family
	// tuners cover roughly 24 MHz to 1.766 GHz.
	SetFreq(hz uint32) error
}

// i2cTransport is the minimum chip-side surface a Tuner needs. The
// rtl2832u satisfies it; tuner implementations and their tests are
// wired against this interface so the tuner side can be tested
// against a small mock without booting the full chip.
//
// enable/disable are split (rather than a single toggle taking
// bool) so call sites read like prose: enable, batch of ops,
// disable. Bundling minimises repeater chatter during demod
// activity.
type i2cTransport interface {
	enableI2CRepeater() error
	disableI2CRepeater() error
	i2cWrite(addr uint8, data []byte) error
	i2cRead(addr uint8, dst []byte) error
}
