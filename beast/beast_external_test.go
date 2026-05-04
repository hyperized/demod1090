package beast_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/hyperized/demod1090/beast"
)

func TestEncodeShortFrame(t *testing.T) {
	t.Parallel()

	// 7-byte short frame, zero timestamp, zero signal, no data
	// bytes equal to 0x1a (so no escaping needed inside).
	data := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11}

	got, err := beast.Encode(nil, data, 0, 0x42)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	want := []byte{
		beast.EscapeByte, beast.TypeModeShort, // magic + type
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // 6-byte timestamp = 0
		0x42,                                     // signal
		0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11, // 7 data bytes
	}

	if !bytes.Equal(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestEncodeLongFrame(t *testing.T) {
	t.Parallel()

	data := []byte{
		0x8D, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82,
		0xD6, 0x90, 0xC8, 0xAC, 0x12, 0x34, 0x56,
	}

	got, err := beast.Encode(nil, data, 0xABCDEF012345, 0xFE)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// First two bytes: 0x1a + 0x33 (long Mode S).
	if got[0] != beast.EscapeByte || got[1] != beast.TypeModeLong {
		t.Errorf("header = %#x %#x, want %#x %#x",
			got[0], got[1], beast.EscapeByte, beast.TypeModeLong)
	}

	// Bytes 2..7: 6-byte big-endian timestamp.
	wantTS := []byte{0xAB, 0xCD, 0xEF, 0x01, 0x23, 0x45}
	if !bytes.Equal(got[2:8], wantTS) {
		t.Errorf("timestamp = %#v, want %#v", got[2:8], wantTS)
	}

	// Byte 8: signal level.
	if got[8] != 0xFE {
		t.Errorf("signal = %#x, want 0xFE", got[8])
	}

	// Bytes 9..22: payload.
	if !bytes.Equal(got[9:], data) {
		t.Errorf("payload = %#v, want %#v", got[9:], data)
	}
}

func TestEncodeEscapesInteriorMagic(t *testing.T) {
	t.Parallel()

	// Construct a short frame whose data contains a 0x1a byte. The
	// encoder must double that byte; the leading magic stays
	// single because it sits OUTSIDE the escaping window.
	data := []byte{0x1a, 0x55, 0x1a, 0x55, 0x55, 0x55, 0x55}

	got, err := beast.Encode(nil, data, 0, 0)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	if got[0] != beast.EscapeByte || got[1] != beast.TypeModeShort {
		t.Fatalf("expected unescaped header, got %#x %#x", got[0], got[1])
	}

	if got[2] == beast.EscapeByte {
		t.Error("first timestamp byte unexpectedly equals magic")
	}

	// Walk the encoded payload (bytes 9 onward; 1 magic + 1 type
	// + 6 timestamp + 1 signal = 9 byte header) and verify each
	// 0x1a in the original data appears doubled.
	payload := got[9:]

	wantPayload := []byte{
		0x1a, 0x1a, // doubled
		0x55,
		0x1a, 0x1a, // doubled
		0x55, 0x55, 0x55, 0x55,
	}
	if !bytes.Equal(payload, wantPayload) {
		t.Errorf("payload = %#v, want %#v", payload, wantPayload)
	}
}

func TestEncodeEscapesInteriorMagicInTimestamp(t *testing.T) {
	t.Parallel()

	// Timestamp transports the LOW 48 bits of the uint64 input
	// MSB-first across six wire bytes. For the FIRST timestamp
	// byte to be 0x1a we need bits [47:40] of ticks = 0x1a:
	//
	//	ticks = 0x1a << 40 = 0x0000_1A00_0000_0000
	const ticks uint64 = 0x0000_1A00_0000_0000

	data := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11}

	got, err := beast.Encode(nil, data, ticks, 0)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// Header (2) + first timestamp byte (0x1a) + double (0x1a)
	// + remaining 5 timestamp bytes (zeros) + signal (0).
	wantPrefix := []byte{
		beast.EscapeByte, beast.TypeModeShort,
		0x1a, 0x1a, // first timestamp byte was 0x1a → doubled
		0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, // signal
	}

	if !bytes.HasPrefix(got, wantPrefix) {
		t.Errorf("prefix = %#v\nwant %#v", got[:len(wantPrefix)], wantPrefix)
	}
}

func TestEncodeRejectsBadLength(t *testing.T) {
	t.Parallel()

	for _, badLen := range []int{0, 1, 6, 8, 13, 15, 100} {
		data := make([]byte, badLen)

		_, err := beast.Encode(nil, data, 0, 0)
		if !errors.Is(err, beast.ErrUnsupportedFrameLength) {
			t.Errorf("len=%d: err = %v, want ErrUnsupportedFrameLength", badLen, err)
		}
	}
}

func TestEncodeAppendsToExistingDst(t *testing.T) {
	t.Parallel()

	// Encode multiple frames into a single growing buffer; the
	// caller should be able to reuse dst as a scratch slice.
	dst := []byte{0xDE, 0xAD, 0xBE, 0xEF}

	short := []byte{0x55, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55}

	dst, err := beast.Encode(dst, short, 0, 0)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	if !bytes.HasPrefix(dst, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Errorf("prefix lost; dst = %#v", dst)
	}
}

func TestFramedSize(t *testing.T) {
	t.Parallel()

	// Header (2) + timestamp (6) + signal (1) + data.
	if got, want := beast.FramedSize(7), 16; got != want {
		t.Errorf("FramedSize(7) = %d, want %d", got, want)
	}

	if got, want := beast.FramedSize(14), 23; got != want {
		t.Errorf("FramedSize(14) = %d, want %d", got, want)
	}
}
