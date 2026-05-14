package beast_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/hyperized/demod1090/beast"
)

func TestFrameEncodeToShort(t *testing.T) {
	t.Parallel()

	frame := beast.Frame{
		Bytes:       []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Ticks12MHz:  0,
		SignalLevel: 0x42,
	}

	got, err := frame.EncodeTo(nil)
	if err != nil {
		t.Fatalf("EncodeTo: %v", err)
	}

	want := []byte{
		beast.EscapeByte, beast.TypeModeShort,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x42,
		0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11,
	}

	if !bytes.Equal(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestFrameEncodeToInvalidLength(t *testing.T) {
	t.Parallel()

	frame := beast.Frame{Bytes: make([]byte, 13)}

	_, err := frame.EncodeTo(nil)
	if !errors.Is(err, beast.ErrUnsupportedFrameLength) {
		t.Errorf("err = %v, want ErrUnsupportedFrameLength", err)
	}
}

func TestFrameEncodeToAppendsToDst(t *testing.T) {
	t.Parallel()

	frame := beast.Frame{
		Bytes:       []byte{0x55, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55},
		Ticks12MHz:  0,
		SignalLevel: 0,
	}

	dst := []byte{0xDE, 0xAD, 0xBE, 0xEF}

	got, err := frame.EncodeTo(dst)
	if err != nil {
		t.Fatalf("EncodeTo: %v", err)
	}

	if !bytes.HasPrefix(got, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Errorf("prefix lost; got %#v", got)
	}
}
