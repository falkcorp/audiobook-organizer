// file: internal/server/diagnostics_ai_ops.go
// guid: 5c8f2a91-3d6e-4b07-9e14-8a2f7c0d3b56

// diagnostics_ai_ops registers the diagnostics.ai-analyze OperationDef, which
// replaces the bare goroutine in handlers.SubmitAI that used to mint a legacy
// operation row and drive its status by hand.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// Batch polling cadence, matching maintenance/dedup_ops.go: OpenAI batches are
// allowed up to 24h, so a shorter budget would abandon a run that is still
// healthy.
const (
	diagAIPollInterval = 5 * time.Minute
	diagAIMaxPolls     = 288 // 24h / 5min
	// diagAICancelTimeout bounds the CancelBatch call a final stop makes.
	diagAICancelTimeout = 30 * time.Second
)

// diagAIRunWillResume reports a run context ended by a restart, after which
// the run resumes from its checkpoint: process shutdown (HEAD's registry and
// the kernel both cancel with lifecycle.ErrShutdown, re-exported as
// tasks.ErrShutdown) or the kernel's quiesce. An operator cancel, a timeout
// and the watchdog end the run for good.
func diagAIRunWillResume(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, tasks.ErrShutdown) || errors.Is(cause, tasks.ErrQuiesced)
}

// diagnosticsAIStore is the read the analysis makes: every book, as the
// diagnostics export collects them.
type diagnosticsAIStore interface {
	CollectDiagnosticsBooks() ([]database.BookCore, error)
}

// diagnosticsAIEnv is what the shared core takes from its shell (rules R2, R10).
// The run writes no library row: it submits to the OpenAI batch API and returns
// the batch's results, so it has a Store and no Writer.
type diagnosticsAIEnv struct {
	t7Env
	Store diagnosticsAIStore
	// Batch resolves the batch API (diagnosticsAIBatchFor).
	Batch func() (diagnosticsAIBatchAPI, error)
}

// diagnosticsAIBatchAPI is what the run calls: books' AI layer submits the
// books.diagnostics batch and reads its job's state, and the result sink
// (diagnosticsResultKV) serves the rows its apply task kept.
// diagnosticsAIBatchFor and diagAIPollEvery are the seams a test replaces to
// drive a run against a fake batch API without waiting five minutes a poll.
type diagnosticsAIBatchAPI interface {
	SubmitDiagnostics(ctx context.Context, reqs []aicall.DiagnosticsRequest) (string, error)
	// BatchStatus is "completed", "failed", "cancelled" or "in_progress".
	BatchStatus(ctx context.Context, jobID string) (string, error)
	CancelBatch(ctx context.Context, jobID string) error
	// Results are the rows the job's apply kept; ok is false until it ran.
	Results(ctx context.Context, jobID string) (rows []aitypes.BatchRawResult, ok bool, err error)
}

// layerDiagnosticsBatch is diagnosticsAIBatchAPI over books' AI layer and the
// result rows its books.diagnostics apply task keeps in the store's raw KV.
type layerDiagnosticsBatch struct {
	*aicall.Layer
	kv diagnosticsResultKV
}

func (b layerDiagnosticsBatch) Results(_ context.Context, jobID string) ([]aitypes.BatchRawResult, bool, error) {
	return b.kv.load(jobID)
}

// diagnosticsAIBatchFor resolves the run's batch API from the server.
var diagnosticsAIBatchFor = func(s *Server) (diagnosticsAIBatchAPI, error) {
	// Fail loudly instead of the old nil-parser branch, which marked the
	// operation completed with a "pending-<opID>" batch id and no results — a
	// run that reported success having submitted nothing.
	l := s.aiLayer()
	if l == nil || !l.IsEnabled() {
		return nil, fmt.Errorf("diagnostics.ai-analyze: AI batch submission is not enabled")
	}
	kv, err := s.diagnosticsResultKV()
	if err != nil {
		return nil, err
	}
	return layerDiagnosticsBatch{Layer: l, kv: kv}, nil
}

var diagAIPollEvery = diagAIPollInterval

// diagnosticsResultKeyPrefix keys a diagnostics job's kept rows in the store's
// raw KV space, under the aijournal: root its siblings share.
const diagnosticsResultKeyPrefix = "aijournal:diag:"

// diagnosticsResultKV keeps a books.diagnostics job's rows until the run that
// submitted it reads them.
type diagnosticsResultKV struct{ kv database.RawKVStore }

func (s *Server) diagnosticsResultKV() (diagnosticsResultKV, error) {
	kv, ok := database.AsCapability[database.RawKVStore](s.Ops())
	if !ok {
		return diagnosticsResultKV{}, fmt.Errorf("diagnostics.ai-analyze: the store keeps no raw KV for batch results")
	}
	return diagnosticsResultKV{kv: kv}, nil
}

// store is the books.diagnostics apply task's sink (aicall.DiagnosticsResultSink).
func (d diagnosticsResultKV) store(_ context.Context, jobID string, rows []aitypes.BatchRawResult) error {
	raw, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return d.kv.SetRaw(diagnosticsResultKeyPrefix+jobID, raw)
}

func (d diagnosticsResultKV) load(jobID string) ([]aitypes.BatchRawResult, bool, error) {
	raw, err := d.kv.GetRaw(diagnosticsResultKeyPrefix + jobID)
	if err != nil || raw == nil {
		return nil, false, nil //nolint:nilerr // not kept yet: the apply has not run
	}
	var rows []aitypes.BatchRawResult
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, false, fmt.Errorf("decode diagnostics results of %s: %w", jobID, err)
	}
	return rows, true, nil
}

// DiagnosticsResultSink is the books.diagnostics apply task's sink: the rows
// land in the store's raw KV for the run polling the job. An error when the
// store keeps no raw KV, so the apply is retried rather than dropping them.
func (s *Server) DiagnosticsResultSink() aicall.DiagnosticsResultSink {
	return func(ctx context.Context, jobID string, rows []aitypes.BatchRawResult) error {
		kv, err := s.diagnosticsResultKV()
		if err != nil {
			return err
		}
		return kv.store(ctx, jobID, rows)
	}
}

// diagnosticsAICore is the body of the op, shared by HEAD's shell and the native
// kind. It returns the result payload GetAIResults and ApplySuggestions read
// back, and hands it to env.SetResult where the shell has one, at the point HEAD
// stored it.
func diagnosticsAICore(ctx context.Context, p handlers.DiagnosticsAIOpParams, env diagnosticsAIEnv) (map[string]any, error) {
	if p.Category == "" {
		p.Category = "general"
	}

	parser, err := env.Batch()
	if err != nil {
		return nil, err
	}

	batchID, requestCount := p.BatchID, p.RequestCount
	if batchID != "" {
		// A run resumed after a restart: the batch it submitted before the
		// restart is still running (and billed) at OpenAI. Poll it; uploading
		// again would pay for a second batch and orphan the first one's results.
		env.Log(slog.LevelInfo, fmt.Sprintf("Resuming: polling batch %s (%d request(s)) submitted before the restart", batchID, requestCount))
	} else {
		if batchID, requestCount, err = diagnosticsAISubmit(ctx, p, env, parser); err != nil {
			return nil, err
		}
	}
	env.progress(80, 100, fmt.Sprintf("Batch %s submitted, awaiting completion", batchID))

	// stop ends the run once its context is done. A restart (process shutdown,
	// or the kernel's quiesce) leaves the batch running: the resumed run polls
	// it from the checkpoint. Any other end (an operator cancel, the watchdog
	// failing a stuck run) is final, and the batch keeps costing money on
	// OpenAI's side if it is left running after the run is gone, so it is
	// cancelled, best effort, on a context that is not already dead.
	stop := func() error {
		if diagAIRunWillResume(ctx) {
			env.Log(slog.LevelInfo, fmt.Sprintf("Stopping for a restart; batch %s keeps running and the resumed run polls it", batchID))
			return ctx.Err()
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diagAICancelTimeout)
		defer cancel()
		if cErr := parser.CancelBatch(cctx, batchID); cErr != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Could not cancel batch %s: %v", batchID, cErr))
		}
		return fmt.Errorf("cancelled")
	}

	for i := range diagAIMaxPolls {
		if ctx.Err() != nil || (env.Canceled != nil && env.Canceled()) {
			return nil, stop()
		}
		select {
		case <-ctx.Done():
			return nil, stop()
		case <-time.After(diagAIPollEvery):
		}

		status, sErr := parser.BatchStatus(ctx, batchID)
		if sErr != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Poll error: %v", sErr))
			continue
		}

		// Creep 80 -> 99 across the poll budget so a long batch still
		// shows movement; the watchdog needs a report each interval
		// regardless of whether the status changed.
		env.progress(80+(i*19/diagAIMaxPolls), 100,
			fmt.Sprintf("Batch %s: %s (poll %d/%d)", batchID, status, i+1, diagAIMaxPolls))

		switch status {
		case "completed":
			rawResults, ok, dErr := parser.Results(ctx, batchID)
			if dErr != nil {
				return nil, fmt.Errorf("read diagnostics results: %w", dErr)
			}
			if !ok {
				return nil, fmt.Errorf("batch %s completed but its results were not kept", batchID)
			}
			// The payload shape GetAIResults and ApplySuggestions read
			// back. It lands on this run's own v2 row; the result route
			// became two-keyspace aware in #2771, which is what makes it
			// readable at all.
			result := map[string]any{
				"batch_id":      batchID,
				"request_count": requestCount,
				"raw_responses": rawResults,
			}
			if env.SetResult != nil {
				if err := env.SetResult(result); err != nil {
					return nil, fmt.Errorf("persist diagnostics results: %w", err)
				}
			}
			env.progress(100, 100, fmt.Sprintf("Batch complete: %d response(s)", len(rawResults)))
			return result, nil

		case "failed", "cancelled":
			return nil, fmt.Errorf("batch %s: %s", batchID, status)
		}
	}
	return nil, fmt.Errorf("batch %s timed out after 24h", batchID)
}

// diagnosticsAISubmit builds the batch from every book, uploads it and creates
// the batch, then checkpoints the batch id with the run's params before
// anything else can happen, so a restart from here on polls this batch instead
// of submitting another.
func diagnosticsAISubmit(ctx context.Context, p handlers.DiagnosticsAIOpParams, env diagnosticsAIEnv, parser diagnosticsAIBatchAPI) (string, int, error) {
	env.progress(10, 100, "Generating export data")
	allBooks, err := env.Store.CollectDiagnosticsBooks()
	if err != nil {
		return "", 0, fmt.Errorf("collect books: %w", err)
	}
	slimBooks := make([]diagnostics.SlimBook, len(allBooks))
	for i, b := range allBooks {
		slimBooks[i] = diagnostics.ToSlimBook(b)
	}

	env.progress(50, 100, "Building batch requests")
	built, err := diagnostics.BuildBatchRequests(p.Category, p.Description, slimBooks, nil, nil, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build batch requests: %w", err)
	}
	requestCount := len(built)
	temp := diagnostics.BatchTemperature
	reqs := make([]aicall.DiagnosticsRequest, 0, len(built))
	for _, r := range built {
		reqs = append(reqs, aicall.DiagnosticsRequest{CustomID: r.CustomID, System: r.System, User: r.User,
			MaxTokens: diagnostics.BatchMaxTokens, Temperature: &temp})
	}

	env.progress(70, 100, "Submitting the AI batch")
	batchID, err := parser.SubmitDiagnostics(ctx, reqs)
	switch {
	case err != nil && batchID != "" && errors.Is(err, coreai.ErrSubmitUnconfirmed):
		// The router stored the job before its remote call and its poll
		// settles it: poll it rather than paying for a second batch.
		env.Log(slog.LevelWarn, fmt.Sprintf("Batch %s submit unconfirmed; polling it: %v", batchID, err))
	case err != nil:
		return "", 0, fmt.Errorf("submit batch: %w", err)
	}
	// The checkpoint is the params with the batch filled in: HEAD's resume
	// merges it into the row's params, the native shell overlays it on them.
	// A failed save is logged, not fatal: the batch is already paid for, and
	// polling it to completion is worth more than the restart it guards.
	if env.Checkpoint != nil {
		ck := p
		ck.BatchID, ck.RequestCount = batchID, requestCount
		if err := env.Checkpoint(ck); err != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Could not checkpoint batch %s; a restart before it completes would submit it again: %v", batchID, err))
		}
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("Batch %s submitted with %d request(s) — polling for completion", batchID, requestCount))
	return batchID, requestCount, nil
}

// headDiagnosticsAIStore is HEAD's read: the server's diagnostics service, or one
// built over the store when the server has none, as HEAD's body built it.
type headDiagnosticsAIStore struct{ s *Server }

func (h headDiagnosticsAIStore) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	return h.s.diagnosticsServiceOrNew().CollectAllBooks()
}

// diagnosticsAIDef is HEAD's definition. Its Run is the v2 shell.
//
// The run polls its own batch to completion rather than handing that job to
// BatchPoller. That is not a style choice: BatchPoller's completion path found
// its operation by listing the 100 most recent legacy rows and matching batch_id
// inside result_data, so an op belonging to a batch that took long enough to
// scroll out of that window had its results dropped with only an info log. The
// two sibling batch producers (maintenance/dedup_ops.go and aiscan/pipeline.go)
// already poll their own batches; this makes all three consistent and lets the
// scan be deleted.
func (s *Server) diagnosticsAIDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              handlers.DiagnosticsAIDefID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "diagnostics",
		DisplayName:     "AI Diagnostics Analysis",
		Description:     "Submits a diagnostics export as an AI batch and collects the analysis.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Isolate:         false,
		// A batch may legitimately run for 24h, so the op has to outlive it.
		Timeout: 25 * time.Hour,
		// Set explicitly for the reason recorded on diagnostics.export: the
		// watchdog's default is 5 minutes, which silently overrides a longer
		// Timeout. The poll loop below reports once per interval, so three
		// consecutive missed polls is the real "this run is wedged" signal.
		ProgressTimeout: 3 * diagAIPollInterval,
		// Resume in place after a restart: the run checkpoints its batch id
		// the moment OpenAI accepts the batch, the registry merges it into the
		// params, and the resumed run polls that batch instead of paying for a
		// second one and orphaning the first one's results. A run killed
		// before the batch existed has no checkpoint and starts over, which
		// submits nothing twice.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: handlers.DiagnosticsAIDefID,
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapNetworkOpenAI},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p handlers.DiagnosticsAIOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("diagnostics.ai-analyze: decode params: %w", err)
				}
			}
			env := diagnosticsAIEnv{t7Env: t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter), Store: headDiagnosticsAIStore{s: s},
				Batch: func() (diagnosticsAIBatchAPI, error) { return diagnosticsAIBatchFor(s) }}
			_, err := diagnosticsAICore(ctx, p, env)
			return err
		},
	}
}

// RegisterDiagnosticsAIOp registers the "diagnostics.ai-analyze" v2 OperationDef.
func (s *Server) RegisterDiagnosticsAIOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.diagnosticsAIDef())
}

// diagnosticsAINative is the native books.diagnostics.ai-analyze kind. It reads
// the library and submits to the OpenAI batch API; it writes no store row, so it
// is declared ReadOnly. It returns the result HEAD stored with ReporterSetResult.
// A resumed run reads back the batch id it checkpointed and polls that batch
// (ResumeContinue) rather than submitting a second paid one.
func (s *Server) diagnosticsAINative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(handlers.DiagnosticsAIDefID)
	c := t7Common(s.diagnosticsAIDef(), sched)
	c.Resume = t7Resume(opsregistry.ResumeRestart, true)
	c.Effects = tasks.ReadOnly()
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, map[string]any]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (map[string]any, error) {
			p, err := t7DecodeNative[handlers.DiagnosticsAIOpParams](kind, raw)
			if err != nil {
				return nil, err
			}
			var ck handlers.DiagnosticsAIOpParams
			if ok, err := rc.Restore(&ck); err != nil {
				return nil, fmt.Errorf("%s: restore checkpoint: %w", kind, err)
			} else if ok && ck.BatchID != "" {
				p = ck
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return nil, err
			}
			return diagnosticsAICore(rc.Context(), p, diagnosticsAIEnv{t7Env: t7NativeEnv(rc), Store: deps.Store,
				Batch: func() (diagnosticsAIBatchAPI, error) { return diagnosticsAIBatchFor(s) }})
		},
	})
}
