package beastsrv

import "log/slog"

// DefaultListenAddr is the canonical Mode-S Beast TCP port. dump1090
// / readsb / tar1090 / virtualradar all default to :30005 on their
// "Beast input" side, so matching that convention means downstream
// consumers can connect with their default configuration.
const DefaultListenAddr = ":30005"

// DefaultClientBufferFrames is the per-client outbound channel
// depth. 256 frames is roughly 1–2 seconds of typical Mode S
// traffic; a healthy consumer drains the channel much faster than
// it fills. A slow consumer fills the buffer and triggers per-frame
// drops without affecting the other clients.
const DefaultClientBufferFrames = 256

// Option configures the Server returned by NewServer. Options are
// pure setters; defaults are applied inside NewServer before the
// options run, so any option always wins over the default.
type Option func(*Server)

// WithListenAddr sets the TCP listen address. Examples: ":30005"
// (all interfaces, the default), "127.0.0.1:30005" (loopback only),
// ":0" (kernel-assigned port — useful in tests to avoid clashes).
func WithListenAddr(addr string) Option {
	return func(s *Server) { s.listenAddr = addr }
}

// WithClientBufferFrames overrides the per-client outbound channel
// depth. Larger buffers tolerate longer consumer stalls before the
// server starts dropping frames on that client; smaller buffers
// surface backpressure sooner. Values < 1 are clamped to 1 — a
// zero-depth channel would block Publish on every send.
func WithClientBufferFrames(frames int) Option {
	return func(s *Server) {
		if frames < 1 {
			frames = 1
		}

		s.clientBufferFrames = frames
	}
}

// WithLogger overrides the slog.Logger the server uses for
// listener-level events (accept errors, listen failures) and for
// the once-per-second per-client drop summary. A nil logger means
// "use slog.Default()"; pass slog.New(slog.NewTextHandler(io.Discard, nil))
// to silence the server entirely.
func WithLogger(log *slog.Logger) Option {
	return func(s *Server) {
		if log == nil {
			log = slog.Default()
		}

		s.log = log
	}
}
