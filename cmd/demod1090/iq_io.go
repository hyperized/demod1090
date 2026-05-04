package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// IQ capture / replay
// ===================
//
// Repeatable A/B testing of demod-side knobs (--error-correction,
// future FIR / DC-IQ / IRR work) needs an input that is identical
// across runs. Live RTL-SDR streams aren't: ADS-B is bursty and
// the aircraft set in range changes minute-by-minute, so two
// back-to-back live runs at the same configuration can swing
// frame-yield by 50 %+ for reasons that have nothing to do with
// the demod.
//
// Solution: capture once, replay many times. The wire format is
// raw interleaved uint8 IQ — the same convention rtl_sdr's
// --output-file uses and dump1090 / readsb consume via --ifile.
// No header, no length prefix, no checksum; the file is just the
// USB bulk stream's bytes verbatim.
//
//   demod1090 --capture-iq /tmp/peak.iq         # captures live
//   demod1090 --replay-iq /tmp/peak.iq          # processes file
//   demod1090 --replay-iq /tmp/peak.iq --error-correction  # repeat
//
// Sample rate and centre frequency aren't stored alongside the
// file — the user supplies them via --sample-rate / --center-freq
// at replay time, defaulting to the project defaults (2.4 MS/s,
// 1090 MHz). A capture taken at non-default settings replays
// correctly only when the user re-passes those flags.

// captureBufferBytes is the bufio buffer behind the capture-file
// writer. 1 MiB swallows several hundred milliseconds of 2.4 MS/s
// IQ before flushing — keeps the stream-side write cheap without
// blowing memory.
const captureBufferBytes = 1 << 20

// captureReader wraps a sampleReader and tees every byte the
// reader produces into a separate writer. Callers Close it to
// flush the bufio buffer and close the underlying file.
//
// captureErr captures the first error encountered while writing
// to the buffered file; we deliberately don't return it from
// Read to avoid stopping the live demod over a capture-side
// problem. Close surfaces it so callers who care can notice.
type captureReader struct {
	upstream   sampleReader
	buffered   *bufio.Writer
	file       *os.File
	captureErr error
}

// newCaptureReader opens path for writing (truncating any
// existing file) and returns a sampleReader that captures every
// byte read into the file. Callers must Close to flush.
func newCaptureReader(upstream sampleReader, path string) (*captureReader, error) {
	file, err := os.Create(path) //nolint:gosec // user-supplied path; intent is to capture to that file.
	if err != nil {
		return nil, fmt.Errorf("capture: open %q: %w", path, err)
	}

	return &captureReader{
		upstream: upstream,
		buffered: bufio.NewWriterSize(file, captureBufferBytes),
		file:     file,
	}, nil
}

func (c *captureReader) Read(ctx context.Context, dst []byte) (int, error) {
	count, err := c.upstream.Read(ctx, dst)
	if count > 0 {
		// Capture errors are non-fatal — the live demod still
		// gets the bytes; we'd rather lose the recording than
		// stop streaming. Surface the error via Close so callers
		// who care can still notice.
		if _, werr := c.buffered.Write(dst[:count]); werr != nil && c.captureErr == nil {
			c.captureErr = werr
		}
	}

	if err == nil {
		return count, nil
	}

	// The upstream sampleReader is the *rtl2832u.Receiver wrapper
	// used by runStream, which already wraps its own errors;
	// preserving its error chain (via fmt.Errorf wrap) keeps
	// errors.Is checks working through this layer.
	return count, fmt.Errorf("capture: upstream: %w", err)
}

// Close flushes the buffered writes and closes the file. Returns
// the first error encountered across capture-write / flush /
// close, in that order.
func (c *captureReader) Close() error {
	flushErr := c.buffered.Flush()

	closeErr := c.file.Close()

	if c.captureErr != nil {
		return fmt.Errorf("capture: stream-side write: %w", c.captureErr)
	}

	if flushErr != nil {
		return fmt.Errorf("capture: flush: %w", flushErr)
	}

	if closeErr != nil {
		return fmt.Errorf("capture: close: %w", closeErr)
	}

	return nil
}

// iqFileReader implements sampleReader by reading from a file.
// Used by --replay-iq to feed the demod the same input across
// multiple runs without any hardware involvement.
type iqFileReader struct {
	file *os.File
}

func newIQFileReader(path string) (*iqFileReader, error) {
	file, err := os.Open(path) //nolint:gosec // user-supplied replay path.
	if err != nil {
		return nil, fmt.Errorf("replay: open %q: %w", path, err)
	}

	return &iqFileReader{file: file}, nil
}

// Read pulls up to len(dst) bytes from the file. EOF surfaces as
// io.EOF; streamFrames treats that the same as context cancel
// (clean shutdown, exit code 0).
func (r *iqFileReader) Read(ctx context.Context, dst []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("replay: cancelled: %w", err)
	}

	count, err := r.file.Read(dst)
	if err == nil {
		return count, nil
	}

	if errors.Is(err, io.EOF) {
		// Surface io.EOF as-is so streamFrames' clean-exit
		// branch can recognise it via errors.Is.
		return count, io.EOF
	}

	return count, fmt.Errorf("replay: file read: %w", err)
}

func (r *iqFileReader) Close() error {
	if err := r.file.Close(); err != nil {
		return fmt.Errorf("replay: close: %w", err)
	}

	return nil
}
