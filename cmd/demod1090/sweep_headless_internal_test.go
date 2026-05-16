package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hyperized/demod1090/demod"
)

// errPreflightTest is the static sentinel for tests of the
// daemon-side preflight shim.
var errPreflightTest = errors.New("preflight test error")

// flagAutoSweep is the test-side constant for the --auto-sweep
// flag name; centralised to keep goconst from firing on the
// 3+ uses across the mutex tests.
const flagAutoSweep = "--auto-sweep"

// preflightFakeRcv is the minimum receiver the preflight shim
// needs: setter calls return forceErr (so the test forces the
// sweep to bail on the first SetLNAGain), Read returns EOF so
// the loop terminates if it gets that far.
type preflightFakeRcv struct {
	forceErr  error
	lnaCalled atomic.Bool
}

func (r *preflightFakeRcv) Read(context.Context, []byte) (int, error) { return 0, io.EOF }

func (r *preflightFakeRcv) SetLNAGain(uint8) error {
	r.lnaCalled.Store(true)

	return r.forceErr
}

func (r *preflightFakeRcv) SetMixerGain(uint8) error { return r.forceErr }
func (r *preflightFakeRcv) SetVGAGain(uint8) error   { return r.forceErr }

func TestRunAutoSweepPreflightReturnsOneOnSweepError(t *testing.T) {
	t.Parallel()

	rcv := &preflightFakeRcv{forceErr: errPreflightTest}
	dem := demod.New()

	if code := runAutoSweepPreflight(t.Context(), rcv, dem, io.Discard); code != 1 {
		t.Errorf("preflight code = %d on setter error, want 1", code)
	}

	if !rcv.lnaCalled.Load() {
		t.Error("preflight should have at least attempted SetLNAGain")
	}
}

func TestParseConfigAcceptsAutoSweepAndAutoGainSeparately(t *testing.T) {
	t.Parallel()

	cfg, err := parseConfig([]string{flagAutoSweep, "--auto-gain"}, io.Discard)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	// parseConfig itself doesn't reject the combination — run()
	// does — but verify both flags landed in cfg.
	if !cfg.autoSweep || !cfg.autoGain {
		t.Errorf("flags not set: autoSweep=%v autoGain=%v", cfg.autoSweep, cfg.autoGain)
	}
}

func TestRunRejectsAutoSweepWithAutoGain(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	code := run([]string{flagAutoSweep, "--auto-gain"}, io.Discard, &stderr)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (usage)", code)
	}

	if !strings.Contains(stderr.String(), "mutually exclusive") {
		t.Errorf("stderr missing exclusivity error: %q", stderr.String())
	}
}

func TestRunRejectsAutoSweepWithReplayIQ(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	code := run([]string{flagAutoSweep, "--replay-iq", "/tmp/whatever.iq"}, io.Discard, &stderr)
	if code != 2 {
		t.Errorf("exit code = %d, want 2 (usage)", code)
	}

	if !strings.Contains(stderr.String(), "auto-sweep") || !strings.Contains(stderr.String(), "replay-iq") {
		t.Errorf("stderr missing exclusivity error: %q", stderr.String())
	}
}
