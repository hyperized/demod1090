//go:build linux && integration

package sdr_test

import (
	"errors"
	"testing"

	"github.com/hyperized/demod1090/sdr"
)

// Integration tests live behind the `integration` build tag because
// they require a real RTL-SDR dongle plugged into the test host.
// Run them explicitly:
//
//	go test -tags=integration -run TestIntegration ./sdr
//
// CI does not run them — none of the runners have an SDR connected.

// TestIntegrationOpenCloseAtADSB exercises the full open path on
// real silicon: enumerate, claim, chip init, sample-rate program,
// tuner detect+init, centre-frequency lock, then close. Without
// bulk reads in place we cannot assert IQ flow yet; the test
// passes if every stage succeeds and Close returns cleanly.
//
// Failure modes a fresh checkout will hit before this passes:
//
//   - permission denied on /dev/bus/usb/* — install the udev rule
//     described in wrapOpenError;
//   - device busy — unbind the dvb_usb_rtl28xxu kernel driver via
//     /sys/bus/usb/drivers/dvb_usb_rtl28xxu/unbind;
//   - tuner not present — confirm the dongle ships an R820T/R860,
//     not an E4000 / FC0012 (some clones still do).
func TestIntegrationOpenCloseAtADSB(t *testing.T) {
	rcv, err := sdr.Open(
		sdr.WithCenterFreq(sdr.DefaultCenterFreqHz),
		sdr.WithSampleRate(sdr.DefaultSampleRateHz),
	)
	if err != nil {
		if errors.Is(err, sdr.ErrNoDevice) {
			t.Skip("no RTL-SDR detected on this host; integration test needs real hardware")
		}

		t.Fatalf("sdr.Open: %v", err)
	}

	if err := rcv.Close(); err != nil {
		t.Errorf("Receiver.Close: %v", err)
	}
}

// TestIntegrationOpenCloseRoundTrip retunes through several common
// SDR frequencies to exercise the full mux-band table. Skipped if
// no hardware is present.
func TestIntegrationOpenCloseRoundTrip(t *testing.T) {
	frequencies := []uint32{
		88_500_000,              // FM broadcast band
		137_100_000,             // NOAA / weather satellites
		446_000_000,             // PMR446
		sdr.DefaultCenterFreqHz, // ADS-B
	}

	for _, hz := range frequencies {
		rcv, err := sdr.Open(sdr.WithCenterFreq(hz))
		if err != nil {
			if errors.Is(err, sdr.ErrNoDevice) {
				t.Skip("no RTL-SDR detected on this host; integration test needs real hardware")
			}

			t.Fatalf("Open at %d Hz: %v", hz, err)
		}

		if err := rcv.Close(); err != nil {
			t.Errorf("Close after %d Hz: %v", hz, err)
		}
	}
}
