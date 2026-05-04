package demod

// Mode S CRC-24
// =============
//
// Every Mode S downlink frame carries a 24-bit parity field at
// the tail. Receivers validate the frame by computing the CRC of
// the full frame (message + parity); the result equals the
// "address parity" (AP) — typically the broadcasting aircraft's
// ICAO 24-bit address (DF 17/18 ES, DF 20/21 Comm-B), an
// interrogator ID (DF 4/5 surveillance), or a known constant
// (DF 11 all-call).
//
// Generator polynomial:
//
//	G(x) = x²⁴ + x²³ + x²² + x²¹ + x²⁰ + x¹⁹ + x¹⁸ + x¹⁷ + x¹⁶
//	     + x¹⁵ + x¹⁴ + x¹³ + x¹² + x¹⁰ + x³ + 1
//
// In 24-bit "feedback" form: 0xFFF409. The implicit top bit
// (x²⁴) is what makes the bit-by-bit shift register cancel
// against the input on overflow.
//
// Validation policy
// -----------------
// What "valid" means depends on the DF:
//
//   - DF 17/18 (ES) — CRC equals the broadcasting aircraft's
//     24-bit ICAO. Any value is plausible; the demod cannot
//     reject by CRC alone, downstream needs an ICAO roster.
//   - DF 11 (all-call) — CRC equals the interrogator ID, which
//     is conventionally zero for unsolicited replies; non-zero
//     CRC indicates a corrupt frame.
//   - DF 0/4/5/16/20/21 — CRC equals the ICAO of the addressed
//     aircraft. Same as DF 17 — needs an ICAO roster to validate.
//
// CRC24 returns the raw checksum so callers can apply whatever
// policy fits their use case. The orchestrator chooses to accept
// frames where the CRC is plausibly an ICAO (24-bit non-zero) and
// leaves stricter validation to the decoder library.

const (
	// crcPoly is the 24-bit feedback form of the Mode S
	// generator polynomial. The implicit x²⁴ term is handled by
	// the bit-by-bit shift below.
	crcPoly uint32 = 0xFFF409

	// crcMask keeps the running remainder inside 24 bits after
	// each shift; without it, overflow into bit 24 would never
	// trigger the polynomial XOR cancellation.
	crcMask uint32 = 0xFFFFFF

	// crcMSB is the top bit of the 24-bit register. When set
	// before a shift, the polynomial gets XORed in to cancel
	// the implicit top bit.
	crcMSB uint32 = 0x800000

	// crcByteShift positions a freshly-fed input byte at the top
	// of the 24-bit register so its bits propagate through the
	// per-bit loop in MSB-first order.
	crcByteShift uint32 = 16

	// CRCSize is the parity field's length on the wire (3 bytes
	// = 24 bits). Useful for callers slicing the parity tail off
	// a Mode S frame.
	CRCSize = 3
)

// CRC24 computes the Mode S 24-bit checksum of data using the
// classic bit-by-bit shift register. For any byte sequence X the
// concatenation X || CRC24(X) has CRC24 = 0 — that's the property
// the receiver exploits to detect transmission errors.
//
// 14-byte (long) frames take 112 iterations; the bit-by-bit loop
// runs comfortably under a microsecond. A precomputed table would
// shave more cycles but obscures the polynomial; the demod's
// bottleneck is the preamble scanner, not the CRC.
func CRC24(data []byte) uint32 {
	var rem uint32

	for _, sample := range data {
		rem ^= uint32(sample) << crcByteShift

		for range BitsPerByte {
			if rem&crcMSB != 0 {
				rem = ((rem << 1) ^ crcPoly) & crcMask
			} else {
				rem = (rem << 1) & crcMask
			}
		}
	}

	return rem
}

// AppendCRC24 returns data with its 24-bit checksum appended in
// MSB-first byte order. Useful for synthesising Mode S frames in
// tests and for any future transmit code.
func AppendCRC24(data []byte) []byte {
	const (
		lowByteMask  uint32 = 0xff
		topByteShift uint32 = 16
		midByteShift uint32 = 8
	)

	checksum := CRC24(data)

	out := make([]byte, len(data)+CRCSize)
	copy(out, data)
	out[len(data)+0] = byte((checksum >> topByteShift) & lowByteMask)
	out[len(data)+1] = byte((checksum >> midByteShift) & lowByteMask)
	out[len(data)+2] = byte(checksum & lowByteMask)

	return out
}
