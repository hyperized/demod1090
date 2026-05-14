package beastsrv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hyperized/demod1090/beast"
)

// silentLogger is a slog.Logger that discards all output. Tests
// that don't assert on log lines use it to keep -v noise down.
func silentLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// mockConn is a minimal net.Conn that captures every Write into an
// internal buffer. The buffer is mutex-guarded so test goroutines
// can read it without racing the client writer goroutine.
type mockConn struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	writeErr error
	closed   bool
	addr     net.Addr
}

func newMockConn() *mockConn {
	return &mockConn{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}}
}

func (*mockConn) Read(_ []byte) (int, error) { return 0, io.EOF }

func (m *mockConn) Write(payload []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.writeErr != nil {
		return 0, m.writeErr
	}

	count, err := m.buf.Write(payload)
	if err != nil {
		return count, fmt.Errorf("mockConn.Write: %w", err)
	}

	return count, nil
}

func (m *mockConn) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.closed = true

	return nil
}

func (m *mockConn) Bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]byte, m.buf.Len())
	copy(out, m.buf.Bytes())

	return out
}

func (m *mockConn) IsClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.closed
}

func (m *mockConn) LocalAddr() net.Addr  { return m.addr }
func (m *mockConn) RemoteAddr() net.Addr { return m.addr }

func (*mockConn) SetDeadline(_ time.Time) error      { return nil }
func (*mockConn) SetReadDeadline(_ time.Time) error  { return nil }
func (*mockConn) SetWriteDeadline(_ time.Time) error { return nil }

func TestClientPublishDropsWhenFull(t *testing.T) {
	t.Parallel()

	const buffer = 2

	cli := newClient(newMockConn(), buffer, silentLogger())

	// Fill the buffer; the writer goroutine never starts, so
	// nothing drains.
	short := []byte{1, 2, 3, 4, 5, 6, 7}
	frame := beast.Frame{Bytes: short}

	for i := range buffer {
		if !cli.publish(frame) {
			t.Fatalf("iteration %d: publish should have succeeded with empty buffer", i)
		}
	}

	// Buffer full — must drop.
	if cli.publish(frame) {
		t.Error("publish should have returned false on full buffer")
	}

	if got := cli.dropped.Load(); got != 1 {
		t.Errorf("dropped counter = %d, want 1", got)
	}
}

func TestClientFlushDropSummaryZeroIsSilent(t *testing.T) {
	t.Parallel()

	// With no drops accumulated, flushDropSummary must not log.
	// We can't directly assert "no log" without a hooked handler,
	// but we can at least verify the counter stays at zero and
	// the call doesn't blow up.
	cli := newClient(newMockConn(), 1, silentLogger())
	cli.flushDropSummary()

	if got := cli.dropped.Load(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

func TestClientFlushDropSummaryResetsCounter(t *testing.T) {
	t.Parallel()

	cli := newClient(newMockConn(), 1, silentLogger())
	cli.dropped.Store(42)

	cli.flushDropSummary()

	if got := cli.dropped.Load(); got != 0 {
		t.Errorf("dropped after flush = %d, want 0", got)
	}
}

func TestClientWriteFrameRejectsBadLength(t *testing.T) {
	t.Parallel()

	conn := newMockConn()
	cli := newClient(conn, 1, silentLogger())

	// Beast wants 7 or 14 bytes; 5 is invalid. writeFrame logs
	// at warn and returns nil — non-fatal so a single malformed
	// frame doesn't kill the connection.
	frame := beast.Frame{Bytes: []byte{1, 2, 3, 4, 5}}
	buf := make([]byte, 0, 32)

	if err := cli.writeFrame(buf, frame); err != nil {
		t.Errorf("writeFrame returned err=%v on invalid length; want nil (non-fatal)", err)
	}

	if got := len(conn.Bytes()); got != 0 {
		t.Errorf("conn received %d bytes; want 0 (encode failed)", got)
	}
}

func TestClientWriteFrameSurfacesSocketError(t *testing.T) {
	t.Parallel()

	conn := newMockConn()
	conn.writeErr = io.ErrClosedPipe
	cli := newClient(conn, 1, silentLogger())

	frame := beast.Frame{Bytes: []byte{1, 2, 3, 4, 5, 6, 7}}

	err := cli.writeFrame(make([]byte, 0, 32), frame)
	if err == nil {
		t.Error("writeFrame returned nil; want non-nil for socket failure")
	}
}

func TestWithClientBufferFramesClampsBelowOne(t *testing.T) {
	t.Parallel()

	srv := NewServer(WithClientBufferFrames(0))
	if srv.clientBufferFrames != 1 {
		t.Errorf("clientBufferFrames = %d, want 1 (clamp)", srv.clientBufferFrames)
	}

	srv = NewServer(WithClientBufferFrames(-5))
	if srv.clientBufferFrames != 1 {
		t.Errorf("clientBufferFrames = %d, want 1 (clamp)", srv.clientBufferFrames)
	}
}

func TestWithLoggerNilFallsBackToDefault(t *testing.T) {
	t.Parallel()

	srv := NewServer(WithLogger(nil))
	if srv.log == nil {
		t.Error("WithLogger(nil) should fall back to slog.Default(), got nil")
	}
}

// fakeListener returns one transient error from Accept, then
// blocks on Accept until Close is called. Used by
// TestRunAcceptLoopLogsTransientError to cover the
// "warn and continue" arm of runAcceptLoop in isolation.
type fakeListener struct {
	mu       sync.Mutex
	cond     *sync.Cond
	emitted  bool
	closed   bool
	addr     net.Addr
	transErr error
}

func newFakeListener(transErr error) *fakeListener {
	listener := &fakeListener{
		addr:     &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
		transErr: transErr,
	}
	listener.cond = sync.NewCond(&listener.mu)

	return listener
}

func (l *fakeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil, net.ErrClosed
	}

	if !l.emitted {
		l.emitted = true

		return nil, l.transErr
	}

	for !l.closed {
		l.cond.Wait()
	}

	return nil, net.ErrClosed
}

func (l *fakeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.closed = true
	l.cond.Broadcast()

	return nil
}

func (l *fakeListener) Addr() net.Addr { return l.addr }

func TestRunAcceptLoopLogsTransientError(t *testing.T) {
	t.Parallel()

	// Direct-construct a Server (bypassing Start) so we can swap
	// in a fakeListener and observe runAcceptLoop's transient-
	// error retry path.
	srv := NewServer(WithLogger(silentLogger()))
	srv.listener = newFakeListener(errFakeAccept)
	close(srv.listenerReady)

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})

	go func() {
		srv.runAcceptLoop(ctx)
		close(done)
	}()

	// Give the loop a few microseconds to consume the transient
	// error and loop back into Accept (which then blocks). Then
	// cancel ctx to trigger the close-listener watcher.
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runAcceptLoop did not exit within 2s of ctx cancel")
	}
}

func TestShouldStopAccepting(t *testing.T) {
	t.Parallel()

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name string
		ctx  context.Context //nolint:containedctx // table-driven test input only.
		err  error
		want bool
	}{
		{"errClosed always stops", context.Background(), net.ErrClosed, true},
		{"cancelled ctx stops", cancelledCtx, errFakeAccept, true},
		{"transient error retries", context.Background(), errFakeAccept, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := shouldStopAccepting(tc.ctx, tc.err); got != tc.want {
				t.Errorf("shouldStopAccepting = %v, want %v", got, tc.want)
			}
		})
	}
}

// errFakeAccept is a transient Accept-side error sentinel used by
// the shouldStopAccepting table-driven test. Distinguished from
// net.ErrClosed so the retry branch fires.
var errFakeAccept = errors.New("beastsrv: fake transient accept error")

func TestClientRunTickerFlushesDrops(t *testing.T) {
	t.Parallel()

	// Drive run() with a 5ms drop-summary interval so the
	// `<-ticker.C` arm fires several times during the test
	// without inflating its duration. We pre-load the dropped
	// counter so the ticker has work to do.
	conn := newMockConn()
	cli := newClientWithDropInterval(conn, 1, silentLogger(), 5*time.Millisecond)
	cli.dropped.Store(7)

	done := make(chan struct{})

	go func() {
		cli.run()
		close(done)
	}()

	// Give the ticker a few cycles to drain the counter, then
	// close the outbound channel so run exits cleanly.
	deadline := time.After(500 * time.Millisecond)

	for cli.dropped.Load() > 0 {
		select {
		case <-deadline:
			t.Fatal("drop counter never reset; ticker arm of run() did not fire")
		case <-time.After(time.Millisecond):
		}
	}

	cli.shutdown()
	<-done
}

func TestClientLogWriteFailureHandlesEOF(t *testing.T) {
	t.Parallel()

	// Cover the EOF / net.ErrClosed arm — these are routine
	// disconnects logged at info, distinguishing them from real
	// network errors logged at warn.
	cli := newClient(newMockConn(), 1, silentLogger())
	cli.logWriteFailure(io.EOF)
	cli.logWriteFailure(net.ErrClosed)
}

func TestServerStartTwiceFailsCleanly(t *testing.T) {
	t.Parallel()

	srv := NewServer(WithListenAddr(":0"), WithLogger(silentLogger()))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)

	go func() { done <- srv.Start(ctx) }()

	// Wait for the listener to be bound before the second Start.
	deadline := time.After(2 * time.Second)

	for srv.Addr() == nil {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for listener to bind")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	if err := srv.Start(ctx); err == nil {
		t.Error("second Start returned nil; want non-nil")
	}

	cancel()

	if err := <-done; err != nil {
		t.Errorf("first Start returned %v; want nil", err)
	}
}
