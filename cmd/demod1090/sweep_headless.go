package main

import (
	"context"
	"io"
	"log/slog"

	"github.com/hyperized/demod1090/demod"
	"github.com/hyperized/demod1090/sweep"
)

// runAutoSweepPreflight is the daemon-mode wrapper around
// sweep.Run: opens a slog text handler on stderr, runs the
// sweep with default config, applies the winner via
// Result.Apply, and maps any error to exit code 1.
//
// rcv must satisfy sweep.Receiver — *rtl2832u.Receiver does.
// Lives in the cmd package (rather than the sweep package
// itself) because the slog wiring + exit-code mapping is
// specific to the daemon's lifecycle. uAirwaves wires sweep.Run
// differently — it uses its own slog logger and signals
// failures through its existing error path.
func runAutoSweepPreflight(
	ctx context.Context,
	rcv sweep.Receiver,
	dem *demod.Demodulator,
	stderr io.Writer,
) int {
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	result, err := sweep.Run(ctx, rcv, dem, sweep.Default(), &sweep.Metrics{}, logger)
	if err != nil {
		logger.Error("auto-sweep failed", slog.Any("error", err))

		return 1
	}

	if err := result.Apply(rcv); err != nil {
		logger.Error("auto-sweep apply failed", slog.Any("error", err))

		return 1
	}

	return 0
}
