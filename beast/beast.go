package beast

import (
	"errors"
	"fmt"
)

// Beast wire format
// =================
//
// Each Mode S frame on the Beast bus carries:
//
//	0x1a              — start-of-frame magic
//	type              — 0x32 short, 0x33 long, 0x31 ModeAC, 0x34 status
//	6 × timestamp     — 12 MHz tick counter, big-endian MSB-first
//	1 × signal        — RSSI, 8-bit
//	N × data          — 7 (short) or 14 (long) Mode S bytes
//
// Any 0x1a inside the timestamp / signal / data fields is doubled
// (`0x1a 0x1a`) so receivers can resync on a single un-escaped
// 0x1a as the next frame's start. demod1090 emits Beast so its
// output can be consumed by dump1090 / readsb / tar1090
// unchanged.

// Frame layout constants. The data portion's length is determined
// by the Mode S frame type and is enforced via dataLengthFor.
const (
	timestampBytes = 6
	signalBytes    = 1

	shortDataBytes = 7  // matches demod.ShortFrameBytes
	longDataBytes  = 14 // matches demod.LongFrameBytes

	// timestampBitsPerByte is how far we right-shift the 64-bit
	// tick counter to walk through its 6 wire bytes MSB-first.
	timestampBitsPerByte = 8
)

// ErrUnsupportedFrameLength is returned when Encode is given a
// frame whose data length is not 7 or 14 bytes — the only two
// shapes the Mode-S Beast format defines for downlink frames.
var ErrUnsupportedFrameLength = errors.New("beast: frame must be 7 or 14 bytes")

// Encode appends a Beast-framed encoding of the given Mode S
// frame to dst and returns the extended slice. The framing byte
// (0x1a) goes through unescaped — only the timestamp, signal,
// and data bytes get the 0x1a-doubling treatment.
//
// ticks12MHz is the chip-relative 12 MHz tick counter at frame
// start. signalLevel is an 8-bit RSSI proxy; callers typically
// derive it from the demodulator's peak preamble magnitude.
func Encode(dst, frameBytes []byte, ticks12MHz uint64, signalLevel byte) ([]byte, error) {
	typeByte, err := typeByteFor(len(frameBytes))
	if err != nil {
		return dst, err
	}

	dst = append(dst, EscapeByte, typeByte)
	dst = appendEscaped(dst, timestampMSBFirst(ticks12MHz))
	dst = appendEscaped(dst, []byte{signalLevel})
	dst = appendEscaped(dst, frameBytes)

	return dst, nil
}

// FramedSize reports the maximum encoded length for a frame
// with the given data length, before any 0x1a escapes are
// counted. Useful for callers preallocating output buffers.
func FramedSize(dataLen int) int {
	const headerBytes = 2 // magic + type

	return headerBytes + timestampBytes + signalBytes + dataLen
}

// typeByteFor maps a Mode S data length to the Beast type byte.
// Anything other than 7 or 14 is invalid for downlink frames.
func typeByteFor(dataLen int) (byte, error) {
	switch dataLen {
	case shortDataBytes:
		return TypeModeShort, nil
	case longDataBytes:
		return TypeModeLong, nil
	default:
		return 0, fmt.Errorf("%w: got %d bytes", ErrUnsupportedFrameLength, dataLen)
	}
}

// timestampMSBFirst lowers the 64-bit tick counter into its 6
// wire bytes, dropping the top 16 bits (ticks come from a
// 48-bit counter even though we transport them as uint64 in Go).
func timestampMSBFirst(ticks uint64) []byte {
	const lowByteMask uint64 = 0xff

	out := make([]byte, timestampBytes)
	for idx := range out {
		shift := timestampBitsPerByte * (timestampBytes - 1 - idx)
		out[idx] = byte((ticks >> shift) & lowByteMask)
	}

	return out
}

// appendEscaped appends src to dst, doubling every 0x1a so
// receivers can resync on a single un-escaped 0x1a as a
// frame-start marker.
func appendEscaped(dst, src []byte) []byte {
	for _, sample := range src {
		dst = append(dst, sample)
		if sample == EscapeByte {
			dst = append(dst, EscapeByte)
		}
	}

	return dst
}
