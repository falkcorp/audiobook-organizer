// file: internal/transcribe/path.go
// guid: 7e41c9a8-2b6d-4f03-8a15-d3c0e9b57a24

package transcribe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var pathLog = logger.New("transcribe-path")

// PathJob is one clip the WORKER extracts: the first Seconds of the audio file
// at Path, a path on THIS server. The worker maps it through its own
// WHISPER_PATH_MAP onto its NFS mount, so no audio is decoded here -- that is
// the standing rule the whole path pipeline exists to honour.
type PathJob struct {
	Path    string
	Seconds int
	// Window, when non-nil, makes this a timed job: the worker cuts Seconds of
	// audio starting at Window.Offset instead of at the start of the file, and
	// returns the timestamped segments of that clip (BatchResult.Segments). The
	// cut is made by ffmpeg on the worker with an input seek, so only the window
	// is read from the library mount, and the transcript check on a chapter
	// boundary never has to decode a whole book.
	//
	// A nil Window is exactly the job this type always was (the first Seconds of
	// the file, text only): same request bytes, same journal key.
	Window *PathWindow
}

// PathWindow positions a timed path job inside its file.
type PathWindow struct {
	// Offset is where the clip starts, in seconds from the start of the file. It
	// must be finite and >= 0; 0 is a valid, explicit value (a window at the
	// start of the file that still wants segments). An offset past the end of
	// the file is answered bad_request: offset_past_end by the worker. TranscribeByPathBatch
	// answers a non-finite or negative offset bad_request: offset_invalid for that
	// job alone, without sending it.
	//
	// A caller that derives offsets from stored chapter or file durations must
	// handle offset_past_end as "the window is wrong" (the stored duration is
	// stale or the file changed), NOT as a verdict on the file: it is a
	// bad_request, which IsNoAnswer treats as a file verdict, but it comes from
	// the caller's own arithmetic, so the caller re-measures the file rather than
	// recording a failure against it. A window that starts inside the file but
	// runs past its end is not an error: the clip is just shorter, and the answer
	// says by how much in BatchResult.ClipSeconds.
	Offset float64
	// Silence, when non-nil, asks where the window is silent instead of what is
	// said in it: the answer is in BatchResult.Silences, with no text and no
	// segments.
	Silence *SilenceProbe
}

// Worker-side per-job error codes (scripts/whisper_mlx_server.py ERR_*). The
// worker prefixes each error "<code>: <detail>"; callers switch on the code via
// PathErrorCode and never parse free-form ffmpeg output. Keep in step with the
// worker's list.
const (
	PathErrUnmapped      = "path_unmapped"  // refused, or its mapped root is unreadable (lost mount)
	PathErrNotFound      = "not_found"      // root readable, file absent
	PathErrFFmpeg        = "ffmpeg_error"   // a decode verdict about the file
	PathErrFFmpegTimeout = "ffmpeg_timeout" // NFS stall: not a verdict, retryable
	PathErrBadRequest    = "bad_request"    // malformed job
	PathErrWhisper       = "whisper_error"  // inference raised
	// PathErrWorkerMisconfigured: the worker cannot do the job at all (ffmpeg
	// missing from its PATH). A fault of the worker, never a verdict on a book.
	PathErrWorkerMisconfigured = "worker_misconfigured"
	// PathErrContainerRejected: ffmpeg refused the container (not on the
	// worker's format whitelist). The worker's policy, not a verdict on the file.
	PathErrContainerRejected = "container_rejected"
	// PathErrTranscribeTimeout: the decoder did not finish this clip inside the
	// worker's per-clip deadline and its process was killed and restarted. A
	// verdict about THIS file's audio (it sends the decoder into a loop), never
	// an outage: the worker is healthy and answered. One strike is retried; the
	// strike limit makes it permanent (see the maintenance ops).
	PathErrTranscribeTimeout = "transcribe_timeout"
	// PathErrDecoderCrashed: the worker's decode process DIED by itself while it
	// held this clip (a Metal abort, a segfault, a non-zero exit). Like a timeout
	// it is evidence about the clip, which the strike counter bounds so a clip
	// that deterministically kills the decoder is not re-sent forever; unlike a
	// decode process that cannot START (worker_misconfigured), which is the
	// worker's fault.
	PathErrDecoderCrashed = "decoder_crashed"
	// PathErrDecoderKilled: the decode process was killed from OUTSIDE while it
	// held this clip (SIGKILL or SIGTERM: macOS jetsam under memory pressure from
	// another job on the box, an operator), or it could not be reaped to say how
	// it died. One kill says little about the clip (it may be a decode that grew
	// until jetsam took it, or another job's memory pressure), so it is counted
	// like a timeout but can only make a file permanent with a second strike
	// from a DIFFERENT worker (the store's IntroTimeoutWorker rule): kills on one
	// host alone never settle a file, kills on two hosts do. It is a strike-type
	// answer (IsStrikeError), so a response that is mostly kills is a worker
	// fault judged like one that is mostly timeouts. whisper_mlx_server.py
	// 1.11.0 and later.
	PathErrDecoderKilled = "decoder_killed"
	// PathErrRequestAbandoned: the worker did not start this clip because the
	// client's request deadline (X-Whisper-Request-Timeout-S) had passed. The
	// client normally stops listening first and never reads it; if it does, it is
	// no answer at all, never a verdict.
	PathErrRequestAbandoned = "request_abandoned"
	// PathErrWorkerFault is made by the DISPATCHER, never sent by a worker: every
	// worker this job was offered to answered it only inside a response that was
	// the worker's fault (see WorkerFaultError), so nothing is known about the
	// file. It is a deferral: the job is retried by a later run and never struck.
	// It is an explicit result rather than a missing one so a caller that
	// re-sends what is missing (an outage retry) cannot resend it into the same
	// faults with its fault memory lost.
	PathErrWorkerFault = "worker_fault"
	pathErrSeparator   = ": "
)

var pathErrCodes = []string{
	PathErrUnmapped, PathErrNotFound, PathErrFFmpeg, PathErrFFmpegTimeout, PathErrBadRequest, PathErrWhisper, PathErrWorkerMisconfigured, PathErrContainerRejected, PathErrTranscribeTimeout, PathErrDecoderCrashed,
	PathErrDecoderKilled, PathErrRequestAbandoned, PathErrWorkerFault,
}

// IsNoAnswer reports whether a per-job error text means the job got NO answer
// about its file: the worker could not do the job (worker_misconfigured), the request was abandoned
// before the clip started (request_abandoned), or the dispatcher gave up on it
// because only faulted workers answered it (worker_fault). Every caller defers
// such a job (nothing written, retried by a later run) and never strikes it,
// writes a status for it, or reads its empty text as silence.
func IsNoAnswer(errText string) bool {
	switch PathErrorCode(errText) {
	case PathErrWorkerMisconfigured, PathErrRequestAbandoned, PathErrWorkerFault:
		return true
	}
	return false
}

// PathErrorCode returns the worker error code that prefixes a path job's error
// text, or "" when the text carries none (an old or foreign worker): callers
// treat that as an ordinary whisper error.
func PathErrorCode(errText string) string {
	code, _, ok := strings.Cut(errText, pathErrSeparator)
	if ok && slices.Contains(pathErrCodes, code) {
		return code
	}
	return ""
}

// pathRefusal is the reason the path pipeline will not use this endpoint, or ""
// to keep it. Three distinct reasons, each fail-closed, each naming what to fix:
// it cannot be read at all; it is a worker with no path map (too old, or
// WHISPER_PATH_MAP unset); or a mapped root is not readable right now.
//
// An unreadable root refuses the ENDPOINT rather than letting every job fail
// inside a 200: the whole page is then deferred with nothing written, instead
// of every book being recorded as failed because a mount dropped.
func pathRefusal(g gatedEndpoint) string {
	switch {
	case !g.Probed:
		return "path pipeline needs /health but it could not be read"
	case !g.Health.PathPipeline || len(g.Health.PathRoots) == 0:
		return "does not advertise path_pipeline (worker older than whisper_mlx_server.py 1.5.0, or WHISPER_PATH_MAP unset)"
	}
	var lost []string
	for _, r := range g.Health.PathRoots {
		if !r.Readable {
			lost = append(lost, r.Prefix)
		}
	}
	if len(lost) > 0 {
		return fmt.Sprintf("mapped root(s) %v not readable on the worker (NFS mount lost?)", lost)
	}
	return ""
}

// pathWindowRefusal is pathRefusal plus the one thing a timed job needs: a
// worker that honours "offset" and returns segments. A worker without it would
// ignore the offset and answer with the first seconds of the file as if they were
// the window, which is wrong data and not an error, so it is refused here rather
// than discovered in the transcript.
func pathWindowRefusal(g gatedEndpoint) string {
	if r := pathRefusal(g); r != "" {
		return r
	}
	if !g.Health.PathWindows {
		return "does not advertise path_windows (worker older than the timestamped-segments release): it would cut from the start of the file and ignore the offset"
	}
	return ""
}

// PathPipelineAvailable reports whether any configured endpoint advertises the
// path pipeline (the CAPABILITY, not current mount health: a lost mount must
// defer pages with a clear reason, not silently flip the op back to decoding on
// the server). When false, reason says why, per endpoint.
func PathPipelineAvailable(ctx context.Context) (ok bool, reason string) {
	return pathCapabilityAvailable(ctx,
		func(h remoteHealth) bool { return h.PathPipeline }, pathRefusal)
}

// PathWindowsAvailable is PathPipelineAvailable for timed jobs (PathJob.Window):
// whether any configured endpoint advertises the path pipeline AND path_windows.
// A caller that wants a window job to wait for a capable worker, rather than be
// deferred with the refusal text, asks this first.
func PathWindowsAvailable(ctx context.Context) (ok bool, reason string) {
	return pathCapabilityAvailable(ctx,
		func(h remoteHealth) bool { return h.PathPipeline && h.PathWindows }, pathWindowRefusal)
}

// pathCapabilityAvailable is the shared body of the two Available functions:
// capable says whether a probed endpoint's /health has the capability, refusal
// gives the per-endpoint reason when none does.
func pathCapabilityAvailable(ctx context.Context, capable func(remoteHealth) bool, refusal func(gatedEndpoint) string) (ok bool, reason string) {
	snap := config.Snapshot()
	endpoints := poolEndpoints(snap.WhisperEndpoints, snap.WhisperRemoteURL)
	if len(endpoints) == 0 {
		return false, "no whisper endpoints configured"
	}
	gated, refused := gateEndpoints(ctx, endpoints, snap.WhisperRequires)
	for _, g := range gated {
		if g.Probed && capable(g.Health) {
			return true, ""
		}
	}
	parts := make([]string, 0, len(gated)+len(refused))
	for _, g := range gated {
		parts = append(parts, fmt.Sprintf("%s: %s", g.Endpoint.URL, refusal(g)))
	}
	for _, r := range refused {
		parts = append(parts, r.String())
	}
	slices.Sort(parts)
	return false, strings.Join(parts, "; ")
}

// TranscribeByPathBatch transcribes clips the worker extracts itself. jobs maps
// an opaque key (the book ID) to the server path and clip length. It goes
// through the same pool as TranscribeBatchOpts -- capability gate, priority
// spill, cooldown, in-flight slots, journal, progress -- restricted to endpoints
// that advertise path_pipeline with every mapped root readable.
//
// Fails closed. There is no local fallback (that would decode on the server),
// and when no endpoint qualifies the error is a *TransportError naming each
// refusal, so the caller defers the page and writes no per-book status. As with
// TranscribeBatchOpts, a per-file failure is a BatchResult.Error inside a
// successful return, never an error here.
//
// On an error the returned map still holds every result that settled before
// the failure (nil only when nothing did), so the caller applies those and
// defers the rest instead of discarding finished work.
func TranscribeByPathBatch(ctx context.Context, jobs map[string]PathJob, opts BatchOptions) (map[string]BatchResult, error) {
	if len(jobs) == 0 {
		return nil, nil
	}
	// A window offset that cannot be sent (NaN and Inf fail json.Marshal, which
	// would fail the whole chunk, untimed jobs in it included) or that names no
	// point of a file is answered for that job alone and never sent.
	jobs, rejected := rejectInvalidWindows(jobs)
	if len(jobs) == 0 {
		return rejected, nil
	}
	snap := config.Snapshot()
	endpoints := poolEndpoints(snap.WhisperEndpoints, snap.WhisperRemoteURL)
	if len(endpoints) == 0 {
		return nil, classifyTransport(nil, fmt.Errorf(
			"no whisper endpoints configured: path jobs run on a worker, never on this server"))
	}
	journal := opts.Journal
	if journal != nil && opts.RefreshJournal {
		journal = lookupBypass{journal}
	}
	// A request holding any timed job goes only to workers that advertise
	// path_windows, and one holding a silence probe only to those that advertise
	// path_silences; an all-untimed request is gated exactly as it always was.
	refusal := pathRefusal
	for _, j := range jobs {
		if j.Window == nil {
			continue
		}
		if j.Window.Silence != nil {
			refusal = pathSilenceRefusal
			break
		}
		refusal = pathWindowRefusal
	}
	results, err := dispatchPool(ctx, endpoints, snap.WhisperRequires, jobs,
		poolOptions{onProgress: opts.OnProgress, extraRefusal: refusal, avoid: opts.AvoidWorkers},
		func(ctx context.Context, g gatedEndpoint, sub map[string]PathJob, progress ProgressFunc) (map[string]BatchResult, error) {
			return transcribePathRemote(ctx, g, sub, progress, journal)
		})
	if len(rejected) == 0 {
		return results, err
	}
	// The rejected jobs settled too: hand them up with the rest, error or not.
	if results == nil {
		results = make(map[string]BatchResult, len(rejected))
	}
	maps.Copy(results, rejected)
	return results, err
}

// errWindowOffsetInvalid is the per-job error for a Window.Offset that is not a
// finite number >= 0, answered by the client before anything is sent. It is the
// worker's own code and category for the same fault (scripts/whisper_path_pipeline.py
// check_offset), so a caller sees one error whichever side caught it.
const errWindowOffsetInvalid = PathErrBadRequest + pathErrSeparator + "offset_invalid"

// rejectInvalidWindows splits jobs into those that can be sent and the
// bad_request answers for timed jobs whose Window.Offset is NaN, infinite or
// negative, or whose silence probe is out of range. jobs is returned as is when
// nothing is rejected.
func rejectInvalidWindows(jobs map[string]PathJob) (ok map[string]PathJob, rejected map[string]BatchResult) {
	for id, j := range jobs {
		if j.Window == nil {
			continue
		}
		reason := ""
		switch {
		case !validWindowOffset(j.Window.Offset):
			reason = errWindowOffsetInvalid
		case j.Window.Silence != nil && !j.Window.Silence.valid():
			reason = errSilenceProbeInvalid
		default:
			continue
		}
		if rejected == nil {
			rejected = make(map[string]BatchResult)
		}
		rejected[id] = BatchResult{Error: reason}
	}
	if len(rejected) == 0 {
		return jobs, nil
	}
	ok = make(map[string]PathJob, len(jobs)-len(rejected))
	for id, j := range jobs {
		if _, bad := rejected[id]; !bad {
			ok[id] = j
		}
	}
	return ok, rejected
}

// validWindowOffset: finite and >= 0, the worker's check_offset without its upper bound.
func validWindowOffset(off float64) bool {
	return !math.IsNaN(off) && !math.IsInf(off, 0) && off >= 0
}

// pathSignature identifies the INPUT of a path job without reading it: a hash of
// the server path, the file's size and mtime, the clip length and, for a timed
// job, its window offset. A stat is
// all the server does -- no audio is read. A file replaced in place changes
// size or mtime and so changes the key, which is what keeps a journalled
// transcript from being served for different audio. "" means the file could not
// be stat'ed; the job is sent anyway (the worker reports the real reason) and
// its result is simply not journalled.
func pathSignature(j PathJob) string {
	fi, err := os.Stat(j.Path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	h := sha256.New()
	parts := []string{j.Path, strconv.FormatInt(fi.Size(), 10), strconv.FormatInt(fi.ModTime().UnixNano(), 10), strconv.Itoa(j.Seconds)}
	if j.Window != nil {
		// Only a timed job adds to the key, so every untimed job keeps the key it
		// always had and no journalled intro transcript is orphaned. Without the
		// offset two windows of one file with the same length would share a key
		// and the second would be served the first's transcript; the "window/v1"
		// marker keeps a timed job at offset 0 apart from the untimed job for the
		// same clip, which was journalled without segments.
		parts = append(parts, "window/v1", strconv.FormatFloat(j.Window.Offset, 'g', -1, 64))
		if p := j.Window.Silence; p != nil {
			parts = append(parts, "silence/v1", strconv.FormatFloat(p.NoiseDB, 'g', -1, 64), strconv.FormatFloat(p.MinSec, 'g', -1, 64))
		}
	}
	for _, part := range parts {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pathKey is the journal key for a path job with the given signature. Its own
// version string and the extract fingerprint keep it disjoint from clip keys.
func (ej *endpointJournal) pathKey(sig string) string {
	return ej.ident().pathKey(sig)
}

// pathKey is the journal key for a path job with the given signature.
func (id journalIdent) pathKey(sig string) string {
	return resultjournal.ContentKey(sig, id.model, id.fingerprint, id.extract, pathParamsVersion)
}

// planPath is plan for path jobs: journalled jobs are served and not sent, the
// rest are sent, and sigs records each sent job's signature so its result can
// be journalled under the key computed BEFORE the send. Unlike plan there are
// no followers: two files are never assumed identical without reading them. A
// nil receiver sends everything.
func (ej *endpointJournal) planPath(jobs map[string]PathJob) (served map[string]BatchResult, send map[string]PathJob, sigs map[string]string) {
	if ej.journalOff() {
		return nil, jobs, nil
	}
	served = make(map[string]BatchResult)
	send = make(map[string]PathJob, len(jobs))
	sigs = make(map[string]string, len(jobs))
	for id, job := range jobs {
		sig := pathSignature(job)
		if sig == "" {
			send[id] = job
			continue
		}
		raw, ok, lerr := ej.journal.Lookup(ej.pathKey(sig))
		if lerr != nil {
			journalLog.Warn("journal lookup failed, re-transcribing: job=%s err=%v", id, lerr)
		}
		if ok {
			var jr journalResult
			if uerr := json.Unmarshal(raw, &jr); uerr == nil {
				served[id] = jr.batchResult()
				continue
			} else {
				journalLog.Warn("journalled result undecodable, re-transcribing: job=%s err=%v", id, uerr)
			}
		}
		send[id] = job
		sigs[id] = sig
	}
	return served, send, sigs
}

// completePath journals results under the keys planPath computed.
//
// A timed job is journalled only with its segments: a result whose list the
// worker did not send, or the client discarded as malformed, has the text of the
// window and nothing to check a boundary with, and journalling it would serve
// "segments unknown" on every later run until the file changed. Not journalling
// re-asks the worker, which is what a retry is for.
//
// A timed job whose worker DID report segments, an empty list beside no text, is
// the answer "no speech in this window": it is journalled like any other (put's
// keepSilent), so a repeat run does not send the same silent stretch to the pool
// again. That is a fact about the audio, not a failure; a degraded answer (text
// with no usable list) is the one that is retried. A silence probe has an answer
// or an error and nothing in between, and put drops errors.
func (ej *endpointJournal) completePath(jobs map[string]PathJob, results map[string]BatchResult, sigs map[string]string) {
	if ej.journalOff() {
		return
	}
	ident := ej.ident()
	for id, r := range results {
		sig := sigs[id]
		if sig == "" {
			continue
		}
		if w := jobs[id].Window; w != nil && w.Silence == nil && !r.SegmentsReported {
			continue
		}
		ej.put(id, ident.pathKey(sig), ident.label(), r, jobs[id].Window != nil)
	}
}

// transcribePathRemote is transcribeRemoteWithHealth for path jobs: journal
// plan, then chunked sends, with progress in units of THIS call's jobs.
func transcribePathRemote(ctx context.Context, g gatedEndpoint, jobs map[string]PathJob, onProgress ProgressFunc, journal ResultJournal) (map[string]BatchResult, error) {
	url := g.Endpoint.URL
	ej := newEndpointJournal(journal, url, g.Health, g.Probed)
	served, send, sigs := ej.planPath(jobs)
	total := len(jobs)

	sendProgress := onProgress
	if onProgress != nil && len(send) != total {
		base := len(served)
		if base > 0 {
			onProgress(base, total)
		}
		sendProgress = func(d, _ int) { onProgress(base+d, total) }
	}

	results := make(map[string]BatchResult, total)
	if len(send) > 0 {
		sent, err := transcribePathChunks(ctx, url, g.Health, g.Endpoint.Concurrency, send, sigs, sendProgress, ej)
		// A failed send still carries the chunks that completed before it.
		maps.Copy(results, sent)
		if err != nil {
			if IsWorkerSwapped(err) {
				// Withheld by the dispatcher as a whole, so not replayable from the
				// journal either (see invalidateWritten).
				ej.invalidateWritten()
			}
			maps.Copy(results, served)
			return results, err
		}
	}
	maps.Copy(results, served)
	return results, nil
}

type pathJobEntry struct {
	id  string
	job PathJob
}

// transcribePathChunks sends jobs in whisperBatchSize chunks to
// /transcribe-path-batch. Same shape as transcribeRemoteBatched: a slot is held
// per request and each chunk is journalled before its progress is reported. A
// failed chunk returns the chunks that completed before it alongside the error.
func transcribePathChunks(ctx context.Context, remoteURL string, h remoteHealth, limit int, jobs map[string]PathJob, sigs map[string]string, onProgress ProgressFunc, ej *endpointJournal) (map[string]BatchResult, error) {
	ordered := make([]pathJobEntry, 0, len(jobs))
	for id, j := range jobs {
		ordered = append(ordered, pathJobEntry{id, j})
	}
	slices.SortFunc(ordered, func(a, b pathJobEntry) int { return strings.Compare(a.id, b.id) })

	results := make(map[string]BatchResult, len(jobs))
	total := len(jobs)
	done := 0
	batchSleep := time.Duration(config.AppConfig.WhisperBatchSleepMS) * time.Millisecond

	size := whisperBatchSize()
	for start := 0; start < len(ordered); start += size {
		end := min(start+size, len(ordered))
		chunk := ordered[start:end]

		release, err := acquireInFlight(ctx, remoteURL, limit)
		if err != nil {
			// Chunks that completed before this one are valid: hand them up.
			return results, err
		}
		// Extraction plus inference both happen inside the request, so the
		// ceiling scales with the clips in THIS chunk (see requestTimeout).
		secs := make([]float64, len(chunk))
		ids := make([]string, len(chunk))
		for i, e := range chunk {
			secs[i], ids[i] = float64(e.job.Seconds), e.id
		}
		timeout := requestTimeout(h, secs, true)
		client := &http.Client{Timeout: timeout}
		var (
			batchResults map[string]BatchResult
			answeredAs   *responseIdentity
		)
		err = superviseRequest(ctx, remoteURL, h, timeout, ids, func(rctx context.Context) error {
			var serr error
			batchResults, answeredAs, serr = sendPathBatch(rctx, client, remoteURL, chunk)
			return serr
		})
		release()
		if err != nil {
			pathLog.Warn("path chunk failed, keeping completed work from this endpoint: url=%s completed=%d total=%d chunk_start=%d stuck=%t err=%s",
				remoteURL, done, total, start, IsWorkerStuck(err), err.Error())
			return results, fmt.Errorf("transcribe-path-batch chunk %d-%d: %w", start, end, err)
		}
		// One response is judged on its own (see workerFaultIn).
		kept, fault := splitWorkerFault(remoteURL, batchResults)
		// Filed under who ANSWERED, not under the probe that preceded the request.
		if ej.observePath(answeredAs) {
			ej.completePath(jobs, kept, sigs)
		}
		for id, r := range kept {
			results[id] = r
			done++
			if onProgress != nil {
				onProgress(done, total)
			}
		}
		if fault != nil {
			pathLog.Warn("path chunk: worker fault, keeping the sound results from this endpoint: url=%s kept=%d faulted=%d chunk_start=%d reason=%s",
				logger.SanitizeLogValue(remoteURL), len(kept), len(fault.Faulted), start, logger.SanitizeLogValue(fault.Reason))
			return results, fmt.Errorf("transcribe-path-batch chunk %d-%d: %w", start, end, fault)
		}
		if batchSleep > 0 && end < len(ordered) {
			select {
			case <-ctx.Done():
				return results, ctx.Err()
			case <-time.After(batchSleep):
			}
		}
	}
	return results, nil
}

// sendPathBatch POSTs one chunk. Keys are echoed back verbatim by the worker. The
// identity is the one the worker put in its answer (nil from an older worker).
func sendPathBatch(ctx context.Context, client *http.Client, remoteURL string, chunk []pathJobEntry) (map[string]BatchResult, *responseIdentity, error) {
	// Offset and Segments are sent only for a timed job (omitempty drops the nil
	// pointer and the false), so an untimed job's request bytes are unchanged and
	// a worker that predates them sees exactly what it always saw.
	type wireProbe struct {
		NoiseDB float64 `json:"noise_db"`
		MinSec  float64 `json:"min_s"`
	}
	type wireJob struct {
		Path     string   `json:"path"`
		Seconds  int      `json:"seconds"`
		Offset   *float64 `json:"offset,omitempty"`
		Segments bool     `json:"segments,omitempty"`
		// Silences makes the job a silence probe, which has no segments.
		Silences *wireProbe `json:"silences,omitempty"`
	}
	wire := make(map[string]wireJob, len(chunk))
	windows := make(map[string]float64)
	probes := make(map[string]bool)
	for _, e := range chunk {
		wj := wireJob{Path: e.job.Path, Seconds: e.job.Seconds}
		if w := e.job.Window; w != nil {
			off := w.Offset
			wj.Offset, wj.Segments = &off, w.Silence == nil
			if p := w.Silence; p != nil {
				wj.Silences = &wireProbe{NoiseDB: p.NoiseDB, MinSec: p.MinSec}
				probes[e.id] = true
			}
			windows[e.id] = off
		}
		wire[e.id] = wj
	}
	body, err := json.Marshal(map[string]any{"jobs": wire})
	if err != nil {
		return nil, nil, fmt.Errorf("encode path batch: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, remoteURL+"/transcribe-path-batch", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	setRequestDeadlineHeader(req, client)
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}
	// Model and Language are optional: a worker that names them on a result (or
	// once for the whole response) is believed over its /health, which only the
	// dispatcher reads. Neither bundled worker sends them today, so both are
	// usually empty here and the dispatcher stamps the model from /health.
	var out struct {
		Model    string `json:"model"`
		Language string `json:"language"`
		Results  map[string]struct {
			Text     string  `json:"text"`
			Error    *string `json:"error"`
			Model    string  `json:"model"`
			Language string  `json:"language"`
			// Segments stays raw so one malformed list cannot fail the whole
			// response's decode (see decodeSegments). Offset is the offset the
			// worker applied, echoed for a timed job.
			Segments json.RawMessage `json:"segments"`
			Offset   *float64        `json:"offset"`
			// ClipSeconds is the measured length of the clip the worker cut. Raw,
			// like Segments: a value of the wrong type costs a result this one
			// field (see clipSecondsOf), never the whole response's decode.
			ClipSeconds json.RawMessage `json:"clip_seconds"`
			Silences    json.RawMessage `json:"silences"`
		} `json:"results"`
		Identity *responseIdentity `json:"identity"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, nil, fmt.Errorf("decode path batch response: %w", err)
	}
	ret := make(map[string]BatchResult, len(out.Results))
	for id, v := range out.Results {
		r := BatchResult{Text: v.Text, Model: firstNonEmpty(v.Model, out.Model), Language: firstNonEmpty(v.Language, out.Language)}
		if v.Error != nil {
			r.Error = *v.Error
		}
		if want, timed := windows[id]; timed && v.Error == nil && !offsetEchoed(v.Offset, want) {
			// The job asked for a window and the worker did not say it applied
			// that offset: it is an older build (restarted onto it after the
			// /health probe that admitted it) that cut from the start of the
			// file. Its text is the wrong audio, so nothing of it is kept, and it
			// is answered as a worker fault, which defers the job and benches the
			// endpoint instead of reading the text as the window's.
			pathLog.Warn("timed path job answered without applying its offset, discarding: job=%s", id)
			ret[id] = BatchResult{Error: errWindowNotApplied}
			continue
		}
		if v.Error == nil && probes[id] {
			sil, derr := decodeSilences(v.Silences)
			if derr != nil {
				pathLog.Warn("silence probe answered without usable silences, discarding: job=%s err=%v", id, derr)
				ret[id] = BatchResult{Error: errSilencesNotReported}
				continue
			}
			r.Text, r.Silences, r.ClipSeconds = "", sil, clipSecondsOf(v.ClipSeconds)
			ret[id] = r
			continue
		}
		if v.Error == nil {
			r.Segments, r.SegmentsReported, r.SegmentsProblem = decodeSegments(v.Segments)
			reconcileSegments(&r)
			r.ClipSeconds = clipSecondsOf(v.ClipSeconds)
			if r.SegmentsProblem != "" {
				pathLog.Warn("worker segments discarded, keeping the transcript: job=%s reason=%s", id, r.SegmentsProblem)
			}
		}
		ret[id] = r
	}
	return ret, out.Identity, nil
}

// clipSecondsOf reads a worker's "clip_seconds": the number when it is a finite
// number above 0, else 0, which means "not reported". Any other value (absent,
// null, a string, an object, zero, a negative, NaN or Inf) is ignored rather than
// failing the response: the clip length is advice for the caller, not the result.
func clipSecondsOf(raw json.RawMessage) float64 {
	var c float64
	if err := json.Unmarshal(raw, &c); err != nil || math.IsNaN(c) || math.IsInf(c, 0) || c <= 0 {
		return 0
	}
	return c
}

// errWindowNotApplied is the per-job error for a timed job whose answer did not
// confirm the offset. worker_misconfigured is the worker-level code: the worker
// cannot do this job at all, which is what an older build asked for a window is.
const errWindowNotApplied = PathErrWorkerMisconfigured + pathErrSeparator + "offset_not_applied"

// offsetEchoed reports whether the worker's echoed offset is the one asked for.
// The worker rounds nothing it was given, so the comparison is exact up to the
// float formatting of the wire.
func offsetEchoed(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) <= 1e-6
}

// firstNonEmpty returns the first argument with any non-space text, trimmed.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
