# demod1090

Pure Go RTL-SDR + 1090 MHz Mode S / ADS-B demodulator.

`demod1090` owns the radio-to-bits stack: USB → IQ samples → demodulated, CRC-validated Mode S frames. Frame *decoding* (DF parsing, CPR, callsigns, altitude, squawk) is delegated to [`kreklow.us/go/go-adsb`](https://kreklow.us/go/go-adsb).

## Status

Early scaffolding. See `Plan.MD` for the full design and milestone roadmap.

| Milestone | Status |
|---|---|
| M1 — Project scaffolding | complete |
| M2 — `sdr.Receiver` + linux/usbfs backend | complete |
| M3 — RTL2832U init + sample rate + center freq | complete |
| M4 — R860 tuner driver | pending |
| M5 — Bulk read loop | pending |
| M6 — Magnitude LUT + preamble detector | pending |
| M7 — PPM bit demod + CRC-24 | pending |
| M8 — Integration test with go-adsb | pending |

## Scope

- Pure Go USB driver for RTL2832U (no `librtlsdr`, no `libusb`, no CGo on the Linux deploy target).
- R860 tuner control.
- 1090 MHz Mode S Extended Squitter demodulator with CRC-24 validation.
- CLI (`cmd/demod1090`) that emits frames as Beast or hex on stdout.

Out of scope: other tuners, other SDRs, 978 MHz UAT, Mode S decoding above bit level.

## Hardware target

RTL-SDR dongle (RTL2832U + R860) on a HackerGadgets All-In-One board attached to a uConsole (`aarch64` Linux). Local development host: darwin/arm64 (file-replay only — no USB on darwin).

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

## License

Business Source License 1.1. See `LICENSE`. Converts to Apache-2.0 on the change date.
