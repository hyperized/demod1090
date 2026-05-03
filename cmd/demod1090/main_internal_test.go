package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunDefault(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	if code := run(nil, &buf); code != 0 {
		t.Fatalf("run returned %d, want 0", code)
	}

	if !strings.Contains(buf.String(), "demod1090") {
		t.Fatalf("output missing identity: %q", buf.String())
	}
}

func TestRunVersion(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	if code := run([]string{"-version"}, &buf); code != 0 {
		t.Fatalf("run returned %d, want 0", code)
	}

	if strings.TrimSpace(buf.String()) != version {
		t.Fatalf("version output = %q, want %q", buf.String(), version)
	}
}

func TestRunBadFlag(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	if code := run([]string{"-nope"}, &buf); code != 2 {
		t.Fatalf("run returned %d, want 2", code)
	}
}
