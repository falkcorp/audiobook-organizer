// file: internal/books/aicall/batch.go
// guid: b344f419-d8db-4c39-b0c1-60adb96b2c96

package aicall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/logger"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicaps"
	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/tasks"
)

// The two batch features HEAD runs through aijobs (aicaps.JobTypes): the
// duplicate-pair review and the whole-library author dedup. Here the submit is
// Router.SubmitBatch, which stores the job (with the payload below) before any
// remote call, and the apply is a BatchHandler that core's BatchApplyTask runs
// when the poll finds the batch finished. The payloads carry what HEAD's job
// rows carry, so a handler can rebuild its state days later.

// dedupReviewPayload is a dedup review job's payload (HEAD's, field for field).
type dedupReviewPayload struct {
	Inputs  []aitypes.DedupPairInput `json:"inputs"`
	ByIndex map[int]int64            `json:"by_index"` // pair Index -> DedupCandidate.ID
}

// authorDedupPayload is an author dedup job's payload (HEAD's, field for field).
type authorDedupPayload struct {
	SourceID string                         `json:"source_id"`
	Inputs   []aitypes.AuthorDiscoveryInput `json:"inputs"`
}

// authorDedupCustomID is the one item of an author dedup batch.
const authorDedupCustomID = "author-dedup-full"

// dedupReviewItems are the batch items of a review: one per
// aiprompts.DedupReviewChunk pairs.
func dedupReviewItems(inputs []aitypes.DedupPairInput) ([]ai.BatchItem, error) {
	var items []ai.BatchItem
	for start := 0; start < len(inputs); start += aiprompts.DedupReviewChunk {
		end := min(start+aiprompts.DedupReviewChunk, len(inputs))
		raw, err := json.Marshal(inputs[start:end])
		if err != nil {
			return nil, fmt.Errorf("marshal sub-batch %d: %w", len(items), err)
		}
		items = append(items, ai.BatchItem{
			CustomID: fmt.Sprintf("dedup-review-%d", len(items)),
			Request:  jsonRequest(aiprompts.DedupReviewSystem, text(aiprompts.DedupReviewUser(raw)), aiprompts.DedupReviewMaxTokens),
		})
	}
	return items, nil
}

// SubmitDedupReview submits a duplicate-pair review (books.dedup_review) and
// returns the job ID; the verdicts are applied by DedupReviewHandler when the
// batch finishes. byIndex maps each pair's Index to its candidate ID. An error
// wrapping ai.ErrSubmitUnconfirmed comes with the job ID: the provider may hold
// the batch, so the caller must not resubmit.
func (l *Layer) SubmitDedupReview(ctx context.Context, inputs []aitypes.DedupPairInput, byIndex map[int]int64) (string, error) {
	if len(inputs) == 0 {
		return "", fmt.Errorf("no inputs to review")
	}
	payload, err := json.Marshal(dedupReviewPayload{Inputs: inputs, ByIndex: byIndex})
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	items, err := dedupReviewItems(inputs)
	if err != nil {
		return "", err
	}
	id, err := l.r.SubmitBatch(ctx, l.caps.DedupReview, items, payload)
	return string(id), err
}

// SubmitAuthorDedup submits the whole author list as one author dedup batch
// (books.author_dedup_batch) and returns the job ID. sourceID names the
// submitting run; AuthorDedupHandler hands it to the sink, which is idempotent
// on it.
func (l *Layer) SubmitAuthorDedup(ctx context.Context, sourceID string, inputs []aitypes.AuthorDiscoveryInput) (string, error) {
	if len(inputs) == 0 {
		return "", fmt.Errorf("no inputs provided")
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return "", fmt.Errorf("failed to marshal inputs: %w", err)
	}
	payload, err := json.Marshal(authorDedupPayload{SourceID: sourceID, Inputs: inputs})
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	item := ai.BatchItem{
		CustomID: authorDedupCustomID,
		Request:  jsonRequest(aiprompts.AuthorDedupFullSystem, text(aiprompts.AuthorDiscoveryUser(raw)), aiprompts.AuthorDedupFullMaxTokens),
	}
	id, err := l.r.SubmitBatch(ctx, l.caps.AuthorDedupBatch, []ai.BatchItem{item}, payload)
	return string(id), err
}

// rows decodes each finished row's text into a T, counting the rows that failed
// (a provider row error, no text, or a reply that does not decode). An error
// from the result stream itself is returned: the results could not be read, so
// nothing is applied and the job stays Applying for the next run.
func rows[T any](results iter.Seq2[ai.BatchResult, error]) (ok []T, failed int, err error) {
	for r, rerr := range results {
		if rerr != nil {
			return nil, 0, fmt.Errorf("read batch results: %w", rerr)
		}
		if r.Err != "" || r.Text == nil {
			failed++
			continue
		}
		var v T
		if json.Unmarshal([]byte(r.Text.Text), &v) != nil {
			failed++
			continue
		}
		ok = append(ok, v)
	}
	return ok, failed, nil
}

// DedupReviewHandler applies a finished dedup review through applier. It is
// replay-safe, as BatchHandler requires: ApplyVerdicts touches only candidates
// still pending, and a candidate gone since the submit is skipped. Outcome
// counts are rows: Applied the rows whose verdicts were handed on, Failed the
// rows that carried none.
func DedupReviewHandler(applier DedupVerdictApplier) ai.BatchHandler {
	return func(rc *tasks.RC, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
		return applyDedupReview(logOf(rc), applier, job, results)
	}
}

func applyDedupReview(log *slog.Logger, applier DedupVerdictApplier, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
	if applier == nil {
		return ai.BatchOutcome{}, errors.New("dedup review: no verdict applier")
	}
	var p dedupReviewPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return ai.BatchOutcome{}, fmt.Errorf("dedup review job %s: decode payload: %w", job.ID, err)
	}
	byIndex := make(map[int]database.DedupCandidate, len(p.ByIndex))
	for pair, id := range p.ByIndex {
		if c, ok := applier.LookupCandidate(id); ok {
			byIndex[pair] = c
		}
	}
	got, failed, err := rows[struct {
		Verdicts []aitypes.DedupPairVerdict `json:"verdicts"`
	}](results)
	if err != nil {
		return ai.BatchOutcome{}, err
	}
	var verdicts []aitypes.DedupPairVerdict
	for _, g := range got {
		verdicts = append(verdicts, g.Verdicts...)
	}
	res := applier.ApplyVerdicts(verdicts, byIndex)
	log.Info("dedup review applied", "job", job.ID, "applied", res.Applied, "skipped_stale", res.SkippedStale,
		"advised", res.Advised, "rows_ok", len(got), "rows_failed", failed)
	return ai.BatchOutcome{Applied: len(got), Failed: failed}, nil
}

// AuthorDedupHandler applies a finished author dedup batch through sink. A
// batch with no usable row is an error, never an empty result: recording it
// would put an empty "complete" scan in the review queue and supersede the last
// real one (HEAD's rule), so the job stays Applying and core's attempt cap
// fails it in the end.
func AuthorDedupHandler(sink AuthorDedupResultSink) ai.BatchHandler {
	return func(rc *tasks.RC, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
		return applyAuthorDedup(rc.Context(), logOf(rc), sink, job, results)
	}
}

func applyAuthorDedup(ctx context.Context, log *slog.Logger, sink AuthorDedupResultSink, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
	if sink == nil {
		return ai.BatchOutcome{}, errors.New("author dedup: no result sink")
	}
	var p authorDedupPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return ai.BatchOutcome{}, fmt.Errorf("author dedup job %s: decode payload: %w", job.ID, err)
	}
	got, failed, err := rows[struct {
		Suggestions []aitypes.AuthorDiscoverySuggestion `json:"suggestions"`
	}](results)
	if err != nil {
		return ai.BatchOutcome{}, err
	}
	if len(got) == 0 {
		return ai.BatchOutcome{Failed: failed}, fmt.Errorf("no usable rows in author dedup batch (%d failed)", failed)
	}
	var suggestions []aitypes.AuthorDiscoverySuggestion
	for _, g := range got {
		suggestions = append(suggestions, g.Suggestions...)
	}
	if err := sink(ctx, p.SourceID, suggestions); err != nil {
		return ai.BatchOutcome{Failed: failed}, fmt.Errorf("apply author dedup results: %w", err)
	}
	log.Info("author dedup applied", "job", job.ID, "source", p.SourceID, "suggestions", len(suggestions),
		"rows_ok", len(got), "rows_failed", failed)
	return ai.BatchOutcome{Applied: len(got), Failed: failed}, nil
}

// logOf is the run's logger, or the default one for a nil run.
func logOf(rc *tasks.RC) *slog.Logger {
	if rc == nil {
		return logger.FromContext(context.Background())
	}
	return rc.Log()
}

// BatchDeps is what books' batch apply tasks write through, and the Effects
// each declares (the module's own resources; the flip's wiring names them).
type BatchDeps struct {
	DedupVerdicts      DedupVerdictApplier
	DedupEffects       tasks.Effects
	AuthorDedupSink    AuthorDedupResultSink
	AuthorDedupEffects tasks.Effects
	// ScanSink applies the AI author scan's batch phases: books.author_review
	// (groups) and the scan half of books.author_dedup_batch (full).
	ScanSink    ScanBatchSink
	ScanEffects tasks.Effects
	// EmbedUpsert stores async embeddings (books.embed_text_batch).
	EmbedUpsert  func(database.Embedding) error
	EmbedEffects tasks.Effects
	// DiagnosticsSink keeps a diagnostics analysis's rows (books.diagnostics).
	DiagnosticsSink    DiagnosticsResultSink
	DiagnosticsEffects tasks.Effects
}

// BatchTasks are books' batch apply task definitions, for Registrar.Tasks.
// Building them is also what lets SubmitBatch accept the capabilities: the
// router refuses a submit whose capability has no apply task
// (ai.ErrNoBatchApply). Their kinds are BatchApplyKinds(), and their Manage
// is books' (taskmanage). books.author_dedup_batch has one handler for both
// of its submitters (the whole-library author dedup and an AI scan's full
// phase), told apart by the job's payload; its Effects are the union of both.
func BatchTasks(caps Caps, d BatchDeps) []tasks.Definition {
	manage := taskmanage.Requirement()
	return []tasks.Definition{
		ai.BatchApplyTask(caps.DedupReview, DedupReviewHandler(d.DedupVerdicts), d.DedupEffects, manage),
		ai.BatchApplyTask(caps.AuthorDedupBatch, authorDedupBatchHandler(d.AuthorDedupSink, d.ScanSink),
			unionEffects(d.AuthorDedupEffects, d.ScanEffects), manage),
		ai.BatchApplyTask(caps.AuthorReview, AuthorReviewBatchHandler(d.ScanSink), d.ScanEffects, manage),
		ai.BatchApplyTask(caps.EmbedTextBatch, EmbedBatchHandler(d.EmbedUpsert), d.EmbedEffects, manage),
		ai.BatchApplyTask(caps.Diagnostics, DiagnosticsHandler(d.DiagnosticsSink), d.DiagnosticsEffects, manage),
	}
}

// BatchApplyKinds are the kinds BatchTasks registers, in its order: the
// router's "<module>.ai.batch-apply.<name>" for each batch capability.
func BatchApplyKinds() []tasks.Kind {
	ids := []string{"books.dedup_review", "books.author_dedup_batch", "books.author_review", "books.embed_text_batch", "books.diagnostics"}
	out := make([]tasks.Kind, 0, len(ids))
	for _, id := range ids {
		name := strings.NewReplacer("_", "-").Replace(strings.TrimPrefix(id, aicaps.Module+"."))
		out = append(out, tasks.Kind(aicaps.Module+".ai.batch-apply."+name))
	}
	return out
}

// unionEffects is the Effects of a task that does a's and b's work: b's
// reads and writes added to a. An undeclared side adds nothing; two read-only
// sides stay read-only.
//
// It carries no deletes: neither side it joins (the author dedup and the AI
// scan sinks) deletes, and a delete set needs the owner review tasklint asks
// for on every AlsoDeletes call, which a generic join cannot give. A side that
// declares deletes is a wiring error, refused at registration rather than
// dropped from the declaration.
func unionEffects(a, b tasks.Effects) tasks.Effects {
	if len(a.DeleteSet()) > 0 || len(b.DeleteSet()) > 0 {
		panic("aicall: unionEffects joins effects without deletes; declare a deleting batch task's Effects directly")
	}
	switch {
	case !b.Declared():
		return a
	case !a.Declared():
		return b
	}
	var out tasks.Effects
	if ws := append(a.WriteSet(), b.WriteSet()...); len(ws) > 0 {
		out = tasks.Writes(ws...)
	} else {
		out = tasks.ReadOnly()
	}
	return out.AlsoReads(append(a.ReadSet(), b.ReadSet()...)...)
}

// DedupVerdictApplier applies LLM dedup verdicts back to the candidate store.
// Implemented by *dedup.Engine.
type DedupVerdictApplier interface {
	// ApplyVerdicts persists verdicts and may trigger auto-merges. It must
	// leave alone any candidate that is no longer pending.
	ApplyVerdicts(verdicts []aitypes.DedupPairVerdict, byIndex map[int]database.DedupCandidate) aitypes.ApplyVerdictsResult
	// LookupCandidate reloads a candidate by ID. Returns ok=false if the
	// candidate has since been deleted or purged.
	LookupCandidate(id int64) (database.DedupCandidate, bool)
}

// AuthorDedupResultSink applies one completed author dedup batch. sourceID
// is the caller's correlation ID from SubmitAuthorDedup (the AI scan ID).
type AuthorDedupResultSink func(ctx context.Context, sourceID string, suggestions []aitypes.AuthorDiscoverySuggestion) error
