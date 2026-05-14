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
	"time"

	"github.com/hyperized/demod1090/beast"
	"github.com/hyperized/demod1090/beastsrv"
	"github.com/hyperized/demod1090/demod"
	"github.com/hyperized/rtl2832u"
)

// readChunkSize is the IQ read chunk: 32 KiB matches one URB-ring
// iteration on the linux backend, so each Process call sees the
// freshest data without coalescing across kernel boundaries.
const readChunkSize = 32 * 1024

// version is overridden at link time with -ldflags "-X main.version=...".
var version = "0.0.0-dev"

// gainStageFlag is the magic value that means "leave this stage on
// AGC". Negative numbers are rejected by R860 step validation, so
// reusing -1 (which is also rtl2832u.GainAGC) is unambiguous.
const gainStageFlagAGC = -1

// config holds the parsed CLI flags. Pulling them into a struct
// keeps run() tractable and lets parseConfig be tested in
// isolation without spinning up a flag parser per test case.
type config struct {
	showVersion        bool
	centerFreqHz       uint32
	sampleRateHz       uint32
	deviceIndex        int
	gainTenthsDB       int
	lnaGainStep        int // -1 = inherit from --gain / AGC
	mixerGainStep      int
	vgaGainStep        int
	vgaGainCentiDB     int // alternative to vgaGainStep; -32768 = unset
	beastOutput        bool
	decodeOutput       bool
	probeStats         bool
	autoGain           bool
	errorCorrection    bool
	permissivePreamble bool

	captureIQPath string
	replayIQPath  string

	beastListenAddr string

	ifBWCoarse int
	ifBWFine   int
	ifHPF      int
	filterExt  int
	biasTee    int

	freqCorrectionPPM int
}

// ifFilterUnset is the sentinel for IF-filter CLI flags meaning
// "leave the chip at its init-seed value". A negative number is
// safe because the underlying register fields are 4-bit unsigned.
const ifFilterUnset = -1

// vgaGainCentiDBUnset is the sentinel that distinguishes "user did
// not pass --vga-gain-db" from "user passed 0". We can't use a
// boolean flag for free here — flag.IntVar covers it with a
// distinct out-of-range default.
const vgaGainCentiDBUnset = -32768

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
	flagSet.Uint64Var(&center, "center-freq", uint64(rtl2832u.DefaultCenterFreqHz), "centre frequency in Hz")
	flagSet.Uint64Var(&rate, "sample-rate", uint64(rtl2832u.DefaultSampleRateHz), "sample rate in Hz")
	flagSet.IntVar(&cfg.deviceIndex, "device", 0, "device index (0 = first dongle)")
	flagSet.IntVar(&cfg.gainTenthsDB, "gain", rtl2832u.GainAGC,
		"librtlsdr-style tuner gain in tenths of dB (e.g. 496 for 49.6 dB); -1 = AGC")
	flagSet.IntVar(&cfg.lnaGainStep, "lna-gain", gainStageFlagAGC,
		"LNA gain step 0..15 (overrides --gain); -1 = AGC")
	flagSet.IntVar(&cfg.mixerGainStep, "mix-gain", gainStageFlagAGC,
		"mixer gain step 0..15 (overrides --gain); -1 = AGC")
	flagSet.IntVar(&cfg.vgaGainStep, "vga-gain", gainStageFlagAGC,
		"VGA gain step 0..15 (overrides --gain and --vga-gain-db); -1 = AGC")
	flagSet.IntVar(&cfg.vgaGainCentiDB, "vga-gain-db", vgaGainCentiDBUnset,
		"VGA gain target in centi-dB (e.g. 200 for +2.00 dB); range -1200..+4050")
	flagSet.IntVar(&cfg.ifBWCoarse, "if-bw-coarse", ifFilterUnset,
		"R860 IF channel-filter coarse bandwidth (FILT_BW): 0=widest, 3=narrowest. "+
			"Leave unset to keep the chip's init-seed value.")
	flagSet.IntVar(&cfg.ifBWFine, "if-bw-fine", ifFilterUnset,
		"R860 IF channel-filter fine bandwidth (FILT_CODE): 0..15, 0=widest, 15=narrowest.")
	flagSet.IntVar(&cfg.ifHPF, "if-hpf", ifFilterUnset,
		"R860 IF high-pass corner code 0..15; see datasheet R11 HPF[3:0] for the "+
			"(corner, attenuation) tuple per code.")
	flagSet.IntVar(&cfg.filterExt, "filter-ext", ifFilterUnset,
		"R860 FILTER_EXT bit (R30[6]): 0=disable, 1=enable; -1=leave at default. Empirical.")
	flagSet.IntVar(&cfg.biasTee, "bias-tee", ifFilterUnset,
		"power the dongle's bias-tee output on GPIO0: 0=off, 1=on; -1=leave the chip at its boot default. "+
			"Most V3-class RTL-SDR dongles wire bias-tee to GPIO0; "+
			"clones with non-standard wiring need a custom build.")
	flagSet.IntVar(&cfg.freqCorrectionPPM, "ppm", 0,
		"TCXO frequency correction in parts per million; positive = crystal runs fast. "+
			"Trims both sample rate and centre frequency via the chip's effective xtal. "+
			"Clamped to ±1000 ppm.")
	flagSet.StringVar(&cfg.captureIQPath, "capture-iq", "",
		"during live streaming, also write the raw interleaved uint8 IQ stream to this file "+
			"(rtl_sdr / dump1090 --ifile compatible). Useful for capturing a peak-traffic "+
			"window once for repeatable replay-mode A/B testing.")
	flagSet.StringVar(&cfg.replayIQPath, "replay-iq", "",
		"replay raw IQ from this file instead of opening a USB device. Lets the demod "+
			"options be A/B-tested against an identical input. Pair with --sample-rate "+
			"matching the capture's rate. Mutually exclusive with --capture-iq.")
	flagSet.BoolVar(&cfg.permissivePreamble, "permissive-preamble", false,
		"use a relaxed preamble detector that accepts marginal preambles. "+
			"Pair with --error-correction; without it the output is dominated by "+
			"random-CRC noise that downstream filters need to reject.")
	flagSet.BoolVar(&cfg.errorCorrection, "error-correction", false,
		"enable Mode S single-bit error correction. Recovers DF 11 unsolicited "+
			"and DF 17/18 frames via AA-extraction; recovers other DFs via an "+
			"internal ICAO cache populated from clean DF 17/18 frames.")
	flagSet.BoolVar(&cfg.beastOutput, "beast", false, "emit Mode-S Beast format on stdout (default: hex)")
	flagSet.BoolVar(&cfg.decodeOutput, "decode", false,
		"decode each frame via the modes package and print structured per-DF lines on stdout. "+
			"Mutually exclusive with --beast.")
	flagSet.StringVar(&cfg.beastListenAddr, "beast-listen", "",
		"listen on this address (e.g. \":30005\") and serve Mode-S Beast frames over TCP to every "+
			"connected consumer (readsb, tar1090, virtualradar, FlightAware feeders). The Beast TCP "+
			"convention is :30005 — downstream tools default to that port on their Beast-input side, "+
			"so pass --beast-listen :30005 for the friction-free path. Runs alongside the configured "+
			"stdout output; does NOT replace --beast or --decode. Empty (default) disables the server. "+
			"On bind failure the error message includes a hint to run lsof -i on the address.")
	flagSet.BoolVar(&cfg.autoGain, "auto-gain", false,
		"run the auto-tune algorithm at Open: pin Mixer/VGA at max, walk LNA "+
			"down until the chip's IF AGC stops demanding aggressive attenuation. "+
			"Overrides --gain and the per-stage flags.")
	flagSet.BoolVar(&cfg.probeStats, "probe-stats", false,
		"open the device, wait for AGC lock, print signal stats to stderr, and exit")

	if err := flagSet.Parse(args); err != nil {
		return cfg, fmt.Errorf("flag parse: %w", err)
	}

	cfg.centerFreqHz = uint32(center) //nolint:gosec // user supplies Hz; uint32 covers the chip's 1.766 GHz max.
	cfg.sampleRateHz = uint32(rate)   //nolint:gosec // sample rate ≤ 3.2 MS/s, fits uint32.

	return cfg, nil
}

// gainOptions converts the parsed CLI flags to the ordered slice
// of rtl2832u.Options that produces the requested gain configuration.
// Resolution order matches functional-options last-wins semantics:
//
//  1. WithGain (librtlsdr-style ladder; AGC if cfg.gainTenthsDB == GainAGC).
//  2. WithLNAGain / WithMixerGain  if --lna-gain / --mix-gain were set.
//  3. WithVGAGain  if --vga-gain (raw step) or --vga-gain-db (centi-dB).
//
// --vga-gain wins over --vga-gain-db when both are set so the more
// precise option wins. Unset stage flags inherit from step 1.
func gainOptions(cfg config) []rtl2832u.Option {
	// --auto-gain takes precedence over every other gain flag:
	// the search produces its own per-stage configuration, so
	// layering --gain or --lna-gain on top would be undefined.
	if cfg.autoGain {
		return []rtl2832u.Option{rtl2832u.WithAutoGain()}
	}

	// At most: 1 base WithGain + 3 per-stage overrides.
	const maxGainOpts = 4

	opts := make([]rtl2832u.Option, 0, maxGainOpts)
	opts = append(opts, rtl2832u.WithGain(cfg.gainTenthsDB))

	if cfg.lnaGainStep != gainStageFlagAGC {
		stage := rtl2832u.ManualGainStep(uint8(cfg.lnaGainStep)) //nolint:gosec // bounded by ManualGainStep clamp.
		opts = append(opts, rtl2832u.WithLNAGain(stage))
	}

	if cfg.mixerGainStep != gainStageFlagAGC {
		stage := rtl2832u.ManualGainStep(uint8(cfg.mixerGainStep)) //nolint:gosec // bounded by ManualGainStep clamp.
		opts = append(opts, rtl2832u.WithMixerGain(stage))
	}

	switch {
	case cfg.vgaGainStep != gainStageFlagAGC:
		stage := rtl2832u.ManualGainStep(uint8(cfg.vgaGainStep)) //nolint:gosec // bounded by ManualGainStep clamp.
		opts = append(opts, rtl2832u.WithVGAGain(stage))
	case cfg.vgaGainCentiDB != vgaGainCentiDBUnset:
		opts = append(opts, rtl2832u.WithVGAGain(rtl2832u.VGAStepForCentiDB(cfg.vgaGainCentiDB)))
	default:
		// No VGA-specific override; the WithGain step (or AGC default) covers it.
	}

	return opts
}

// baseOptions assembles the always-present rtl2832u.Options every code
// path needs (centre frequency, sample rate, device index, and
// frequency correction). Pulled out so probeSignalStats and
// runStream stay in sync without copy-paste drift when a new
// always-on knob lands.
func baseOptions(cfg config) []rtl2832u.Option {
	return []rtl2832u.Option{
		rtl2832u.WithCenterFreq(cfg.centerFreqHz),
		rtl2832u.WithSampleRate(cfg.sampleRateHz),
		rtl2832u.WithDevice(cfg.deviceIndex),
		rtl2832u.WithFrequencyCorrection(cfg.freqCorrectionPPM),
	}
}

// filterOptions converts the IF-filter CLI flags to the matching
// rtl2832u.Options. Unset flags (sentinel ifFilterUnset = -1) skip the
// option entirely so the chip stays at its init-seed value.
func filterOptions(cfg config) []rtl2832u.Option {
	const maxFilterOpts = 4 // bw, hpf, ext, biasTee

	opts := make([]rtl2832u.Option, 0, maxFilterOpts)

	if cfg.ifBWCoarse != ifFilterUnset || cfg.ifBWFine != ifFilterUnset {
		coarse := cfg.ifBWCoarse
		fine := cfg.ifBWFine

		if coarse == ifFilterUnset {
			coarse = 0
		}

		if fine == ifFilterUnset {
			fine = 0
		}

		//nolint:gosec // bounded above by ManualGainStep-style range checks in the sdr package.
		opts = append(opts, rtl2832u.WithIFBandwidth(uint8(coarse), uint8(fine)))
	}

	if cfg.ifHPF != ifFilterUnset {
		opts = append(opts, rtl2832u.WithIFHighPass(uint8(cfg.ifHPF))) //nolint:gosec // 0..15 by user contract.
	}

	if cfg.filterExt != ifFilterUnset {
		opts = append(opts, rtl2832u.WithFilterExt(cfg.filterExt != 0))
	}

	if cfg.biasTee != ifFilterUnset {
		opts = append(opts, rtl2832u.WithBiasTee(cfg.biasTee != 0))
	}

	return opts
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

	if cfg.captureIQPath != "" && cfg.replayIQPath != "" {
		_, _ = fmt.Fprintln(stderr, "demod1090: --capture-iq and --replay-iq are mutually exclusive")

		return 2
	}

	if cfg.beastOutput && cfg.decodeOutput {
		_, _ = fmt.Fprintln(stderr, "demod1090: --beast and --decode are mutually exclusive")

		return 2
	}

	if cfg.probeStats {
		return probeSignalStats(ctx, cfg, stderr)
	}

	if cfg.replayIQPath != "" {
		return replayStream(ctx, cfg, stdout, stderr)
	}

	return runStream(ctx, cfg, stdout, stderr)
}

// replayStream runs the demod loop against a captured IQ file
// instead of an open USB device. Skips rtl2832u.Open entirely so the
// path is repeatable across runs and works on hosts without an
// SDR backend.
func replayStream(ctx context.Context, cfg config, stdout, stderr io.Writer) int {
	reader, err := newIQFileReader(cfg.replayIQPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demod1090: %v\n", err)

		return 1
	}

	defer func() {
		if cerr := reader.Close(); cerr != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: %v\n", cerr)
		}
	}()

	dem := demod.New(buildDemodOptions(cfg)...)

	srv, shutdown, code := startBeastServer(ctx, cfg, stderr)
	if code != 0 {
		return code
	}
	defer shutdown()

	return streamFrames(ctx, reader, dem.Process, cfg, publisherFor(srv), stdout, stderr)
}

// buildDemodOptions assembles the demod.Option slice that
// reflects the demod-side CLI flags (--error-correction,
// --permissive-preamble). Pulled out so runStream and
// replayStream stay in sync without copy-paste drift.
func buildDemodOptions(cfg config) []demod.Option {
	const maxOpts = 3 // sample rate + correction + permissive

	opts := make([]demod.Option, 0, maxOpts)
	opts = append(opts, demod.WithSampleRate(cfg.sampleRateHz))

	if cfg.errorCorrection {
		opts = append(opts, demod.WithErrorCorrection())
	}

	if cfg.permissivePreamble {
		opts = append(opts, demod.WithPermissivePreamble())
	}

	return opts
}

// agcSettleDelay is how long we wait between Open and reading
// SignalStats so the chip's analogue AGC has a chance to lock.
// The chip's loop_gain default (20) is conservative — librtlsdr
// observed ~200 ms is enough for a stable read on cold opens, so
// 500 ms is comfortable headroom.
const agcSettleDelay = 500 * time.Millisecond

// probeSignalStats opens the device with the requested gain
// configuration, waits for the chip's AGC to settle, samples
// SignalStats `probeStatsSamples` times at `probeStatsInterval`
// apart, and prints both the mean and the spread (min/max) of
// each AGC value to stderr. Single-shot reads are noisy — ADS-B
// is bursty so the AGC hunts — and the auto-tune metric we'll
// drive off these values uses the average too.
func probeSignalStats(ctx context.Context, cfg config, stderr io.Writer) int {
	const (
		probeStatsSamples  = 16
		probeStatsInterval = 30 * time.Millisecond
	)

	base := baseOptions(cfg)
	gain := gainOptions(cfg)
	filt := filterOptions(cfg)
	opts := make([]rtl2832u.Option, 0, len(base)+len(gain)+len(filt))
	opts = append(opts, base...)
	opts = append(opts, gain...)
	opts = append(opts, filt...)

	//nolint:contextcheck // rtl2832u.Open does not take a ctx; the auto-tune path self-bounds.
	rcv, err := rtl2832u.Open(opts...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demod1090: open: %v\n", err)

		return 1
	}

	defer func() {
		if cerr := rcv.Close(); cerr != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: close: %v\n", cerr)
		}
	}()

	select {
	case <-ctx.Done():
		return 0
	case <-time.After(agcSettleDelay):
	}

	rfSum, ifSum := 0, 0
	rfMin, ifMin := int(maxInt16), int(maxInt16)
	rfMax, ifMax := int(minInt16), int(minInt16)
	locks := 0

	for range probeStatsSamples {
		stats, err := rcv.SignalStats()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: signal stats: %v\n", err)

			return 1
		}

		rfSum += int(stats.RFAGCValue)
		ifSum += int(stats.IFAGCValue)

		rfMin = min(rfMin, int(stats.RFAGCValue))
		rfMax = max(rfMax, int(stats.RFAGCValue))
		ifMin = min(ifMin, int(stats.IFAGCValue))
		ifMax = max(ifMax, int(stats.IFAGCValue))

		if stats.AAGCLocked {
			locks++
		}

		select {
		case <-ctx.Done():
			return 0
		case <-time.After(probeStatsInterval):
		}
	}

	_, _ = fmt.Fprintf(stderr,
		"signal_stats samples=%d rf_agc_mean=%d rf_agc_min=%d rf_agc_max=%d "+
			"if_agc_mean=%d if_agc_min=%d if_agc_max=%d locked=%d/%d\n",
		probeStatsSamples,
		rfSum/probeStatsSamples, rfMin, rfMax,
		ifSum/probeStatsSamples, ifMin, ifMax,
		locks, probeStatsSamples)

	return 0
}

// AGC value bounds, expressed as Go int constants so probeSignalStats
// can seed running min/max accumulators without importing math.
const (
	minInt16 = -1 << 15
	maxInt16 = 1<<15 - 1
)

// sampleReader is the subset of *rtl2832u.Receiver runStream consumes
// once the device is open. Defining it here lets streamFrames take
// a mock so the demod/output loop can be tested without real
// silicon — the only hardware-required code stays inside runStream
// itself.
type sampleReader interface {
	Read(ctx context.Context, p []byte) (int, error)
}

// processFunc maps an IQ chunk to demodulated frames. Production
// passes demod.Demodulator.Process; tests inject a closure that
// returns canned frames so the output branches can run without
// synthesising real IQ waveforms.
type processFunc func(iq []byte) []demod.Frame

// runStream is the hardware-touching path. On hosts without an SDR
// backend it returns 1 after rtl2832u.Open's helpful-error wrap surfaces
// ErrUnsupportedPlatform / ErrNoDevice on stderr.
func runStream(ctx context.Context, cfg config, stdout, stderr io.Writer) int {
	base := baseOptions(cfg)
	gain := gainOptions(cfg)
	filt := filterOptions(cfg)
	opts := make([]rtl2832u.Option, 0, len(base)+len(gain)+len(filt))
	opts = append(opts, base...)
	opts = append(opts, gain...)
	opts = append(opts, filt...)

	//nolint:contextcheck // rtl2832u.Open does not take a ctx; the auto-tune path self-bounds.
	rcv, err := rtl2832u.Open(opts...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demod1090: open: %v\n", err)

		return 1
	}

	defer func() {
		if cerr := rcv.Close(); cerr != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: close: %v\n", cerr)
		}
	}()

	dem := demod.New(buildDemodOptions(cfg)...)

	var streamReader sampleReader = rcv

	if cfg.captureIQPath != "" {
		capture, cerr := newCaptureReader(rcv, cfg.captureIQPath)
		if cerr != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: %v\n", cerr)

			return 1
		}

		defer func() {
			if cerr := capture.Close(); cerr != nil {
				_, _ = fmt.Fprintf(stderr, "demod1090: %v\n", cerr)
			}
		}()

		streamReader = capture
	}

	srv, shutdown, code := startBeastServer(ctx, cfg, stderr)
	if code != 0 {
		return code
	}
	defer shutdown()

	return streamFrames(ctx, streamReader, dem.Process, cfg, publisherFor(srv), stdout, stderr)
}

// publisherFor lifts a *beastsrv.Server into the framePublisher
// interface, but returns a true-nil interface when srv is nil.
// Without this lift the Go interface-vs-typed-nil pitfall would
// bite: assigning (*Server)(nil) to a framePublisher variable
// produces a non-nil interface that subsequently dereferences a
// nil receiver on Publish.
//
//nolint:ireturn // streamFrames accepts framePublisher; this helper returns a true-nil to opt out of publish.
func publisherFor(srv *beastsrv.Server) framePublisher {
	if srv == nil {
		return nil
	}

	return srv
}

// startBeastServer brings up the optional TCP fanout server when
// --beast-listen is set. Returns:
//
//   - publisher: a framePublisher streamFrames threads through to
//     emitFrames. nil when the server is disabled — callers
//     happily pass nil downstream without per-frame branching.
//   - shutdown: a deferred-cleanup function. Always non-nil so
//     callers can `defer shutdown()` unconditionally; the no-op
//     case is the cheapest possible early return.
//   - code: 0 on success or no-op, non-zero exit code on failure
//     (matches the rest of the CLI's exit-code convention so
//     callers can short-circuit on a non-zero return).
func startBeastServer(ctx context.Context, cfg config, stderr io.Writer) (*beastsrv.Server, func(), int) {
	if cfg.beastListenAddr == "" {
		return nil, func() {}, 0
	}

	srv := beastsrv.NewServer(beastsrv.WithListenAddr(cfg.beastListenAddr))

	// startResult carries the goroutine's final state. A buffered
	// channel of capacity 1 lets the Start goroutine post once and
	// move on without blocking on whoever reads — and lets the
	// main flow distinguish "Start hasn't returned yet" (no
	// receive ready) from "Start returned (with error or nil)"
	// without sharing a mutable variable across goroutines.
	startResult := make(chan error, 1)

	go func() {
		startResult <- srv.Start(ctx)
	}()

	// Block briefly until either the listener binds or Start
	// returns an error. Poll-with-sleep is justified here because
	// Start does not expose a "ready" signal and the alternative
	// (synchronous bind here, async accept there) would
	// re-implement half of Start in the caller.
	deadline := time.After(beastServerBindTimeout)

	for srv.Addr() == nil {
		select {
		case err := <-startResult:
			// Start returned before the listener bound. Surface
			// the error (always non-nil on the early-return
			// path — a successful Start does not return until
			// after ctx cancellation).
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "demod1090: %v\n", err)
			} else {
				_, _ = fmt.Fprintln(stderr, "demod1090: beast-listen: Start returned nil before listener bound")
			}

			return nil, func() {}, 1
		case <-deadline:
			_, _ = fmt.Fprintln(stderr, "demod1090: beast-listen: timed out waiting for listener to bind")

			return nil, func() {}, 1
		case <-time.After(time.Millisecond):
		}
	}

	_, _ = fmt.Fprintf(stderr, "demod1090: beast-listen serving on %s\n", srv.Addr())

	shutdown := func() {
		// Start observes ctx done and drains every client
		// goroutine before returning. Receiving from
		// startResult ensures we don't exit before that drain
		// completes — keeping the binary's clean-shutdown
		// guarantee honest.
		<-startResult
	}

	return srv, shutdown, 0
}

// beastServerBindTimeout caps how long startBeastServer will wait
// for the listener to bind. 2 s is generous — Listen typically
// returns within microseconds on Linux — but allows for slow CI
// runners and rare scheduling stalls.
const beastServerBindTimeout = 2 * time.Second

// framePublisher mirrors *beastsrv.Server.Publish so streamFrames
// can fan frames to the TCP server without depending on the
// concrete type — keeps the test injection ergonomic and the
// streamFrames signature stable across hardware / replay / test
// code paths.
type framePublisher interface {
	Publish(frame beast.Frame)
}

// streamFrames runs the read-demodulate-emit loop after the device
// is open. Returns 0 on context cancellation, 0 on io.EOF (replay
// file exhausted), and 1 on any other read error.
//
// publisher may be nil — when nil the per-frame publish step is
// skipped, preserving the historical behaviour for hosts that do
// not run the TCP fanout server.
func streamFrames(
	ctx context.Context, rcv sampleReader, process processFunc,
	cfg config, publisher framePublisher, stdout, stderr io.Writer,
) int {
	iqBuf := make([]byte, readChunkSize)
	encodeBuf := make([]byte, 0, beast.FramedSize(demod.LongFrameBytes))

	for {
		count, err := rcv.Read(ctx, iqBuf)

		// Process the bytes we got *before* deciding whether to
		// exit on EOF — the last chunk of a replay file
		// typically returns (n>0, io.EOF) in one call, and we
		// want those samples demodulated.
		if count > 0 {
			encodeBuf = emitFrames(stdout, stderr, encodeBuf, process(iqBuf[:count]), cfg, publisher)
		}

		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(err, io.EOF) {
				return 0
			}

			_, _ = fmt.Fprintf(stderr, "demod1090: read: %v\n", err)

			return 1
		}
	}
}

// emitFrames writes each demodulated frame to stdout in the
// configured output format: Beast binary, decoded human-readable
// lines, or hex (the default). encodeBuf is reused across the
// Beast path so each call can return the (possibly-grown) backing
// slice for the next iteration.
//
// publisher (when non-nil) receives a beast.Frame for every
// demodulated frame, in addition to whatever stdout path is
// configured. Publish runs FIRST so the network sink stays close
// to wire-time even on slow stdout sinks (e.g. terminal scrolling).
func emitFrames(
	stdout, stderr io.Writer, encodeBuf []byte, frames []demod.Frame,
	cfg config, publisher framePublisher,
) []byte {
	for _, frame := range frames {
		if publisher != nil {
			publisher.Publish(toBeastFrame(frame))
		}

		switch {
		case cfg.beastOutput:
			encodeBuf = encodeBeastFrame(encodeBuf[:0], frame, stderr)
			if encodeBuf == nil {
				continue
			}

			_, _ = stdout.Write(encodeBuf)
		case cfg.decodeOutput:
			_, _ = fmt.Fprintln(stdout, formatDecoded(frame))
		case frame.Errors > 0:
			_, _ = fmt.Fprintf(stdout, "%s !errors=%d\n",
				hex.EncodeToString(frame.Bytes), frame.Errors)
		default:
			_, _ = fmt.Fprintln(stdout, hex.EncodeToString(frame.Bytes))
		}
	}

	return encodeBuf
}

// toBeastFrame translates a demod.Frame into the wire-ready
// beast.Frame the TCP server fans out. The conversion mirrors
// encodeBeastFrame's timestamp / RSSI arithmetic so a Beast-listen
// consumer sees the same wire bytes a --beast stdout consumer
// would, modulo escapes.
func toBeastFrame(frame demod.Frame) beast.Frame {
	const (
		// 2.4 MS/s sample tick → 12 MHz Beast tick. Match
		// encodeBeastFrame so both sinks agree byte-for-byte.
		beastTickRatio uint64 = 5

		// Top byte of demod.Frame.Mag → 8-bit RSSI proxy. See
		// encodeBeastFrame's comment for the rationale.
		signalShift = 8
	)

	return beast.Frame{
		Bytes:       frame.Bytes,
		Ticks12MHz:  uint64(frame.SampleTime) * beastTickRatio, //nolint:gosec // SampleTime is monotonic, non-negative.
		SignalLevel: byte(frame.Mag >> signalShift),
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
