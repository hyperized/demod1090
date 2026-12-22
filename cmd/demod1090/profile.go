package main

import (
	"fmt"
	"os"
	"runtime/pprof"
)

// startCPUProfile begins a runtime/pprof CPU profile, writing to
// path. Returns a stop function the caller must defer; the stop
// closes the profile and the file. Used by the --cpuprofile flag
// for ad-hoc diagnosis of wall-time bottlenecks on the deployment
// host.
//
// The returned stop function logs and continues on a close error
// rather than panicking — the profile is a diagnostic, not a
// correctness mechanism, and we don't want a tail-end I/O glitch
// to mask the run's exit code.
func startCPUProfile(path string) (func(), error) {
	file, err := os.Create(path) //nolint:gosec // operator-provided diagnostic path; no untrusted input.
	if err != nil {
		return nil, fmt.Errorf("create cpu profile: %w", err)
	}

	if err := pprof.StartCPUProfile(file); err != nil {
		_ = file.Close()

		return nil, fmt.Errorf("start cpu profile: %w", err)
	}

	stop := func() {
		pprof.StopCPUProfile()

		if cerr := file.Close(); cerr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "demod1090: close cpuprofile: %v\n", cerr)
		}
	}

	return stop, nil
}
