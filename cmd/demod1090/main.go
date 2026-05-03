// Command demod1090 reads IQ samples from an RTL-SDR dongle, demodulates
// 1090 MHz Mode S frames, and emits them on stdout.
//
// This binary is currently a placeholder that prints its build identity
// and exits. The radio + DSP pipelines land as the library matures; see
// the README's status table.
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

	_, _ = fmt.Fprintf(stdout, "demod1090 %s — scaffolding only; see README for status\n", version)

	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}
