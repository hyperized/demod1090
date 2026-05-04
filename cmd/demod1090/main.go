// Command demod1090 reads IQ samples from an RTL-SDR dongle,
// demodulates 1090 MHz Mode S frames, and emits them on stdout.
//
// Default output is one hex-encoded frame per line. With --beast,
// frames go out in Mode-S Beast binary format suitable for piping
// into dump1090 / readsb / tar1090 ecosystems.
//
// Ctrl-C (or SIGTERM) shuts the receiver down cleanly: the
// streaming goroutine drains its in-flight URBs before the device
// handle is released.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/hyperized/demod1090/beast"
	"github.com/hyperized/demod1090/demod"
	"github.com/hyperized/demod1090/sdr"
)

// readChunkSize is the IQ read chunk: 32 KiB matches one URB-ring
// iteration on the linux backend, so each Process call sees the
// freshest data without coalescing across kernel boundaries.
const readChunkSize = 32 * 1024

// version is overridden at link time with -ldflags "-X main.version=...".
var version = "0.0.0-dev"

// config holds the parsed CLI flags. Pulling them into a struct
// keeps run() tractable and lets parseConfig be tested in
// isolation without spinning up a flag parser per test case.
type config struct {
	showVersion  bool
	centerFreqHz uint32
	sampleRateHz uint32
	deviceIndex  int
	gainTenthsDB int
	beastOutput  bool
}

// parseConfig wires the Go flag package to a config. Returns the
// parsed config plus any flag.Parse error (caller maps to exit
// code 2 — the conventional "usage" exit).
func parseConfig(args []string, stderr io.Writer) (config, error) {
	var cfg config

	flagSet := flag.NewFlagSet("demod1090", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	var (
		center uint64
		rate   uint64
	)

	flagSet.BoolVar(&cfg.showVersion, "version", false, "print version and exit")
	flagSet.Uint64Var(&center, "center-freq", uint64(sdr.DefaultCenterFreqHz), "centre frequency in Hz")
	flagSet.Uint64Var(&rate, "sample-rate", uint64(sdr.DefaultSampleRateHz), "sample rate in Hz")
	flagSet.IntVar(&cfg.deviceIndex, "device", 0, "device index (0 = first dongle)")
	flagSet.IntVar(&cfg.gainTenthsDB, "gain", sdr.GainAGC, "tuner gain in tenths of dB; -1 for AGC")
	flagSet.BoolVar(&cfg.beastOutput, "beast", false, "emit Mode-S Beast format on stdout (default: hex)")

	if err := flagSet.Parse(args); err != nil {
		return cfg, fmt.Errorf("flag parse: %w", err)
	}

	cfg.centerFreqHz = uint32(center) //nolint:gosec // user supplies Hz; uint32 covers the chip's 1.766 GHz max.
	cfg.sampleRateHz = uint32(rate)   //nolint:gosec // sample rate ≤ 3.2 MS/s, fits uint32.

	return cfg, nil
}

// run is the real entry point — main() just calls os.Exit(run(...))
// so tests can drive it with their own argv and capture stdout/
// stderr without forking a subprocess.
func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseConfig(args, stderr)
	if err != nil {
		return 2
	}

	if cfg.showVersion {
		_, _ = fmt.Fprintln(stdout, version)

		return 0
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	return runStream(ctx, cfg, stdout, stderr)
}

// runStream is the hardware-touching path. Tests don't drive it
// directly (no real dongle on CI); on platforms without an SDR
// backend it returns 1 after sdr.Open's helpful-error wrap
// surfaces ErrUnsupportedPlatform / ErrNoDevice on stderr.
func runStream(ctx context.Context, cfg config, stdout, stderr io.Writer) int {
	rcv, err := sdr.Open(
		sdr.WithCenterFreq(cfg.centerFreqHz),
		sdr.WithSampleRate(cfg.sampleRateHz),
		sdr.WithDevice(cfg.deviceIndex),
		sdr.WithGain(cfg.gainTenthsDB),
	)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demod1090: open: %v\n", err)

		return 1
	}

	defer func() {
		if cerr := rcv.Close(); cerr != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: close: %v\n", cerr)
		}
	}()

	dem := demod.New(demod.WithSampleRate(cfg.sampleRateHz))

	iqBuf := make([]byte, readChunkSize)
	encodeBuf := make([]byte, 0, beast.FramedSize(demod.LongFrameBytes))

	for {
		count, err := rcv.Read(ctx, iqBuf)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return 0
			}

			_, _ = fmt.Fprintf(stderr, "demod1090: read: %v\n", err)

			return 1
		}

		for _, frame := range dem.Process(iqBuf[:count]) {
			if cfg.beastOutput {
				encodeBuf = encodeBeastFrame(encodeBuf[:0], frame, stderr)
				if encodeBuf == nil {
					continue
				}

				_, _ = stdout.Write(encodeBuf)
			} else {
				_, _ = fmt.Fprintln(stdout, hex.EncodeToString(frame.Bytes))
			}
		}
	}
}

// encodeBeastFrame appends the Beast-framed encoding of frame to
// dst and returns the result, or nil with the error logged when
// the frame's length is unsupported. Splitting this out keeps
// runStream's main loop readable.
func encodeBeastFrame(dst []byte, frame demod.Frame, stderr io.Writer) []byte {
	const (
		// 2.4 MS/s sample tick → 12 MHz Beast tick.
		beastTickRatio uint64 = 5

		// Beast's signal-level field is 8-bit; demod's Mag is
		// 16-bit. Top byte gives a coarse RSSI proxy with no
		// arithmetic — sufficient for tar1090's signal-level
		// histogram, which only uses the relative magnitude.
		signalShift = 8
	)

	// SampleTime is monotonically increasing; the int64 → uint64
	// cast is safe because Process always emits non-negative
	// counts. gosec can't see the invariant from this site.
	ticks := uint64(frame.SampleTime) * beastTickRatio //nolint:gosec
	rssi := byte(frame.Mag >> signalShift)

	encoded, err := beast.Encode(dst, frame.Bytes, ticks, rssi)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demod1090: beast: %v\n", err)

		return nil
	}

	return encoded
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
