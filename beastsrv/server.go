package beastsrv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"

	"github.com/hyperized/demod1090/beast"
)

// ErrAlreadyStarted is returned by Start when Start has already
// been called on this Server. A Server is single-shot: build a new
// one if you need a second listen lifecycle.
var ErrAlreadyStarted = errors.New("beastsrv: server already started")

// Server fans demodulated Beast frames out to every connected TCP
// client. One Server per listener; safe for concurrent use by one
// publisher (typically the demod goroutine) and multiple readers
// (one per connected TCP client).
//
// The publisher calls Publish on the hot path; that call is
// non-blocking and the maximum extra work it does per active
// client is one channel send attempt under a read lock. The actual
// socket writes happen on per-client goroutines so the hot path
// never touches the network.
type Server struct {
	listenAddr         string
	clientBufferFrames int
	log                *slog.Logger

	// startCalled flips from 0 → 1 the first time Start is called.
	// Subsequent calls observe 1 and return ErrAlreadyStarted
	// without entering the accept loop. atomic.CompareAndSwap is
	// the synchronization point — no mutex needed for the flag.
	startCalled atomic.Bool

	// listenerReady closes once the listener has been successfully
	// bound. Callers of Addr() / Publish() that need to observe
	// the bind synchronize via this channel; once it is closed,
	// `listener` is safe to read from any goroutine.
	listenerReady chan struct{}

	// listener is written ONCE inside Start before
	// closing listenerReady. After listenerReady is closed,
	// readers see the write thanks to channel-close happens-before
	// semantics; before close, listener is not safe to read.
	listener net.Listener

	mu      sync.RWMutex
	clients map[*client]struct{}

	wg sync.WaitGroup
}

// NewServer builds a Server with the given options applied. The
// returned server does not listen until Start is called.
//
// Defaults: listen on DefaultListenAddr, per-client buffer of
// DefaultClientBufferFrames, log via slog.Default().
func NewServer(opts ...Option) *Server {
	srv := &Server{
		listenAddr:         DefaultListenAddr,
		clientBufferFrames: DefaultClientBufferFrames,
		log:                slog.Default(),
		listenerReady:      make(chan struct{}),
		clients:            make(map[*client]struct{}),
	}

	for _, opt := range opts {
		opt(srv)
	}

	return srv
}

// Start binds the listener and runs the accept loop until ctx is
// cancelled. Returns nil on clean shutdown via ctx cancellation, or
// the bind error if the listener could not be created.
//
// Start blocks the calling goroutine; the typical pattern is to
// spawn it in its own goroutine and pass the same ctx the rest of
// the application uses for shutdown signalling.
//
// On bind failure the error message includes the address and a
// hint operators can act on: another process may be bound to that
// port, check with `lsof -i :30005`.
//
// A second call to Start on the same Server returns
// ErrAlreadyStarted immediately — Server instances are single-use
// by design so a botched-start retry doesn't accidentally double
// the accept loop.
func (s *Server) Start(ctx context.Context) error {
	if !s.startCalled.CompareAndSwap(false, true) {
		return ErrAlreadyStarted
	}

	// net.ListenConfig lets the bind step honour ctx (cancellation
	// before the listener returns) and keeps the noctx linter happy.
	// On the happy path it is functionally equivalent to net.Listen.
	listenCfg := &net.ListenConfig{}

	listener, err := listenCfg.Listen(ctx, "tcp", s.listenAddr)
	if err != nil {
		// listenerReady stays open forever on the failure path so
		// callers polling Addr() see the nil return. That matches
		// the "Server failed to start" model without exposing the
		// internal state.
		return fmt.Errorf(
			"beastsrv: listen %q: %w "+
				"(another process may be bound to this port; "+
				"check with `lsof -i %s`)",
			s.listenAddr, err, s.listenAddr,
		)
	}

	s.listener = listener
	close(s.listenerReady)

	s.runAcceptLoop(ctx)
	s.drainClients()

	return nil
}

// Addr reports the listener's address, or nil if Start has not yet
// bound the listener. Useful for tests that pass ":0" to let the
// kernel pick a port and then dial it back.
//
// Addr is non-blocking: it returns nil if the bind has not yet
// happened. Tests waiting for the bind poll Addr until it returns
// non-nil; production code typically only calls Addr after Start
// has been observed to be running.
func (s *Server) Addr() net.Addr {
	select {
	case <-s.listenerReady:
		return s.listener.Addr()
	default:
		return nil
	}
}

// ClientCount reports how many TCP clients are currently connected.
// Snapshot only: by the time the caller reads the value, the count
// may already be stale. Useful for diagnostics and for tests that
// need to wait until at least N clients have connected before
// publishing.
func (s *Server) ClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.clients)
}

// Publish fans frame out to every currently-connected client. Each
// client receives via a non-blocking send; clients whose outbound
// channel is full have their per-client drop counter incremented
// and the frame is discarded for that client only. Publish never
// blocks the caller, so it is safe to call from the demod hot path.
//
// Publish is a no-op when the server has not yet been Started or
// when there are no connected clients.
func (s *Server) Publish(frame beast.Frame) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for cli := range s.clients {
		cli.publish(frame)
	}
}

// runAcceptLoop accepts incoming TCP connections until ctx is
// cancelled or the listener closes. A goroutine watches ctx and
// closes the listener on cancel — that unblocks Accept with a
// net.ErrClosed which the loop treats as a clean exit.
func (s *Server) runAcceptLoop(ctx context.Context) {
	closeOnce := sync.Once{}
	closeListener := func() { _ = s.listener.Close() }

	s.wg.Go(func() {
		<-ctx.Done()
		closeOnce.Do(closeListener)
	})

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if shouldStopAccepting(ctx, err) {
				break
			}

			s.log.Warn("accept failed", "err", err)

			continue
		}

		s.startClient(conn)
	}

	// Belt-and-braces: if Accept returned an unexpected error
	// before ctx was cancelled, close the listener so the watcher
	// goroutine exits.
	closeOnce.Do(closeListener)
}

// startClient registers a freshly-accepted connection and spawns
// its writer goroutine. The fanout map is mutated under the write
// lock; Publish only takes the read lock so it never contends with
// itself across multiple concurrent publishers.
func (s *Server) startClient(conn net.Conn) {
	cli := newClient(conn, s.clientBufferFrames, s.log)

	s.mu.Lock()
	s.clients[cli] = struct{}{}
	s.mu.Unlock()

	s.log.Info("client connected", "addr", cli.addr)

	s.wg.Go(func() {
		cli.run()

		s.mu.Lock()
		delete(s.clients, cli)
		s.mu.Unlock()
	})
}

// shouldStopAccepting reports whether the accept loop should exit
// on the given Accept-returned error. We exit on net.ErrClosed
// (the listener was closed, either by ctx cancel or by an external
// call) or when ctx itself has been cancelled. Every other error
// (transient EMFILE, ECONNABORTED, etc.) is logged and the loop
// retries — those are routine on busy servers and don't justify
// tearing down the whole accept path.
func shouldStopAccepting(ctx context.Context, err error) bool {
	if errors.Is(err, net.ErrClosed) {
		return true
	}

	return ctx.Err() != nil
}

// drainClients evicts every client from the fanout map and closes
// their outbound channels so the per-client writer goroutines
// exit, then waits for all goroutines (accept-watcher + every
// active client + the accept loop itself, already returned) to
// finish via the shared WaitGroup.
//
// The map-deletion happens BEFORE the channel close, both under
// the same write lock. That ordering matters: any concurrent
// Publish takes the read lock, so a Publish-in-flight either
// completes its iteration (with all client channels still open,
// because it holds the lock and we don't) or starts after this
// function returns (with an empty map). The "send on closed
// channel" window is closed.
func (s *Server) drainClients() {
	s.mu.Lock()

	toShutdown := make([]*client, 0, len(s.clients))
	for cli := range s.clients {
		toShutdown = append(toShutdown, cli)
		delete(s.clients, cli)
	}

	s.mu.Unlock()

	for _, cli := range toShutdown {
		cli.shutdown()
	}

	s.wg.Wait()
}
