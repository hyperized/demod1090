package beastsrv_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperized/demod1090/beast"
	"github.com/hyperized/demod1090/beastsrv"
)

// silentLogger discards every log line. External tests don't assert
// log content; silencing keeps -v output focused on test failures.
func silentLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// shortFrame is a canonical 7-byte payload reused across tests so
// failures aren't masked by random-looking inputs.
func shortFrame() beast.Frame {
	return beast.Frame{
		Bytes:       []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11},
		Ticks12MHz:  0,
		SignalLevel: 0x42,
	}
}

// runningServer bundles the live server, its address, the cancel
// that triggers shutdown, and the WaitGroup that completes when
// Start has returned. Tests defer Stop to drain cleanly.
type runningServer struct {
	srv    *beastsrv.Server
	addr   net.Addr
	cancel context.CancelFunc
	waiter *sync.WaitGroup
}

// Stop triggers shutdown and waits for Start to return. Idempotent
// only in the sense that Wait blocks at most once meaningfully;
// callers Defer Stop and forget.
func (r runningServer) Stop() {
	r.cancel()
	r.waiter.Wait()
}

// startServer spins up a server on :0 (kernel-picked port), waits
// for the listener to bind, and returns the bundle of handles a
// test needs to drive and shut it down.
func startServer(t *testing.T, opts ...beastsrv.Option) runningServer {
	t.Helper()

	// Force ":0" so tests never collide on a fixed port; users of
	// startServer can still pass other options.
	allOpts := append([]beastsrv.Option{
		beastsrv.WithListenAddr(":0"),
		beastsrv.WithLogger(silentLogger()),
	}, opts...)

	srv := beastsrv.NewServer(allOpts...)

	ctx, cancel := context.WithCancel(t.Context())

	waiter := &sync.WaitGroup{}

	waiter.Go(func() {
		if err := srv.Start(ctx); err != nil {
			t.Errorf("Start: %v", err)
		}
	})

	// Wait for bind.
	deadline := time.After(2 * time.Second)

	for srv.Addr() == nil {
		select {
		case <-deadline:
			cancel()
			waiter.Wait()
			t.Fatal("timed out waiting for listener to bind")
		default:
			time.Sleep(time.Millisecond)
		}
	}

	return runningServer{srv: srv, addr: srv.Addr(), cancel: cancel, waiter: waiter}
}

// dialTCP wraps net.Dialer.DialContext so the lint config's noctx
// linter is satisfied — every TCP connect in this package carries
// a ctx with the test's deadline.
func dialTCP(t *testing.T, addr string) net.Conn {
	t.Helper()

	dialer := &net.Dialer{Timeout: 5 * time.Second}

	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}

	return conn
}

func TestPublishRoundTripsThroughTCP(t *testing.T) {
	t.Parallel()

	running := startServer(t)
	defer running.Stop()

	conn := dialTCP(t, running.addr.String())
	defer conn.Close() //nolint:errcheck // test teardown.

	// Wait for the server to register the client before publish.
	waitForClients(t, running.srv, 1)

	running.srv.Publish(shortFrame())

	// 16 bytes = 2 header + 6 timestamp + 1 signal + 7 data.
	got := readN(t, conn, 16, 2*time.Second)

	want := []byte{
		beast.EscapeByte, beast.TypeModeShort,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x42,
		0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11,
	}

	if !bytes.Equal(got, want) {
		t.Errorf("frame bytes:\n got=%#v\nwant=%#v", got, want)
	}
}

func TestPublishWithoutClientsIsNoop(t *testing.T) {
	t.Parallel()

	running := startServer(t)
	defer running.Stop()

	// No clients connected. Publish must not block, must not
	// panic, and must accept any number of calls.
	for range 1000 {
		running.srv.Publish(shortFrame())
	}
}

func TestServerFanoutToMultipleClients(t *testing.T) {
	t.Parallel()

	running := startServer(t)
	defer running.Stop()

	const numClients = 3

	conns := make([]net.Conn, numClients)

	for clientIdx := range numClients {
		conns[clientIdx] = dialTCP(t, running.addr.String())
	}

	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()

	waitForClients(t, running.srv, numClients)

	running.srv.Publish(shortFrame())

	// Each client must receive 16 bytes.
	for clientIdx, conn := range conns {
		got := readN(t, conn, 16, 2*time.Second)
		if got[0] != beast.EscapeByte || got[1] != beast.TypeModeShort {
			t.Errorf("client %d: header = %#x %#x", clientIdx, got[0], got[1])
		}
	}
}

func TestSlowClientDoesNotBlockFastClients(t *testing.T) {
	t.Parallel()

	// Per-client buffer of 32 is large enough that the fast
	// client's writer goroutine can keep up with a production-
	// cadence publisher (~20 k frames/sec — well above any real
	// on-air Mode S rate), but small enough that the slow client
	// (which never reads — its server-side writer goroutine
	// ultimately blocks on conn.Write once the OS kernel TCP
	// buffer fills) still overflows. publishCount is sized to
	// 8× the slow client's buffer so the slow client's drop
	// counter clearly trips while the fast client still has
	// room to keep up at the configured cadence.
	//
	// The publishCadence sleep is the load-bearing part: a tight
	// publish loop outruns conn.Write on TCP loopback by ~50×, so
	// without it even the fast client experiences ~96 % drops
	// (channel-full on the fanout's non-blocking send). demod1090
	// emits frames at on-air rate, not in a tight infinite loop,
	// so a small inter-publish sleep is the more faithful model.
	const (
		bufferDepth     = 32
		publishCount    = 256
		shortFrameBytes = 16 // 2 header + 6 timestamp + 1 signal + 7 data.
		// Lower bound on how many frames the fast client should
		// see — comfortably below publishCount so a single
		// transient drop doesn't flake the test, well above what
		// a starved consumer would receive.
		minFastFrames  = 100
		publishCadence = 50 * time.Microsecond
	)

	running := startServer(t, beastsrv.WithClientBufferFrames(bufferDepth))
	defer running.Stop()

	slowConn := dialTCP(t, running.addr.String())
	defer slowConn.Close() //nolint:errcheck // test teardown.

	fastConn := dialTCP(t, running.addr.String())
	defer fastConn.Close() //nolint:errcheck // test teardown.

	waitForClients(t, running.srv, 2)

	// Drain the fast client in a background goroutine; track
	// byte counts to assert frames arrive.
	fastBytes := make(chan int, 1)

	go func() {
		buf := make([]byte, 4096)

		total := 0

		_ = fastConn.SetReadDeadline(time.Now().Add(5 * time.Second))

		want := shortFrameBytes * minFastFrames

		for total < want {
			count, rerr := fastConn.Read(buf)
			total += count

			if rerr != nil {
				break
			}
		}

		fastBytes <- total
	}()

	// Publish many more frames than fit in the slow client's
	// buffer. Publish must not block.
	publishDone := make(chan struct{})

	go func() {
		for range publishCount {
			running.srv.Publish(shortFrame())
			time.Sleep(publishCadence)
		}

		close(publishDone)
	}()

	select {
	case <-publishDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish blocked — slow client backpressured the publisher")
	}

	select {
	case got := <-fastBytes:
		if got < shortFrameBytes*minFastFrames {
			t.Errorf("fast client received %d bytes; want ≥ %d",
				got, shortFrameBytes*minFastFrames)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fast client read timed out")
	}
}

func TestShutdownTerminatesGoroutines(t *testing.T) {
	t.Parallel()

	baseline := runtime.NumGoroutine()

	running := startServer(t)

	conn := dialTCP(t, running.addr.String())

	waitForClients(t, running.srv, 1)

	// Sanity check: goroutine count should be above the baseline
	// while clients are connected. Logged-not-asserted because
	// goroutine counts on busy test runners are flaky.
	if got := runtime.NumGoroutine(); got <= baseline {
		t.Logf("note: NumGoroutine = %d, baseline = %d (no growth — flaky on busy test runners)",
			got, baseline)
	}

	running.Stop()

	_ = conn.Close()

	// Give the scheduler one beat to retire any straggler caller
	// goroutines from the harness.
	time.Sleep(50 * time.Millisecond)

	if got := runtime.NumGoroutine(); got > baseline+2 {
		t.Errorf("goroutine leak: NumGoroutine = %d, baseline = %d", got, baseline)
	}
}

func TestPublishAfterShutdownIsSafe(t *testing.T) {
	t.Parallel()

	running := startServer(t)
	running.Stop()

	// Server is shut down; map is empty. Publish must remain
	// safe — no send on closed channel, no panic.
	running.srv.Publish(shortFrame())
}

func TestStartFailsOnBoundPort(t *testing.T) {
	t.Parallel()

	// Bind a listener manually, then ask the server to bind the
	// same address. The Listen call must surface a wrapped error
	// that names the address and includes the lsof hint.
	cfg := &net.ListenConfig{}

	listener, err := cfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("preflight listen: %v", err)
	}
	defer listener.Close() //nolint:errcheck // test teardown.

	srv := beastsrv.NewServer(
		beastsrv.WithListenAddr(listener.Addr().String()),
		beastsrv.WithLogger(silentLogger()),
	)

	startErr := srv.Start(t.Context())
	if startErr == nil {
		t.Fatal("Start returned nil; want bind failure")
	}

	if !strings.Contains(startErr.Error(), "lsof") {
		t.Errorf("error %q should suggest lsof", startErr.Error())
	}

	if !strings.Contains(startErr.Error(), listener.Addr().String()) {
		t.Errorf("error %q should name the address %q",
			startErr.Error(), listener.Addr().String())
	}
}

func TestPublishLongFrameRoundTrip(t *testing.T) {
	t.Parallel()

	running := startServer(t)
	defer running.Stop()

	conn := dialTCP(t, running.addr.String())
	defer conn.Close() //nolint:errcheck // test teardown.

	waitForClients(t, running.srv, 1)

	data := []byte{
		0x8D, 0x40, 0x62, 0x1D, 0x58, 0xC3, 0x82,
		0xD6, 0x90, 0xC8, 0xAC, 0x12, 0x34, 0x56,
	}

	running.srv.Publish(beast.Frame{
		Bytes:       data,
		Ticks12MHz:  0xABCDEF012345,
		SignalLevel: 0xFE,
	})

	// 2 + 6 + 1 + 14 = 23 bytes for a long frame, no internal 0x1a.
	got := readN(t, conn, 23, 2*time.Second)

	if got[0] != beast.EscapeByte || got[1] != beast.TypeModeLong {
		t.Errorf("header = %#x %#x; want %#x %#x",
			got[0], got[1], beast.EscapeByte, beast.TypeModeLong)
	}

	wantTimestamp := []byte{0xAB, 0xCD, 0xEF, 0x01, 0x23, 0x45}
	if !bytes.Equal(got[2:8], wantTimestamp) {
		t.Errorf("timestamp = %#v; want %#v", got[2:8], wantTimestamp)
	}

	if got[8] != 0xFE {
		t.Errorf("signal = %#x; want 0xFE", got[8])
	}

	if !bytes.Equal(got[9:], data) {
		t.Errorf("payload = %#v; want %#v", got[9:], data)
	}
}

func TestClientDisconnectIsRecognised(t *testing.T) {
	t.Parallel()

	running := startServer(t)
	defer running.Stop()

	conn := dialTCP(t, running.addr.String())

	waitForClients(t, running.srv, 1)

	// Close from the client side; the server's writer goroutine
	// should notice on the next Publish and clean up.
	_ = conn.Close()

	// Force a write attempt by publishing — multiple times in case
	// the first one happens before the close propagates.
	deadline := time.After(2 * time.Second)

	for {
		running.srv.Publish(shortFrame())

		if running.srv.ClientCount() == 0 {
			return
		}

		select {
		case <-deadline:
			t.Fatalf("server still reports %d client(s) after disconnect",
				running.srv.ClientCount())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Helpers.

func readN(t *testing.T, conn net.Conn, want int, deadline time.Duration) []byte {
	t.Helper()

	_ = conn.SetReadDeadline(time.Now().Add(deadline))

	buf := make([]byte, want)

	_, err := io.ReadFull(conn, buf)
	if err != nil {
		t.Fatalf("ReadFull(%d): %v", want, err)
	}

	return buf
}

// waitForClients polls the server until at least `count` clients
// are registered, or fails the test on a 2-second deadline.
func waitForClients(t *testing.T, srv *beastsrv.Server, count int) {
	t.Helper()

	deadline := time.After(2 * time.Second)

	for {
		if srv.ClientCount() >= count {
			return
		}

		select {
		case <-deadline:
			t.Fatalf("waited 2s for %d clients; saw %d", count, srv.ClientCount())
		case <-time.After(time.Millisecond):
		}
	}
}
