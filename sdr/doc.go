// Package sdr provides access to RTL-SDR hardware for IQ sample capture.
//
// The package exposes a Receiver that yields interleaved unsigned 8-bit IQ
// samples from an RTL2832U-based dongle with an R860 tuner. The Linux backend
// talks to the kernel usbfs interface directly; no librtlsdr or libusb is
// required, and no CGo is used on the deploy target.
//
// This package only handles radio access. Demodulation is the job of the
// sibling demod package.
package sdr

// DefaultCenterFreqHz is the ADS-B 1090 MHz Extended Squitter centre frequency.
const DefaultCenterFreqHz uint32 = 1_090_000_000

// DefaultSampleRateHz is the sample rate used by FlightAware dump1090. It
// gives 2.4 samples per bit at the 1 µs Mode S bit period.
const DefaultSampleRateHz uint32 = 2_400_000

// GainAGC is the sentinel value that selects automatic gain control instead
// of a fixed tuner gain.
const GainAGC int = -1
