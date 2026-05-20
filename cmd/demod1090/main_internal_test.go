package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hyperized/demod1090/beast"
	"github.com/hyperized/demod1090/beastsrv"
	"github.com/hyperized/demod1090/demod"
	"github.com/hyperized/rtl2832u"
)

func TestRunVersion(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	if code := run([]string{"-version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run returned %d, want 0", code)
	}

	if strings.TrimSpace(stdout.String()) != version {
		t.Errorf("version output = %q, want %q", stdout.String(), version)
	}
}

func TestRunBadFlag(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	if code := run([]string{"-nope"}, &stdout, &stderr); code != 2 {
		t.Fatalf("run returned %d, want 2 (bad-flag exit)", code)
	}
}

func TestRunNoHardwareExitsOne(t *testing.T) {
	t.Parallel()

	// On platforms without an SDR backend (darwin always; linux
	// without a dongle) rtl2832u.Open returns ErrUnsupportedPlatform
	// or ErrNoDevice, both of which the CLI surfaces as exit 1
	// with a "demod1090: open:" line on stderr.
	var stdout, stderr bytes.Buffer

	code := run(nil, &stdout, &stderr)
	if code != 1 {
		t.Errorf("run() = %d, want 1 (no-hardware open failure)", code)
	}

	if !strings.Contains(stderr.String(), "demod1090: open:") {
		t.Errorf("stderr missing diagnostic prefix; got %q", stderr.String())
	}
}

func TestParseConfigDefaults(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig(nil, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if cfg.centerFreqHz != 1_090_000_000 {
		t.Errorf("centerFreqHz = %d, want 1_090_000_000", cfg.centerFreqHz)
	}

	if cfg.sampleRateHz != 2_400_000 {
		t.Errorf("sampleRateHz = %d, want 2_400_000", cfg.sampleRateHz)
	}

	if cfg.deviceIndex != 0 {
		t.Errorf("deviceIndex = %d, want 0", cfg.deviceIndex)
	}

	if cfg.gainTenthsDB != -1 {
		t.Errorf("gainTenthsDB = %d, want -1 (AGC)", cfg.gainTenthsDB)
	}

	if cfg.lnaGainStep != gainStageFlagAGC || cfg.mixerGainStep != gainStageFlagAGC ||
		cfg.vgaGainStep != gainStageFlagAGC {
		t.Errorf("default per-stage flags = (%d, %d, %d), want all %d",
			cfg.lnaGainStep, cfg.mixerGainStep, cfg.vgaGainStep, gainStageFlagAGC)
	}

	if cfg.vgaGainCentiDB != vgaGainCentiDBUnset {
		t.Errorf("vgaGainCentiDB = %d, want %d (unset)", cfg.vgaGainCentiDB, vgaGainCentiDBUnset)
	}

	if cfg.beastOutput {
		t.Error("beastOutput = true, want false (hex by default)")
	}
}

func TestParseConfigBeastFlag(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig([]string{"-beast"}, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if !cfg.beastOutput {
		t.Error("beastOutput = false, want true")
	}
}

func TestParseConfigPreambleRatioParses(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig([]string{"-permissive-preamble", "-preamble-ratio", "4"}, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if !cfg.permissivePreamble {
		t.Error("permissivePreamble = false, want true")
	}

	if cfg.permissivePreambleRatio != 4 {
		t.Errorf("permissivePreambleRatio = %d, want 4", cfg.permissivePreambleRatio)
	}
}

func TestParseConfigPreambleRatioDefaultsToZero(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig(nil, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if cfg.permissivePreambleRatio != 0 {
		t.Errorf("default permissivePreambleRatio = %d, want 0 (library default sentinel)",
			cfg.permissivePreambleRatio)
	}
}

func TestRunRejectsNegativePreambleRatio(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	rc := run([]string{"-preamble-ratio", "-1"}, &stdout, &stderr)
	if rc != 2 {
		t.Errorf("run rc = %d, want 2 (usage error)", rc)
	}

	if !strings.Contains(stderr.String(), "preamble-ratio") {
		t.Errorf("stderr = %q, want diagnostic mentioning preamble-ratio", stderr.String())
	}
}

func TestBuildDemodOptionsAppendsRatioWhenSet(t *testing.T) {
	t.Parallel()

	cfg := config{
		sampleRateHz:            2_400_000,
		permissivePreamble:      true,
		permissivePreambleRatio: 5,
	}

	opts := buildDemodOptions(cfg)

	dem := demod.New(opts...)
	if got := dem.PermissivePreambleRatio(); got != 5 {
		t.Errorf("after applying buildDemodOptions, ratio = %d, want 5", got)
	}
}

func TestBuildDemodOptionsSkipsRatioWhenZero(t *testing.T) {
	t.Parallel()

	cfg := config{
		sampleRateHz:            2_400_000,
		permissivePreamble:      true,
		permissivePreambleRatio: 0,
	}

	opts := buildDemodOptions(cfg)

	dem := demod.New(opts...)
	if got := dem.PermissivePreambleRatio(); got != demod.DefaultPermissivePreambleRatio {
		t.Errorf("after buildDemodOptions with ratio=0, demod ratio = %d, want library default %d",
			got, demod.DefaultPermissivePreambleRatio)
	}
}

func TestParseConfigMatchedPreambleParses(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig([]string{"-matched-preamble", "-matched-preamble-ratio", "3"}, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if !cfg.matchedPreamble {
		t.Error("matchedPreamble = false, want true")
	}

	if cfg.matchedPreambleRatio != 3 {
		t.Errorf("matchedPreambleRatio = %d, want 3", cfg.matchedPreambleRatio)
	}
}

func TestRunRejectsNegativeMatchedPreambleRatio(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	rc := run([]string{"-matched-preamble-ratio", "-1"}, &stdout, &stderr)
	if rc != 2 {
		t.Errorf("run rc = %d, want 2 (usage error)", rc)
	}

	if !strings.Contains(stderr.String(), "matched-preamble-ratio") {
		t.Errorf("stderr = %q, want diagnostic mentioning matched-preamble-ratio", stderr.String())
	}
}

func TestBuildDemodOptionsAppendsMatchedRatioWhenSet(t *testing.T) {
	t.Parallel()

	cfg := config{
		sampleRateHz:         2_400_000,
		matchedPreamble:      true,
		matchedPreambleRatio: 4,
	}

	dem := demod.New(buildDemodOptions(cfg)...)

	if !dem.MatchedPreamble() {
		t.Error("MatchedPreamble = false after buildDemodOptions with matchedPreamble=true")
	}

	if got := dem.MatchedPreambleRatio(); got != 4 {
		t.Errorf("MatchedPreambleRatio = %d, want 4", got)
	}
}

func TestParseConfigOverrides(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig([]string{
		"-center-freq", "978000000",
		"-sample-rate", "2048000",
		"-device", "3",
		"-gain", "496",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if cfg.centerFreqHz != 978_000_000 {
		t.Errorf("centerFreqHz = %d, want 978_000_000", cfg.centerFreqHz)
	}

	if cfg.sampleRateHz != 2_048_000 {
		t.Errorf("sampleRateHz = %d, want 2_048_000", cfg.sampleRateHz)
	}

	if cfg.deviceIndex != 3 {
		t.Errorf("deviceIndex = %d, want 3", cfg.deviceIndex)
	}

	if cfg.gainTenthsDB != 496 {
		t.Errorf("gainTenthsDB = %d, want 496", cfg.gainTenthsDB)
	}
}

func TestParseConfigPerStageFlags(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	cfg, err := parseConfig([]string{
		"-lna-gain", "12",
		"-mix-gain", "5",
		"-vga-gain-db", "2000",
	}, &stderr)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	if cfg.lnaGainStep != 12 {
		t.Errorf("lnaGainStep = %d, want 12", cfg.lnaGainStep)
	}

	if cfg.mixerGainStep != 5 {
		t.Errorf("mixerGainStep = %d, want 5", cfg.mixerGainStep)
	}

	if cfg.vgaGainCentiDB != 2000 {
		t.Errorf("vgaGainCentiDB = %d, want 2000", cfg.vgaGainCentiDB)
	}

	if cfg.vgaGainStep != gainStageFlagAGC {
		t.Errorf("vgaGainStep = %d, want %d (only --vga-gain-db was set)",
			cfg.vgaGainStep, gainStageFlagAGC)
	}
}

func TestGainOptionsDefaultIsBaseGainOnly(t *testing.T) {
	t.Parallel()

	cfg := config{
		gainTenthsDB:   -1,
		lnaGainStep:    gainStageFlagAGC,
		mixerGainStep:  gainStageFlagAGC,
		vgaGainStep:    gainStageFlagAGC,
		vgaGainCentiDB: vgaGainCentiDBUnset,
	}

	opts := gainOptions(cfg)
	if len(opts) != 1 {
		t.Errorf("len(opts) = %d, want 1 (only WithGain when no per-stage flags)", len(opts))
	}
}

func TestGainOptionsLayersPerStageOnTopOfWithGain(t *testing.T) {
	t.Parallel()

	cfg := config{
		gainTenthsDB:   420,
		lnaGainStep:    gainStageFlagAGC,
		mixerGainStep:  3,
		vgaGainStep:    9,
		vgaGainCentiDB: 2000, // ignored: --vga-gain wins over --vga-gain-db
	}

	opts := gainOptions(cfg)
	// Expect: WithGain, WithMixerGain, WithVGAGain — 3 entries.
	if len(opts) != 3 {
		t.Errorf("len(opts) = %d, want 3", len(opts))
	}
}

func TestGainOptionsAutoGainShortCircuits(t *testing.T) {
	t.Parallel()

	cfg := config{
		autoGain:       true,
		gainTenthsDB:   420,
		lnaGainStep:    7,
		mixerGainStep:  3,
		vgaGainStep:    9,
		vgaGainCentiDB: 200,
	}

	opts := gainOptions(cfg)
	if len(opts) != 1 {
		t.Errorf("len(opts) = %d, want 1 (auto-gain takes precedence over every other flag)", len(opts))
	}
}

func TestGainOptionsLNAOnly(t *testing.T) {
	t.Parallel()

	cfg := config{
		gainTenthsDB:   -1,
		lnaGainStep:    7,
		mixerGainStep:  gainStageFlagAGC,
		vgaGainStep:    gainStageFlagAGC,
		vgaGainCentiDB: vgaGainCentiDBUnset,
	}

	opts := gainOptions(cfg)
	// WithGain (AGC) + WithLNAGain.
	if len(opts) != 2 {
		t.Errorf("len(opts) = %d, want 2", len(opts))
	}
}

func TestGainOptionsVGADBWhenStepUnset(t *testing.T) {
	t.Parallel()

	cfg := config{
		gainTenthsDB:   -1,
		lnaGainStep:    gainStageFlagAGC,
		mixerGainStep:  gainStageFlagAGC,
		vgaGainStep:    gainStageFlagAGC,
		vgaGainCentiDB: 1000,
	}

	opts := gainOptions(cfg)
	// Expect: WithGain (AGC), WithVGAGain (centi-dB form). No LNA / Mixer overrides.
	if len(opts) != 2 {
		t.Errorf("len(opts) = %d, want 2", len(opts))
	}
}

func TestEncodeBeastFrameShort(t *testing.T) {
	t.Parallel()

	frame := demod.Frame{
		Bytes:      []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Mag:        0xFF00,
		SampleTime: 1000,
		WallTime:   time.Time{},
	}

	var stderr bytes.Buffer

	got := encodeBeastFrame(nil, frame, &stderr)

	if len(got) == 0 {
		t.Fatal("encodeBeastFrame returned nil")
	}

	if got[0] != 0x1a {
		t.Errorf("got[0] = %#x, want 0x1a (Beast magic)", got[0])
	}

	if got[1] != 0x32 {
		t.Errorf("got[1] = %#x, want 0x32 (short Mode S)", got[1])
	}

	if stderr.Len() != 0 {
		t.Errorf("stderr should be empty on success, got %q", stderr.String())
	}
}

// fakeReader implements sampleReader for streamFrames tests.
// readResults is a FIFO queue: each Read pops one entry and either
// returns its bytes (with err=nil) or its error verbatim.
type fakeReader struct {
	readResults []fakeRead
}

type fakeRead struct {
	data []byte
	err  error
}

// errFakeReadQueueExhausted fires when a test under-provisions the
// fakeReader queue; signalling rather than panicking lets the test
// surface the bug as a normal failure with a recognisable sentinel.
var errFakeReadQueueExhausted = errors.New("fakeReader: queue exhausted")

// errFakeRead is the synthetic non-cancel read error injected to
// exercise streamFrames' "read failed" branch.
var errFakeRead = errors.New("synthetic read failure")

func (f *fakeReader) Read(_ context.Context, dst []byte) (int, error) {
	if len(f.readResults) == 0 {
		return 0, errFakeReadQueueExhausted
	}

	next := f.readResults[0]
	f.readResults = f.readResults[1:]

	if next.err != nil {
		return 0, next.err
	}

	return copy(dst, next.data), nil
}

func TestStreamFramesContextCanceled(t *testing.T) {
	t.Parallel()

	rcv := &fakeReader{
		readResults: []fakeRead{{err: context.Canceled}},
	}

	var stdout, stderr bytes.Buffer

	code := streamFrames(t.Context(), rcv, emptyProcess, config{}, nil, &stdout, &stderr)
	if code != 0 {
		t.Errorf("streamFrames = %d, want 0 (canceled is clean shutdown)", code)
	}

	if stderr.Len() != 0 {
		t.Errorf("stderr should be silent on cancel, got %q", stderr.String())
	}
}

func TestStreamFramesDeadlineExceeded(t *testing.T) {
	t.Parallel()

	rcv := &fakeReader{
		readResults: []fakeRead{{err: context.DeadlineExceeded}},
	}

	var stdout, stderr bytes.Buffer

	code := streamFrames(t.Context(), rcv, emptyProcess, config{}, nil, &stdout, &stderr)
	if code != 0 {
		t.Errorf("streamFrames = %d, want 0 (deadline is clean shutdown)", code)
	}
}

func TestStreamFramesReadErrorReturns1(t *testing.T) {
	t.Parallel()

	rcv := &fakeReader{
		readResults: []fakeRead{{err: errFakeRead}},
	}

	var stdout, stderr bytes.Buffer

	code := streamFrames(t.Context(), rcv, emptyProcess, config{}, nil, &stdout, &stderr)
	if code != 1 {
		t.Errorf("streamFrames = %d, want 1 (read error)", code)
	}

	if !strings.Contains(stderr.String(), "demod1090: read:") {
		t.Errorf("stderr missing read diagnostic; got %q", stderr.String())
	}
}

func TestStreamFramesEmitsHexFrame(t *testing.T) {
	t.Parallel()

	frame := demod.Frame{
		Bytes: []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Mag:   0xFF00,
	}

	rcv := &fakeReader{
		readResults: []fakeRead{
			{data: []byte{0x00}}, // arbitrary IQ; process is mocked
			{err: context.Canceled},
		},
	}

	process := func(_ []byte) []demod.Frame { return []demod.Frame{frame} }

	var stdout, stderr bytes.Buffer

	code := streamFrames(t.Context(), rcv, process, config{}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("streamFrames = %d, want 0", code)
	}

	const wantHex = "aabbccddeeff11\n"
	if stdout.String() != wantHex {
		t.Errorf("stdout = %q, want %q", stdout.String(), wantHex)
	}
}

func TestStreamFramesEmitsBeastFrame(t *testing.T) {
	t.Parallel()

	frame := demod.Frame{
		Bytes: []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Mag:   0xFF00,
	}

	rcv := &fakeReader{
		readResults: []fakeRead{
			{data: []byte{0x00}},
			{err: context.Canceled},
		},
	}

	process := func(_ []byte) []demod.Frame { return []demod.Frame{frame} }

	var stdout, stderr bytes.Buffer

	code := streamFrames(t.Context(), rcv, process, config{beastOutput: true}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("streamFrames = %d, want 0", code)
	}

	if stdout.Len() == 0 {
		t.Error("stdout empty; expected Beast bytes")
	}

	if stdout.Bytes()[0] != 0x1a {
		t.Errorf("stdout[0] = %#x, want 0x1a (Beast magic)", stdout.Bytes()[0])
	}
}

func TestStreamFramesSkipsBeastEncodeFailure(t *testing.T) {
	t.Parallel()

	// 13-byte frame: invalid for Beast (must be 7 or 14). The
	// loop must continue rather than returning an error code.
	frame := demod.Frame{Bytes: make([]byte, 13)}

	rcv := &fakeReader{
		readResults: []fakeRead{
			{data: []byte{0x00}},
			{err: context.Canceled},
		},
	}

	process := func(_ []byte) []demod.Frame { return []demod.Frame{frame} }

	var stdout, stderr bytes.Buffer

	code := streamFrames(t.Context(), rcv, process, config{beastOutput: true}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("streamFrames = %d, want 0 (skip-and-continue)", code)
	}

	if stdout.Len() != 0 {
		t.Errorf("stdout should be empty when Beast encoding fails; got %d bytes", stdout.Len())
	}

	if !strings.Contains(stderr.String(), "demod1090: beast:") {
		t.Errorf("stderr missing beast diagnostic; got %q", stderr.String())
	}
}

// emptyProcess is the default no-frame process function for tests
// that don't exercise the output branches.
func emptyProcess(_ []byte) []demod.Frame { return nil }

func TestToBeastFrame(t *testing.T) {
	t.Parallel()

	frame := demod.Frame{
		Bytes:      []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Mag:        0xFF00,
		SampleTime: 1000,
	}

	got := toBeastFrame(frame)

	if got.Ticks12MHz != 5000 {
		t.Errorf("Ticks12MHz = %d, want 5000 (1000 sample ticks * 5)", got.Ticks12MHz)
	}

	if got.SignalLevel != 0xFF {
		t.Errorf("SignalLevel = %#x, want 0xFF (top byte of 0xFF00)", got.SignalLevel)
	}

	if len(got.Bytes) != 7 {
		t.Errorf("len(Bytes) = %d, want 7", len(got.Bytes))
	}
}

func TestPublisherForNilSrvReturnsTrueNil(t *testing.T) {
	t.Parallel()

	// Pass a true nil — publisherFor must return a true-nil
	// interface, not the (*Server)(nil) typed-nil that would
	// fail `publisher != nil` checks downstream.
	publisher := publisherFor(nil)
	if publisher != nil {
		t.Error("publisherFor(nil) returned a non-nil interface; will misfire downstream")
	}
}

func TestPublisherForNonNilSrvReturnsItself(t *testing.T) {
	t.Parallel()

	srv := beastsrv.NewServer()

	publisher := publisherFor(srv)
	if publisher == nil {
		t.Error("publisherFor(non-nil) returned nil")
	}
}

func TestStartBeastServerDisabledReturnsNoop(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	srv, shutdown, code := startBeastServer(t.Context(), config{}, &stderr)
	if srv != nil {
		t.Error("startBeastServer with empty addr returned non-nil server")
	}

	if shutdown == nil {
		t.Error("startBeastServer must always return a non-nil shutdown func")
	}

	if code != 0 {
		t.Errorf("startBeastServer with empty addr returned code %d, want 0", code)
	}

	// Shutdown should be safely callable.
	shutdown()
}

func TestStartBeastServerBindsAndShutsDown(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	srv, shutdown, code := startBeastServer(ctx, config{beastListenAddr: "127.0.0.1:0"}, &stderr)
	if code != 0 {
		t.Fatalf("startBeastServer code = %d, want 0; stderr = %q", code, stderr.String())
	}

	if srv == nil {
		t.Fatal("startBeastServer returned nil server on happy path")
	}

	// Bind should have surfaced an info-style message about the
	// listen address.
	if !strings.Contains(stderr.String(), "beast-listen serving on") {
		t.Errorf("stderr missing serving line; got %q", stderr.String())
	}

	cancel()
	shutdown()
}

func TestEmitFramesInvokesPublisher(t *testing.T) {
	t.Parallel()

	captured := make([]beast.Frame, 0, 1)
	publisher := capturingPublisher{onPublish: func(f beast.Frame) {
		captured = append(captured, f)
	}}

	frame := demod.Frame{
		Bytes:      []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Mag:        0xFF00,
		SampleTime: 100,
	}

	var stdout, stderr bytes.Buffer

	encodeBuf := emitFrames(&stdout, &stderr, nil, []demod.Frame{frame}, config{}, publisher)
	if encodeBuf != nil {
		t.Errorf("emitFrames returned non-nil encodeBuf on non-beast path; got %v", encodeBuf)
	}

	if len(captured) != 1 {
		t.Fatalf("publisher saw %d frames, want 1", len(captured))
	}

	if captured[0].SignalLevel != 0xFF {
		t.Errorf("captured frame SignalLevel = %#x, want 0xFF", captured[0].SignalLevel)
	}
}

// capturingPublisher records every Publish into onPublish. Used by
// TestEmitFramesInvokesPublisher to verify the emit path fans into
// the framePublisher hook.
type capturingPublisher struct {
	onPublish func(beast.Frame)
}

func (c capturingPublisher) Publish(frame beast.Frame) { c.onPublish(frame) }

func TestWriteProbeStatsLineFormat(t *testing.T) {
	t.Parallel()

	stats := rtl2832u.SampleStats{
		Samples:        131_072,
		DCI:            -0.42,
		DCQ:            0.17,
		RMS:            45.67,
		Peak:           120.5,
		SaturationFrac: 0.00345,
	}

	var buf bytes.Buffer
	writeProbeStatsLine(&buf, stats)
	line := buf.String()

	// One stable line per call, terminated with a newline.
	if !strings.HasSuffix(line, "\n") {
		t.Errorf("output not newline-terminated: %q", line)
	}

	// Required key=value pairs. Values are formatted; key=val.* lets
	// the test pin the schema without coupling to %.2f vs %.3f.
	for _, want := range []string{
		"samples=131072",
		"rms=45.67",
		"peak=120.50",
		"saturation=0.345%",
		"dci=-0.42",
		"dcq=0.17",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("output missing %q; got: %s", want, line)
		}
	}
}

func TestWriteProbeStatsLineZeroValue(t *testing.T) {
	t.Parallel()

	// Zero SampleStats must render without panic and with zeroed
	// numeric fields — the call site uses this when the loop
	// terminates before any sample arrived (a guard, not the
	// normal path).
	var buf bytes.Buffer
	writeProbeStatsLine(&buf, rtl2832u.SampleStats{})

	got := buf.String()
	if !strings.Contains(got, "samples=0") || !strings.Contains(got, "saturation=0.000%") {
		t.Errorf("zero-valued render unexpected: %q", got)
	}
}

func TestEncodeBeastFrameInvalidLengthLogsAndReturnsNil(t *testing.T) {
	t.Parallel()

	frame := demod.Frame{
		Bytes: make([]byte, 13), // not 7 or 14 — invalid for Beast
	}

	var stderr bytes.Buffer

	got := encodeBeastFrame(nil, frame, &stderr)

	if got != nil {
		t.Errorf("got = %#v, want nil for invalid length", got)
	}

	if !strings.Contains(stderr.String(), "demod1090: beast:") {
		t.Errorf("stderr missing diagnostic prefix; got %q", stderr.String())
	}
}
