// Package demod implements the DSP layer that converts a stream of
// interleaved unsigned 8-bit IQ samples into Mode S frames with
// CRC residuals.
//
// Pipeline:
//
//  1. Magnitude conversion via a precomputed lookup table.
//  2. Preamble detection. Three detectors share the scanner:
//     - strict (point-sample, default; lowest false-positive rate)
//     - permissive (zone-based; admits more candidates)
//     - matched-filter (magnitude-domain cross-correlation with
//     the Mode S preamble template; recovers weaker signals at
//     the cost of more phase-decode work downstream).
//  3. Pulse Position Modulation bit demodulation across six sub-
//     sample alignment phases. A precomputed half-partition table
//     replaces the per-bit integer division a naive classifier
//     would do — keeps the hot loop branchless and portable.
//  4. CRC-24 over the full frame; Downlink Format length
//     classification; first-byte DF gate that drops candidates
//     whose probe lands on a spec-reserved DF before the remaining
//     bit decode + CRC ever run.
//  5. Optional single-bit error correction (DF 11 / 17 / 18 via
//     the syndrome table, DF 0 / 4 / 5 / 16 / 20 / 21 via an
//     opportunistically-learned ICAO cache).
//
// The output is a slice of Frame values. Each frame carries the
// raw bytes (7 or 14), the peak preamble magnitude (signal-level
// proxy), the sample- and wall-clock-time of reception, and the
// CRC residual a downstream decoder can interpret as the ICAO
// address (DF 17/18), interrogator ID (DF 11), or whatever else
// the DF dictates.
//
// # Concurrency
//
// Demodulator.Process is single-writer — call it from one
// goroutine; it advances an internal sample counter per call.
//
// Demodulator.ProcessChunkWith is the position-explicit, scratch-
// reusing variant intended for streaming tile pipelines: any
// number of goroutines may invoke it concurrently on the same
// Demodulator, each holding its own ChunkScratch. The ICAO cache
// is lock-free on the read path (atomic snapshot) so concurrent
// EC lookups do not serialise.
package demod

// ShortFrameBytes is the wire length of a 56-bit Mode S frame.
const ShortFrameBytes = 7

// LongFrameBytes is the wire length of a 112-bit Mode S frame, used by
// Extended Squitter and a handful of other Downlink Formats.
const LongFrameBytes = 14

// PreambleMicroseconds is the duration of the 1090 MHz Mode S preamble.
const PreambleMicroseconds = 8
