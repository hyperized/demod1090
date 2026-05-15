package beast_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/hyperized/demod1090/beast"
)

// FuzzReaderDecodeRoundTrip drives an arbitrary payload /
// timestamp / signal through Encode → NewReader.Frame and
// asserts every field round-trips. Catches escape / unescape
// asymmetries.
func FuzzReaderDecodeRoundTrip(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6}, uint64(0), byte(0))
	f.Add(bytes.Repeat([]byte{0x1a}, 7), uint64(0x1a1a1a1a1a1a), byte(0x1a))
	f.Add(bytes.Repeat([]byte{0xff}, 14), uint64(0xFFFFFFFFFFFF), byte(0xFF))

	f.Fuzz(func(t *testing.T, payload []byte, ticks uint64, signal byte) {
		if len(payload) != 7 && len(payload) != 14 {
			return
		}

		encoded, err := beast.Encode(nil, payload, ticks, signal)
		if err != nil {
			t.Fatalf("Encode err = %v", err)
		}

		got, err := beast.NewReader(bytes.NewReader(encoded)).Frame()
		if err != nil {
			t.Fatalf("Frame err = %v", err)
		}

		if !bytes.Equal(got.Bytes, payload) {
			t.Fatalf("Bytes round-trip: got %x, want %x", got.Bytes, payload)
		}

		// Ticks transport drops the top 16 bits — only the low 48
		// are on the wire.
		const ticksMask = (uint64(1) << 48) - 1
		if got.Ticks12MHz != ticks&ticksMask {
			t.Fatalf("Ticks round-trip: got %x, want %x", got.Ticks12MHz, ticks&ticksMask)
		}

		if got.SignalLevel != signal {
			t.Fatalf("Signal round-trip: got %#x, want %#x", got.SignalLevel, signal)
		}
	})
}

// FuzzReaderArbitraryBytes feeds completely random input to the
// Reader and asserts it never panics and any returned Frame has
// a 7- or 14-byte payload. Catches state-machine regressions on
// malformed streams.
func FuzzReaderArbitraryBytes(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0x1a})
	f.Add([]byte{0x1a, 0x32})
	f.Add(bytes.Repeat([]byte{0x1a}, 64))

	f.Fuzz(func(t *testing.T, input []byte) {
		reader := beast.NewReader(bytes.NewReader(input))

		// Cap iterations to avoid pathological inputs spinning
		// forever inside the resync loop.
		for range 64 {
			frame, err := reader.Frame()
			if err != nil {
				return
			}

			if len(frame.Bytes) != 7 && len(frame.Bytes) != 14 {
				t.Fatalf("returned Frame with len=%d, want 7 or 14", len(frame.Bytes))
			}
		}
	})
}

// FuzzEncodeRoundTrip exercises the encoder against arbitrary
// payloads and timestamps. It can't round-trip via a decoder
// (the package only encodes today), but it can assert structural
// invariants:
//
//   - 7-byte and 14-byte payloads always encode without error.
//   - Other lengths always return ErrUnsupportedFrameLength.
//   - The first byte of the encoded output is the unescaped magic.
//   - Every interior 0x1a appears doubled — that is, the count of
//     0x1a bytes from offset 1 onward is divisible by 2 — and
//     the original 0x1a count is recoverable by dividing the
//     interior 0x1a count by 2.
func FuzzEncodeRoundTrip(f *testing.F) {
	// Seeds: short + long happy paths, all-0x1a payloads, plain
	// payloads, and a deliberate bad-length case.
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6}, uint64(0), byte(0))
	f.Add(bytes.Repeat([]byte{0x1a}, 7), uint64(0x1a1a1a1a1a1a), byte(0x1a))
	f.Add(bytes.Repeat([]byte{0xff}, 14), uint64(0xFFFFFFFFFFFF), byte(0xFF))
	f.Add(make([]byte, 13), uint64(0), byte(0)) // invalid length seed

	f.Fuzz(func(t *testing.T, payload []byte, ticks uint64, signal byte) {
		got, err := beast.Encode(nil, payload, ticks, signal)
		validLen := len(payload) == 7 || len(payload) == 14

		if !validLen {
			if !errors.Is(err, beast.ErrUnsupportedFrameLength) {
				t.Fatalf("len=%d: err=%v, want ErrUnsupportedFrameLength", len(payload), err)
			}

			return
		}

		if err != nil {
			t.Fatalf("len=%d: unexpected err: %v", len(payload), err)
		}

		if got[0] != beast.EscapeByte {
			t.Fatalf("got[0]=%#x, want unescaped magic %#x", got[0], beast.EscapeByte)
		}

		// Count interior 0x1a bytes (offset 1 onwards). Every
		// interior 0x1a in the original (timestamp + signal +
		// payload) appears doubled on the wire, so the interior
		// count must equal 2 × (original interior count).
		interior := got[1:]
		wireMagicCount := bytes.Count(interior, []byte{beast.EscapeByte})

		// The type byte is at interior[0] and is NEVER 0x1a
		// (TypeModeShort=0x32, TypeModeLong=0x33). Anything else
		// from the doubling rule.
		if wireMagicCount%2 != 0 {
			t.Fatalf("wire magic count %d is not even — escaping is broken", wireMagicCount)
		}

		originalMagicCount := countByte(payload, beast.EscapeByte)
		originalMagicCount += countByte(timestampBytes(ticks), beast.EscapeByte)
		originalMagicCount += countByte([]byte{signal}, beast.EscapeByte)

		if wireMagicCount/2 != originalMagicCount {
			t.Fatalf("expected %d doubled 0x1a bytes on the wire; saw %d/2=%d",
				originalMagicCount, wireMagicCount, wireMagicCount/2)
		}
	})
}

// countByte tallies occurrences of a single byte value in src.
// Tiny enough to inline by hand but pulled out so the assertion
// reads as the predicate it expresses.
func countByte(src []byte, target byte) int {
	out := 0

	for _, value := range src {
		if value == target {
			out++
		}
	}

	return out
}

// timestampBytes returns the 6-byte big-endian transport encoding
// of ticks (low 48 bits). Used inside the fuzz to recover the
// pre-escape interior bytes the encoder will have emitted.
func timestampBytes(ticks uint64) []byte {
	const (
		fieldBytes = 6
		bitsPerOct = 8
	)

	out := make([]byte, fieldBytes)
	for idx := range out {
		shift := bitsPerOct * (fieldBytes - 1 - idx)
		out[idx] = byte((ticks >> shift) & 0xff)
	}

	return out
}
