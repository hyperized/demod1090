package main

import (
	"bytes"
	"strings"
	"testing"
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
	// without a dongle) sdr.Open returns ErrUnsupportedPlatform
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
