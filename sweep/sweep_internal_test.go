package sweep

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperized/demod1090/demod"
)

// errSweepTest is the static sentinel for sweep tests that want
// to assert an error propagates through.
var errSweepTest = errors.New("sweep test error")

func TestMetricsIngestCountsValidExtendedSquitter(t *testing.T) {
	t.Parallel()

	const (
		dfExtendedSquitter = 17
		dfNonTransponderES = 18
		dfSurveillanceAlt  = 4
	)

	metrics := &Metrics{}

	metrics.Ingest(demod.Frame{DF: dfExtendedSquitter, CRC: 0})
	metrics.Ingest(demod.Frame{DF: dfNonTransponderES, CRC: 0})
	metrics.Ingest(demod.Frame{DF: dfExtendedSquitter, CRC: 0x123456}) // bad CRC
	metrics.Ingest(demod.Frame{DF: dfSurveillanceAlt, CRC: 0})         // wrong DF

	if got := metrics.Snapshot(); got != 2 {
		t.Errorf("Snapshot = %d, want 2", got)
	}
}

func TestStepsForStride(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		stride int
		want   []uint8
	}{
		{"stride_5", 5, []uint8{0, 5, 10, 15}},
		{"stride_3", 3, []uint8{0, 3, 6, 9, 12, 15}},
		{"stride_4_appends_15", 4, []uint8{0, 4, 8, 12, 15}},
		{"stride_zero_clamps_to_one", 0, []uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}},
		{"stride_15_just_endpoints", 15, []uint8{0, 15}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := StepsForStride(testCase.stride)
			if len(got) != len(testCase.want) {
				t.Fatalf("len = %d, want %d (%v)", len(got), len(testCase.want), got)
			}

			for i, want := range testCase.want {
				if got[i] != want {
					t.Errorf("[%d] = %d, want %d", i, got[i], want)
				}
			}
		})
	}
}

func TestYieldFromDeltaClampsNegative(t *testing.T) {
	t.Parallel()

	if got := yieldFromDelta(100, 50, time.Second); got != 0 {
		t.Errorf("backwards counter should yield 0, got %v", got)
	}

	if got := yieldFromDelta(10, 30, time.Second); got != 20 {
		t.Errorf("20 frames / 1s = %v, want 20", got)
	}

	if got := yieldFromDelta(0, 10, 2*time.Second); got != 5 {
		t.Errorf("10 frames / 2s = %v, want 5", got)
	}
}

func TestSleepCtxRespectsCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if sleepCtx(ctx, time.Second, time.Millisecond) {
		t.Error("sleepCtx returned true on cancelled context; want false")
	}
}

func TestSleepCtxCompletesWithoutCancel(t *testing.T) {
	t.Parallel()

	if !sleepCtx(t.Context(), 5*time.Millisecond, time.Millisecond) {
		t.Error("sleepCtx returned false despite running to completion")
	}
}

// chunkedSampler returns a fixed payload N times then signals
// EOF. Drives sampleWindow / Run without real silicon.
type chunkedSampler struct {
	payload   []byte
	remaining atomic.Int64
	delay     time.Duration
	err       error
}

func newChunkedSampler(payload []byte, count int, delay time.Duration) *chunkedSampler {
	s := &chunkedSampler{payload: payload, delay: delay}
	s.remaining.Store(int64(count))

	return s
}

func (s *chunkedSampler) Read(ctx context.Context, dst []byte) (int, error) {
	if s.delay > 0 {
		select {
		case <-ctx.Done():
			return 0, ctx.Err() //nolint:wrapcheck // test fake.
		case <-time.After(s.delay):
		}
	}

	if s.err != nil {
		return 0, s.err
	}

	if s.remaining.Add(-1) < 0 {
		return 0, io.EOF
	}

	return copy(dst, s.payload), nil
}

func TestSampleWindowRespectsDeadline(t *testing.T) {
	t.Parallel()

	sampler := newChunkedSampler(make([]byte, 1024), 1_000_000, 0)
	dem := demod.New()
	metrics := &Metrics{}

	start := time.Now()

	if err := sampleWindow(t.Context(), &readOnlyReceiver{r: sampler}, dem, metrics, 20*time.Millisecond); err != nil {
		t.Fatalf("sampleWindow: %v", err)
	}

	elapsed := time.Since(start)
	if elapsed < 15*time.Millisecond || elapsed > 200*time.Millisecond {
		t.Errorf("elapsed = %v, want within ~20 ms of the 20 ms window", elapsed)
	}
}

func TestSampleWindowReturnsOnEOF(t *testing.T) {
	t.Parallel()

	sampler := newChunkedSampler(make([]byte, 1024), 1, 0)
	dem := demod.New()
	metrics := &Metrics{}

	if err := sampleWindow(t.Context(), &readOnlyReceiver{r: sampler}, dem, metrics, time.Second); err != nil {
		t.Errorf("EOF should be swallowed, got %v", err)
	}
}

func TestSampleWindowSurfacesRealError(t *testing.T) {
	t.Parallel()

	sampler := newChunkedSampler(make([]byte, 1024), 1, 0)
	sampler.err = errSweepTest

	dem := demod.New()
	metrics := &Metrics{}

	err := sampleWindow(t.Context(), &readOnlyReceiver{r: sampler}, dem, metrics, time.Second)
	if !errors.Is(err, errSweepTest) {
		t.Errorf("err = %v, want wrapped %v", err, errSweepTest)
	}
}

// readOnlyReceiver satisfies the Receiver interface but routes
// Set* calls to no-ops. Used by tests that only exercise the
// sample-window path.
type readOnlyReceiver struct {
	r *chunkedSampler
}

func (r *readOnlyReceiver) Read(ctx context.Context, dst []byte) (int, error) {
	return r.r.Read(ctx, dst)
}

func (*readOnlyReceiver) SetLNAGain(uint8) error   { return nil }
func (*readOnlyReceiver) SetMixerGain(uint8) error { return nil }
func (*readOnlyReceiver) SetVGAGain(uint8) error   { return nil }

// fakeReceiver is the full sweep fake: tracks per-stage step,
// counts setter calls, and arms a one-shot bump (deterministic,
// no sleep races) on the next Read after each SetVGAGain.
type fakeReceiver struct {
	chunkedSampler

	mu            sync.Mutex
	lna, mix, vga uint8
	lnaCalls      int
	mixCalls      int
	vgaCalls      int
	forceErr      error
	metrics       *Metrics
	yieldByXYZ    map[[3]uint8]uint64
	armed         atomic.Bool
}

func newFakeReceiver(metrics *Metrics, yieldByXYZ map[[3]uint8]uint64) *fakeReceiver {
	rcv := &fakeReceiver{
		metrics:    metrics,
		yieldByXYZ: yieldByXYZ,
	}
	rcv.payload = make([]byte, 1024)
	rcv.remaining.Store(1_000_000)

	return rcv
}

func (r *fakeReceiver) SetLNAGain(step uint8) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lnaCalls++
	r.lna = step

	return r.forceErr
}

func (r *fakeReceiver) SetMixerGain(step uint8) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.mixCalls++
	r.mix = step

	return r.forceErr
}

func (r *fakeReceiver) SetVGAGain(step uint8) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.vgaCalls++
	r.vga = step

	if r.forceErr != nil {
		return r.forceErr
	}

	r.armed.Store(true)

	return nil
}

func (r *fakeReceiver) Read(ctx context.Context, dst []byte) (int, error) {
	count, err := r.chunkedSampler.Read(ctx, dst)

	if count > 0 && r.armed.CompareAndSwap(true, false) {
		r.mu.Lock()
		key := [3]uint8{r.lna, r.mix, r.vga}
		r.mu.Unlock()

		if bump, ok := r.yieldByXYZ[key]; ok {
			for range bump {
				r.metrics.df17Valid.Add(1)
			}
		}
	}

	return count, err
}

// fastConfig collapses Stride / Settle / Measure / Poll to the
// shortest values that still exercise the wait paths. Stride
// 15 → 2³ = 8 cells.
func fastConfig() Config {
	return Config{
		Stride:        15,
		SettleDelay:   time.Millisecond,
		MeasureWindow: 5 * time.Millisecond,
		PollInterval:  time.Millisecond,
	}
}

func TestRunPicksHighestYieldCell(t *testing.T) {
	t.Parallel()

	metrics := &Metrics{}
	rcv := newFakeReceiver(metrics, map[[3]uint8]uint64{
		{0, 0, 0}:    1,
		{0, 0, 15}:   2,
		{0, 15, 0}:   3,
		{0, 15, 15}:  4,
		{15, 0, 0}:   5,
		{15, 0, 15}:  6,
		{15, 15, 0}:  7,
		{15, 15, 15}: 50, // clear winner
	})
	dem := demod.New()
	logger := slog.New(slog.DiscardHandler)

	best, err := Run(t.Context(), rcv, dem, fastConfig(), metrics, logger)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if best.LNA != 15 || best.Mix != 15 || best.VGA != 15 {
		t.Errorf("best = LNA=%d Mix=%d VGA=%d, want 15/15/15", best.LNA, best.Mix, best.VGA)
	}

	if best.Yield != 10_000 {
		t.Errorf("best.Yield = %v, want 10000 (50 frames / 5 ms)", best.Yield)
	}

	// Run no longer applies — caller does. Expect cells (8)
	// writes per stage, NOT cells+1.
	const totalCells = 8
	if rcv.lnaCalls != totalCells || rcv.mixCalls != totalCells || rcv.vgaCalls != totalCells {
		t.Errorf("setter calls = LNA=%d Mix=%d VGA=%d, want %d each",
			rcv.lnaCalls, rcv.mixCalls, rcv.vgaCalls, totalCells)
	}
}

func TestRunCancelExits(t *testing.T) {
	t.Parallel()

	metrics := &Metrics{}
	rcv := newFakeReceiver(metrics, map[[3]uint8]uint64{})
	dem := demod.New()
	logger := slog.New(slog.DiscardHandler)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := Run(ctx, rcv, dem, fastConfig(), metrics, logger)
	if err == nil {
		t.Error("cancelled Run returned nil error")
	}
}

func TestRunSetterErrorPropagates(t *testing.T) {
	t.Parallel()

	metrics := &Metrics{}
	rcv := newFakeReceiver(metrics, map[[3]uint8]uint64{})
	rcv.forceErr = errSweepTest

	dem := demod.New()
	logger := slog.New(slog.DiscardHandler)

	_, err := Run(t.Context(), rcv, dem, fastConfig(), metrics, logger)
	if !errors.Is(err, errSweepTest) {
		t.Errorf("err = %v, want wrapped %v", err, errSweepTest)
	}
}

func TestResultApply(t *testing.T) {
	t.Parallel()

	metrics := &Metrics{}
	rcv := newFakeReceiver(metrics, map[[3]uint8]uint64{})

	result := Result{LNA: 7, Mix: 11, VGA: 3}
	if err := result.Apply(rcv); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if rcv.lna != 7 || rcv.mix != 11 || rcv.vga != 3 {
		t.Errorf("Apply did not set all stages: %+v", rcv)
	}
}

func TestResultApplyPropagatesError(t *testing.T) {
	t.Parallel()

	metrics := &Metrics{}
	rcv := newFakeReceiver(metrics, map[[3]uint8]uint64{})
	rcv.forceErr = errSweepTest

	err := Result{LNA: 1, Mix: 2, VGA: 3}.Apply(rcv)
	if !errors.Is(err, errSweepTest) {
		t.Errorf("Apply err = %v, want wrapped %v", err, errSweepTest)
	}
}

func TestDefaultConfigSensibleValues(t *testing.T) {
	t.Parallel()

	cfg := Default()
	if cfg.Stride <= 0 {
		t.Errorf("Stride = %d, want > 0", cfg.Stride)
	}

	if cfg.SettleDelay <= 0 || cfg.MeasureWindow <= 0 || cfg.PollInterval <= 0 {
		t.Errorf("Default returned a zero-duration field: %+v", cfg)
	}
}
