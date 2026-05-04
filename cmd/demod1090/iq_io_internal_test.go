package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// recordingReader is a simple sampleReader for capture tests:
// returns canned chunks one Read at a time, then io.EOF.
type recordingReader struct {
	chunks [][]byte
	idx    int
}

func (r *recordingReader) Read(_ context.Context, dst []byte) (int, error) {
	if r.idx >= len(r.chunks) {
		return 0, io.EOF
	}

	count := copy(dst, r.chunks[r.idx])
	r.idx++

	return count, nil
}

func TestCaptureReaderTeesBytesAndCloses(t *testing.T) {
	t.Parallel()

	upstream := &recordingReader{
		chunks: [][]byte{
			{0x00, 0x01, 0x02, 0x03},
			{0x04, 0x05},
			{0xff},
		},
	}

	path := filepath.Join(t.TempDir(), "capture.iq")

	capture, err := newCaptureReader(upstream, path)
	if err != nil {
		t.Fatalf("newCaptureReader: %v", err)
	}

	// Drain the upstream through the capture wrapper.
	buf := make([]byte, 8)

	for {
		count, rerr := capture.Read(t.Context(), buf)
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				t.Fatalf("Read: %v", rerr)
			}

			break
		}

		if count == 0 {
			break
		}
	}

	if cerr := capture.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}

	got, err := os.ReadFile(path) //nolint:gosec // path is t.TempDir()-rooted; test fixture only.
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	want := []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0xff}
	if !bytes.Equal(got, want) {
		t.Errorf("captured = %x, want %x", got, want)
	}
}

func TestCaptureReaderRejectsUnopenablePath(t *testing.T) {
	t.Parallel()

	// /dev/null exists but is path-traversal-ish; pick a definitively
	// invalid one (a directory we can't write into).
	bogus := filepath.Join(t.TempDir(), "missing-subdir", "capture.iq")

	if _, err := newCaptureReader(&recordingReader{}, bogus); err == nil {
		t.Error("err = nil, want path-open failure")
	}
}

func TestIQFileReaderRoundTrip(t *testing.T) {
	t.Parallel()

	want := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0}

	path := filepath.Join(t.TempDir(), "replay.iq")
	if werr := os.WriteFile(path, want, 0o600); werr != nil {
		t.Fatalf("WriteFile: %v", werr)
	}

	reader, err := newIQFileReader(path)
	if err != nil {
		t.Fatalf("newIQFileReader: %v", err)
	}

	defer func() {
		if cerr := reader.Close(); cerr != nil {
			t.Errorf("Close: %v", cerr)
		}
	}()

	got := make([]byte, 0, len(want))
	buf := make([]byte, 4) // small chunks force multiple reads

	for {
		n, rerr := reader.Read(t.Context(), buf)
		if n > 0 {
			got = append(got, buf[:n]...)
		}

		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				t.Fatalf("Read: %v", rerr)
			}

			break
		}
	}

	if !bytes.Equal(got, want) {
		t.Errorf("replayed = %x, want %x", got, want)
	}
}

func TestIQFileReaderRejectsMissingPath(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "no-such-file.iq")

	if _, err := newIQFileReader(missing); err == nil {
		t.Error("err = nil, want open failure for missing file")
	}
}

func TestIQFileReaderHonoursContextCancellation(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "any.iq")
	if werr := os.WriteFile(path, []byte{0x01, 0x02}, 0o600); werr != nil {
		t.Fatalf("WriteFile: %v", werr)
	}

	reader, err := newIQFileReader(path)
	if err != nil {
		t.Fatalf("newIQFileReader: %v", err)
	}

	defer func() { _ = reader.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := reader.Read(ctx, make([]byte, 8)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
