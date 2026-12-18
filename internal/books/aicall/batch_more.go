// file: internal/books/aicall/batch_more.go
// guid: 311a2181-78fd-40ea-8391-0a62c5aaf276

package aicall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/tasks"
)

// The batch features HEAD ran outside aijobs, on its own OpenAI batch poller
// (internal/server/batch_poller.go): the AI author scan's two batch phases
// (aiscan's groups_scan and full_scan), the async book embedding (embed_async)
// and the diagnostics analysis. Each is now a Router.SubmitBatch whose results
// a BatchHandler applies, and the job's payload names what the results belong
// to, so the apply needs no lookup by provider batch ID.

// payloadKindScan marks an author dedup or author review job submitted by an
// AI author scan phase. An author dedup job without a kind is the
// whole-library author dedup (HEAD's author_dedup_full, M6-imported jobs
// included).
const payloadKindScan = "scan"

// ScanBatchOwner names the AI scan phase a batch belongs to. Nonce is the
// scan's creation time, so a reused scan ID never matches an older batch.
type ScanBatchOwner struct {
	ScanID int    `json:"scan_id"`
	Phase  string `json:"phase"`
	Nonce  string `json:"nonce"`
}

// scanPayload is the payload of an AI scan phase's batch job.
type scanPayload struct {
	Kind  string         `json:"kind"`
	Owner ScanBatchOwner `json:"owner"`
}

// ScanBatchSink applies a finished AI scan batch to its phase (aiscan's
// PipelineManager). It must be replay-safe: a second call for a phase that is
// no longer waiting for its batch does nothing and returns nil.
type ScanBatchSink interface {
	ApplyGroupsBatch(ctx context.Context, owner ScanBatchOwner, jobID string, suggestions []aitypes.AuthorDedupSuggestion) error
	ApplyFullBatch(ctx context.Context, owner ScanBatchOwner, jobID string, suggestions []aitypes.AuthorDiscoverySuggestion) error
}

// SubmitScanGroupsReview submits an AI scan's groups phase as one batch
// (books.author_review, batch mode) and returns the job ID. A job ID returned
// with an error wrapping ai.ErrSubmitUnconfirmed is a job the router's poll
// reconciles: the caller records it and does not resubmit.
func (l *Layer) SubmitScanGroupsReview(ctx context.Context, owner ScanBatchOwner, groups []aitypes.AuthorDedupInput) (string, error) {
	if len(groups) == 0 {
		return "", errors.New("no groups provided")
	}
	raw, err := json.Marshal(groups)
	if err != nil {
		return "", fmt.Errorf("failed to marshal groups: %w", err)
	}
	item := ai.BatchItem{
		CustomID: "author-dedup-groups",
		Request: jsonRequest(aiprompts.AuthorReviewGroupsBatchSystem, text(aiprompts.AuthorReviewGroupsBatchUser(raw)),
			aiprompts.AuthorReviewGroupsBatchMaxTokens),
	}
	return l.submitScan(ctx, l.caps.AuthorReview, owner, item)
}

// SubmitScanDiscovery submits an AI scan's full phase as one batch
// (books.author_dedup_batch) and returns the job ID, as SubmitScanGroupsReview.
func (l *Layer) SubmitScanDiscovery(ctx context.Context, owner ScanBatchOwner, inputs []aitypes.AuthorDiscoveryInput) (string, error) {
	if len(inputs) == 0 {
		return "", errors.New("no inputs provided")
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return "", fmt.Errorf("failed to marshal inputs: %w", err)
	}
	item := ai.BatchItem{
		CustomID: authorDedupCustomID,
		Request:  jsonRequest(aiprompts.AuthorDedupFullSystem, text(aiprompts.AuthorDiscoveryUser(raw)), aiprompts.AuthorDedupFullMaxTokens),
	}
	return l.submitScan(ctx, l.caps.AuthorDedupBatch, owner, item)
}

func (l *Layer) submitScan(ctx context.Context, c ai.Capability, owner ScanBatchOwner, item ai.BatchItem) (string, error) {
	payload, err := json.Marshal(scanPayload{Kind: payloadKindScan, Owner: owner})
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	id, err := l.r.SubmitBatch(ctx, c, []ai.BatchItem{item}, payload)
	return string(id), err
}

// BatchStatus is a batch job's state in the words HEAD's batch callers used:
// "completed", "failed", "cancelled", or "in_progress" while it is open. A job
// the router does not know (one submitted to OpenAI directly before the flip)
// reads "failed".
func (l *Layer) BatchStatus(ctx context.Context, jobID string) (string, error) {
	j, err := l.r.BatchJob(ctx, ai.BatchJobID(jobID))
	if errors.Is(err, ai.ErrJobNotFound) {
		return "failed", nil
	}
	if err != nil {
		return "", err
	}
	switch j.State {
	case ai.JobCompleted:
		return "completed", nil
	case ai.JobFailed:
		return "failed", nil
	case ai.JobCanceled:
		return "cancelled", nil
	default:
		return "in_progress", nil
	}
}

// CancelBatch cancels a batch job (best effort at the provider).
func (l *Layer) CancelBatch(ctx context.Context, jobID string) error {
	return l.r.CancelBatch(ctx, ai.BatchJobID(jobID))
}

// AuthorReviewBatchHandler applies a finished AI scan groups batch through sink.
func AuthorReviewBatchHandler(sink ScanBatchSink) ai.BatchHandler {
	return func(rc *tasks.RC, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
		if sink == nil {
			return ai.BatchOutcome{}, errors.New("author review batch: no scan sink")
		}
		var p scanPayload
		if err := json.Unmarshal(job.Payload, &p); err != nil || p.Kind != payloadKindScan {
			return ai.BatchOutcome{}, fmt.Errorf("author review job %s: payload is not a scan phase's (%v)", job.ID, err)
		}
		got, failed, err := rows[struct {
			Suggestions []aitypes.AuthorDedupSuggestion `json:"suggestions"`
		}](results)
		if err != nil {
			return ai.BatchOutcome{}, err
		}
		var suggestions []aitypes.AuthorDedupSuggestion
		for _, g := range got {
			suggestions = append(suggestions, g.Suggestions...)
		}
		if err := sink.ApplyGroupsBatch(rc.Context(), p.Owner, string(job.ID), suggestions); err != nil {
			return ai.BatchOutcome{Failed: failed}, err
		}
		return ai.BatchOutcome{Applied: len(got), Failed: failed}, nil
	}
}

// authorDedupBatchHandler is books.author_dedup_batch's one handler: an AI
// scan's full phase (payload kind "scan") goes to scans, the whole-library
// author dedup to sink.
func authorDedupBatchHandler(sink AuthorDedupResultSink, scans ScanBatchSink) ai.BatchHandler {
	full := AuthorDedupHandler(sink)
	return func(rc *tasks.RC, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
		var p scanPayload
		if json.Unmarshal(job.Payload, &p) != nil || p.Kind != payloadKindScan {
			return full(rc, job, results)
		}
		if scans == nil {
			return ai.BatchOutcome{}, errors.New("author dedup batch: no scan sink")
		}
		got, failed, err := rows[struct {
			Suggestions []aitypes.AuthorDiscoverySuggestion `json:"suggestions"`
		}](results)
		if err != nil {
			return ai.BatchOutcome{}, err
		}
		var suggestions []aitypes.AuthorDiscoverySuggestion
		for _, g := range got {
			suggestions = append(suggestions, g.Suggestions...)
		}
		if err := scans.ApplyFullBatch(rc.Context(), p.Owner, string(job.ID), suggestions); err != nil {
			return ai.BatchOutcome{Failed: failed}, err
		}
		return ai.BatchOutcome{Applied: len(got), Failed: failed}, nil
	}
}

// embedBatchPayload is an async embedding job's payload: the pinned model the
// vectors are stored under, and each book's text hash so a stored vector
// carries the hash its text had (HEAD stored none, so every async vector was
// re-embedded by the next sync pass).
type embedBatchPayload struct {
	Model  string            `json:"model"`
	Hashes map[string]string `json:"hashes"` // book ID -> aitypes.TextHash of its text
}

// embedCustomIDPrefix prefixes a book's ID in an async embedding row (HEAD's).
const embedCustomIDPrefix = "book-"

// SubmitEmbedBatch submits books' texts for async embedding on model
// (books.embed_text_batch, pinned to model) and returns the job ID; the
// vectors are stored by EmbedBatchHandler when the batch finishes.
func (l *Layer) SubmitEmbedBatch(ctx context.Context, model string, items []aitypes.EmbedBatchItem) (string, error) {
	if len(items) == 0 {
		return "", errors.New("no items to embed")
	}
	if model == "" {
		return "", errors.New("async embedding needs a model")
	}
	p := embedBatchPayload{Model: model, Hashes: make(map[string]string, len(items))}
	batch := make([]ai.BatchItem, 0, len(items))
	for _, it := range items {
		p.Hashes[it.BookID] = aitypes.TextHash(it.Text)
		batch = append(batch, ai.EmbedItem(embedCustomIDPrefix+it.BookID, ai.EmbedRequest{Inputs: []string{it.Text}, User: userEmbeddings}))
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("marshal payload: %w", err)
	}
	id, err := l.r.SubmitBatch(ctx, l.caps.EmbedTextBatch, batch, payload, ai.WithPinnedModel(model))
	return string(id), err
}

// EmbedBatchHandler stores a finished async embedding batch's vectors through
// upsert. Replay-safe: an upsert overwrites the book's row with the same
// vector. A failed upsert fails the run, so the job is applied again.
func EmbedBatchHandler(upsert func(database.Embedding) error) ai.BatchHandler {
	return func(rc *tasks.RC, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
		if upsert == nil {
			return ai.BatchOutcome{}, errors.New("embed batch: no embedding store")
		}
		var p embedBatchPayload
		if err := json.Unmarshal(job.Payload, &p); err != nil {
			return ai.BatchOutcome{}, fmt.Errorf("embed batch job %s: decode payload: %w", job.ID, err)
		}
		var out ai.BatchOutcome
		var firstErr error
		for r, rerr := range results {
			if rerr != nil {
				return ai.BatchOutcome{}, fmt.Errorf("read batch results: %w", rerr)
			}
			bookID, ok := strings.CutPrefix(r.CustomID, embedCustomIDPrefix)
			if !ok || r.Err != "" || r.Embed == nil || len(r.Embed.Vectors) == 0 {
				out.Failed++
				continue
			}
			if err := upsert(database.Embedding{EntityType: "book", EntityID: bookID, Vector: r.Embed.Vectors[0],
				Model: p.Model, TextHash: p.Hashes[bookID]}); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("book %s: %w", bookID, err)
			}
			out.Applied++
		}
		if firstErr != nil {
			return out, fmt.Errorf("embed batch job %s: %w", job.ID, firstErr)
		}
		logOf(rc).Info("async embeddings stored", "job", job.ID, "stored", out.Applied, "rows_failed", out.Failed)
		return out, nil
	}
}

// DiagnosticsRequest is one request of a diagnostics analysis batch.
type DiagnosticsRequest struct {
	CustomID    string
	System      string
	User        string
	MaxTokens   int
	Temperature *float64
}

// SubmitDiagnostics submits a diagnostics analysis (books.diagnostics) and
// returns the job ID; DiagnosticsHandler hands the rows to its sink.
func (l *Layer) SubmitDiagnostics(ctx context.Context, reqs []DiagnosticsRequest) (string, error) {
	if len(reqs) == 0 {
		return "", errors.New("no diagnostics requests")
	}
	items := make([]ai.BatchItem, 0, len(reqs))
	for _, r := range reqs {
		items = append(items, ai.BatchItem{CustomID: r.CustomID, Request: ai.TextRequest{
			System:          r.System,
			Messages:        []ai.Message{{Role: ai.RoleUser, Parts: text(r.User)}},
			MaxOutputTokens: r.MaxTokens,
			Temperature:     r.Temperature,
		}})
	}
	id, err := l.r.SubmitBatch(ctx, l.caps.Diagnostics, items, []byte("{}"))
	return string(id), err
}

// DiagnosticsResultSink keeps a finished diagnostics batch's rows for the run
// that submitted it, under its job ID. Replay-safe: a second call overwrites.
type DiagnosticsResultSink func(ctx context.Context, jobID string, rows []aitypes.BatchRawResult) error

// DiagnosticsHandler hands a finished diagnostics batch's rows to sink.
func DiagnosticsHandler(sink DiagnosticsResultSink) ai.BatchHandler {
	return func(rc *tasks.RC, job ai.BatchJob, results iter.Seq2[ai.BatchResult, error]) (ai.BatchOutcome, error) {
		if sink == nil {
			return ai.BatchOutcome{}, errors.New("diagnostics batch: no result sink")
		}
		var out ai.BatchOutcome
		var rowsOut []aitypes.BatchRawResult
		for r, rerr := range results {
			if rerr != nil {
				return ai.BatchOutcome{}, fmt.Errorf("read batch results: %w", rerr)
			}
			row := aitypes.BatchRawResult{CustomID: r.CustomID, Error: r.Err}
			if r.Text != nil {
				row.Content = r.Text.Text
			}
			if row.Error != "" || r.Text == nil {
				out.Failed++
			} else {
				out.Applied++
			}
			rowsOut = append(rowsOut, row)
		}
		if err := sink(rc.Context(), string(job.ID), rowsOut); err != nil {
			return ai.BatchOutcome{}, fmt.Errorf("diagnostics job %s: keep results: %w", job.ID, err)
		}
		return out, nil
	}
}

// DedupReviewInFlight is the set of candidate IDs an unsettled dedup review
// job already carries (HEAD's DedupReviewInFlightCandidates): a re-run must
// not pay for a second review of them.
func (l *Layer) DedupReviewInFlight(ctx context.Context) (map[int64]bool, error) {
	jobs, err := l.r.OpenBatchJobs(ctx, l.caps.DedupReview)
	if err != nil {
		return nil, err
	}
	held := map[int64]bool{}
	for _, j := range jobs {
		var p dedupReviewPayload
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			return nil, fmt.Errorf("dedup review job %s: decode payload: %w", j.ID, err)
		}
		for _, id := range p.ByIndex {
			held[id] = true
		}
	}
	return held, nil
}

// FindScanBatch finds the unsettled batch job an AI scan phase submitted, by
// the owner its payload carries: what lets a phase whose submit outcome was
// lost (a crash between the submit and recording its ID) re-attach instead of
// paying for a second batch. A job already applied is not open, and its
// handler has completed the phase from the payload.
func (l *Layer) FindScanBatch(ctx context.Context, owner ScanBatchOwner) (string, bool, error) {
	for _, c := range []ai.Capability{l.caps.AuthorReview, l.caps.AuthorDedupBatch} {
		jobs, err := l.r.OpenBatchJobs(ctx, c)
		if err != nil {
			return "", false, err
		}
		for _, j := range jobs {
			var p scanPayload
			if json.Unmarshal(j.Payload, &p) == nil && p.Kind == payloadKindScan && p.Owner == owner {
				return string(j.ID), true, nil
			}
		}
	}
	return "", false, nil
}

// AuthorDedupInFlight returns the ID of an unsettled library-wide author
// dedup job (books.author_dedup_batch submitted by SubmitAuthorDedup, not an
// AI scan's), or "" when none is open. An open job is running at the
// provider or applying, so its suggestions are still coming: another
// submission would only pay for a second copy.
func (l *Layer) AuthorDedupInFlight(ctx context.Context) (string, error) {
	jobs, err := l.r.OpenBatchJobs(ctx, l.caps.AuthorDedupBatch)
	if err != nil {
		return "", err
	}
	for _, j := range jobs {
		var p scanPayload
		if json.Unmarshal(j.Payload, &p) == nil && p.Kind == payloadKindScan {
			continue
		}
		return string(j.ID), nil
	}
	return "", nil
}
