package demod

// Mode S CRC-24
// =============
//
// Every Mode S downlink frame carries a 24-bit parity field at
// the tail. Receivers validate the frame by computing the CRC of
// the full frame (message + parity); the result is the residual.
// For unsolicited broadcasts (DF 11 acquisition squitter, DF 17 /
// 18 extended squitter) the parity field is plain CRC with no
// overlay, so a clean frame has residual = 0. For interrogated
// replies (DF 0/4/5/16/20/21) the parity is the CRC XORed with
// the addressed aircraft's 24-bit ICAO ("address-parity overlay"),
// so residual = ICAO; the demod cannot validate by CRC alone here
// and downstream needs an ICAO roster.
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
//   - DF 17/18 (ES) and DF 11 unsolicited — clean residual is
//     zero; non-zero residual indicates a corrupt frame.
//   - DF 0/4/5/16/20/21 — residual equals the ICAO of the
//     addressed aircraft; the demod cannot reject by CRC alone
//     and downstream needs an ICAO roster.
//
// CRC24 returns the raw checksum so callers can apply whatever
// policy fits their use case.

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
