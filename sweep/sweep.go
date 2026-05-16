// Package sweep implements a headless 3D gain sweep that
// optimises decoded ADS-B (DF17/18-valid) frame yield. The
// walker writes every (LNA, Mixer, VGA) cell on a configurable
// stride grid, measures yield for a fixed window per cell, and
// returns the winning cell. Callers can apply the winner via
// their own Receiver after Run returns — the package does not
// re-write the gain at the end, so the same Result can be used
// to drive different downstream actions (apply, log, persist).
//
// The sweep is sampler-side: it issues both Read and Set*Gain
// against the supplied Receiver, which means callers MUST hold
// exclusive ownership of the receiver for the duration of Run.
// In particular, do not run Run alongside another goroutine
// that's already pumping rcv.Read — the rtl2832u library is
// single-producer on the bulk endpoint.
//
// Run is shared by demod1090's daemon-mode --auto-sweep and by
// uAirwaves' local-SDR boot path so both decode pipelines
// converge on the same yield-maximising configuration.
package sweep

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/hyperized/demod1090/demod"
)

// ErrNoCells is returned by Run when the configured stride
// produces an empty grid. Static so callers can wrap-and-branch
// without err113 firing.
var ErrNoCells = errors.New("sweep: no cells in grid")

// MaxStep is the highest ladder position the R820T2/R860 tuner
// exposes for each gain stage. Mirrored here from rtl2832u so
// the sweep package doesn't drag the SDR library into its
// import surface — callers that already depend on rtl2832u can
// cross-check.
const MaxStep = 15

// readChunkSize matches the rtl2832u URB size: a 32 KiB chunk
// at 2.4 MS/s is ~3.4 ms of samples, sized so one Read maps to
// one URB completion. Tuning this lower buys nothing
// (sub-millisecond chunks still gate on the URB ring's
// scheduling); larger doesn't help because the demod processes
// in chunks anyway.
const readChunkSize = 32 * 1024

// Receiver is the subset of *rtl2832u.Receiver the sweep needs:
// a sampleReader to drive the measurement windows plus the
// per-stage gain setters to walk the grid.
type Receiver interface {
	Read(ctx context.Context, p []byte) (int, error)
	SetLNAGain(step uint8) error
	SetMixerGain(step uint8) error
	SetVGAGain(step uint8) error
}

// Processor is the subset of *demod.Demodulator the sweep
// needs: convert an IQ chunk into the frames that get fed to
// Metrics.Ingest. Defined as an interface so callers that
// already hold the concrete type (cmd/demod1090) and callers
// that hold an interface (uAirwaves's pkg/adsb.Demodulator)
// can both pass their value directly without an adapter.
type Processor interface {
	Process(samples []byte) []demod.Frame
}

// Config tunes Run's grid resolution and per-cell timing.
//
// Stride controls grid resolution. Stride=5 → {0,5,10,15} per
// axis = 4 values × 3 axes = 64 cells. Stride=3 → {0,3,6,9,12,15}
// = 6 × 3 = 216 cells (much slower). Run always probes both 0
// and MaxStep so the corners of the grid are sampled even when
// the stride doesn't divide MaxStep (e.g. Stride=4 →
// {0,4,8,12,15}).
//
// SettleDelay is how long Run waits after each cell's gain
// writes before opening the measurement window. The R820T2
// tuner settles in sub-ms; the dominant component is the URB
// ring at the rtl2832u layer (~110 ms residency). 500 ms is
// the safe default.
//
// MeasureWindow is how long Run counts frames at each cell.
// ADS-B traffic is bursty (~100 frames/s aggregate; each
// aircraft transmits a few times/sec), so the window has to be
// long enough that the count isn't dominated by burst luck.
// 1 s × 64 cells = ~96 s total walk time, which is tolerable
// for a daemon startup or a local-SDR boot.
//
// PollInterval is the granularity at which Run checks for
// context cancellation during the sleep phases. 50 ms keeps
// the walker responsive to cancel without spinning.
type Config struct {
	Stride        int
	SettleDelay   time.Duration
	MeasureWindow time.Duration
	PollInterval  time.Duration
}

// Default returns the production settings: stride 5 (64 cells),
// 500 ms settle, 1 s measure, 50 ms poll. ~96 s total walk.
func Default() Config {
	const (
		defaultStride        = 5
		defaultSettleDelay   = 500 * time.Millisecond
		defaultMeasureWindow = 1 * time.Second
		defaultPollInterval  = 50 * time.Millisecond
	)

	return Config{
		Stride:        defaultStride,
		SettleDelay:   defaultSettleDelay,
		MeasureWindow: defaultMeasureWindow,
		PollInterval:  defaultPollInterval,
	}
}

// Result is the winning cell Run returns. Yield is the measured
// DF17/18-valid frames per second at (LNA, Mix, VGA).
type Result struct {
	LNA   uint8
	Mix   uint8
	VGA   uint8
	Yield float64
}

// Metrics is the atomic-counter object Run uses to score cells.
// Exposed so callers can:
//   - share a single Metrics across multiple Run invocations and
//     observe the cumulative valid-frame count across the
//     daemon's lifetime;
//   - call Ingest from outside the sweep (e.g. a TUI that wants
//     to count frames during the sweep window using the same
//     definition Run uses for scoring).
//
// Concurrent use is safe — all fields are atomic.
type Metrics struct {
	df17Valid atomic.Uint64
}

// Ingest updates the counter for a single frame using Run's
// "valid DF17 or DF18" rule. Anything else is ignored.
func (m *Metrics) Ingest(frame demod.Frame) {
	const (
		dfExtendedSquitter = 17
		dfNonTransponderES = 18
	)

	if (frame.DF == dfExtendedSquitter || frame.DF == dfNonTransponderES) && frame.CRC == 0 {
		m.df17Valid.Add(1)
	}
}

// Snapshot returns the current valid-frame count.
func (m *Metrics) Snapshot() uint64 { return m.df17Valid.Load() }

// StepsForStride returns the ladder positions to probe on a
// single dimension for the given stride. Always includes 0 and
// MaxStep so the corners of the grid are sampled. Stride ≤ 0 is
// treated as 1 (full ladder).
//
// Exported so callers (e.g. UI code) can preview the grid size
// without having to call Run.
func StepsForStride(stride int) []uint8 {
	if stride <= 0 {
		stride = 1
	}

	steps := make([]uint8, 0, (MaxStep/stride)+2) //nolint:mnd // +2 = both endpoints.
	for s := 0; s <= MaxStep; s += stride {
		steps = append(steps, uint8(s)) //nolint:gosec // s bounded by MaxStep.
	}

	if len(steps) == 0 || steps[len(steps)-1] != MaxStep {
		steps = append(steps, MaxStep)
	}

	return steps
}

// Run performs the 3D LNA × Mix × VGA gain sweep. Returns the
// winning Result, or an error from the gain setter, the sampler,
// or ctx cancellation.
//
// metrics must be non-nil. Callers that don't share a Metrics
// across runs can pass &Metrics{} for a fresh per-run counter.
// logger must be non-nil; pass slog.New(slog.DiscardHandler) to
// silence.
//
// Run does NOT apply the winning cell at the end — the caller
// decides what to do with the Result (apply, log, persist).
func Run(
	ctx context.Context,
	rcv Receiver,
	processor Processor,
	cfg Config,
	metrics *Metrics,
	logger *slog.Logger,
) (Result, error) {
	steps := StepsForStride(cfg.Stride)
	total := len(steps) * len(steps) * len(steps)

	logger.Info("sweep starting",
		slog.Int("cells", total),
		slog.Duration("settle_per_cell", cfg.SettleDelay),
		slog.Duration("measure_per_cell", cfg.MeasureWindow),
		slog.Duration("estimated_total", time.Duration(total)*(cfg.SettleDelay+cfg.MeasureWindow)),
	)

	best, bestKnown, err := walkGrid(ctx, rcv, processor, cfg, steps, metrics, logger)
	if err != nil {
		return Result{}, err
	}

	if !bestKnown {
		return Result{}, ErrNoCells
	}

	logger.Info("sweep complete",
		slog.Int("lna", int(best.LNA)),
		slog.Int("mix", int(best.Mix)),
		slog.Int("vga", int(best.VGA)),
		slog.Float64("yield_df17_valid_per_s", best.Yield),
	)

	return best, nil
}

// walkGrid is the triple-loop body of Run, factored out so Run
// stays inside revive's funlen budget.
func walkGrid(
	ctx context.Context,
	rcv Receiver,
	processor Processor,
	cfg Config,
	steps []uint8,
	metrics *Metrics,
	logger *slog.Logger,
) (Result, bool, error) {
	var (
		best      Result
		bestKnown bool
		cells     int
	)

	total := len(steps) * len(steps) * len(steps)

	for _, lna := range steps {
		for _, mix := range steps {
			for _, vga := range steps {
				cells++

				cell, err := probeCell(ctx, rcv, processor, cfg, metrics, lna, mix, vga)
				if err != nil {
					return Result{}, false, err
				}

				logger.Debug("sweep cell",
					slog.Int("cell", cells), slog.Int("total", total),
					slog.Int("lna", int(lna)), slog.Int("mix", int(mix)), slog.Int("vga", int(vga)),
					slog.Float64("yield_df17_valid_per_s", cell.Yield),
				)

				if !bestKnown || cell.Yield > best.Yield {
					best = cell
					bestKnown = true
				}
			}
		}
	}

	return best, bestKnown, nil
}

// probeCell writes one cell, settles, samples for the
// measurement window, and returns the cell's yield.
func probeCell(
	ctx context.Context,
	rcv Receiver,
	processor Processor,
	cfg Config,
	metrics *Metrics,
	lna, mix, vga uint8,
) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("sweep cancelled: %w", err)
	}

	if err := writeCell(rcv, lna, mix, vga); err != nil {
		return Result{}, fmt.Errorf("sweep: %w", err)
	}

	if !sleepCtx(ctx, cfg.SettleDelay, cfg.PollInterval) {
		return Result{}, fmt.Errorf("sweep cancelled: %w", ctx.Err())
	}

	before := metrics.Snapshot()

	if err := sampleWindow(ctx, rcv, processor, metrics, cfg.MeasureWindow); err != nil {
		return Result{}, err
	}

	after := metrics.Snapshot()
	yield := yieldFromDelta(before, after, cfg.MeasureWindow)

	return Result{LNA: lna, Mix: mix, VGA: vga, Yield: yield}, nil
}

// writeCell sets all three gain stages in LNA → Mix → VGA order
// (matching the rtl-probe convention so behavioural traces line
// up). Wraps each error with the stage name + step so a USB
// failure points at the offender.
func writeCell(rcv Receiver, lna, mix, vga uint8) error {
	if err := rcv.SetLNAGain(lna); err != nil {
		return fmt.Errorf("set LNA=%d: %w", lna, err)
	}

	if err := rcv.SetMixerGain(mix); err != nil {
		return fmt.Errorf("set Mix=%d: %w", mix, err)
	}

	if err := rcv.SetVGAGain(vga); err != nil {
		return fmt.Errorf("set VGA=%d: %w", vga, err)
	}

	return nil
}

// sampleWindow drives rcv.Read → processor.Process for window
// duration, feeding every frame into metrics.Ingest. Returns
// when the deadline elapses or ctx is cancelled; surfaces only
// real I/O errors (not ctx-cancellation / EOF).
//
// Read may block on URBs for a few ms each; the loop checks the
// deadline before each Read so we don't overshoot by more than
// one URB period.
func sampleWindow(
	ctx context.Context,
	rcv Receiver,
	processor Processor,
	metrics *Metrics,
	window time.Duration,
) error {
	iqBuf := make([]byte, readChunkSize)
	deadline := time.Now().Add(window)

	for time.Now().Before(deadline) {
		count, err := rcv.Read(ctx, iqBuf)
		if count > 0 {
			for _, frame := range processor.Process(iqBuf[:count]) {
				metrics.Ingest(frame)
			}
		}

		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
				errors.Is(err, io.EOF) {
				return nil
			}

			return fmt.Errorf("sweep: read: %w", err)
		}
	}

	return nil
}

// yieldFromDelta computes frames-per-second from before / after
// counter snapshots. Clamps to 0 when before > after — the only
// way the counter goes backwards is the operator zeroing it
// from another goroutine during the measurement window, which
// invalidates the cell's reading; treating it as zero yield
// lets the walk continue without aborting.
func yieldFromDelta(before, after uint64, window time.Duration) float64 {
	if after < before {
		return 0
	}

	delta := after - before

	return float64(delta) / window.Seconds()
}

// sleepCtx is the cancellation-aware sleep. Polls on poll
// intervals so a cancel reaches the walker within at most one
// poll period. Returns false if ctx was cancelled, true if the
// full duration elapsed.
func sleepCtx(ctx context.Context, total, poll time.Duration) bool {
	if poll <= 0 || poll > total {
		poll = total
	}

	deadline := time.Now().Add(total)

	for time.Now().Before(deadline) {
		step := min(time.Until(deadline), poll)

		select {
		case <-ctx.Done():
			return false
		case <-time.After(step):
		}
	}

	return true
}

// Apply writes the cell defined by r to the receiver. Provided
// as a convenience for callers that want to apply Run's result
// directly without restating the writeCell sequence.
func (r Result) Apply(rcv Receiver) error {
	if err := writeCell(rcv, r.LNA, r.Mix, r.VGA); err != nil {
		return fmt.Errorf("sweep: apply result: %w", err)
	}

	return nil
}
