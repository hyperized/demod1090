package beast

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

// errResync is the internal signal that a Frame body read ran
// into an un-escaped 0x1a — per spec, that byte is a frame-start
// marker, so the partial frame is discarded and Frame() loops
// back to look for the next valid frame start.
//
// errResync is package-private: callers see it as "skipped a
// malformed/restarted frame, here's the next good one".
var errResync = errors.New("beast: un-escaped 0x1a mid-frame, resyncing")

// Reader streams Mode-S Beast frames from an io.Reader. One
// goroutine per Reader; callers that need concurrent decode
// should serialise at the Reader level or hold one Reader per
// goroutine. The Reader does not own the underlying io.Reader —
// callers are responsible for closing it.
//
// Cancellation (e.g. for a TCP source) is the caller's
// responsibility via SetReadDeadline on the underlying conn; the
// Reader simply surfaces the underlying read error so callers can
// decide whether to retry or abort.
type Reader struct {
	src *bufio.Reader

	// atFrameStart is true when a previous read consumed an
	// un-escaped 0x1a (the frame-start marker) and the next byte
	// in src is therefore the new frame's type byte. readOne uses
	// it to skip seekFrameStart on the retry after errResync, so
	// mid-body frame restarts don't drop the new frame's type.
	atFrameStart bool
}

// NewReader wraps src in a Reader. A nil src panics on first use
// — the same contract as bufio.NewReader.
func NewReader(src io.Reader) *Reader {
	return &Reader{src: bufio.NewReader(src)}
}

// Frame returns the next short or long Mode-S frame from the
// stream. Mode-AC (0x31) and any other unknown type bytes are
// silently skipped — Frame keeps reading until it finds a
// short / long frame or the underlying reader returns an error.
//
// Error contract:
//
//   - io.EOF when the source cleanly ends between frames.
//   - io.ErrUnexpectedEOF when the source truncates mid-frame.
//   - Any other read error wrapped with "beast: ...".
//
// The returned Frame owns its Bytes slice; callers may retain it
// without coordinating with subsequent Frame calls.
func (r *Reader) Frame() (Frame, error) {
	for {
		frame, err := r.readOne()
		if errors.Is(err, errResync) {
			continue
		}

		return frame, err
	}
}

// readOne attempts a single frame parse. Returns errResync when
// the parse hit a frame-restart marker so Frame can loop back.
//
// When atFrameStart is set, the previous attempt left the new
// frame's type byte at the head of the buffer — seekFrameStart
// is skipped so we don't lose it.
func (r *Reader) readOne() (Frame, error) {
	if r.atFrameStart {
		r.atFrameStart = false
	} else if err := r.seekFrameStart(); err != nil {
		return Frame{}, err
	}

	// Either seekFrameStart's final Peek or the previous attempt's
	// errResync left this byte in bufio's buffer, so ReadByte can
	// never miss here.
	typeByte, _ := r.src.ReadByte()

	dataLen, supported := dataLengthFor(typeByte)
	if !supported {
		// Unknown / unsupported type. We don't know its length, so
		// the only safe move is to resync — discard everything up
		// to the next un-escaped 0x1a and try again.
		return Frame{}, errResync
	}

	var header [timestampBytes + signalBytes]byte
	if err := r.readUnescaped(header[:]); err != nil {
		return Frame{}, err
	}

	data := make([]byte, dataLen)
	if err := r.readUnescaped(data); err != nil {
		return Frame{}, err
	}

	return Frame{
		Bytes:       data,
		Ticks12MHz:  decodeTimestamp(header[:timestampBytes]),
		SignalLevel: header[timestampBytes],
	}, nil
}

// seekFrameStart consumes bytes until it has passed one
// un-escaped 0x1a. An un-escaped 0x1a is the next byte is NOT
// 0x1a; a doubled 0x1a means the first one was an escape and the
// scanner should keep looking.
//
// Returns io.EOF wrapped via fmt.Errorf when the source cleanly
// ends — errors.Is(err, io.EOF) still recognises it, while the
// wrap keeps the wrapcheck linter happy.
func (r *Reader) seekFrameStart() error {
	for {
		current, err := r.src.ReadByte()
		if err != nil {
			return fmt.Errorf("beast: seek frame start: %w", err)
		}

		if current != EscapeByte {
			continue
		}

		next, err := r.src.Peek(1)
		if err != nil {
			return unexpectedEOF(fmt.Errorf("beast: peek after escape: %w", err))
		}

		if next[0] == EscapeByte {
			// Doubled escape — consume the second 0x1a and keep
			// scanning. The first 0x1a was an escape for some
			// in-flight payload byte we don't have context for.
			// Peek succeeded so the byte is in the buffer; the
			// ReadByte cannot miss.
			_, _ = r.src.ReadByte()

			continue
		}

		return nil
	}
}

// readUnescaped reads exactly len(dst) bytes into dst, collapsing
// 0x1a-doubling on the way in. An un-escaped 0x1a mid-body is a
// frame-restart marker — readUnescaped returns errResync so the
// outer loop can try again from the type byte.
func (r *Reader) readUnescaped(dst []byte) error {
	for idx := range dst {
		current, err := r.src.ReadByte()
		if err != nil {
			return unexpectedEOF(fmt.Errorf("beast: read body byte: %w", err))
		}

		if current != EscapeByte {
			dst[idx] = current

			continue
		}

		next, err := r.src.Peek(1)
		if err != nil {
			return unexpectedEOF(fmt.Errorf("beast: peek body escape: %w", err))
		}

		if next[0] != EscapeByte {
			// Un-escaped 0x1a mid-body: per spec, the receiver
			// treats this as a frame-restart and discards the
			// in-progress frame. We've already consumed the
			// 0x1a marker; the byte we just Peeked is therefore
			// the new frame's type byte. Flag that so readOne
			// skips seekFrameStart on its next attempt and reads
			// the type byte directly.
			r.atFrameStart = true

			return errResync
		}

		// Doubled escape — emit a single 0x1a and consume the
		// second byte we peeked. Peek already pulled it into the
		// buffer, so the discarded ReadByte can never miss.
		_, _ = r.src.ReadByte()
		dst[idx] = EscapeByte
	}

	return nil
}

// dataLengthFor maps a Beast type byte to its Mode-S data
// length. Returns ok=false for any type byte the decoder doesn't
// emit downlink frames for (Mode-AC 0x31, status 0x34, etc.).
func dataLengthFor(typeByte byte) (int, bool) {
	switch typeByte {
	case TypeModeShort:
		return shortDataBytes, true
	case TypeModeLong:
		return longDataBytes, true
	default:
		return 0, false
	}
}

// decodeTimestamp reverses timestampMSBFirst — 6 big-endian
// bytes back into a uint64 (low 48 bits).
func decodeTimestamp(src []byte) uint64 {
	var ticks uint64

	for _, octet := range src {
		ticks = (ticks << timestampBitsPerByte) | uint64(octet)
	}

	return ticks
}

// unexpectedEOF re-tags any wrapped io.EOF as io.ErrUnexpectedEOF.
// A clean EOF before the first byte of a frame is handled by
// seekFrameStart returning the raw io.EOF straight to the caller.
func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}

	return err
}
