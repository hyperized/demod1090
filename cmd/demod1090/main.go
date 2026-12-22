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
	"log/slog"
	"os"
	"os/signal"
	"runtime"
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
	showVersion             bool
	centerFreqHz            uint32
	sampleRateHz            uint32
	deviceIndex             int
	gainTenthsDB            int
	lnaGainStep             int // -1 = inherit from --gain / AGC
	mixerGainStep           int
	vgaGainStep             int
	vgaGainCentiDB          int // alternative to vgaGainStep; -32768 = unset
	beastOutput             bool
	decodeOutput            bool
	probeStats              bool
	autoGain                bool
	autoSweep               bool
	errorCorrection         bool
	permissivePreamble      bool
	permissivePreambleRatio int
	matchedPreamble         bool
	matchedPreambleRatio    int
	phaseDecodeWorkers      int
	tui                     bool
	cpuProfile              string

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
	registerPreambleFlags(flagSet, &cfg)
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
			"down until the dongle's ADC stops clipping (host-side saturation "+
			"fraction below threshold). Overrides --gain and the per-stage flags.")
	flagSet.BoolVar(&cfg.autoSweep, "auto-sweep", false,
		"3D LNA×Mix×VGA preflight sweep (~96s); see README")
	flagSet.BoolVar(&cfg.probeStats, "probe-stats", false,
		"open the device, sample the I/Q stream, print host-side magnitude "+
			"statistics (saturation fraction, RMS, peak, DC) to stderr and exit")
	flagSet.StringVar(&cfg.cpuProfile, "cpuprofile", "",
		"write a runtime/pprof CPU profile to this file path for the lifetime "+
			"of the process. Useful for diagnosing wall-time bottlenecks on the "+
			"deployment host — analyse the dump locally with `go tool pprof`. "+
			"Empty (default) disables profiling.")
	flagSet.BoolVar(&cfg.tui, "tui", false,
		"open a live demodulator TUI instead of writing frames to stdout. "+
			"Shows per-DF counters, single-bit-correction yield, preamble→frame "+
			"ratio, scrolling recent frames, and live toggles for "+
			"--permissive-preamble (p) and --error-correction (e). When the "+
			"input is a real SDR, also exposes gain controls (l/L m/M v/V b), "+
			"one-shot LNA auto-tune (a), and 3D LNA×Mix×VGA sweep (s) — both "+
			"walkers optimise DF17-valid frames/sec. Mutually exclusive with "+
			"--beast, --beast-listen, --decode, --capture-iq.")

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
// path needs (centre frequency, sample rate, device index,
// frequency correction, and a stderr-bound logger so the driver's
// auto-tune convergence and ppm-clamp warnings surface to the
// operator). Pulled out so probeSignalStats and runStream stay in
// sync without copy-paste drift when a new always-on knob lands.
func baseOptions(cfg config, stderr io.Writer) []rtl2832u.Option {
	return []rtl2832u.Option{
		rtl2832u.WithCenterFreq(cfg.centerFreqHz),
		rtl2832u.WithSampleRate(cfg.sampleRateHz),
		rtl2832u.WithDevice(cfg.deviceIndex),
		rtl2832u.WithFrequencyCorrection(cfg.freqCorrectionPPM),
		rtl2832u.WithLogger(slog.New(slog.NewTextHandler(stderr, nil))),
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
// registerPreambleFlags wires the preamble-detector CLI flags. Pulled
// out of parseConfig so adding new detector variants (or per-detector
// tunables) does not keep pushing parseConfig past revive's line budget.
func registerPreambleFlags(flagSet *flag.FlagSet, cfg *config) {
	flagSet.BoolVar(&cfg.permissivePreamble, "permissive-preamble", false,
		"use a relaxed preamble detector that accepts marginal preambles. "+
			"Pair with --error-correction; without it the output is dominated by "+
			"random-CRC noise that downstream filters need to reject.")
	flagSet.IntVar(&cfg.permissivePreambleRatio, "preamble-ratio", 0,
		"override the permissive-preamble pulse:gap ratio floor. 0 = use the library "+
			"default (currently 2). Lower values raise recall and lower precision; on "+
			"real captures dropping from 3 → 2 roughly triples CRC-clean yield, 2 → 1 "+
			"doubles it again. Has no effect without --permissive-preamble.")
	flagSet.BoolVar(&cfg.matchedPreamble, "matched-preamble", false,
		"use the magnitude-domain matched-filter preamble detector (Neyman-Pearson "+
			"optimal for a known signal in Gaussian noise). Aggregates evidence "+
			"across all four pulses instead of vetoing on the weakest pulse zone "+
			"the way --permissive-preamble does. Overrides --permissive-preamble "+
			"when both are set. Pair with --error-correction.")
	flagSet.IntVar(&cfg.matchedPreambleRatio, "matched-preamble-ratio", 0,
		"override the matched-filter per-sample-average pulse:gap ratio. 0 = use the "+
			"library default (currently 2). Has no effect without --matched-preamble.")
	flagSet.IntVar(&cfg.phaseDecodeWorkers, "phase-decode-workers", 0,
		"number of phase-decode goroutines. In --beast / --decode / --replay-iq streaming "+
			"modes this drives the tile-pipeline worker count (one goroutine per concurrent "+
			"IQ tile). In --tui mode this drives the within-chunk fan-out inside "+
			"Demodulator.Process (used because TUI does not run the tile pipeline). "+
			"0 = library default (= runtime.NumCPU() at startup); 1 disables both forms of "+
			"multi-threading (the historical single-thread streamFrames path). On a Pi 4 "+
			"leave at the default; drop to 3 when one core is reserved for a downstream "+
			"BEAST server or other workload on the same host.")
}

// validatePreambleRatios checks the numeric preamble-ratio flags.
// Extracted from validateConfig so each detector knob keeps its own
// diagnostic without growing the parent function's cyclomatic count.
func validatePreambleRatios(cfg config, stderr io.Writer) int {
	if cfg.permissivePreambleRatio < 0 {
		_, _ = fmt.Fprintf(stderr,
			"demod1090: --preamble-ratio must be >= 0 (0 keeps library default), got %d\n",
			cfg.permissivePreambleRatio)

		return 2
	}

	if cfg.matchedPreambleRatio < 0 {
		_, _ = fmt.Fprintf(stderr,
			"demod1090: --matched-preamble-ratio must be >= 0 (0 keeps library default), got %d\n",
			cfg.matchedPreambleRatio)

		return 2
	}

	if cfg.phaseDecodeWorkers < 0 {
		_, _ = fmt.Fprintf(stderr,
			"demod1090: --phase-decode-workers must be >= 0 (0 keeps library default), got %d\n",
			cfg.phaseDecodeWorkers)

		return 2
	}

	return 0
}

// validateConfig enforces the mutual-exclusion rules across
// the cfg's flags. Returns 0 when the combination is legal,
// otherwise writes a one-line diagnostic to stderr and returns
// exit code 2 (usage error). Pulled out of run() so the
// orchestration above stays inside revive's cyclomatic budget
// and the rules read as a flat checklist.
func validateConfig(cfg config, stderr io.Writer) int {
	if cfg.captureIQPath != "" && cfg.replayIQPath != "" {
		_, _ = fmt.Fprintln(stderr, "demod1090: --capture-iq and --replay-iq are mutually exclusive")

		return 2
	}

	if cfg.beastOutput && cfg.decodeOutput {
		_, _ = fmt.Fprintln(stderr, "demod1090: --beast and --decode are mutually exclusive")

		return 2
	}

	if cfg.autoSweep && cfg.autoGain {
		_, _ = fmt.Fprintln(stderr, "demod1090: --auto-sweep and --auto-gain are mutually exclusive")

		return 2
	}

	if cfg.autoSweep && cfg.replayIQPath != "" {
		_, _ = fmt.Fprintln(stderr, "demod1090: --auto-sweep cannot be used with --replay-iq (no live IQ to score)")

		return 2
	}

	if cfg.tui && (cfg.beastOutput || cfg.decodeOutput || cfg.beastListenAddr != "" || cfg.captureIQPath != "") {
		_, _ = fmt.Fprintln(stderr,
			"demod1090: --tui is mutually exclusive with --beast, --decode, --beast-listen, --capture-iq")

		return 2
	}

	if code := validatePreambleRatios(cfg, stderr); code != 0 {
		return code
	}

	return 0
}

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

	if code := validateConfig(cfg, stderr); code != 0 {
		return code
	}

	if cfg.cpuProfile != "" {
		stop, err := startCPUProfile(cfg.cpuProfile)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: cpuprofile: %v\n", err)

			return 1
		}
		defer stop()
	}

	if cfg.probeStats {
		return probeSignalStats(ctx, cfg, stderr)
	}

	if cfg.tui {
		return runTUIMode(ctx, cfg, stderr)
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

	return runStreamLoop(ctx, reader, dem, cfg, publisherFor(srv), stdout, stderr)
}

// runStreamLoop picks the per-cfg variant of the read-demodulate-
// emit loop. When phaseDecodeWorkers ≥ 2 (default since
// runtime.NumCPU() on any non-trivial host) the streaming tile
// pipeline runs the IQ stream through a worker pool with N-way
// concurrency. Otherwise the historical single-thread
// streamFrames loop is preserved (used by tests, TUI, and any
// explicit --phase-decode-workers=1 invocation).
func runStreamLoop(
	ctx context.Context,
	reader sampleReader,
	dem *demod.Demodulator,
	cfg config,
	publisher framePublisher,
	stdout, stderr io.Writer,
) int {
	workers := pipelineWorkerCount(cfg)
	if workers >= 2 {
		return streamFramesPipelined(ctx, reader, dem, workers, cfg, publisher, stdout, stderr)
	}

	return streamFrames(ctx, reader, dem.Process, cfg, publisher, stdout, stderr)
}

// pipelineWorkerCount derives the tile-pipeline worker count from
// the CLI config. 0 (the unset sentinel) means "library default";
// the demod package already resolves that to runtime.NumCPU() at
// New() time, but the pipeline driver needs the same value to
// size its worker pool. Read it back from the Demodulator after
// construction, or re-derive NumCPU here? Simpler to re-derive —
// keeps the pipeline self-contained.
func pipelineWorkerCount(cfg config) int {
	if cfg.phaseDecodeWorkers > 0 {
		return cfg.phaseDecodeWorkers
	}

	return runtime.NumCPU()
}

// buildDemodOptions assembles the demod.Option slice that
// reflects the demod-side CLI flags (--error-correction,
// --permissive-preamble). Pulled out so runStream and
// replayStream stay in sync without copy-paste drift.
func buildDemodOptions(cfg config) []demod.Option {
	const maxOpts = 7 // rate + correction + permissive + permissive-ratio + matched + matched-ratio + workers

	opts := make([]demod.Option, 0, maxOpts)
	opts = append(opts, demod.WithSampleRate(cfg.sampleRateHz))

	if cfg.errorCorrection {
		opts = append(opts, demod.WithErrorCorrection())
	}

	if cfg.permissivePreamble {
		opts = append(opts, demod.WithPermissivePreamble())
	}

	if cfg.permissivePreambleRatio > 0 {
		//nolint:gosec // CLI flag is range-checked in parseConfig.
		ratio := uint32(cfg.permissivePreambleRatio)
		opts = append(opts, demod.WithPermissivePreambleRatio(ratio))
	}

	if cfg.matchedPreamble {
		opts = append(opts, demod.WithMatchedPreamble())
	}

	if cfg.matchedPreambleRatio > 0 {
		//nolint:gosec // CLI flag is range-checked in parseConfig.
		ratio := uint32(cfg.matchedPreambleRatio)
		opts = append(opts, demod.WithMatchedPreambleRatio(ratio))
	}

	if cfg.phaseDecodeWorkers > 0 {
		opts = append(opts, demod.WithPhaseDecodeWorkers(cfg.phaseDecodeWorkers))
	}

	return opts
}

// probeSettleDelay is how long we wait between Open and the first
// sample read. The URB ring is 32 × 16 KiB = 512 KiB (~110 ms of
// samples at 2.4 MS/s); 500 ms is comfortable headroom for both
// the tuner's analogue settle and for the ring to flush any pre-
// gain-change buffering.
const probeSettleDelay = 500 * time.Millisecond

// probeSampleTarget is the minimum number of I/Q pairs the probe
// reads before computing statistics. 128 K samples ≈ 54 ms at
// 2.4 MS/s — long enough for SaturationFrac and RMS to stabilise
// against a continuous source, short enough that the probe stays
// snappy on a development laptop.
const probeSampleTarget = 128 * 1024

// probeSignalStats opens the device with the requested gain
// configuration, waits for the URB ring to flush, reads a window
// of raw I/Q samples, and prints host-side magnitude statistics
// to stderr.
//
// The metric set is intentionally derived from the bulk endpoint
// rather than the chip's AGC registers (see rtl2832u's
// disableRFIFAGC for why the R820T2 path leaves those registers
// effectively static). SaturationFrac is the clean overload
// indicator, RMS tracks signal power, DCI/DCQ surface a tuner /
// DC-cancellation problem if either drifts.
func probeSignalStats(ctx context.Context, cfg config, stderr io.Writer) int {
	base := baseOptions(cfg, stderr)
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
	case <-time.After(probeSettleDelay):
	}

	stats, err := rcv.ReadSampleStats(ctx, probeSampleTarget)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "demod1090: sample stats: %v\n", err)

		return 1
	}

	writeProbeStatsLine(stderr, stats)

	return 0
}

// writeProbeStatsLine renders one SampleStats summary to w in the
// stable "sample_stats key=value" format consumed by operators and
// any downstream parser. Factored out so the format is unit-
// testable without an open device.
func writeProbeStatsLine(w io.Writer, stats rtl2832u.SampleStats) {
	const percent = 100.0

	_, _ = fmt.Fprintf(w,
		"sample_stats samples=%d rms=%.2f peak=%.2f saturation=%.3f%% dci=%.2f dcq=%.2f\n",
		stats.Samples,
		stats.RMS,
		stats.Peak,
		stats.SaturationFrac*percent,
		stats.DCI,
		stats.DCQ,
	)
}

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
	base := baseOptions(cfg, stderr)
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

	if cfg.autoSweep {
		if code := runAutoSweepPreflight(ctx, rcv, dem, stderr); code != 0 {
			return code
		}
	}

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

	return runStreamLoop(ctx, streamReader, dem, cfg, publisherFor(srv), stdout, stderr)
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
		if err := <-startResult; err != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: beast-listen: %v\n", err)
		}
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
