// Package beastsrv serves Mode-S Beast frames over TCP to one or
// more downstream consumers (readsb, tar1090, virtualradar,
// uAirwaves, FlightAware feeders).
//
// A single Server accepts connections on a single TCP listener and
// fans each Published frame out to every connected client. The
// fanout is non-blocking from the publisher's perspective: each
// client has a bounded per-connection buffer and a dedicated
// writer goroutine that drains the buffer into the socket. When a
// client falls behind enough to fill its buffer, frames are
// dropped on that client only — the publisher never blocks, and
// the other clients keep receiving in real time.
//
// The server is concurrency-safe: Publish is callable from the
// demod hot path, Start runs the accept loop, and cancelling the
// Start context triggers a clean shutdown — the accept loop exits,
// every per-client writer goroutine drains, and a shared WaitGroup
// pins Start's return until every goroutine has finished. No
// goroutine survives ctx.Done(); the internal test suite verifies
// that by observing runtime.NumGoroutine before and after a Start /
// cancel cycle.
//
// Typical wiring:
//
//	srv := beastsrv.NewServer(beastsrv.WithListenAddr(":30005"))
//	go func() { _ = srv.Start(ctx) }()
//	// ... later, on each demodulated frame:
//	srv.Publish(beast.Frame{Bytes: ..., Ticks12MHz: ..., SignalLevel: ...})
//
// Cancelling ctx (e.g. on SIGINT) drains and returns from Start.
package beastsrv
