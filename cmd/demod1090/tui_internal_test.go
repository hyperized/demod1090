package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hyperized/demod1090/demod"
	"github.com/hyperized/rtl2832u"
)

// errTUITest is the static sentinel for tests that need to assert
// an error propagated through the model. Reused so err113 stays
// happy.
var errTUITest = errors.New("demod1090 tui test error")

func TestOnOff(t *testing.T) {
	t.Parallel()

	if onOff(true) != "on" {
		t.Errorf("onOff(true) = %q, want on", onOff(true))
	}

	if onOff(false) != "off" {
		t.Errorf("onOff(false) = %q, want off", onOff(false))
	}
}

func TestDFLabel(t *testing.T) {
	t.Parallel()

	cases := []struct {
		df   uint8
		want string
	}{
		{dfShortAirAir, "ACAS-S"},
		{dfSurveillanceAlt, "Surv-A"},
		{dfSurveillanceID, "Surv-I"},
		{dfAllCallReply, "AllCall"},
		{dfLongAirAir, "ACAS-L"},
		{dfExtendedSquitter, dfLabelADSB},
		{dfNonTransponderES, dfLabelADSBNonXponder},
		{dfCommBAltitude, "CommB-A"},
		{dfCommBIdentity, "CommB-I"},
		{255, dfLabelOther}, // unknown DF falls through
	}

	for _, tc := range cases {
		if got := dfLabel(tc.df); got != tc.want {
			t.Errorf("dfLabel(%d) = %q, want %q", tc.df, got, tc.want)
		}
	}
}

func TestClampGainStep(t *testing.T) {
	t.Parallel()

	if got := clampGainStep(-5); got != 0 {
		t.Errorf("clampGainStep(-5) = %d, want 0", got)
	}

	if got := clampGainStep(100); got != tuiMaxR860Step {
		t.Errorf("clampGainStep(100) = %d, want %d", got, tuiMaxR860Step)
	}

	if got := clampGainStep(7); got != 7 {
		t.Errorf("clampGainStep(7) = %d, want 7", got)
	}
}

func TestExtractDisplayICAO(t *testing.T) {
	t.Parallel()

	// DF17/18/11 → AA from bytes 1-3.
	esFrame := demod.Frame{
		DF:    dfExtendedSquitter,
		Bytes: []byte{0x8d, 0xab, 0xcd, 0xef, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
	}

	if got := extractDisplayICAO(esFrame); got != 0xabcdef {
		t.Errorf("ES AA extract = %06X, want abcdef", got)
	}

	// DF4 / overlay DFs → CRC residual.
	survFrame := demod.Frame{DF: dfSurveillanceAlt, CRC: 0x123456}

	if got := extractDisplayICAO(survFrame); got != 0x123456 {
		t.Errorf("Surv CRC overlay = %06X, want 123456", got)
	}

	// Unknown DF → 0.
	other := demod.Frame{DF: 99, CRC: 0x999999}

	if got := extractDisplayICAO(other); got != 0 {
		t.Errorf("unknown DF = %06X, want 0", got)
	}

	// ES too short → 0 (bytes < 4).
	short := demod.Frame{DF: dfExtendedSquitter, Bytes: []byte{0x8d}}

	if got := extractDisplayICAO(short); got != 0 {
		t.Errorf("short ES bytes = %06X, want 0", got)
	}
}

func TestBumpDFCount(t *testing.T) {
	t.Parallel()

	counts := make(map[uint8]uint64)

	var other uint64

	bumpDFCount(counts, &other, dfExtendedSquitter)
	bumpDFCount(counts, &other, dfExtendedSquitter)
	bumpDFCount(counts, &other, dfAllCallReply)
	bumpDFCount(counts, &other, 99) // not tracked

	if counts[dfExtendedSquitter] != 2 {
		t.Errorf("DF17 count = %d, want 2", counts[dfExtendedSquitter])
	}

	if counts[dfAllCallReply] != 1 {
		t.Errorf("DF11 count = %d, want 1", counts[dfAllCallReply])
	}

	if other != 1 {
		t.Errorf("other = %d, want 1", other)
	}
}

func TestModelIngestUpdatesAllCounters(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), false)

	// Three frames: DF17 clean, DF17 corrected, DF11.
	frames := []demod.Frame{
		{DF: dfExtendedSquitter, CRC: 0, Errors: 0, WallTime: time.Now(),
			Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}},
		{DF: dfExtendedSquitter, CRC: 0, Errors: 1, WallTime: time.Now(),
			Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}},
		{DF: dfAllCallReply, CRC: 0, WallTime: time.Now(),
			Bytes: []byte{0x5d, 4, 5, 6, 0, 0, 0}},
	}

	for _, f := range frames {
		model.ingest(f)
	}

	snap := model.snapshot()

	if snap.totalRecv != 3 {
		t.Errorf("totalRecv = %d, want 3", snap.totalRecv)
	}

	if snap.dfCounts[dfExtendedSquitter] != 2 {
		t.Errorf("DF17 count = %d, want 2", snap.dfCounts[dfExtendedSquitter])
	}

	if snap.dfCounts[dfAllCallReply] != 1 {
		t.Errorf("DF11 count = %d, want 1", snap.dfCounts[dfAllCallReply])
	}

	if snap.df17Valid != 2 {
		t.Errorf("df17Valid = %d, want 2 (both DF17 had CRC=0)", snap.df17Valid)
	}

	if snap.corrected != 1 {
		t.Errorf("corrected = %d, want 1", snap.corrected)
	}

	if len(snap.stream) != 3 {
		t.Errorf("stream len = %d, want 3", len(snap.stream))
	}
}

func TestModelStreamRingEviction(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), false)

	// Push 1 more than capacity; the oldest should be evicted.
	for i := range tuiStreamCapacity + 5 {
		model.ingest(demod.Frame{
			DF:       dfExtendedSquitter,
			Bytes:    []byte{0x8d, byte(i), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			WallTime: time.Now(),
		})
	}

	snap := model.snapshot()
	if len(snap.stream) != tuiStreamCapacity {
		t.Errorf("stream len = %d, want %d (ring should cap)", len(snap.stream), tuiStreamCapacity)
	}

	// Oldest entry should be index 5 of the original sequence.
	if snap.stream[0].bytes[1] != 5 {
		t.Errorf("oldest entry = %d, want 5", snap.stream[0].bytes[1])
	}
}

func TestModelReset(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, false)

	// Drive a couple of frames into the model.
	model.ingest(demod.Frame{DF: dfExtendedSquitter, WallTime: time.Now(),
		Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}})
	model.recordSamplerError(errTUITest)
	model.recordControlOK("test summary")

	// Force the demod's preamble counter to advance so reset's
	// baseline-rebaseline is observable.
	dem.Process(make([]byte, 1024))

	model.reset()

	snap := model.snapshot()
	if snap.totalRecv != 0 || snap.df17Valid != 0 {
		t.Errorf("reset failed to zero counters: %+v", snap)
	}

	if snap.lastErr != nil {
		t.Errorf("reset failed to clear lastErr: %v", snap.lastErr)
	}

	if snap.lastControlOK != "" {
		t.Errorf("reset failed to clear lastControlOK: %q", snap.lastControlOK)
	}

	if snap.preambleCandidates != 0 {
		t.Errorf("reset failed to rebaseline preambles: %d", snap.preambleCandidates)
	}
}

func TestModelGainState(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)

	snap := model.snapshot()
	if snap.gain.lnaStep != tuiMaxR860Step {
		t.Errorf("initial LNA = %d, want %d", snap.gain.lnaStep, tuiMaxR860Step)
	}

	if !snap.gainEnabled {
		t.Error("gainEnabled should be true when constructed with gainEnabled=true")
	}

	model.setGain(gainState{lnaStep: 5, mixerStep: 6, vgaStep: 7, biasOn: true})

	snap = model.snapshot()
	if snap.gain.lnaStep != 5 || !snap.gain.biasOn {
		t.Errorf("setGain did not propagate: %+v", snap.gain)
	}
}

func TestComputeRateZeroWhenNoFrames(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), false)

	if got := model.computeRate(); got != 0 {
		t.Errorf("computeRate on empty model = %v, want 0", got)
	}
}

func TestComputeRateAccumulatesAcrossBuckets(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), false)

	// Stamp 10 frames at one wall-second, all should land in the
	// same bucket → rate = 10 frames / 10s window = 1/s.
	now := time.Unix(1_700_000_000, 0)

	for range 10 {
		model.ingest(demod.Frame{DF: dfExtendedSquitter, WallTime: now,
			Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}})
	}

	if got := model.computeRate(); got != 1.0 {
		t.Errorf("computeRate = %v, want 1.0 (10 frames spread over 10s window)", got)
	}
}

func TestRenderHeaderIncludesAllCounters(t *testing.T) {
	t.Parallel()

	snap := tuiSnapshot{
		totalRecv:          1234,
		preambleCandidates: 5678,
		frameRate:          12.3,
		corrected:          5,
		df17Valid:          900,
	}

	got := renderHeader(snap)
	for _, want := range []string{"frames=1234", "preambles=5678", "rate=12.3", "corrected=5", "DF17-valid=900"} {
		if !strings.Contains(got, want) {
			t.Errorf("header missing %q: %q", want, got)
		}
	}
}

func TestRenderStatusGainOnlyWhenEnabled(t *testing.T) {
	t.Parallel()

	noGain := renderStatus(tuiSnapshot{permissive: true})
	if strings.Contains(noGain, "gain=") {
		t.Errorf("replay-mode status should not show gain: %q", noGain)
	}

	withGain := renderStatus(tuiSnapshot{
		gainEnabled: true,
		gain:        gainState{lnaStep: 12, mixerStep: 15, vgaStep: 15, biasOn: false},
	})
	if !strings.Contains(withGain, "gain=LNA=12") {
		t.Errorf("SDR-mode status missing gain block: %q", withGain)
	}
}

func TestRenderStatusShowsControlOK(t *testing.T) {
	t.Parallel()

	got := renderStatus(tuiSnapshot{lastControlOK: "test result"})
	if !strings.Contains(got, "test result") {
		t.Errorf("status missing lastControlOK: %q", got)
	}
}

func TestRenderFooterErrorBranch(t *testing.T) {
	t.Parallel()

	got := renderFooter(tuiSnapshot{lastErr: errTUITest})
	if !strings.Contains(got, "sampler error") {
		t.Errorf("error footer missing sampler error: %q", got)
	}
}

func TestRenderFooterIncludesGainKeysOnlyWhenEnabled(t *testing.T) {
	t.Parallel()

	noGain := renderFooter(tuiSnapshot{})
	if strings.Contains(noGain, "auto-tune") || strings.Contains(noGain, "LNA") {
		t.Errorf("replay footer should not show gain keys: %q", noGain)
	}

	withGain := renderFooter(tuiSnapshot{gainEnabled: true})
	for _, want := range []string{"LNA", "Mix", "VGA", "bias", "auto-tune"} {
		if !strings.Contains(withGain, want) {
			t.Errorf("SDR footer missing %q: %q", want, withGain)
		}
	}
}

func TestRenderDFPaneEmptyHandling(t *testing.T) {
	t.Parallel()

	if got := renderDFPane(tuiSnapshot{}, 0, 10); got != "" {
		t.Errorf("zero width should render empty: %q", got)
	}

	if got := renderDFPane(tuiSnapshot{}, 40, 0); got != "" {
		t.Errorf("zero height should render empty: %q", got)
	}
}

func TestRenderDFPaneShowsRowsForTracked(t *testing.T) {
	t.Parallel()

	snap := tuiSnapshot{
		dfCounts: map[uint8]uint64{dfExtendedSquitter: 100, dfAllCallReply: 50},
		dfOther:  3,
	}

	got := renderDFPane(snap, 60, 20)
	if !strings.Contains(got, dfLabelADSB) {
		t.Errorf("DF pane missing ADS-B row: %q", got)
	}

	if !strings.Contains(got, "AllCall") {
		t.Errorf("DF pane missing AllCall row: %q", got)
	}

	if !strings.Contains(got, dfLabelOther) {
		t.Errorf("DF pane missing other row: %q", got)
	}
}

func TestRenderStreamPaneRendersNewestFirst(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	stream := []streamEntry{
		{at: now, df: dfAllCallReply, icao: 0x111111, bytes: []byte{0, 0, 0, 0, 0, 0, 0}},
		{at: now.Add(time.Second), df: dfExtendedSquitter, icao: 0xabcdef,
			bytes: []byte{0x8d, 0xab, 0xcd, 0xef, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}},
	}

	got := renderStreamPane(tuiSnapshot{stream: stream}, 80, 5)
	lines := strings.Split(got, "\n")

	if len(lines) != 2 {
		t.Fatalf("rows = %d, want 2", len(lines))
	}

	if !strings.Contains(lines[0], "ABCDEF") {
		t.Errorf("first line should be the newest entry (ABCDEF): %q", lines[0])
	}

	if !strings.Contains(lines[1], "111111") {
		t.Errorf("second line should be older entry (111111): %q", lines[1])
	}
}

func TestRenderStreamPaneEmptyStream(t *testing.T) {
	t.Parallel()

	if got := renderStreamPane(tuiSnapshot{}, 80, 5); got != "" {
		t.Errorf("empty stream should render empty: %q", got)
	}
}

func TestFormatStreamRowEcMarkAndTrunc(t *testing.T) {
	t.Parallel()

	entry := streamEntry{
		at: time.Unix(0, 0), df: dfExtendedSquitter,
		icao: 0xabcdef, mag: 200, errors: 1,
		bytes: []byte{0x8d, 0xab, 0xcd, 0xef, 0x58, 0x12, 0x34, 0x56, 0xab, 0, 0, 0, 0, 0},
	}

	full := formatStreamRow(entry, 200)
	if !strings.Contains(full, "ec=1") {
		t.Errorf("ec=1 marker missing for corrected frame: %q", full)
	}

	if !strings.Contains(full, "8dabcdef") {
		t.Errorf("hex prefix missing: %q", full)
	}

	narrow := formatStreamRow(entry, 30)
	if len(narrow) > 30 {
		t.Errorf("narrow row not truncated: len=%d, want ≤30", len(narrow))
	}
}

func TestHandleToggleKeyP(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, false)

	if !handleToggleKey(dem, model, 'p') {
		t.Fatal("'p' was not consumed")
	}

	if !dem.PermissivePreamble() {
		t.Error("'p' did not turn permissive on")
	}

	handleToggleKey(dem, model, 'P')

	if dem.PermissivePreamble() {
		t.Error("'P' did not turn permissive off")
	}
}

func TestHandleToggleKeyE(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, false)

	handleToggleKey(dem, model, 'e')

	if !dem.ErrorCorrection() {
		t.Error("'e' did not turn error correction on")
	}

	handleToggleKey(dem, model, 'e')

	if dem.ErrorCorrection() {
		t.Error("'e' did not toggle error correction off")
	}
}

func TestHandleToggleKeyResetsModel(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, false)

	model.ingest(demod.Frame{DF: dfExtendedSquitter, WallTime: time.Now(),
		Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}})

	if !handleToggleKey(dem, model, 'r') {
		t.Fatal("'r' was not consumed")
	}

	if got := model.snapshot().totalRecv; got != 0 {
		t.Errorf("reset via 'r' failed: totalRecv = %d", got)
	}
}

func TestHandleToggleKeyUnrelatedNotConsumed(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, false)

	if handleToggleKey(dem, model, 'x') {
		t.Error("'x' should not be consumed by toggle handler")
	}
}

// stubGainController implements gainController for testing the
// gain keybinds without a real Receiver.
type stubGainController struct {
	lna, mix, vga                uint8
	lnaCalls, mixCalls, vgaCalls int
	biasOn                       bool
	biasCalls                    int
	autoTuneCalls                int
	forceErr                     error
}

func (s *stubGainController) SetLNAGain(step uint8) error {
	s.lnaCalls++
	s.lna = step

	return s.forceErr
}

func (s *stubGainController) SetMixerGain(step uint8) error {
	s.mixCalls++
	s.mix = step

	return s.forceErr
}

func (s *stubGainController) SetVGAGain(step uint8) error {
	s.vgaCalls++
	s.vga = step

	return s.forceErr
}

func (s *stubGainController) SetBiasTee(enable bool) error {
	s.biasCalls++
	s.biasOn = enable

	return s.forceErr
}

func (s *stubGainController) AutoTuneGain(
	_ context.Context, _ rtl2832u.AutoTuneOptions,
) (rtl2832u.AutoTuneResult, error) {
	s.autoTuneCalls++

	return rtl2832u.AutoTuneResult{}, nil
}

func TestApplyGainStepLNA(t *testing.T) {
	t.Parallel()

	gain := &stubGainController{}
	model := newTUIModel(demod.New(), true)

	applyGainStep(gain, model, gainAxisLNA, -1)

	if gain.lna != tuiMaxR860Step-1 {
		t.Errorf("LNA after -1 from max = %d, want %d", gain.lna, tuiMaxR860Step-1)
	}

	if model.snapshot().gain.lnaStep != tuiMaxR860Step-1 {
		t.Errorf("model LNA = %d, want %d", model.snapshot().gain.lnaStep, tuiMaxR860Step-1)
	}
}

func TestApplyGainStepClamp(t *testing.T) {
	t.Parallel()

	gain := &stubGainController{}
	model := newTUIModel(demod.New(), true)

	// Walk up from max; should clamp to max (no underflow).
	applyGainStep(gain, model, gainAxisLNA, +1)

	if got := model.snapshot().gain.lnaStep; got != tuiMaxR860Step {
		t.Errorf("clamp at max failed: %d", got)
	}
}

func TestApplyGainStepRecordsError(t *testing.T) {
	t.Parallel()

	gain := &stubGainController{forceErr: errTUITest}
	model := newTUIModel(demod.New(), true)

	applyGainStep(gain, model, gainAxisVGA, -1)

	if snap := model.snapshot(); !errors.Is(snap.lastErr, errTUITest) {
		t.Errorf("lastErr not recorded: %v", snap.lastErr)
	}
}

func TestToggleBias(t *testing.T) {
	t.Parallel()

	gain := &stubGainController{}
	model := newTUIModel(demod.New(), true)

	toggleBias(gain, model)

	if !gain.biasOn || !model.snapshot().gain.biasOn {
		t.Error("first toggle did not turn bias on")
	}

	toggleBias(gain, model)

	if gain.biasOn || model.snapshot().gain.biasOn {
		t.Error("second toggle did not turn bias off")
	}
}

func TestToggleBiasRecordsError(t *testing.T) {
	t.Parallel()

	gain := &stubGainController{forceErr: errTUITest}
	model := newTUIModel(demod.New(), true)

	toggleBias(gain, model)

	if snap := model.snapshot(); !errors.Is(snap.lastErr, errTUITest) {
		t.Errorf("bias error not recorded: %v", snap.lastErr)
	}

	if model.snapshot().gain.biasOn {
		t.Error("model gain.biasOn flipped despite setter error")
	}
}

func TestHandleGainKeyDispatch(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		key   rune
		check func(s *stubGainController) bool
	}{
		{"l", 'l', func(s *stubGainController) bool { return s.lnaCalls > 0 }},
		{"L", 'L', func(s *stubGainController) bool { return s.lnaCalls > 0 }},
		{"m", 'm', func(s *stubGainController) bool { return s.mixCalls > 0 }},
		{"M", 'M', func(s *stubGainController) bool { return s.mixCalls > 0 }},
		{"v", 'v', func(s *stubGainController) bool { return s.vgaCalls > 0 }},
		{"V", 'V', func(s *stubGainController) bool { return s.vgaCalls > 0 }},
		{"b", 'b', func(s *stubGainController) bool { return s.biasCalls > 0 }},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			gain := &stubGainController{}
			model := newTUIModel(demod.New(), true)

			if !handleGainKey(t.Context(), gain, model, testCase.key) {
				t.Fatalf("key %q not consumed", testCase.key)
			}

			if !testCase.check(gain) {
				t.Errorf("key %q did not call the expected setter", testCase.key)
			}
		})
	}
}

// fastAutoTuneConfig collapses settle / measure / poll to the
// shortest values that still exercise the wait paths, so the
// table-driven walker tests run in tens of milliseconds rather
// than the production ~40 s.
func fastAutoTuneConfig() autoTuneConfig {
	return autoTuneConfig{
		settleDelay:   time.Millisecond,
		measureWindow: 5 * time.Millisecond,
		pollInterval:  time.Millisecond,
	}
}

// autoTuneFakeGain couples a stubGainController to a tuiModel so
// every SetLNAGain call also injects a synthetic df17Valid bump
// corresponding to the yield curve the test wants the walker to
// see at that LNA step. yieldByLNA gives the number of df17Valid
// frames to count during the cell's measurement window.
type autoTuneFakeGain struct {
	stubGainController

	model      *tuiModel
	yieldByLNA map[uint8]uint64
	bumps      sync.WaitGroup
}

func (g *autoTuneFakeGain) SetLNAGain(step uint8) error {
	if err := g.stubGainController.SetLNAGain(step); err != nil {
		return err
	}

	bump, ok := g.yieldByLNA[step]
	if !ok {
		return nil
	}

	// Inject the synthetic frames *during* the walker's measurement
	// window — the walker snapshots df17Valid after settleDelay
	// (1 ms in fastAutoTuneConfig) and again after measureWindow
	// (5 ms later), so wait 2 ms then bump to land in the window.
	g.bumps.Go(func() {
		time.Sleep(2 * time.Millisecond) //nolint:mnd // test-fixture timing tied to fastAutoTuneConfig.

		for range bump {
			g.model.ingest(demod.Frame{
				DF:       dfExtendedSquitter,
				CRC:      0,
				WallTime: time.Now(),
				Bytes:    []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			})
		}
	})

	return nil
}

func TestRunAutoTunePicksLNAWithHighestYield(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &autoTuneFakeGain{
		model: model,
		// Synthetic yield curve: peak at LNA=8.
		yieldByLNA: map[uint8]uint64{
			0: 0, 1: 1, 2: 2, 3: 4, 4: 8, 5: 12, 6: 16, 7: 18,
			8: 20, // peak
			9: 18, 10: 14, 11: 9, 12: 5, 13: 3, 14: 1, 15: 0,
		},
	}

	// Fake clock: the synthetic frames land at a fixed instant inside
	// the measurement window instead of racing the scheduler.
	synctest.Test(t, func(t *testing.T) {
		runAutoTune(t.Context(), gain, model, fastAutoTuneConfig())
		gain.bumps.Wait()
	})

	snap := model.snapshot()
	if !snap.autoTune.completed {
		t.Fatalf("auto-tune not completed: %+v", snap.autoTune)
	}

	if !snap.autoTune.bestKnown {
		t.Fatal("bestKnown false after a completed walk")
	}

	if snap.autoTune.bestLNA != 8 {
		t.Errorf("best LNA = %d, want 8 (synthetic peak)", snap.autoTune.bestLNA)
	}

	// Walker should have applied the winning LNA after the walk.
	if snap.gain.lnaStep != 8 {
		t.Errorf("post-walk gain.lnaStep = %d, want 8 (applied winner)", snap.gain.lnaStep)
	}

	// totalCells should reflect the full 16-step scan.
	const totalSteps = tuiMaxR860Step + 1
	if snap.autoTune.totalCells != totalSteps {
		t.Errorf("totalCells = %d, want %d", snap.autoTune.totalCells, totalSteps)
	}
}

func TestRunAutoTuneCancelExitsCleanly(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &autoTuneFakeGain{model: model, yieldByLNA: map[uint8]uint64{}}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	runAutoTune(ctx, gain, model, fastAutoTuneConfig())

	snap := model.snapshot()
	if snap.autoTune.completed {
		t.Error("completed set on cancelled walk")
	}

	if snap.autoTune.err == nil {
		t.Error("autoTune.err nil after cancel")
	}
}

func TestRunAutoTuneFailsOnSetterError(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &autoTuneFakeGain{
		forceErr:   errTUITest,
		model:      model,
		yieldByLNA: map[uint8]uint64{},
	}

	runAutoTune(t.Context(), gain, model, fastAutoTuneConfig())

	snap := model.snapshot()
	if snap.autoTune.completed {
		t.Error("completed set after setter error")
	}

	if !errors.Is(snap.autoTune.err, errTUITest) {
		t.Errorf("autoTune.err = %v, want wrapped %v", snap.autoTune.err, errTUITest)
	}
}

func TestRunAutoTunePreservesMixerAndVGA(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	// Operator's manual setup: non-default Mixer + VGA.
	model.setGain(gainState{lnaStep: 15, mixerStep: 7, vgaStep: 9})

	gain := &autoTuneFakeGain{model: model, yieldByLNA: map[uint8]uint64{5: 100}}

	runAutoTune(t.Context(), gain, model, fastAutoTuneConfig())

	// Walker must not have touched the Mixer / VGA setters.
	if gain.mixCalls != 0 {
		t.Errorf("auto-tune called SetMixerGain %d times; should preserve operator's value", gain.mixCalls)
	}

	if gain.vgaCalls != 0 {
		t.Errorf("auto-tune called SetVGAGain %d times; should preserve operator's value", gain.vgaCalls)
	}

	snap := model.snapshot()
	if snap.gain.mixerStep != 7 || snap.gain.vgaStep != 9 {
		t.Errorf("Mixer/VGA changed by auto-tune: got Mix=%d VGA=%d, want 7/9",
			snap.gain.mixerStep, snap.gain.vgaStep)
	}
}

func TestModelStartAutoTuneSecondCallIsNoOp(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)

	ctx1, started := model.startAutoTune(t.Context())
	if !started || ctx1 == nil {
		t.Fatal("first startAutoTune returned not-started")
	}

	ctx2, started := model.startAutoTune(t.Context())
	if started || ctx2 != nil {
		t.Errorf("second startAutoTune returned (ctx=%v, started=%v); want (nil, false)", ctx2, started)
	}
}

func TestModelCancelAutoTuneCancelsDerivedContext(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)

	ctx, started := model.startAutoTune(t.Context())
	if !started {
		t.Fatal("startAutoTune did not start")
	}

	model.cancelAutoTune()

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("derived ctx not cancelled within 1s")
	}
}

func TestHandleAutoTuneKeySecondPressCancels(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &autoTuneFakeGain{model: model, yieldByLNA: map[uint8]uint64{}}

	// First press: start.
	handleAutoTuneKey(t.Context(), gain, model)

	// Wait for the goroutine to actually mark itself running so
	// the second press has something to cancel. The goroutine
	// may not have raced ahead to the snapshot.status check yet.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if model.snapshot().autoTune.status == autoTuneRunning {
			break
		}

		time.Sleep(time.Millisecond)
	}

	// Second press: cancel.
	handleAutoTuneKey(t.Context(), gain, model)

	// Walker should wind down to idle within a poll-interval or two.
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if model.snapshot().autoTune.status == autoTuneIdle {
			return
		}

		time.Sleep(time.Millisecond)
	}

	t.Error("autoTune.status did not return to idle within 1s of cancel")
}

func TestHandleGainKeyBlockedDuringAutoTune(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	// Pretend a walk is running.
	_, _ = model.startAutoTune(t.Context())

	gain := &stubGainController{}

	// LNA-up should be consumed but no-op.
	if !handleGainKey(t.Context(), gain, model, 'l') {
		t.Error("'l' should be consumed (and dropped) while auto-tune is running")
	}

	if gain.lnaCalls != 0 {
		t.Errorf("'l' during auto-tune still called SetLNAGain (%d times)", gain.lnaCalls)
	}
}

func TestHandleToggleKeyResetBlockedDuringAutoTune(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, true)

	model.ingest(demod.Frame{DF: dfExtendedSquitter, WallTime: time.Now(),
		Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}})

	_, _ = model.startAutoTune(t.Context())

	if !handleToggleKey(dem, model, 'r') {
		t.Error("'r' should be consumed during auto-tune (but no-op)")
	}

	if got := model.snapshot().totalRecv; got != 1 {
		t.Errorf("reset fired during auto-tune; totalRecv = %d, want 1 (unchanged)", got)
	}
}

func TestRenderFooterAutoTuneRunning(t *testing.T) {
	t.Parallel()

	snap := tuiSnapshot{
		gainEnabled: true,
		autoTune: autoTuneState{
			status:      autoTuneRunning,
			currentLNA:  8,
			cellsProbed: 9,
			totalCells:  16,
			bestLNA:     6,
			bestYield:   12.5,
			bestKnown:   true,
		},
	}

	out := renderFooter(snap)
	if !strings.Contains(out, "probing LNA=8") || !strings.Contains(out, "cell 9/16") {
		t.Errorf("running footer missing progress: %q", out)
	}

	if !strings.Contains(out, "best LNA=6") {
		t.Errorf("running footer missing best-so-far: %q", out)
	}

	if !strings.Contains(out, "cancel") {
		t.Errorf("running footer missing cancel hint: %q", out)
	}
}

func TestRenderFooterAutoTuneError(t *testing.T) {
	t.Parallel()

	snap := tuiSnapshot{autoTune: autoTuneState{err: errTUITest}}

	out := renderFooter(snap)
	if !strings.Contains(out, "auto-tune") || !strings.Contains(out, "test error") {
		t.Errorf("error footer missing diagnostic: %q", out)
	}

	if !strings.Contains(out, "retry") {
		t.Errorf("error footer missing retry hint: %q", out)
	}
}

func TestYieldFromDeltaClampsNegative(t *testing.T) {
	t.Parallel()

	// after < before (e.g., reset during measurement) → 0.
	if got := yieldFromDelta(100, 50, time.Second); got != 0 {
		t.Errorf("backwards counter should yield 0, got %v", got)
	}

	if got := yieldFromDelta(10, 30, time.Second); got != 20 {
		t.Errorf("20 frames over 1s = %v, want 20", got)
	}

	if got := yieldFromDelta(0, 10, 2*time.Second); got != 5 {
		t.Errorf("10 frames over 2s = %v, want 5", got)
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

func TestHandleGainKeyUnrelatedNotConsumed(t *testing.T) {
	t.Parallel()

	gain := &stubGainController{}
	model := newTUIModel(demod.New(), true)

	if handleGainKey(t.Context(), gain, model, 'z') {
		t.Error("'z' should not be consumed by gain handler")
	}
}

func TestFormatDFRowNoCountMaxStillRenders(t *testing.T) {
	t.Parallel()

	got := formatDFRow(dfLabelADSB, 0, 0, 10)
	if got == "" {
		t.Error("formatDFRow should render even with zero max")
	}

	if !strings.Contains(got, dfLabelADSB) {
		t.Errorf("label missing: %q", got)
	}
}

func TestSweepStepsForStride(t *testing.T) {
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

			got := sweepStepsForStride(testCase.stride)
			if len(got) != len(testCase.want) {
				t.Fatalf("len=%d, want %d (%v)", len(got), len(testCase.want), got)
			}

			for i, want := range testCase.want {
				if got[i] != want {
					t.Errorf("[%d] = %d, want %d", i, got[i], want)
				}
			}
		})
	}
}

// fastSweepConfig collapses settle / measure / poll to the
// shortest values that still exercise the wait paths.
// stride=15 → {0, 15} per axis → 2³ = 8 cells so the table-
// driven walker test runs in tens of milliseconds.
func fastSweepConfig() sweepConfig {
	return sweepConfig{
		stride:        15,
		settleDelay:   time.Millisecond,
		measureWindow: 5 * time.Millisecond,
		pollInterval:  time.Millisecond,
	}
}

// sweepFakeGain mirrors autoTuneFakeGain but keyed on the (LNA,
// Mix, VGA) triple. The synthetic bump is injected during the
// measurement window via the same delayed-goroutine trick.
type sweepFakeGain struct {
	stubGainController

	model      *tuiModel
	yieldByXYZ map[[3]uint8]uint64
	bumps      sync.WaitGroup
}

func (g *sweepFakeGain) SetLNAGain(step uint8) error {
	return g.stubGainController.SetLNAGain(step)
}

func (g *sweepFakeGain) SetMixerGain(step uint8) error {
	return g.stubGainController.SetMixerGain(step)
}

func (g *sweepFakeGain) SetVGAGain(step uint8) error {
	// VGA is the last setter in writeSweepCell's triplet, so we
	// schedule the synthetic bump here once the cell is fully
	// committed.
	if err := g.stubGainController.SetVGAGain(step); err != nil {
		return err
	}

	bump, ok := g.yieldByXYZ[[3]uint8{g.lna, g.mix, g.vga}]
	if !ok {
		return nil
	}

	g.bumps.Go(func() {
		time.Sleep(2 * time.Millisecond) //nolint:mnd // test-fixture timing tied to fastSweepConfig.

		for range bump {
			g.model.ingest(demod.Frame{
				DF:       dfExtendedSquitter,
				CRC:      0,
				WallTime: time.Now(),
				Bytes:    []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			})
		}
	})

	return nil
}

func TestRunSweepPicksHighestYieldCell(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &sweepFakeGain{
		model: model,
		// fastSweepConfig stride=15 → cells at {0,15}³.
		// Make (15, 0, 15) the winner.
		yieldByXYZ: map[[3]uint8]uint64{
			{0, 0, 0}:    1,
			{0, 0, 15}:   2,
			{0, 15, 0}:   3,
			{0, 15, 15}:  4,
			{15, 0, 0}:   5,
			{15, 0, 15}:  20, // winner
			{15, 15, 0}:  6,
			{15, 15, 15}: 7,
		},
	}

	// Fake clock: the synthetic frames land at a fixed instant inside
	// the measurement window instead of racing the scheduler.
	synctest.Test(t, func(t *testing.T) {
		runSweep(t.Context(), gain, model, fastSweepConfig())
		gain.bumps.Wait()
	})

	snap := model.snapshot()
	if !snap.sweep.completed {
		t.Fatalf("sweep not completed: %+v", snap.sweep)
	}

	if !snap.sweep.bestKnown {
		t.Fatal("bestKnown false after a completed sweep")
	}

	if snap.sweep.best.lna != 15 || snap.sweep.best.mix != 0 || snap.sweep.best.vga != 15 {
		t.Errorf("best cell = LNA=%d Mix=%d VGA=%d, want 15/0/15",
			snap.sweep.best.lna, snap.sweep.best.mix, snap.sweep.best.vga)
	}

	// Post-sweep state should reflect the applied winner.
	if snap.gain.lnaStep != 15 || snap.gain.mixerStep != 0 || snap.gain.vgaStep != 15 {
		t.Errorf("post-sweep gain = %+v, want LNA=15 Mix=0 VGA=15 (winner)", snap.gain)
	}

	if snap.sweep.totalCells != 8 {
		t.Errorf("totalCells = %d, want 8 (2³ for stride=15)", snap.sweep.totalCells)
	}
}

func TestRunSweepCancelExitsCleanly(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &sweepFakeGain{model: model, yieldByXYZ: map[[3]uint8]uint64{}}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	runSweep(ctx, gain, model, fastSweepConfig())

	snap := model.snapshot()
	if snap.sweep.completed {
		t.Error("completed set on cancelled sweep")
	}

	if snap.sweep.err == nil {
		t.Error("sweep.err nil after cancel")
	}
}

func TestRunSweepFailsOnSetterError(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &sweepFakeGain{
		forceErr:   errTUITest,
		model:      model,
		yieldByXYZ: map[[3]uint8]uint64{},
	}

	runSweep(t.Context(), gain, model, fastSweepConfig())

	snap := model.snapshot()
	if snap.sweep.completed {
		t.Error("completed set after setter error")
	}

	if !errors.Is(snap.sweep.err, errTUITest) {
		t.Errorf("sweep.err = %v, want wrapped %v", snap.sweep.err, errTUITest)
	}
}

func TestModelStartSweepRefusesIfAutoTuneRunning(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	_, _ = model.startAutoTune(t.Context())

	_, started := model.startSweep(t.Context())
	if started {
		t.Error("startSweep started while auto-tune was running; want refusal")
	}
}

func TestModelStartAutoTuneRefusesIfSweepRunning(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	_, _ = model.startSweep(t.Context())

	_, started := model.startAutoTune(t.Context())
	if started {
		t.Error("startAutoTune started while sweep was running; want refusal")
	}
}

func TestModelCancelSweepCancelsDerivedContext(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)

	ctx, started := model.startSweep(t.Context())
	if !started {
		t.Fatal("startSweep did not start")
	}

	model.cancelSweep()

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("derived ctx not cancelled within 1s")
	}
}

func TestHandleGainKeyBlockedDuringSweep(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	_, _ = model.startSweep(t.Context())

	gain := &stubGainController{}

	if !handleGainKey(t.Context(), gain, model, 'l') {
		t.Error("'l' should be consumed (no-op) while sweep is running")
	}

	if gain.lnaCalls != 0 {
		t.Errorf("'l' during sweep called SetLNAGain (%d times)", gain.lnaCalls)
	}
}

func TestHandleToggleKeyResetBlockedDuringSweep(t *testing.T) {
	t.Parallel()

	dem := demod.New()
	model := newTUIModel(dem, true)

	model.ingest(demod.Frame{DF: dfExtendedSquitter, WallTime: time.Now(),
		Bytes: []byte{0x8d, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}})

	_, _ = model.startSweep(t.Context())

	if !handleToggleKey(dem, model, 'r') {
		t.Error("'r' should be consumed during sweep")
	}

	if got := model.snapshot().totalRecv; got != 1 {
		t.Errorf("reset fired during sweep; totalRecv = %d, want 1", got)
	}
}

func TestRenderFooterSweepRunning(t *testing.T) {
	t.Parallel()

	snap := tuiSnapshot{
		gainEnabled: true,
		sweep: sweepState{
			status:     sweepRunning,
			currentLNA: 10, currentMix: 5, currentVGA: 15,
			cellsProbed: 32, totalCells: 64,
			best:      sweepResult{lna: 15, mix: 10, vga: 15, yield: 18.5},
			bestKnown: true,
		},
	}

	out := renderFooter(snap)
	if !strings.Contains(out, "cell 32/64") {
		t.Errorf("running footer missing progress: %q", out)
	}

	if !strings.Contains(out, "best LNA=15 Mix=10 VGA=15") {
		t.Errorf("running footer missing best-so-far cell: %q", out)
	}

	if !strings.Contains(out, "18.5 DF17-valid/s") {
		t.Errorf("running footer missing yield: %q", out)
	}
}

func TestRenderFooterSweepError(t *testing.T) {
	t.Parallel()

	snap := tuiSnapshot{sweep: sweepState{err: errTUITest}}

	out := renderFooter(snap)
	if !strings.Contains(out, "sweep") || !strings.Contains(out, "test error") {
		t.Errorf("error footer missing diagnostic: %q", out)
	}
}

func TestRenderFooterIncludesSweepHintWhenGainEnabled(t *testing.T) {
	t.Parallel()

	if got := renderFooter(tuiSnapshot{gainEnabled: true}); !strings.Contains(got, "sweep") {
		t.Errorf("SDR footer should mention sweep keybind: %q", got)
	}

	if got := renderFooter(tuiSnapshot{}); strings.Contains(got, "sweep") {
		t.Errorf("replay footer should not mention sweep keybind: %q", got)
	}
}

func TestHandleSweepKeySecondPressCancels(t *testing.T) {
	t.Parallel()

	model := newTUIModel(demod.New(), true)
	gain := &sweepFakeGain{model: model, yieldByXYZ: map[[3]uint8]uint64{}}

	handleSweepKey(t.Context(), gain, model)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if model.snapshot().sweep.status == sweepRunning {
			break
		}

		time.Sleep(time.Millisecond)
	}

	handleSweepKey(t.Context(), gain, model)

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if model.snapshot().sweep.status == sweepIdle {
			return
		}

		time.Sleep(time.Millisecond)
	}

	t.Error("sweep status did not return to idle within 1s of cancel")
}
