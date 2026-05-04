# demod1090

Pure Go RTL-SDR + 1090 MHz Mode S / ADS-B demodulator.

`demod1090` owns the radio-to-bits stack: USB → IQ samples → demodulated, CRC-validated Mode S frames. Frame *decoding* (DF parsing, CPR, callsigns, altitude, squawk) is out of scope here; it lives in a separate project paired with this one.

## Status

Early. The radio side is taking shape; the DSP side is stubbed.

- **Done**
  - Project scaffolding (module, CI, lint, license).
  - `sdr.Receiver` public API with functional options and typed error sentinels.
  - Linux usbfs backend: sysfs enumeration and USB interface claim.
  - RTL2832U register read/write primitives over `USBDEVFS_CONTROL`.
  - RTL2832U baseband init sequence (FIR, AGC, Zero-IF, etc.).
  - `SetSampleRate` with valid-range and gap validation.
  - `Tuner` interface + `SetCenterFreq` delegation.
  - R820T / R860 tuner driver: detect, init register table, PLL synthesis (band selection + integer-N + 16-bit sigma-delta fractional), per-band setMux front-end configuration.
  - End-to-end `Open` flow: enumerate → claim → chip init → sample rate → tuner detect+init → centre-frequency lock.
  - Bulk-read URB ring: lazy-start on first `Read`, ring of 32 × 16 KiB URBs, drop-oldest backpressure with a dropped-chunk counter.
  - I/Q magnitude LUT (256×256 → uint16 at package init).
  - Mode S preamble detector at 2.4 MS/s (4-pulse pattern matcher).
  - PPM bit demod with exact 12/5 sample-per-bit ratio arithmetic.
  - DF / frame-length classifier and Mode S CRC-24 with self-cancelling parity.
  - `Demodulator.Process(iq) []Frame` orchestrator: magnitude → preamble → bits → CRC.
  - Mode-S Beast wire-format encoder.
  - `cmd/demod1090` end-to-end pipeline: `sdr.Open` → `demod.New` → read/process loop → hex (default) or Beast (`--beast`) output, with Ctrl-C / SIGTERM clean shutdown.

## Scope

- Pure Go USB driver for RTL2832U (no `librtlsdr`, no `libusb`, no CGo on the Linux deploy target).
- R860 tuner control.
- 1090 MHz Mode S Extended Squitter demodulator with CRC-24 validation.
- CLI (`cmd/demod1090`) that emits frames as Beast or hex on stdout.

Out of scope: other tuners, other SDRs, 978 MHz UAT, Mode S decoding above bit level.

## Hardware target

RTL-SDR dongle (RTL2832U demodulator + R860 tuner) on a Linux host.

## Layout

```
sdr/         radio layer (RTL2832U + R860 over usbfs)
demod/       DSP layer (magnitude, preamble, PPM bits, CRC)
beast/       Beast frame encoder
cmd/demod1090/  CLI entry point
testdata/    captured IQ samples for tests
```

## Build & test

```sh
make           # fmt + vet + test (race + cover)
make lint      # golangci-lint run ./...
make build     # build cmd/demod1090 for the host
```

## Usage

```sh
# Default: hex frames on stdout, Ctrl-C to stop.
demod1090

# Beast format for piping into tar1090 / readsb / dump1090:
demod1090 --beast | nc -lq0 -p 30005

# Override defaults:
demod1090 --center-freq 1090000000 --sample-rate 2400000 \
          --device 0 --gain -1
```

Flags:

- `--center-freq` (default `1090000000` — Mode S 1090 MHz)
- `--sample-rate` (default `2400000` — 2.4 MS/s)
- `--device` (default `0` — first enumerated dongle)
- `--gain` (default `-1` — tuner AGC; pin via tenths of dB, e.g. `496` for 49.6 dB)
- `--beast` (default off — hex output)
- `--version`

## License

Business Source License 1.1. See `LICENSE`. Converts to Apache-2.0 on the change date.
