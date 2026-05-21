package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/hyperized/demod1090/beast"
	"github.com/hyperized/demod1090/demod"
)

// Streaming tile pipeline
// ========================
//
// The historical streamFrames loop reads a 32 KiB chunk, calls
// demod.Process, emits frames, and repeats. Every step within one
// chunk runs on a single core; only the phase-decode step (inside
// Process) parallelises. On a Pi 4 that caps the achievable speedup
// at ~2.3× (Amdahl), well short of realtime for the
// matched-r1 + EC configuration.
//
// streamFramesPipelined cuts the IQ stream into smaller "tiles"
// (default 1 KiB ≈ 0.2 ms of radio at 2.4 MS/s) and pipelines
// scan + decode across a worker pool:
//
//	[producer] → [job channel] → [N workers] → [result channel]
//	                                                ↓
//	                                          [reorderer + emit]
//
// Each job is a fresh []byte holding tile + lookahead bytes
// (default tile = 1 KiB, lookahead = 1 KiB ≈ one Mode S long-frame
// worth of samples). The producer copies the IQ bytes into the
// job's []byte so workers never share mutable buffers with the
// producer — no ring buffer, no refcounts. Each sample is scanned
// by exactly one worker: tile N scans bytes [0, tileBytes) of its
// job; the lookahead is decode-only. Tile N+1's scan picks up
// exactly where N's scan ended, so a Mode S preamble straddling
// the tile boundary is still discovered by N (its frame extends
// into N's lookahead) without being double-counted by N+1.
//
// Frames come back out of order (worker scheduling is not
// deterministic); the reorderer holds out-of-sequence batches in
// a map keyed by tile seqID and releases them in seqID order to
// the BEAST/stdout sink. That preserves the wire-monotonic
// SampleTime invariant the downstream consumers expect.

// pipelineTileBytes is the IQ-byte size of one scan tile. 1 KiB
// (512 samples ≈ 213 µs at 2.4 MS/s) is small enough that the
// per-job memcpy is invisible compared to scan + decode, and large
// enough to keep channel overhead amortised. Tuneable if profiles
// later argue otherwise.
const pipelineTileBytes = 1024

// pipelineLookaheadBytes is the additional IQ-byte window each
// job carries past its scan tile. A Mode S long frame is 112 bits
// × 2.4 samples/bit ≈ 269 samples = 538 bytes; rounding up to
// 1 KiB gives margin for the 20-sample preamble and any straggler
// scanner emissions near the tile tail. The lookahead bytes are
// decode-only; the scanner ignores them via the SampleTime trim
// inside each worker.
const pipelineLookaheadBytes = 1024

// pipelineJobBytes is the total per-job IQ-byte allocation
// (scan tile + lookahead). The producer copies this many bytes
// into a fresh []byte per emitted job.
const pipelineJobBytes = pipelineTileBytes + pipelineLookaheadBytes

// pipelineSamplesPerTile is the sample count covered by a tile's
// scan area (each sample is 2 bytes of IQ).
const pipelineSamplesPerTile = pipelineTileBytes / 2

// pipelineQueueMultiplier multiplies the worker count to size the
// job and result channels. Deep enough that producer/reorderer
// can run a few jobs ahead of the slowest worker without back-
// pressure, shallow enough to bound memory.
const pipelineQueueMultiplier = 4

// iqBytesPerSample matches the demod package's wire-size constant:
// one IQ sample is one I byte + one Q byte. Redefined here so the
// pipeline driver can convert between byte and sample counts
// without importing the unexported demod constant.
const iqBytesPerSample = 2

// pipelineJob holds one tile's IQ bytes plus the metadata the
// worker needs (sequence, sample position). seq is the integer
// order tiles were produced in; chunkStart is the sample offset
// of the tile's first sample in the overall stream (so the
// resulting frames carry correct SampleTime values). lastTile is
// set on the EOF tail tile so the worker keeps preambles found
// across its full extent — normal tiles drop preambles that fall
// in the look-ahead area because the next tile is the owner, but
// the EOF tile has no next tile.
type pipelineJob struct {
	seq        int
	chunkStart int64
	samples    []byte
	lastTile   bool
}

// pipelineResult is what each worker sends to the reorderer.
// frames are already trimmed to the tile's scan area (preambles
// whose SampleTime falls inside the next tile's window have been
// dropped).
type pipelineResult struct {
	seq    int
	frames []demod.Frame
}

// streamFramesPipelined is the multi-tile streaming variant of
// streamFrames. The IQ stream is sliced into pipelineTileBytes
// scan tiles + pipelineLookaheadBytes look-ahead bytes by a
// producer goroutine, processed concurrently by `workers`
// goroutines, and re-ordered by sequence number before emit.
//
// Returns 0 on context cancellation or io.EOF, 1 on any other
// read error. Match the historical streamFrames contract so the
// CLI's exit-code propagation is unchanged.
//
//nolint:gocognit // pipeline orchestration is naturally branchy; splitting more would hide the flow.
func streamFramesPipelined(
	ctx context.Context,
	rcv sampleReader,
	dem *demod.Demodulator,
	workers int,
	cfg config,
	publisher framePublisher,
	stdout, stderr io.Writer,
) int {
	queueDepth := workers * pipelineQueueMultiplier

	jobs := make(chan pipelineJob, queueDepth)
	results := make(chan pipelineResult, queueDepth)

	// Workers
	var workerWG sync.WaitGroup

	for range workers {
		workerWG.Go(func() {
			pipelineWorker(dem, jobs, results)
		})
	}

	// Closer goroutine — once every worker has drained the job
	// channel, the result channel can be closed so the reorderer
	// terminates.
	go func() {
		workerWG.Wait()
		close(results)
	}()

	// Reorderer + emit (runs in this goroutine).
	emitErrCh := make(chan int, 1)

	go func() {
		emitErrCh <- pipelineReorderEmit(results, cfg, publisher, stdout, stderr)
	}()

	// Producer (also runs in this goroutine — the caller is the
	// producer's thread).
	producerExit := pipelineProducer(ctx, rcv, jobs, stderr)
	close(jobs) // tells workers no more jobs are coming

	// Wait for the emit/reorderer to finish flushing every result.
	emitExit := <-emitErrCh

	// Producer error dominates (it's where context cancellation
	// and read failures surface); fall through to emit's status
	// otherwise.
	if producerExit != 0 {
		return producerExit
	}

	return emitExit
}

// pipelineProducer reads IQ bytes from rcv into a rolling buffer
// and emits one pipelineJob per pipelineTileBytes consumed. Each
// job carries pipelineTileBytes + pipelineLookaheadBytes of IQ
// (the scan tile + the decode look-ahead), copied into a fresh
// []byte so the worker owns its window outright.
//
//nolint:gocognit // producer is the natural place for read/EOF/shutdown branching.
func pipelineProducer(
	ctx context.Context,
	rcv sampleReader,
	jobs chan<- pipelineJob,
	stderr io.Writer,
) int {
	readBuf := make([]byte, readChunkSize)
	// streamBuf accumulates bytes between reads until we have
	// enough for a full tile+lookahead job.
	streamBuf := make([]byte, 0, pipelineJobBytes*2)

	var (
		sampleCounter int64
		seq           int
	)

	emit := func(jobBytes []byte, lastTile bool) {
		jobCopy := make([]byte, len(jobBytes))
		copy(jobCopy, jobBytes)

		jobs <- pipelineJob{
			seq:        seq,
			chunkStart: sampleCounter,
			samples:    jobCopy,
			lastTile:   lastTile,
		}

		seq++
		sampleCounter += int64(pipelineTileBytes / iqBytesPerSample)
	}

	for {
		count, err := rcv.Read(ctx, readBuf)
		if count > 0 {
			streamBuf = append(streamBuf, readBuf[:count]...)

			// Slice out as many full tile+lookahead jobs as the
			// buffer can carry. Advance only by tileBytes between
			// jobs so the lookahead bytes are re-presented to the
			// next tile's job (they become part of that tile's
			// scan area on the next iteration).
			for len(streamBuf) >= pipelineJobBytes {
				emit(streamBuf[:pipelineJobBytes], false)
				streamBuf = streamBuf[pipelineTileBytes:]
			}
		}

		if err == nil {
			continue
		}

		// End-of-stream: drain the remainder as a final (possibly
		// short) job so any preambles in the tail get a chance to
		// decode.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, io.EOF) {
			if len(streamBuf) > 0 {
				emit(streamBuf, true)
			}

			return 0
		}

		_, _ = fmt.Fprintf(stderr, "demod1090: read: %v\n", err)

		return 1
	}
}

// pipelineWorker pulls jobs off the channel, runs each through
// demod.ProcessChunkWith with the tile's scan-area limit, and
// sends the resulting frames to the result channel.
//
// The worker holds one ChunkScratch across all its jobs — the
// magBuf and frameBuf are reused tile-to-tile so per-tile work
// allocates nothing in steady state (after the magBuf grows to
// the tile-buffer size on the first job).
//
// scanSamples bounds the scanner to the tile area only: on every
// tile except the EOF tail, the worker passes pipelineSamplesPerTile
// so the look-ahead bytes are decode-only and not re-scanned by
// the next tile. The EOF tail passes 0 (scan everything) since
// it has no next tile to recover lookahead-area preambles.
func pipelineWorker(dem *demod.Demodulator, jobs <-chan pipelineJob, results chan<- pipelineResult) {
	var scratch demod.ChunkScratch

	for job := range jobs {
		scanSamples := pipelineSamplesPerTile
		if job.lastTile {
			scanSamples = 0
		}

		frames := dem.ProcessChunkWith(job.samples, job.chunkStart, scanSamples, &scratch)
		results <- pipelineResult{seq: job.seq, frames: frames}
	}
}

// pipelineReorderEmit drains the result channel and emits frames
// to the BEAST/stdout sink in tile sequence order. Out-of-order
// arrivals are buffered in a pending map keyed by seq; once the
// next-expected seq lands, every contiguous downstream batch is
// flushed.
func pipelineReorderEmit(
	results <-chan pipelineResult,
	cfg config,
	publisher framePublisher,
	stdout, stderr io.Writer,
) int {
	// 64 KiB matches the kernel pipe buffer and gives ~13 000
	// short-frame BEAST emissions per flush. Cuts the number of
	// write(2) syscalls by ~3-4 orders of magnitude on a busy
	// matched-r1 capture — pprof showed the per-frame syscall path
	// as ~11 % of total Pi CPU before this buffering landed.
	const stdoutBufferSize = 64 * 1024

	bufferedStdout := bufio.NewWriterSize(stdout, stdoutBufferSize)
	defer func() {
		if err := bufferedStdout.Flush(); err != nil {
			_, _ = fmt.Fprintf(stderr, "demod1090: flush stdout: %v\n", err)
		}
	}()

	encodeBuf := make([]byte, 0, beast.FramedSize(demod.LongFrameBytes))
	pending := make(map[int][]demod.Frame)

	nextSeq := 0

	for r := range results {
		pending[r.seq] = r.frames

		for {
			frames, ok := pending[nextSeq]
			if !ok {
				break
			}

			encodeBuf = emitFrames(bufferedStdout, stderr, encodeBuf, frames, cfg, publisher)

			delete(pending, nextSeq)
			nextSeq++
		}
	}

	// Drain any stragglers that never got an in-order predecessor.
	// On a clean stream this map is empty by now; we play it safe
	// in case of producer aborts that skipped a seqID.
	for {
		frames, ok := pending[nextSeq]
		if !ok {
			break
		}

		encodeBuf = emitFrames(bufferedStdout, stderr, encodeBuf, frames, cfg, publisher)

		delete(pending, nextSeq)
		nextSeq++
	}

	return 0
}
