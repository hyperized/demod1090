package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hyperized/demod1090/demod"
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

	code := streamFrames(t.Context(), rcv, emptyProcess, config{}, &stdout, &stderr)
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

	code := streamFrames(t.Context(), rcv, emptyProcess, config{}, &stdout, &stderr)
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

	code := streamFrames(t.Context(), rcv, emptyProcess, config{}, &stdout, &stderr)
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

	code := streamFrames(t.Context(), rcv, process, config{}, &stdout, &stderr)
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

	code := streamFrames(t.Context(), rcv, process, config{beastOutput: true}, &stdout, &stderr)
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

	code := streamFrames(t.Context(), rcv, process, config{beastOutput: true}, &stdout, &stderr)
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
