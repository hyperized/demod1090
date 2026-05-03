// Package beast encodes Mode S frames into the Mode-S Beast binary format.
//
// Beast frames are framed by 0x1a, carry a 6-byte 12 MHz timestamp and a
// 1-byte signal-level field, and are escaped by doubling any 0x1a inside
// the payload. demod1090 emits Beast so its output can be consumed by the
// existing dump1090 / readsb / tar1090 ecosystem unchanged.
package beast

// EscapeByte is the Beast framing byte that introduces a frame and that must
// be doubled when it appears inside a payload.
const EscapeByte byte = 0x1a

// TypeModeShort is the Beast type byte for a 56-bit Mode S short frame.
const TypeModeShort byte = 0x32

// TypeModeLong is the Beast type byte for a 112-bit Mode S long frame.
const TypeModeLong byte = 0x33
