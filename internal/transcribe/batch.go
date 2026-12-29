// file: internal/transcribe/batch.go
// guid: d4e5f6a7-b8c9-0123-defa-234567890123

package transcribe

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

//go:embed batch_whisper.py
var batchWhisperPy []byte

// localWhisperModel is the openai-whisper model the local uv subprocess loads.
const localWhisperModel = "base.en"

// BatchResult holds the transcript for one book.
type BatchResult struct {
	Text  string
	Error string // non-empty means transcription failed for this item
	// Segments are the timestamped stretches of speech the worker recognised, in
	// seconds from the start of the transcribed clip (for a path job with a
	// Window, from Window.Offset). Only a job that asked for them (PathJob.Window)
	// gets any: the local uv script (batch_whisper.py) does not emit segments,
	// though parseLocalBatchOutput would read them if it did. See
	// SegmentsReported for what nil means.
	Segments []Segment
	// SegmentsReported is true when the worker sent a well-formed segments list.
	// With it, an empty Segments is "no speech recognised"; without it, Segments
	// is nil and nothing is known (an older worker, a job that did not ask, or a
	// list that was malformed, in which case SegmentsProblem says why). Text is
	// valid either way.
	SegmentsReported bool
	// SegmentsProblem is why a segments list the worker sent was discarded; empty
	// when there was none or it was fine. For logs and diagnostics only.
	SegmentsProblem string
	// ClipSeconds is the length of the clip the worker actually transcribed, as
	// it measured the WAV it cut, for a timed path job; 0 when not reported. A
	// window that starts inside a file but runs past its end is cut short, and
	// this is how a caller sees that (ClipSeconds < the Seconds it asked for)
	// rather than reading the end of the file as silence.
	ClipSeconds float64
	// Silences is the answer to a silence probe (PathWindow.Silence), in time
	// order: non-nil and empty for a window with none, nil for every other job.
	Silences []Silence
	// Condemned marks a result the DISPATCHER made, not a worker: this file was
	// the only job in its request on distinct workers and each of them failed on
	// it. It is the strongest evidence the pool can give about a file, so the
	// callers' "do not strike what a failing pool reported" rule does not apply
	// to it.
	Condemned bool
	// Endpoint is the URL of the endpoint whose answer this is, set by the
	// dispatcher, for logs only: it is an internal address and is never stored.
	// For a Condemned verdict it names every endpoint the file was stuck on
	// alone, joined with WorkerSeparator. Empty for a result no worker gave (the
	// local in-process path, a dispatcher deferral).
	Endpoint string
	// Worker is the opaque identity of the MACHINE that gave the answer (see
	// workerid.go): two ports on one box are one worker. The maintenance ops
	// store it with a transcribe_timeout strike, and a file is made permanent
	// only by a strike from a machine that has not struck it before, so one sick
	// machine cannot do it. For a Condemned verdict it names every distinct
	// machine the file was stuck on alone, joined with WorkerSeparator. Empty
	// when no worker gave the result, or the endpoint's /health could not be
	// read (an unknown machine never earns a file another strike).
	Worker string
	// Model is the whisper model the answering worker had loaded, from its
	// /health (or, when the worker's response names one, from the response). The
	// per-file op records it in IntroMeta so a transcript carries what produced
	// it. Empty for a result no worker gave and for a worker whose /health could
	// not be read: absent is "not known", never a default.
	Model string
	// Language is the decode language, when the worker or its response reports
	// one. Neither bundled worker reports it today (both hard-code it), so this
	// stays empty until they do; it is deliberately NOT defaulted here, because a
	// language the code assumed would be stored as if the worker had said it.
	Language string
}

// ProgressFunc is an optional callback invoked after each book finishes
// transcribing on the remote path. done is the number completed so far, total
// the batch size. Callers use it to emit per-book progress — critical so the
// operation watchdog sees liveness during a multi-minute batch instead of
// cancelling it for "no progress". May be nil.
type ProgressFunc func(done, total int)

// TranscribeBatch transcribes multiple WAV files. jobs maps an opaque key to a WAV path.
//
// If WHISPER_REMOTE_URL is set (e.g. "http://192.168.1.x:8000"), jobs are sent
// to the remote faster-whisper server running scripts/whisper_server.py. On any
// failure the warning is logged and the function falls back to the local
// uv/openai-whisper path. onProgress (if non-nil) fires per book on the remote
// path; the local single-subprocess path reports only on completion.
//
// Local path uses torch==2.0.1+cu118 for CC 6.1 GPU support (GTX 1050 Ti).
func TranscribeBatch(ctx context.Context, jobs map[string]string, onProgress ProgressFunc) (map[string]BatchResult, error) {
	return TranscribeBatchOpts(ctx, jobs, BatchOptions{OnProgress: onProgress})
}

// ResultJournal is the durable result cache TranscribeBatchOpts consults
// (implemented by *resultjournal.Journal). Declared here, narrow, so this
// package depends on the two calls it makes rather than on the journal type.
type ResultJournal interface {
	// Lookup returns the journalled result for contentKey; ok=false is a miss.
	Lookup(contentKey string) (result json.RawMessage, ok bool, err error)
	// Complete durably journals result; it must not return before the write
	// is persisted.
	Complete(contentKey, endpoint, model string, result any) error
	// Invalidate durably removes the entries for contentKeys (a missing key is
	// not an error). The transport calls it for the results it journalled during
	// a request that was then found to have been answered by another machine
	// than the one the dispatch sent it to (WorkerSwappedError): they must not be
	// replayed to a later run.
	Invalidate(contentKeys []string) error
}

// BatchOptions are TranscribeBatchOpts' optional inputs.
type BatchOptions struct {
	// OnProgress: see ProgressFunc. May be nil.
	OnProgress ProgressFunc
	// Journal, when non-nil, makes the REMOTE path restart-safe: a job whose
	// clip bytes + endpoint model already have a journalled result is served
	// from it and never sent, and every result an endpoint returns is
	// journalled before progress is reported for it. See endpointJournal.
	// The local uv path ignores it (see TranscribeBatchOpts).
	Journal ResultJournal
	// RefreshJournal skips every journal LOOKUP -- every clip is sent -- while
	// still journalling the fresh results. For runs whose point is to get a
	// different answer for the same audio (retry_silence after VAD/decoder
	// tuning); serving the journal there would defeat the run.
	RefreshJournal bool
	// AvoidWorkers maps a job id to the stored worker value of the file's last
	// counted timeout strike (BatchResult.Worker, possibly several joined with
	// WorkerSeparator). The pool sends such a job to an endpoint on a DIFFERENT
	// machine whenever one is healthy this round, because only another machine's
	// strike can settle the file: priority routing otherwise hands a lone job to
	// the same priority-1 worker every night, and the file is re-sent forever
	// without ever becoming permanent. A preference, not a refusal: with no
	// other machine available the job is sent anyway. Nil when no job carries a
	// strike.
	AvoidWorkers map[string]string
}

// TranscribeBatchOpts is TranscribeBatch with options. The journal applies to
// the remote path only: the local uv subprocess is an OOM-prone last resort
// whose model is hard-coded, returns every result in one shot at the end (so
// there is no partial progress for a journal to save), and is not how
// production transcribes.
func TranscribeBatchOpts(ctx context.Context, jobs map[string]string, opts BatchOptions) (map[string]BatchResult, error) {
	onProgress := opts.OnProgress
	journal := opts.Journal
	if journal != nil && opts.RefreshJournal {
		journal = lookupBypass{journal}
	}
	if len(jobs) == 0 {
		return nil, nil
	}

	// Remote precedence: non-empty whisper_endpoints → multi-endpoint pool;
	// else whisper_remote_url as a one-element pool (functionally identical to
	// the historical direct path); else the local uv path below.
	snap := config.Snapshot()
	if endpoints := poolEndpoints(snap.WhisperEndpoints, snap.WhisperRemoteURL); len(endpoints) > 0 {
		results, err := transcribePool(ctx, endpoints, snap.WhisperRequires, jobs, onProgress, journal, opts.AvoidWorkers)
		if err != nil {
			// Do NOT fall back to the local uv path when remote endpoints are
			// configured. The local subprocess loads the full Whisper model into
			// RAM; at batch sizes of 100–200 books this reliably OOMs the server
			// (signal: killed after 40+ minutes) and produces zero results anyway.
			// Returning the error lets the caller (processTranscribePage) log a
			// warning, skip the page, and advance to the next one — far better
			// than stalling for an hour and triggering the watchdog.
			//
			// 🔴 transcribePool returns a *TransportError (via classifyTransport)
			// ONLY when every endpoint is exhausted — a BATCH-level failure
			// carrying no per-file meaning, so the caller defers the page instead
			// of writing whisper_error to every book in it. Returning a bare
			// error here is what turned the 2026-07-01 outage into ~34,000 false
			// per-book verdicts.
			//
			// The results returned WITH the error are the jobs that settled
			// before the batch failed (transcripts, and condemned
			// transcribe_timeout verdicts). They are valid per-file answers: a
			// caller applies them and then handles the error, because
			// discarding them redoes the work and loses the verdict that a
			// file wedges the decoder.
			return results, err
		}
		return results, nil
	}

	results, err := runLocalUV(ctx, jobs)
	if err != nil {
		return nil, err
	}
	// The local subprocess returns all results at once, so we can only report
	// completion (not per-book). The op def's generous ProgressTimeout covers
	// the silent gap during a local-fallback batch.
	if onProgress != nil {
		onProgress(len(results), len(jobs))
	}
	return results, nil
}

// runLocalUV transcribes jobs (an opaque key to a WAV path) with HEAD's local
// uv/openai-whisper subprocess (batch_whisper.py, model localWhisperModel): it
// loads the model once, decodes every job, and returns one result per key.
// TranscribeBatchOpts runs it when no remote endpoint is configured, and
// LocalRunner runs it for books' whisper_local adapter.
func runLocalUV(ctx context.Context, jobs map[string]string) (map[string]BatchResult, error) {
	// Write jobs JSON to temp file.
	jobsFile, err := os.CreateTemp("", "ao-batch-jobs-*.json")
	if err != nil {
		return nil, fmt.Errorf("transcribe batch: create jobs file: %w", err)
	}
	defer os.Remove(jobsFile.Name())
	if err := json.NewEncoder(jobsFile).Encode(jobs); err != nil {
		jobsFile.Close()
		return nil, fmt.Errorf("transcribe batch: encode jobs: %w", err)
	}
	jobsFile.Close()

	// Write the embedded Python script to a temp file.
	scriptFile, err := os.CreateTemp("", "ao-batch-whisper-*.py")
	if err != nil {
		return nil, fmt.Errorf("transcribe batch: create script: %w", err)
	}
	defer os.Remove(scriptFile.Name())
	if _, err := scriptFile.Write(batchWhisperPy); err != nil {
		scriptFile.Close()
		return nil, fmt.Errorf("transcribe batch: write script: %w", err)
	}
	scriptFile.Close()

	uvBin := resolveUVBin()
	cuda := detectCUDA()

	// Build uv args dynamically from CUDA probe results.
	// --index-strategy unsafe-best-match: required when the PyTorch wheel index
	// also serves a higher version of a pinned dep (e.g. setuptools>=70 on the
	// cu118 index would block setuptools<67 under default first-match strategy).
	uvArgs := []string{
		"run",
		"--python", cuda.PythonVersion,
		"--index-strategy", "unsafe-best-match",
		"--with", "openai-whisper",
		"--with", cuda.TorchPkg,
	}
	for _, dep := range cuda.ExtraDeps {
		uvArgs = append(uvArgs, "--with", dep)
	}
	uvArgs = append(uvArgs, "python", scriptFile.Name(), localWhisperModel, jobsFile.Name())

	cmd := exec.CommandContext(ctx, uvBin, uvArgs...)

	home := os.Getenv("HOME")
	if home == "" {
		home = "/tmp"
	}
	env := append(os.Environ(),
		"UV_CACHE_DIR="+home+"/.uv-cache",
		"UV_PYTHON_INSTALL_DIR="+home+"/.uv-python",
	)
	if cuda.ExtraIndexURL != "" {
		env = append(env, "UV_EXTRA_INDEX_URL="+cuda.ExtraIndexURL)
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if len(errMsg) > 500 {
			errMsg = errMsg[len(errMsg)-500:] // keep tail (most relevant)
		}
		return nil, fmt.Errorf("transcribe batch: uv run: %w: %s", err, errMsg)
	}

	return parseLocalBatchOutput(stdout.Bytes())
}

// parseLocalBatchOutput decodes batch_whisper.py's stdout: one object per job
// key with text, error and (new) segments. The segments stay raw per result, so
// a malformed list costs that result its segments (see decodeSegments), never
// the whole batch.
func parseLocalBatchOutput(out []byte) (map[string]BatchResult, error) {
	var raw map[string]struct {
		Text     string          `json:"text"`
		Error    *string         `json:"error"`
		Segments json.RawMessage `json:"segments"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("transcribe batch: parse output: %w", err)
	}
	results := make(map[string]BatchResult, len(raw))
	for k, v := range raw {
		r := BatchResult{Text: v.Text}
		r.Segments, r.SegmentsReported, r.SegmentsProblem = decodeSegments(v.Segments)
		reconcileSegments(&r)
		if v.Error != nil {
			r.Error = *v.Error
		}
		results[k] = r
	}
	return results, nil
}

// poolEndpoints converts config-layer endpoint declarations into transcribe
// Endpoints, applying the precedence documented at the call site: a non-empty
// whisper_endpoints list wins; otherwise a non-empty whisper_remote_url
// becomes a one-element pool; otherwise nil (caller uses the local path).
// The conversion lives here so internal/config never imports
// internal/transcribe.
func poolEndpoints(cfgEndpoints []config.WhisperEndpoint, singleURL string) []Endpoint {
	if len(cfgEndpoints) > 0 {
		endpoints := make([]Endpoint, 0, len(cfgEndpoints))
		// One URL must occupy at most ONE pool slot. Two entries for the same
		// server would each get their own allocation AND present conflicting
		// in-flight limits for a single shared cap -- see acquireInFlight.
		seen := make(map[string]bool, len(cfgEndpoints))
		for _, e := range cfgEndpoints {
			if e.URL == "" {
				continue
			}
			if seen[e.URL] {
				slog.Warn("transcribe: duplicate whisper endpoint URL ignored", "url", e.URL, "label", e.Label)
				continue
			}
			seen[e.URL] = true
			// An omitted/zero concurrency means ONE in-flight request, not
			// "unlimited". That differs from whisper_max_in_flight, where 0
			// does mean unlimited -- so resolve it here, explicitly, rather
			// than leaving a bare 0 to be interpreted by a clamp three layers
			// down where nobody reading the config would find it.
			conc := max(e.Concurrency, 1)
			endpoints = append(endpoints, Endpoint{
				URL:          e.URL,
				Concurrency:  conc,
				Label:        e.Label,
				Priority:     e.Priority,
				RequireGPU:   e.RequireGPU,
				Capabilities: e.Capabilities,
			})
		}
		if len(endpoints) > 0 {
			return endpoints
		}
	}
	if singleURL != "" {
		return []Endpoint{{URL: singleURL, Concurrency: 1}}
	}
	return nil
}

// resolveUVBin returns the path to a uv binary that is NOT routed through
// snap-confine. Snap packages require cap_dac_override which systemd services
// typically drop. We prefer a non-snap install (e.g. installed via the
// official uv installer to ~/.local/bin/uv) over the snap at /snap/bin/uv.
func resolveUVBin() string {
	// /home/<user>/.local has 700 perms — world-inaccessible to the audiobook
	// service user. /home/<user>/uv is a copy with 755, world-executable.
	// /usr/local/bin/uv would be ideal (requires root to install there).
	candidates := []string{
		"/home/<user>/uv",
		"/usr/local/bin/uv",
		"/opt/uv/bin/uv",
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	// Fall back to PATH lookup; may be the snap version, but is better than
	// nothing (works fine for non-systemd invocations like dev/test).
	if p, err := exec.LookPath("uv"); err == nil {
		return p
	}
	return "uv"
}
