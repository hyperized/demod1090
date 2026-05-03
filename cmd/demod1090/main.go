// Command demod1090 reads IQ samples from an RTL-SDR dongle, demodulates
// 1090 MHz Mode S frames, and emits them on stdout.
//
// At M1 this binary is a placeholder that prints its build identity and
// exits. Real radio + DSP pipelines land in later milestones.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// version is overridden at link time with -ldflags "-X main.version=...".
var version = "0.0.0-dev"

func run(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("demod1090", flag.ContinueOnError)
	fs.SetOutput(stdout)

	showVersion := fs.Bool("version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version)

		return 0
	}

	_, _ = fmt.Fprintf(stdout, "demod1090 %s — scaffolding only; see Plan.MD\n", version)

	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}
