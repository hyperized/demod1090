// Package demod implements the DSP layer that converts a stream of
// interleaved unsigned 8-bit IQ samples into Mode S frames with
// CRC residuals.
//
// Pipeline:
//
//  1. Magnitude conversion via a precomputed lookup table.
//  2. Preamble detection at the 1090 MHz Mode S preamble pattern.
//  3. Pulse Position Modulation bit demodulation.
//  4. CRC-24 over the full frame; Downlink Format length classification.
//
// The output is a slice of Frame values. Each frame carries the
// raw bytes (7 or 14), the peak preamble magnitude (signal-level
// proxy), the sample- and wall-clock-time of reception, and the
// CRC residual a downstream decoder can interpret as the ICAO
// address (DF 17/18), interrogator ID (DF 11), or whatever else
// the DF dictates.
package demod

// ShortFrameBytes is the wire length of a 56-bit Mode S frame.
const ShortFrameBytes = 7

// LongFrameBytes is the wire length of a 112-bit Mode S frame, used by
// Extended Squitter and a handful of other Downlink Formats.
const LongFrameBytes = 14

// PreambleMicroseconds is the duration of the 1090 MHz Mode S preamble.
const PreambleMicroseconds = 8
