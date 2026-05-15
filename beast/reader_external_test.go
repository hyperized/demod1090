package beast_test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/hyperized/demod1090/beast"
)

// helperShortFrame is the canonical 7-byte short Mode-S body the
// round-trip tests use. The constant matters less than the round-trip
// itself; the value is arbitrary.
//
//nolint:gochecknoglobals // table fixture, read-only for the test package.
var helperShortFrame = []byte{0x5d, 0x40, 0x62, 0x10, 0xa1, 0x82, 0x10}

//nolint:gochecknoglobals // table fixture, read-only for the test package.
var helperLongFrame = []byte{
	0x8d, 0x40, 0x62, 0x10, 0x58, 0xc3, 0x82,
	0xd6, 0x90, 0xc8, 0xac, 0x28, 0x63, 0xa7,
}

func TestReaderRoundTripShortFrame(t *testing.T) {
	t.Parallel()

	encoded, err := beast.Encode(nil, helperShortFrame, 0x12_3456_789a, 0xC0)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	reader := beast.NewReader(bytes.NewReader(encoded))

	got, err := reader.Frame()
	if err != nil {
		t.Fatalf("Frame err = %v", err)
	}

	if !bytes.Equal(got.Bytes, helperShortFrame) {
		t.Errorf("Bytes = %x, want %x", got.Bytes, helperShortFrame)
	}

	if got.Ticks12MHz != 0x12_3456_789a {
		t.Errorf("Ticks12MHz = %x, want %x", got.Ticks12MHz, uint64(0x12_3456_789a))
	}

	if got.SignalLevel != 0xC0 {
		t.Errorf("SignalLevel = %#x, want %#x", got.SignalLevel, 0xC0)
	}
}

func TestReaderRoundTripLongFrame(t *testing.T) {
	t.Parallel()

	encoded, err := beast.Encode(nil, helperLongFrame, 0xFFFF_FFFF_FFFF, 0x80)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	got, err := beast.NewReader(bytes.NewReader(encoded)).Frame()
	if err != nil {
		t.Fatalf("Frame err = %v", err)
	}

	if !bytes.Equal(got.Bytes, helperLongFrame) {
		t.Errorf("Bytes = %x, want %x", got.Bytes, helperLongFrame)
	}

	if got.Ticks12MHz != 0xFFFF_FFFF_FFFF {
		t.Errorf("Ticks12MHz = %x, want %x", got.Ticks12MHz, uint64(0xFFFF_FFFF_FFFF))
	}
}

func TestReaderRoundTripFrameWithEscapesInPayload(t *testing.T) {
	t.Parallel()

	// Payload containing every literal 0x1a position the encoder
	// must double.
	payload := bytes.Repeat([]byte{beast.EscapeByte}, 7)

	encoded, err := beast.Encode(nil, payload, 0x1a1a_1a1a_1a1a, beast.EscapeByte)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	got, err := beast.NewReader(bytes.NewReader(encoded)).Frame()
	if err != nil {
		t.Fatalf("Frame err = %v", err)
	}

	if !bytes.Equal(got.Bytes, payload) {
		t.Errorf("Bytes = %x, want %x", got.Bytes, payload)
	}

	if got.Ticks12MHz != 0x1a1a_1a1a_1a1a {
		t.Errorf("Ticks12MHz = %x, want %x", got.Ticks12MHz, uint64(0x1a1a_1a1a_1a1a))
	}

	if got.SignalLevel != beast.EscapeByte {
		t.Errorf("SignalLevel = %#x, want %#x", got.SignalLevel, beast.EscapeByte)
	}
}

func TestReaderMultipleFramesInOneStream(t *testing.T) {
	t.Parallel()

	var stream []byte

	for idx := range 3 {
		body := append([]byte(nil), helperShortFrame...)
		body[0] = byte(idx) // distinguishable first byte per frame

		encoded, err := beast.Encode(stream, body, uint64(idx), byte(idx))
		if err != nil {
			t.Fatalf("Encode[%d] err = %v", idx, err)
		}

		stream = encoded
	}

	reader := beast.NewReader(bytes.NewReader(stream))

	for idx := range 3 {
		got, err := reader.Frame()
		if err != nil {
			t.Fatalf("Frame[%d] err = %v", idx, err)
		}

		if got.Bytes[0] != byte(idx) {
			t.Errorf("Frame[%d].Bytes[0] = %#x, want %#x", idx, got.Bytes[0], byte(idx))
		}

		if got.Ticks12MHz != uint64(idx) {
			t.Errorf("Frame[%d].Ticks = %d, want %d", idx, got.Ticks12MHz, idx)
		}
	}

	if _, err := reader.Frame(); !errors.Is(err, io.EOF) {
		t.Errorf("Frame after exhaustion = %v, want io.EOF", err)
	}
}

func TestReaderSkipsUnknownType(t *testing.T) {
	t.Parallel()

	// Hand-craft: 0x1a 0x99 (unknown type — should resync) then a
	// real frame.
	good, err := beast.Encode(nil, helperShortFrame, 7, 0x10)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	stream := append([]byte{beast.EscapeByte, 0x99}, good...)

	got, err := beast.NewReader(bytes.NewReader(stream)).Frame()
	if err != nil {
		t.Fatalf("Frame after unknown type = %v", err)
	}

	if !bytes.Equal(got.Bytes, helperShortFrame) {
		t.Errorf("Bytes = %x, want %x", got.Bytes, helperShortFrame)
	}
}

func TestReaderColdStartSkipsLeadingGarbage(t *testing.T) {
	t.Parallel()

	good, err := beast.Encode(nil, helperShortFrame, 1, 2)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	// 5 random non-0x1a bytes before the real frame.
	stream := append([]byte{0xff, 0xee, 0xdd, 0xcc, 0xbb}, good...)

	got, err := beast.NewReader(bytes.NewReader(stream)).Frame()
	if err != nil {
		t.Fatalf("Frame after garbage prefix = %v", err)
	}

	if !bytes.Equal(got.Bytes, helperShortFrame) {
		t.Errorf("Bytes = %x, want %x", got.Bytes, helperShortFrame)
	}
}

func TestReaderResyncsOnUnescapedMidFrame(t *testing.T) {
	t.Parallel()

	good, err := beast.Encode(nil, helperShortFrame, 42, 0x40)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	// Build: a half-written long frame (1 marker + type + 6
	// timestamp + 1 signal + 3 body) interrupted by the un-escaped
	// 0x1a starting the good frame. The decoder must discard the
	// half-written frame and return the good one.
	stream := make([]byte, 0, 12+len(good))
	stream = append(stream,
		beast.EscapeByte, beast.TypeModeLong,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // timestamp (6)
		0x00,             // signal (1)
		0x01, 0x02, 0x03, // <- only 3 of 14 body bytes
	)
	stream = append(stream, good...)

	got, err := beast.NewReader(bytes.NewReader(stream)).Frame()
	if err != nil {
		t.Fatalf("Frame after resync = %v", err)
	}

	if !bytes.Equal(got.Bytes, helperShortFrame) {
		t.Errorf("Bytes = %x, want %x", got.Bytes, helperShortFrame)
	}

	if got.Ticks12MHz != 42 {
		t.Errorf("Ticks = %d, want 42", got.Ticks12MHz)
	}
}

func TestReaderCleanEOF(t *testing.T) {
	t.Parallel()

	if _, err := beast.NewReader(bytes.NewReader(nil)).Frame(); !errors.Is(err, io.EOF) {
		t.Errorf("Frame on empty stream = %v, want io.EOF", err)
	}
}

func TestReaderTruncatedFrame(t *testing.T) {
	t.Parallel()

	encoded, err := beast.Encode(nil, helperShortFrame, 0, 0)
	if err != nil {
		t.Fatalf("Encode err = %v", err)
	}

	// Drop the last few bytes to simulate truncation.
	truncated := encoded[:len(encoded)-3]

	if _, err := beast.NewReader(bytes.NewReader(truncated)).Frame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Frame on truncated = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestReaderTruncatedHeader(t *testing.T) {
	t.Parallel()

	// Only the frame marker + type byte are present — readOne
	// fails inside the header readUnescaped (not the body).
	truncated := []byte{beast.EscapeByte, beast.TypeModeShort}

	if _, err := beast.NewReader(bytes.NewReader(truncated)).Frame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("Frame on header-truncated = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestReaderFrameBytesAreIndependent(t *testing.T) {
	t.Parallel()

	var stream []byte

	for idx := range 2 {
		body := append([]byte(nil), helperShortFrame...)
		body[0] = byte(0xa0 + idx)

		stream, _ = beast.Encode(stream, body, uint64(idx), 0)
	}

	reader := beast.NewReader(bytes.NewReader(stream))

	first, err := reader.Frame()
	if err != nil {
		t.Fatalf("Frame[0] err = %v", err)
	}

	firstSnapshot := append([]byte(nil), first.Bytes...)

	// Read second frame and mutate its Bytes; the first frame's
	// Bytes must be untouched.
	second, err := reader.Frame()
	if err != nil {
		t.Fatalf("Frame[1] err = %v", err)
	}

	for idx := range second.Bytes {
		second.Bytes[idx] = 0xff
	}

	if !bytes.Equal(first.Bytes, firstSnapshot) {
		t.Errorf("first frame's Bytes were aliased to second; got %x, want %x", first.Bytes, firstSnapshot)
	}
}
