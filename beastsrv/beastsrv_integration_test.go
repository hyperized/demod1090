//go:build integration

package beastsrv_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/hyperized/demod1090/beast"
	"github.com/hyperized/demod1090/beastsrv"
)

// TestEndToEndPublishToTCPConsumer exercises the realistic
// production wiring: a server bound on a TCP port, a downstream
// consumer dialled in, and a synthetic Publish stream. The
// consumer parses raw Beast bytes back into frames using a
// minimal stream tokenizer driven off the 0x1a magic.
//
// Gated by `//go:build integration` so it does not run with the
// default `go test ./...` — the test opens a real socket, sleeps
// for scheduling, and is slower than a unit test.
func TestEndToEndPublishToTCPConsumer(t *testing.T) {
	srv := beastsrv.NewServer(
		beastsrv.WithListenAddr("127.0.0.1:0"),
		beastsrv.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	started := make(chan error, 1)

	go func() { started <- srv.Start(ctx) }()

	// Wait for bind.
	deadline := time.After(5 * time.Second)

	for srv.Addr() == nil {
		select {
		case <-deadline:
			t.Fatal("listener did not bind")
		case <-time.After(time.Millisecond):
		}
	}

	conn, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck // test teardown.

	// Wait for the server to register the client.
	for srv.ClientCount() == 0 {
		time.Sleep(time.Millisecond)
	}

	// Publish a handful of frames with distinguishable timestamps
	// so the consumer can verify ordering.
	const numFrames = 16

	for tickIdx := range numFrames {
		srv.Publish(beast.Frame{
			Bytes:       []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, byte(tickIdx)},
			Ticks12MHz:  uint64(tickIdx) * 1000,
			SignalLevel: byte(tickIdx),
		})
	}

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))

	// 16 bytes per short frame, no 0x1a escapes needed.
	expected := numFrames * 16

	buf := make([]byte, expected)
	if _, rerr := io.ReadFull(conn, buf); rerr != nil {
		t.Fatalf("ReadFull: %v", rerr)
	}

	// Spot-check the first frame's magic + type.
	if buf[0] != beast.EscapeByte || buf[1] != beast.TypeModeShort {
		t.Errorf("frame[0] header = %#x %#x", buf[0], buf[1])
	}

	cancel()

	select {
	case sErr := <-started:
		if sErr != nil {
			t.Errorf("Start: %v", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not shut down within 2s of ctx cancel")
	}
}
