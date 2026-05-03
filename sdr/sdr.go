package sdr

import (
	"context"
	"errors"
	"fmt"
)

// ErrUnsupportedPlatform reports that this build target has no USB backend.
// Linux is the only platform that ships a real implementation; darwin and
// other operating systems are buildable for editing/CI but cannot open a
// dongle. We return a typed sentinel rather than a string so callers can
// branch on it with errors.Is in cross-platform integration code.
var ErrUnsupportedPlatform = errors.New(
	"demod1090/sdr: USB backend is not implemented on this platform " +
		"(Linux is the only deploy target; on darwin use file replay or " +
		"run demod1090 inside a Linux container with /dev/bus/usb mounted)",
)

// ErrNoDevice reports that no RTL-SDR dongle was found at the requested
// device index. The Linux backend matches dongles by USB VID:PID against
// a known-good list (see sysfs.go); unknown clones must be added there
// before they will enumerate.
var ErrNoDevice = errors.New("demod1090/sdr: no RTL-SDR device found")

// Option configures the Receiver returned by Open. Configuration is set
// only at Open time; there are deliberately no setter methods on Receiver
// so that the open device's parameters cannot drift mid-stream.
type Option func(*config)

// config holds the resolved option values that Open hands to the backend.
// It is unexported because callers should never construct a Receiver
// without going through Open.
type config struct {
	centerFreqHz uint32
	sampleRateHz uint32
	gainTenthsDB int
	deviceIndex  int
}

func defaultConfig() config {
	return config{
		centerFreqHz: DefaultCenterFreqHz,
		sampleRateHz: DefaultSampleRateHz,
		gainTenthsDB: GainAGC,
		deviceIndex:  0,
	}
}

// WithCenterFreq overrides the centre frequency. The default targets
// 1090 MHz Mode S Extended Squitter; override only when reusing this
// receiver for other narrowband RF tasks.
func WithCenterFreq(hz uint32) Option {
	return func(c *config) { c.centerFreqHz = hz }
}

// WithSampleRate overrides the sample rate. The default of 2.4 MS/s gives
// 2.4 samples per Mode S bit, matching FlightAware dump1090. Lower rates
// reduce CPU but also degrade preamble selectivity and frame yield.
func WithSampleRate(hz uint32) Option {
	return func(c *config) { c.sampleRateHz = hz }
}

// WithGain pins the tuner gain in tenths of a dB. Pass GainAGC to delegate
// to the tuner's automatic gain control. Real R860 dongles snap to a
// discrete gain ladder; values between steps are quantised by the tuner.
func WithGain(tenthsDB int) Option {
	return func(c *config) { c.gainTenthsDB = tenthsDB }
}

// WithDevice selects a receiver by zero-based enumeration index. The order
// is the sysfs directory listing, which is stable per boot but not across
// reboots — pin by serial number once the EEPROM reader lands.
func WithDevice(index int) Option {
	return func(c *config) { c.deviceIndex = index }
}

// Receiver represents an open RTL-SDR device. Read is single-producer:
// USB bulk endpoints serialise transfers, so a Receiver must not be
// shared between goroutines for reading. Close is safe to call from any
// goroutine and is idempotent.
type Receiver struct {
	cfg     config
	backend backend
}

// backend is the OS-specific transport. usbfs_linux.go provides the real
// implementation; usbfs_other.go returns ErrUnsupportedPlatform from
// openBackend so that go test ./... still works on darwin dev hosts.
type backend interface {
	Read(ctx context.Context, p []byte) (int, error)
	Close() error
}

// Open enumerates RTL-SDR devices and opens the one at the configured
// index. The returned Receiver has a claimed USB interface and a
// chip-initialised demodulator. Tuning to a centre frequency requires
// a Tuner; bulk reads land once the URB ring is in place. Always
// Close the Receiver when done.
func Open(opts ...Option) (*Receiver, error) {
	cfg := defaultConfig()
	for _, opt := range opts {
		opt(&cfg)
	}

	b, err := openBackend(cfg)
	if err != nil {
		return nil, err
	}

	return &Receiver{cfg: cfg, backend: b}, nil
}

// Read fills p with interleaved unsigned 8-bit IQ samples
// (I, Q, I, Q, ...) and returns the number of bytes written. The buffer
// length determines USB transfer pacing; values between 16 KiB and 256
// KiB match the URB sizes used by librtlsdr and dump1090.
func (r *Receiver) Read(ctx context.Context, p []byte) (int, error) {
	n, err := r.backend.Read(ctx, p)
	if err != nil {
		return n, fmt.Errorf("sdr: read: %w", err)
	}

	return n, nil
}

// Close releases the USB interface and closes the device handle.
// Subsequent calls return the first close's error.
func (r *Receiver) Close() error {
	if err := r.backend.Close(); err != nil {
		return fmt.Errorf("sdr: close: %w", err)
	}

	return nil
}
