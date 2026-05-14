package beastsrv

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/hyperized/demod1090/beast"
)

// defaultDropSummaryInterval is how often a client logs a single
// rolled-up drop count instead of one log line per dropped frame.
// A flooded client during a peak-traffic burst can easily drop
// hundreds of frames in milliseconds; per-frame logging would
// itself become a performance problem. One summary per second per
// slow client is loud enough to be noticed in operations but
// quiet enough not to dominate the log.
//
// Tests (internal_test.go) override via newClientWithDropInterval
// so the ticker arm of run() can be exercised in milliseconds
// instead of seconds.
const defaultDropSummaryInterval = time.Second

// client owns one TCP connection. The server holds it via a
// pointer-keyed map; ownership of the conn and the outbound channel
// stays inside the client so the publisher and accept-loop never
// touch them directly.
//
// out is buffered (depth = Server.clientBufferFrames). Send is
// non-blocking via the default branch of a select inside Server.
// Publish; the writer goroutine is the only consumer.
//
// dropped is atomic so the publisher can increment from any
// goroutine without taking the server's fanout lock. The writer
// goroutine reads-and-resets it inside its drop-summary ticker.
type client struct {
	conn                net.Conn
	out                 chan beast.Frame
	dropped             atomic.Uint64
	log                 *slog.Logger
	addr                string
	dropSummaryInterval time.Duration
}

// newClient wires a connection to a fresh outbound channel sized
// per the server's WithClientBufferFrames option.
func newClient(conn net.Conn, bufferFrames int, log *slog.Logger) *client {
	return newClientWithDropInterval(conn, bufferFrames, log, defaultDropSummaryInterval)
}

// newClientWithDropInterval is the test-friendly form: lets the
// drop-summary ticker fire on a millisecond cadence instead of the
// production one second, so internal tests can cover the ticker
// arm of run() without sleeping for a second per case.
func newClientWithDropInterval(
	conn net.Conn, bufferFrames int, log *slog.Logger, interval time.Duration,
) *client {
	return &client{
		conn:                conn,
		out:                 make(chan beast.Frame, bufferFrames),
		log:                 log,
		addr:                conn.RemoteAddr().String(),
		dropSummaryInterval: interval,
	}
}

// publish attempts a non-blocking send into the client's outbound
// channel. Returns true if accepted, false if the channel was full
// (and increments the dropped counter on the false path). The
// caller — Server.Publish — uses the return value only for
// bookkeeping; from the publisher's perspective both outcomes are
// indistinguishable on the hot path.
func (c *client) publish(frame beast.Frame) bool {
	select {
	case c.out <- frame:
		return true
	default:
		c.dropped.Add(1)

		return false
	}
}

// run is the per-client writer goroutine. Drains c.out into the
// socket; encodes each frame with beast.Encode; logs a rolled-up
// drop count on the dropSummaryInterval ticker. Exits when c.out
// is closed by the server (clean shutdown) or when a socket write
// returns an error (peer hang-up, network error, etc).
//
// The encode buffer is reused across frames so the steady-state
// per-frame allocation is zero — encoded data is written directly
// from the reused slice. This matches the rest of the project's
// hot-path discipline.
func (c *client) run() {
	defer func() {
		_ = c.conn.Close()
	}()

	// Sized for a long frame with worst-case escaping; the slice
	// reuses across the connection's lifetime.
	encodeBuf := make([]byte, 0, beast.FramedSize(longFrameBytesMax)*escapeWorstCase)

	ticker := time.NewTicker(c.dropSummaryInterval)
	defer ticker.Stop()

	for {
		select {
		case frame, ok := <-c.out:
			if !ok {
				return
			}

			if err := c.writeFrame(encodeBuf, frame); err != nil {
				c.logWriteFailure(err)

				return
			}

			encodeBuf = encodeBuf[:0]
		case <-ticker.C:
			c.flushDropSummary()
		}
	}
}

// writeFrame encodes frame into buf, then writes the encoded bytes
// to the socket. Returns any error from the encode or the write.
// Encode errors (only ErrUnsupportedFrameLength today) are logged
// at warn level and treated as non-fatal so a malformed frame from
// one upstream caller doesn't sever every connected client.
func (c *client) writeFrame(buf []byte, frame beast.Frame) error {
	encoded, err := frame.EncodeTo(buf)
	if err != nil {
		c.log.Warn("dropping malformed frame", "addr", c.addr, "err", err)

		return nil
	}

	if _, werr := c.conn.Write(encoded); werr != nil {
		return fmt.Errorf("beastsrv: client write: %w", werr)
	}

	return nil
}

// logWriteFailure distinguishes a clean peer hang-up from a real
// network error so operators don't get woken up by routine client
// disconnects. EPIPE / "connection reset" / EOF go to info; anything
// else goes to warn.
func (c *client) logWriteFailure(err error) {
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, net.ErrClosed):
		c.log.Info("client disconnected", "addr", c.addr)
	default:
		c.log.Warn("client write failed", "addr", c.addr, "err", err)
	}
}

// flushDropSummary emits one log line carrying the drops accumulated
// since the previous tick — or nothing at all when the count is
// zero. The atomic Swap is the only point where this counter is
// reset; the publisher only ever Adds.
func (c *client) flushDropSummary() {
	count := c.dropped.Swap(0)
	if count == 0 {
		return
	}

	c.log.Warn("dropped frames (slow client)",
		"addr", c.addr, "frames", count, "interval", c.dropSummaryInterval)
}

// shutdown is invoked by the server during ctx cancellation. Closes
// the outbound channel so run's range receives the zero-ok signal
// and returns; the deferred conn.Close inside run handles the
// socket. Safe to call exactly once; closing a closed channel
// panics, so the server's WaitGroup is the only path that calls it.
func (c *client) shutdown() {
	close(c.out)
}

// longFrameBytesMax mirrors demod.LongFrameBytes (14) without
// importing the demod package — the server is positioned below the
// demod / cmd boundary in the dependency graph and stays neutral
// about who calls it.
const longFrameBytesMax = 14

// escapeWorstCase is the upper bound on byte expansion when every
// byte inside the timestamp / signal / data window happens to be
// 0x1a. In practice 0x1a is one of 256 values so worst-case is the
// extreme tail; sizing for it keeps the encodeBuf reservation a
// one-shot allocation per client.
const escapeWorstCase = 2
