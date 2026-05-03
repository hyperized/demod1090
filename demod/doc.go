// Package demod implements the DSP layer that converts a stream of
// interleaved unsigned 8-bit IQ samples into validated Mode S frames.
//
// Pipeline:
//
//  1. Magnitude conversion via a precomputed lookup table.
//  2. Preamble detection at the 1090 MHz Mode S preamble pattern.
//  3. Pulse Position Modulation bit demodulation.
//  4. CRC-24 parity check and Downlink Format length classification.
//
// The output is a slice of Frame values whose byte payload is suitable for
// kreklow.us/go/go-adsb's RawMessage.UnmarshalBinary.
package demod

// ShortFrameBytes is the wire length of a 56-bit Mode S frame.
const ShortFrameBytes = 7

// LongFrameBytes is the wire length of a 112-bit Mode S frame, used by
// Extended Squitter and a handful of other Downlink Formats.
const LongFrameBytes = 14

// PreambleMicroseconds is the duration of the 1090 MHz Mode S preamble.
const PreambleMicroseconds = 8
