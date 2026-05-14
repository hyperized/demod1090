package beast

// Frame is a pre-encoded handle on the data a single Beast wire
// frame carries — the demodulated Mode S bytes plus the two
// metadata fields the wire format threads alongside them.
//
// Bytes is the raw Mode S frame (length 7 for short, 14 for long).
// Ticks12MHz is the chip-relative tick counter at frame start; only
// the low 48 bits are transported. SignalLevel is an 8-bit RSSI
// proxy — callers typically derive it from the demodulator's peak
// preamble magnitude.
//
// Frame is value-typed so callers can pass it across goroutines
// (e.g. into a fanout server's Publish) without worrying about
// aliasing — but Bytes is a slice and Frame does NOT copy it on
// construction. Callers who hold the slice's backing array across
// goroutines must not mutate it; the demod pipeline already
// allocates a fresh slice per accepted frame so that contract holds
// for production callers.
type Frame struct {
	// Bytes is the demodulated frame in wire order. Length 7 or 14.
	Bytes []byte

	// Ticks12MHz is the 12 MHz tick counter at frame start. Wraps
	// modulo 2^48 — the wire format only carries the low 48 bits.
	Ticks12MHz uint64

	// SignalLevel is an 8-bit RSSI proxy. The dump1090 / readsb
	// convention is "higher = stronger"; demod1090 derives it from
	// the peak preamble magnitude.
	SignalLevel byte
}

// EncodeTo appends the Beast-framed encoding of f to dst and
// returns the extended slice, or an error from Encode (currently
// only ErrUnsupportedFrameLength). EncodeTo is the convenience
// pairing for Frame; callers that want the raw three-argument form
// (e.g. tests) can still call Encode directly.
func (f Frame) EncodeTo(dst []byte) ([]byte, error) {
	return Encode(dst, f.Bytes, f.Ticks12MHz, f.SignalLevel)
}
