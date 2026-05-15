package beast

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"
)

// errSentinel is a package-private static error used as the
// "non-EOF passthrough" case for unexpectedEOF. err113 forbids
// ad-hoc errors.New so the sentinel lives here.
var errSentinel = errors.New("beast test: passthrough sentinel")

func TestDataLengthFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   byte
		wantLen int
		wantOK  bool
	}{
		{name: "short", input: TypeModeShort, wantLen: shortDataBytes, wantOK: true},
		{name: "long", input: TypeModeLong, wantLen: longDataBytes, wantOK: true},
		{name: "mode AC unsupported", input: 0x31, wantLen: 0, wantOK: false},
		{name: "status unsupported", input: 0x34, wantLen: 0, wantOK: false},
		{name: "zero byte unsupported", input: 0x00, wantLen: 0, wantOK: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			gotLen, gotOK := dataLengthFor(testCase.input)
			if gotLen != testCase.wantLen || gotOK != testCase.wantOK {
				t.Errorf("dataLengthFor(%#x) = (%d, %v), want (%d, %v)",
					testCase.input, gotLen, gotOK, testCase.wantLen, testCase.wantOK)
			}
		})
	}
}

func TestDecodeTimestampRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []uint64{
		0,
		1,
		0x0000_0000_0000_00ff,
		0x0123_4567_89ab,
		(uint64(1) << (timestampBytes * timestampBitsPerByte)) - 1, // max 48-bit value
	}

	for _, ticks := range tests {
		t.Run(fmt.Sprintf("%012x", ticks), func(t *testing.T) {
			t.Parallel()

			encoded := timestampMSBFirst(ticks)
			if got := decodeTimestamp(encoded); got != ticks {
				t.Errorf("round-trip failed: encoded=%x, decoded=%012x, want=%012x", encoded, got, ticks)
			}
		})
	}
}

func TestUnexpectedEOF(t *testing.T) {
	t.Parallel()

	if got := unexpectedEOF(io.EOF); !errors.Is(got, io.ErrUnexpectedEOF) {
		t.Errorf("unexpectedEOF(io.EOF) = %v, want io.ErrUnexpectedEOF", got)
	}

	wrapped := fmt.Errorf("outer: %w", io.EOF)
	if got := unexpectedEOF(wrapped); !errors.Is(got, io.ErrUnexpectedEOF) {
		t.Errorf("unexpectedEOF(wrapped EOF) = %v, want io.ErrUnexpectedEOF", got)
	}

	if got := unexpectedEOF(errSentinel); !errors.Is(got, errSentinel) {
		t.Errorf("unexpectedEOF(other) = %v, want passthrough of %v", got, errSentinel)
	}
}

func TestSeekFrameStartColdEOF(t *testing.T) {
	t.Parallel()

	reader := &Reader{src: bufio.NewReader(bytes.NewReader(nil))}
	if err := reader.seekFrameStart(); !errors.Is(err, io.EOF) {
		t.Errorf("seekFrameStart on empty reader = %v, want io.EOF", err)
	}
}

func TestSeekFrameStartSkipsDoubledEscape(t *testing.T) {
	t.Parallel()

	// 0x1a 0x1a (doubled escape — discarded) then 0x1a 0x32 (valid
	// frame start).
	input := []byte{EscapeByte, EscapeByte, EscapeByte, TypeModeShort}

	reader := &Reader{src: bufio.NewReader(bytes.NewReader(input))}
	if err := reader.seekFrameStart(); err != nil {
		t.Fatalf("seekFrameStart err = %v, want nil", err)
	}

	got, err := reader.src.ReadByte()
	if err != nil {
		t.Fatalf("read after seek: %v", err)
	}

	if got != TypeModeShort {
		t.Errorf("byte after frame start = %#x, want %#x", got, TypeModeShort)
	}
}

func TestSeekFrameStartTruncatedAfterEscape(t *testing.T) {
	t.Parallel()

	// Lone 0x1a, no follow-up byte to Peek — must report unexpected EOF.
	reader := &Reader{src: bufio.NewReader(bytes.NewReader([]byte{EscapeByte}))}
	if err := reader.seekFrameStart(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("seekFrameStart on lone 0x1a = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestSeekFrameStartTruncatedAfterDoubled(t *testing.T) {
	t.Parallel()

	// 0x1a 0x1a — Peek sees the doubled 0x1a, but the consume-the-
	// second-byte step is supposed to succeed because Peek already
	// confirmed it. Sanity-check: this is the documented happy path
	// for "skip doubled, keep scanning" — the *next* iteration of
	// the for loop runs ReadByte on an empty buffer and reports EOF.
	reader := &Reader{src: bufio.NewReader(bytes.NewReader([]byte{EscapeByte, EscapeByte}))}
	if err := reader.seekFrameStart(); !errors.Is(err, io.EOF) {
		t.Errorf("seekFrameStart after consuming doubled escape at EOF = %v, want io.EOF", err)
	}
}

func TestReadUnescapedPlainBytes(t *testing.T) {
	t.Parallel()

	input := []byte{0x01, 0x02, 0x03}
	reader := &Reader{src: bufio.NewReader(bytes.NewReader(input))}

	dst := make([]byte, len(input))
	if err := reader.readUnescaped(dst); err != nil {
		t.Fatalf("readUnescaped err = %v", err)
	}

	if !bytes.Equal(dst, input) {
		t.Errorf("dst = %x, want %x", dst, input)
	}
}

func TestReadUnescapedCollapsesDoubledEscape(t *testing.T) {
	t.Parallel()

	// Stream: 0x05, 0x1a 0x1a (escaped 0x1a), 0x07 → expect 3 bytes
	// {0x05, 0x1a, 0x07}.
	input := []byte{0x05, EscapeByte, EscapeByte, 0x07}
	reader := &Reader{src: bufio.NewReader(bytes.NewReader(input))}

	dst := make([]byte, 3)
	if err := reader.readUnescaped(dst); err != nil {
		t.Fatalf("readUnescaped err = %v", err)
	}

	want := []byte{0x05, EscapeByte, 0x07}
	if !bytes.Equal(dst, want) {
		t.Errorf("dst = %x, want %x", dst, want)
	}
}

func TestReadUnescapedResyncOnLoneEscape(t *testing.T) {
	t.Parallel()

	// 0x05 then a lone 0x1a 0x42 (un-escaped 0x1a → frame restart).
	// readUnescaped must report errResync, flag atFrameStart, and
	// leave the 0x42 (the new frame's type byte) at the head of
	// the buffer.
	input := []byte{0x05, EscapeByte, 0x42}
	reader := &Reader{src: bufio.NewReader(bytes.NewReader(input))}

	dst := make([]byte, 3)

	err := reader.readUnescaped(dst)
	if !errors.Is(err, errResync) {
		t.Fatalf("readUnescaped err = %v, want errResync", err)
	}

	if !reader.atFrameStart {
		t.Error("atFrameStart should be set after a mid-body resync")
	}

	// The byte after the un-escaped 0x1a should now be the next
	// ReadByte result — that's the new frame's type byte.
	next, err := reader.src.ReadByte()
	if err != nil {
		t.Fatalf("ReadByte after resync: %v", err)
	}

	if next != 0x42 {
		t.Errorf("byte after resync = %#x, want 0x42 (the new type byte)", next)
	}
}

func TestReadUnescapedTruncatedBody(t *testing.T) {
	t.Parallel()

	reader := &Reader{src: bufio.NewReader(bytes.NewReader([]byte{0x01}))}

	dst := make([]byte, 3)
	if err := reader.readUnescaped(dst); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("readUnescaped truncated = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestReadUnescapedTruncatedAfterEscape(t *testing.T) {
	t.Parallel()

	// Lone 0x1a with no follower — Peek hits EOF → ErrUnexpectedEOF.
	reader := &Reader{src: bufio.NewReader(bytes.NewReader([]byte{EscapeByte}))}

	dst := make([]byte, 1)
	if err := reader.readUnescaped(dst); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("readUnescaped lone 0x1a = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestReadUnescapedTruncatedAfterDoubledFirst(t *testing.T) {
	t.Parallel()

	// 0x1a 0x1a — readUnescaped consumes both and writes one 0x1a.
	// The second byte we expect to write hits EOF.
	reader := &Reader{src: bufio.NewReader(bytes.NewReader([]byte{EscapeByte, EscapeByte}))}

	dst := make([]byte, 2)
	if err := reader.readUnescaped(dst); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("readUnescaped truncated after escape pair = %v, want io.ErrUnexpectedEOF", err)
	}

	if dst[0] != EscapeByte {
		t.Errorf("first byte = %#x, want %#x", dst[0], EscapeByte)
	}
}
