# demod1090

Pure Go RTL-SDR + 1090 MHz Mode S / ADS-B demodulator.

`demod1090` owns the radio-to-bits stack: USB → IQ samples → demodulated, CRC-validated Mode S frames. Frame *decoding* (DF parsing, CPR, callsigns, altitude, squawk) is out of scope here; it lives in a separate project paired with this one.

## Status

End-to-end pipeline working on real hardware: enumerate → init → tune → stream → demodulate → emit valid Mode S frames. Hardware-validated on a uConsole + Realtek RTL2838 (R820T) over usbfs.

- **Done**
  - Project scaffolding (module, CI, lint, license).
  - `sdr.Receiver` public API with functional options and typed error sentinels.
  - Linux usbfs backend: sysfs enumeration (handles real symlink layout), USB interface claim, descriptive error messages with recovery hints.
  - RTL2832U register read/write primitives over `USBDEVFS_CONTROL`.
  - RTL2832U baseband init sequence (FIR pre-packed at init, AGC, Zero-IF, etc.) and stream-arm (`ResetSampleBuffer`: EPA_CTL halt+run + demod page-0 sync trigger).
  - `SetSampleRate` with valid-range and gap validation.
  - `Tuner` interface (`SetFreq` + per-stage gain methods) + `SetCenterFreq` delegation.
  - R820T / R860 tuner driver: strict chip-ID gate (R0 = 0x96 per datasheet §6 Read Mode), seed register table written in chunked I²C transactions (8-byte cap), PLL synthesis (band selection + integer-N + 16-bit sigma-delta fractional), per-band setMux front-end configuration, per-stage gain control (LNA / Mixer / VGA in both manual and auto modes).
  - End-to-end `Open` flow: enumerate → claim → chip init → sample rate → tuner detect+init → centre-frequency lock → tuner gain → sample-buffer arm.
  - Bulk-read URB ring with EINTR-safe REAPURB: lazy-start on first `Read`, ring of 32 × 16 KiB URBs, drop-oldest backpressure with a dropped-chunk counter exposed on `Receiver.DroppedSampleChunks`.
  - I/Q magnitude LUT (256×256 → uint16 at package init).
  - Mode S preamble detector at 2.4 MS/s (4-pulse pattern matcher).
  - PPM bit demod with exact 12/5 sample-per-bit ratio arithmetic.
  - DF / frame-length classifier and Mode S CRC-24 with self-cancelling parity.
  - `Demodulator.Process(iq) []Frame` orchestrator: magnitude → preamble → bits → CRC.
  - Mode-S Beast wire-format encoder.
  - `cmd/demod1090` end-to-end pipeline: `sdr.Open` → `demod.New` → read/process loop → hex (default) or Beast (`--beast`) output, with Ctrl-C / SIGTERM clean shutdown (~10 ms).
  - `Receiver.SignalStats()` — read the chip's analogue AGC state (RTL2832U datasheet §8.1.5: `if_agc_val` / `rf_agc_val` / `aagc_lock` on demod page 3). Useful as a diagnostic and as the metric for auto-tune.
  - `Receiver.AutoTuneGain(ctx, opts)` + `WithAutoGain()` Option + `--auto-gain` CLI flag: closed-loop gain search that pins Mixer + VGA at maximum and walks LNA down until the chip's IF AGC stops demanding aggressive attenuation. Hardware-validated: 13–53× more frames per 30 s than librtlsdr's canonical `--gain 49.6` ladder on both passive and SAW+LNA-inline antenna chains.
  - `--probe-stats` diagnostic mode: open device, sample averaged signal stats over ~500 ms, print to stderr, exit. No streaming — for quickly characterising the RF chain at a given gain config.
  - R860 IF channel-filter API: `WithIFBandwidth(coarse, fine)`, `WithIFHighPass(code)`, `WithFilterExt(enable)` plus `--if-bw-coarse / --if-bw-fine / --if-hpf / --filter-ext` CLI flags. Defaults to the chip's init seed (librtlsdr's `FILT_BW=narrow, FILT_CODE=6`), which is empirically near-optimal for Mode S; the flags are opt-in for users wanting to chase the last few %.
  - Bias-tee toggle for powering external LNAs/filters from the antenna port: `WithBiasTee(enable)` plus `--bias-tee` CLI flag. Default is to leave the chip at boot state.
  - Mode S single-bit error correction (`demod.WithErrorCorrection()` / `--error-correction`): a stateless `CorrectSingleBitError` primitive plus pipeline wiring covering DF 11 (zero overlay), DF 17/18 (AA-extraction + ICAO-cache fallback), and DF 0/4/5/16/20/21 (cache-only). The per-Demodulator ICAO cache is FIFO-bounded at 1024 entries and populated only when a clean DF 17/18 frame's residual matches its own AA. Corrected frames carry `Frame.Errors > 0`; the hex output annotates them with ` !errors=N`.
  - Shape-aware permissive preamble detector (`demod.WithPermissivePreamble()` / `--permissive-preamble`): replaces strict's all-pairs `minHigh > maxLow` veto with a per-edge structural test (each pulse sample must outshine its directly adjacent gap samples), keeping the same 4× average-ratio floor. Pair with `--error-correction` to feed the correction path more candidates without flooding output with random-CRC noise.
  - IQ capture / replay (`--capture-iq` / `--replay-iq`): write the raw interleaved uint8 IQ stream to a file while live streaming, or replay a captured file (rtl_sdr / dump1090 `--ifile` compatible) instead of opening a USB device. Lets demod options be A/B-tested deterministically against an identical input.
  - TCXO ppm correction (`sdr.WithFrequencyCorrection(ppm)` / `--ppm`): trims the chip's effective reference crystal so both `rsamp_ratio` (sample rate) and the R860 PLL (centre frequency) compensate for a drifty TCXO. Clamped to ±1000 ppm to match librtlsdr's `rtlsdr_set_freq_correction` range.
  - Mode-S Beast TCP fanout server (`beastsrv` package + `--beast-listen ADDR`): non-blocking publish from the demod hot path, per-client bounded buffers, per-client writer goroutines, drop-on-slow-client policy so one stalled consumer never backpressures the others. Stdlib `net` only, no third-party deps.
  - Runtime-mutable demodulator toggles: `Demodulator.SetPermissivePreamble(bool)` / `SetErrorCorrection(bool)` (plus matching getters) so a TUI can flip the detector / correction path while another goroutine is in `Process`. The fields are atomic; `Process` itself stays single-writer.
  - Per-demodulator preamble-candidate counter: `Demodulator.PreambleCandidates() uint64`. The detector-yield ratio (frames out / preamble candidates) is the headline diagnostic for `--permissive-preamble` tuning and is what the `--tui` mode plots in the header.
  - `--tui` mode: live in-app TUI showing per-DF frame counts, single-bit-correction yield, preamble→frame ratio, scrolling recent-frames stream, and live keybind toggles `p` (permissive), `e` (error-correction), `r` (reset). On a real SDR it also exposes manual gain (`l/L m/M v/V b`), a one-shot LNA auto-tune (`a`) and a 3D LNA × Mix × VGA sweep (`s`). Both walkers optimise **decoded DF17/18-valid frames per second** — a directly-meaningful metric, unlike the sat-based walks in the rtl-probe TUI. Mutually exclusive with `--beast`, `--beast-listen`, `--decode`, `--capture-iq`.
  - `--auto-sweep` daemon-mode preflight: runs the same 3D yield sweep before entering the BEAST emit loop and applies the winning cell. ~96 s startup cost; mutually exclusive with `--auto-gain` and `--replay-iq`. Backed by the shared `github.com/hyperized/demod1090/sweep` package so other ADSB consumers (e.g. uAirwaves) can reuse the algorithm.
  - `sweep` package (`github.com/hyperized/demod1090/sweep`): public, library-style 3D gain sweep. `sweep.Run(ctx, rcv, processor, cfg, metrics, logger)` walks the configured grid, scores cells by `Metrics.df17Valid` deltas, returns the winning `Result`. The Receiver interface is the subset of `*rtl2832u.Receiver` needed (Read + Set{LNA,Mixer,VGA}Gain); Processor is the subset of `*demod.Demodulator` (Process). uAirwaves wires its own ADSB stream into the same package, optimising the same metric.
  - Matched-filter preamble detector (`demod.WithMatchedPreamble()` / `--matched-preamble`): magnitude-domain cross-correlation with the +1/-1 Mode S preamble template, plus a 3-of-4 per-pulse-pair structural veto that rejects noise false-positives without sacrificing the matched filter's textbook tolerance for one weak/missing pulse. Tunable ratio via `--matched-preamble-ratio` (default 2; drop to 1 for maximum recall at higher decode cost).
  - First-byte DF bail-out in the phase decoder: candidates whose first-byte probe decodes to a Mode S Downlink Format the spec leaves reserved (1, 2, 3, 6, 7, 8, 9, 10, 12, 13, 14, 15, 23) skip the remaining bit decode + CRC24 + correction round. Cuts ~40 % of noise candidates with zero recall cost.
  - Streaming tile pipeline (`cmd/demod1090/pipeline.go`): the IQ stream is sliced into 1 KiB scan tiles + 1 KiB lookahead bytes by a producer goroutine, processed concurrently by N worker goroutines (`--phase-decode-workers`, default `runtime.NumCPU()`), and re-ordered by sequence number before emit. Each worker holds its own `demod.ChunkScratch` so per-tile work allocates nothing in steady state. Saturates all 4 cores on a Pi 4. Tile-boundary frame-loss is eliminated by the lookahead: preambles found at the tail of a tile decode in place using the lookahead bytes.
  - Lock-free ICAO cache: the EC path's hot lookup (`icaoCache.contains` is called up to 112× per CRC-failing candidate) is wait-free via an `atomic.Pointer[icaoSnapshot]` + immutable map. Writes serialise on a `sync.Mutex` and build a fresh snapshot. Eliminated ~24 % of total Pi 4 CPU that the previous `sync.RWMutex` variant spent on the reader-count atomic ping-ponging across cores.
  - Precomputed bit-half partition table: the per-bit PPM classifier's integer-division math is hoisted into a 112 × 6 lookup of sample indices pre-split by which-half-of-the-bit-window they fall in. Replaces `~4` integer divisions per bit (called 672 × candidate-count times in the matched-r1 pipeline) with one cache-line load + two short index walks. Portable Go; no SIMD intrinsics.
  - `--cpuprofile <path>` flag: writes a `runtime/pprof` CPU profile for the lifetime of the process. Analyse the dump locally with `go tool pprof`. Useful for diagnosing wall-time bottlenecks on the deployment host without re-instrumenting.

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
demod/          DSP layer (magnitude, preamble, PPM bits, CRC, single-bit error correction)
beast/          Mode-S Beast wire-format encoder
beastsrv/       Mode-S Beast TCP fanout server (stdlib net only)
cmd/demod1090/  CLI entry point
```

The radio layer (RTL2832U + R860 over usbfs) lives in the external `github.com/hyperized/rtl2832u` module; structured Mode-S frame decoding for `--decode` lives in `github.com/hyperized/modes`. Both are pinned in `go.mod`.

## Build & test

```sh
make                 # fmt + vet + test (race + cover) — the default
make lint            # golangci-lint run ./...
make cover           # write coverage.html alongside coverage.out
make build           # build cmd/demod1090 for the host
make build-aarch64   # cross-compile cmd/demod1090 for linux/arm64
```

Integration tests live behind the `integration` build tag and stay out of the default `make test` so they don't fight for ports on developer machines:

```sh
go test -race -tags integration ./...
```

Fuzz corpora ship with the repo. Re-running a fuzz target for a fresh corpus:

```sh
go test -run=^$ -fuzz=FuzzCRC24 -fuzztime=30s ./demod
go test -run=^$ -fuzz=FuzzDecodeBitsPhase -fuzztime=30s ./demod
```

## Usage

```sh
# Default: hex frames on stdout, Ctrl-C to stop. AGC on every stage.
demod1090

# Closed-loop gain search at Open — recommended for unknown RF chains.
# Picks the best per-stage config given whatever's between the antenna and
# the dongle. Hardware-validated to outperform every other gain mode tested.
demod1090 --auto-gain

# Beast format for piping into tar1090 / readsb / dump1090:
demod1090 --beast | nc -lq0 -p 30005

# Serve Beast over TCP to one or many networked consumers (see "Networked operation"):
demod1090 --auto-gain --beast-listen :30005

# librtlsdr-compatible single knob (49.6 dB, the same scale dump1090 uses):
demod1090 --gain 496

# Per-stage gain control (matches the R820T/R860's three independent stages):
demod1090 --lna-gain 15 --mix-gain 12 --vga-gain-db 1600

# Diagnose your RF chain — prints the chip's AGC opinion to stderr and exits.
demod1090 --probe-stats

# Override frequency/rate/device:
demod1090 --center-freq 1090000000 --sample-rate 2400000 --device 0

# Capture peak traffic to a file for later A/B replay (rtl_sdr / dump1090 --ifile compatible).
demod1090 --auto-gain --capture-iq /tmp/peak.iq

# Replay the captured file with single-bit error correction and the shape-aware
# permissive preamble detector enabled. No USB device needed.
demod1090 --replay-iq /tmp/peak.iq --permissive-preamble --error-correction
```

Flags:

- `--center-freq` (default `1090000000` — Mode S 1090 MHz)
- `--sample-rate` (default `2400000` — 2.4 MS/s)
- `--device` (default `0` — first enumerated dongle)
- `--beast` (default off — hex output)
- `--beast-listen <addr>` (default unset — serve Beast over TCP to networked consumers on the given address; pass `:30005` to match the dump1090 / readsb / tar1090 default. Runs alongside stdout — see "Networked operation".)
- `--decode` (default off — parse each frame via the modes package and print structured per-DF lines on stdout; mutually exclusive with `--beast`)
- `--error-correction` (default off — opt in to single-bit Mode S CRC recovery)
- `--permissive-preamble` (default off — shape-aware detector that admits more candidates; pair with `--error-correction`)
- `--preamble-ratio N` (default `0` = library default 2; override the permissive-preamble pulse:gap ratio floor — lower values raise recall and lower precision)
- `--matched-preamble` (default off — magnitude-domain matched-filter detector with a 3-of-4 per-pulse-pair structural veto. Recovers more weak preambles than `--permissive-preamble`; pair with `--error-correction`. Overrides `--permissive-preamble` when both are set.)
- `--matched-preamble-ratio N` (default `0` = library default 2; override the matched-filter per-sample-average pulse:gap ratio. Drop to `1` for the most aggressive recall — beats readsb on aircraft count on every capture we've tested, at higher decode cost.)
- `--phase-decode-workers N` (default `0` = `runtime.NumCPU()`). In `--beast` / `--decode` / `--replay-iq` streaming modes this is the number of goroutines the **tile pipeline** uses to scan and phase-decode concurrent IQ tiles. In `--tui` mode it's the number of goroutines `Demodulator.Process` fans out across when a chunk has ≥ 64 candidates (the within-chunk phase decoder, used because TUI doesn't run the tile pipeline). Pass `1` to disable both forms of multi-threading. Drop below `NumCPU()` to reserve cores for other workloads on the same host.
- `--capture-iq <path>` (default unset — also write raw IQ to disk while streaming)
- `--replay-iq <path>` (default unset — read IQ from a file instead of a USB device; mutually exclusive with `--capture-iq`)
- `--bias-tee` (default `-1` — leave chip at boot default; `0` off, `1` on)
- `--ppm` (default `0` — TCXO frequency correction in parts per million; clamped to ±1000)
- `--cpuprofile <path>` (default unset — write a `runtime/pprof` CPU profile for the lifetime of the process; analyse locally with `go tool pprof`)
- `--version`

Gain flags resolve in this order:

0. `--auto-gain` — runs the closed-loop search at Open. Takes precedence over every other gain flag; the algorithm picks per-stage settings using the chip's IF AGC readback as feedback. Logs the converged config to stderr.
1. `--gain` (default `-1` — AGC). Tenths of a dB on the librtlsdr ladder, e.g. `496` for 49.6 dB. Programs all three stages via the empirically calibrated table from `osmocom/rtl-sdr` (BSD-2, attributed in `sdr/gain_librtlsdr.go`).
2. `--lna-gain` / `--mix-gain` (default `-1` = inherit from `--gain`). Raw 4-bit stage code 0..15. The R820T/R860 datasheet documents the bits but not a dB-per-step scale for these stages, so they're exposed as step indices.
3. `--vga-gain` (raw step 0..15) **or** `--vga-gain-db` (centi-dB target, e.g. `1600` for +16.00 dB). VGA's scale is documented (3.5 dB/step, range -12.0 dB to +40.5 dB per R860 datasheet table 6-3); pick whichever flag matches your mental model. `--vga-gain` wins if both are set.

`-1` (the `sdr.GainAGC` sentinel) hands a stage back to the chip's AGC. AGC is the default for all three stages, but on every chain we've measured `--auto-gain` outperforms it by 4–53×; consider AGC the "library compatibility" default and `--auto-gain` the "I just want frames" default.

## Example setups

### Setup A — bare dongle, passive antenna

Just the RTL-SDR with whatever antenna ships with it (or any 1090 MHz-tuned passive whip). No external amplifier, no SAW filter, nothing on the coax.

```sh
demod1090 --auto-gain
```

`--auto-gain` runs a closed-loop search at Open and lands on per-stage settings tailored to your chain. On a passive antenna this typically converges at LNA=15 / Mixer=15 / VGA=15 in one iteration and yields about **13×** more frames than `--gain 496` (librtlsdr's canonical 49.6 dB ladder).

### Setup B — external LNA + SAW filter inline, bias-tee powered

A V3-class RTL-SDR with a 1090 MHz SAW filter and an active LNA on the antenna coax, powered from the dongle's bias-tee output. Common upgrade: it pushes the noise figure down and clamps the front end to the band of interest.

```sh
demod1090 --auto-gain --bias-tee 1
```

`--bias-tee 1` switches GPIO0 high, sending 4.5 V up the coax to feed the external LNA. `--auto-gain` again picks all-stages-max in one iteration on this chain; total yield is roughly **53×** `--gain 496` on the same hardware. Remember to disable bias-tee (`--bias-tee 0`) before connecting any DC-coupled receiver downstream.

## Performance on Pi 4

The headline configuration — `--matched-preamble --matched-preamble-ratio 1 --error-correction` — beats readsb's aircraft recall on every reference capture, comfortably under realtime.

Reference setup: Raspberry Pi 4 (Cortex-A72 @ 1.5 GHz, 4 cores) replaying 90-second `rtl_sdr`-format captures taken at a moderate-traffic site. readsb is the upstream tool we benchmark against; aircraft count is the number of unique 24-bit ICAO addresses observed.

| Capture | readsb wall · ICAOs | **demod1090** matched-r1 + EC · 4 workers · wall · ICAOs | Aircraft recall vs readsb |
|---|---|---|---|
| `A_librtlsdr.iq` | 3.2 s · 24 | **61 s · 30** | **+25 %** |
| `B_librtlsdr.iq` | 3.3 s · 29 | **67 s · 31** | +7 % |
| `A_rtl2832u.iq` | 2.6 s · 28 | **63 s · 30** | +7 % |
| `B_rtl2832u.iq` | 2.7 s · 26 | **62 s · 29** | +12 % |
| **mean** | **3.0 s · 26.75** | **63.3 s · 30.0** | **+12.1 %** |

90 s of IQ in 63.3 s of wall = **0.70× realtime, 30 % CPU headroom** for downstream consumers (BEAST server, icaofilter, MLAT) running on the same Pi.

readsb stays ~20× faster (it does a coarser preamble scan and skips multi-phase decode), but it leaves real aircraft on the table; demod1090 trades CPU for sensitivity and recovers ones at the edge of the noise floor.

### Configuration trade-offs

The recall-vs-CPU trade is exposed via `--matched-preamble-ratio` and `--error-correction`. Approximate per-capture-mean numbers on the same Pi 4 reference setup:

| Configuration | Wall (90 s capture, mean) | Aircraft recall (mean) | Notes |
|---|---|---|---|
| `--matched-preamble --matched-preamble-ratio 2` (no EC) | ~20 s | ~21 | Fastest sensible matched-filter config; CPU-light. |
| `--matched-preamble --matched-preamble-ratio 2 --error-correction` | ~25 s | ~22.75 | Default-grade recall, ~3.6× realtime headroom. |
| **`--matched-preamble --matched-preamble-ratio 1 --error-correction`** | **63 s** | **30.0** | Beats readsb. The recommended deployment config. |

### Other Linux / arm64 hosts

The full DSP pipeline is pure Go with no SIMD intrinsics and no asm; everything that runs on the Pi 4 also runs on a faster Cortex-A76 (Pi 5), an Apple M-series Mac (development host), or any x86_64 Linux box. Numbers scale roughly with core count and per-core clock. The recall numbers above are platform-independent: they're a property of the algorithm, not the silicon.

## Networked operation

`--beast-listen ADDR` adds an embedded TCP server that fans Mode-S Beast frames out to every connected downstream consumer (readsb, tar1090, virtualradar, dump1090, FlightAware feeders). It runs **alongside** the existing stdout output, so you can pipe hex to a local tail and serve Beast to the network from the same process.

`:30005` is the de-facto Beast TCP port — dump1090, readsb, tar1090, and virtualradar all default to it on their Beast-input side, so binding `--beast-listen :30005` means downstream tools connect with their stock configuration.

The two-host split:

```sh
# Radio host: pin the SDR, run auto-gain, and serve Beast on the canonical port.
demod1090 --auto-gain --beast-listen :30005
```

```sh
# Consumer host: any tool that speaks Beast over TCP works.
readsb --net --net-only --net-connector RADIO_HOST,30005,beast_in
```

```sh
# Quick sanity check from any machine:
nc RADIO_HOST 30005 | xxd | head
# Look for 0x1a frame-start magic followed by 0x32 (short) or 0x33 (long).
```

Single-host loopback works too — bind `127.0.0.1:30005` to keep the port off the LAN entirely.

The server is non-blocking by construction: each connected client has its own bounded outbound buffer and dedicated writer goroutine. A slow consumer drops frames on its own connection without affecting the demod hot path or the other connected clients. Per-client drops are summarised in a single log line per second so a flooded client doesn't dominate the log.

If the bind fails (the most common cause is another process already on the port), the surfaced error includes the address and an actionable hint, e.g.:

```
demod1090: beastsrv: listen ":30005": ... (another process may be bound to this port; check with `lsof -i :30005`)
```

No TLS, no auth, no rate limiting — this is an open TCP port designed for LAN deployment. Restrict access at the firewall.

## License

Business Source License 1.1. See `LICENSE`. Converts to Apache-2.0 on the change date.
