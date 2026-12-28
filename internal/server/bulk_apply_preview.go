// file: internal/server/bulk_apply_preview.go
// guid: 6a2e9c15-4f70-4b3d-8e21-d5c7a0f9b384
//
// The bulk-apply DRY RUN: "metadata.bulk-apply-preview".
//
// For every book in scope it reports what a bulk apply would do — the
// candidate it would take, the certainty gate's verdict (internal/applygate),
// the per-field changes after locked fields are stripped, and whether the
// file sequel would rename and to where — WITHOUT applying anything.
//
// READ-ONLY. It writes no book, author, series, tag, file, field state,
// change history or metadata cache. The single thing it writes is its own
// report: one OperationResult row per book under the preview op's id. Those
// rows are op bookkeeping, not library state, and the dry-run test's
// fail-on-write store exempts nothing else. GET /api/v1/operations/:id/results
// serves the rows (bulk_apply_preview_report.go); the finished operation's
// message carries the summary.
//
// The decision it reports comes from planCachedApply / planOpResultApply, the
// same functions the real applies call, so the preview cannot disagree with
// the apply about which candidate is taken or whether the gate lets it through.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const bulkApplyPreviewOpID = "metadata.bulk-apply-preview"

// What the retired POST and GET /metadata/bulk-apply-preview stubs name.
const (
	bulkApplyPreviewGone       = `POST /api/core/v1/tasks/definitions/books.metadata.bulk-apply-preview/runs {"mode":"preview","params":{...}} (or POST /api/v1/metadata/batch-apply-candidates / POST /api/v1/audiobooks/metadata/batch-apply-cached, which are dry runs unless the body sends dry_run:false)`
	bulkApplyPreviewReportGone = "GET /api/v1/operations/:id/results (the per-book report; the finished operation's message carries the summary)"
)

// Preview verdicts.
const (
	previewVerdictApply   = "apply"   // the gate passes: a real apply would write this
	previewVerdictBlocked = "blocked" // the gate (or policy) refuses: manual review
	previewVerdictSkipped = "skipped" // nothing to apply (no candidate, book gone, ...)
)

// Preview candidate sources.
const (
	previewSourceCache     = "cache"             // metadata.batch-apply-cached
	previewSourceOpResults = "operation_results" // /metadata/batch-apply-candidates
)

// bulkApplyPreviewParams is the op's params.
type bulkApplyPreviewParams struct {
	BookIDs []string `json:"book_ids,omitempty"`
	// AllCached previews every book that has cached candidates instead of a
	// list. Cache source only. Applied books keep their candidates, so they
	// are in that set; their rows say skipped / already_applied, which is
	// what the apply does with them.
	AllCached bool `json:"all_cached,omitempty"`
	// Source is previewSourceCache (default) or previewSourceOpResults.
	Source string `json:"source,omitempty"`
	// OperationID is the candidate-fetch op whose results are previewed, for
	// previewSourceOpResults. With no BookIDs, every matched book in it.
	OperationID string `json:"operation_id,omitempty"`
	// WriteBack mirrors the apply's write_back (default true): whether the
	// apply would run the file sequel, which is where the rename happens.
	WriteBack *bool `json:"write_back,omitempty"`
}

// previewService is what the preview needs from *metafetch.Service.
type previewService interface {
	cachedApplyReader
	// PreviewMetadataCandidateWithOptions previews the apply with the same
	// ApplyOptions the apply would use (cachedApplyPlan.applyOptions).
	PreviewMetadataCandidateWithOptions(id string, candidate metafetch.MetadataCandidate, writeBack bool, opts metafetch.ApplyOptions) (*metafetch.ApplyPreview, error)
}

// previewBook is the book as it is now.
type previewBook struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Author   string `json:"author"`
	Series   string `json:"series"`
	Position string `json:"position"`
	FilePath string `json:"file_path"`
	// DurationSec is the files' runtime; the gate's runtime check reads it.
	DurationSec int    `json:"duration_sec,omitempty"`
	Narrator    string `json:"narrator,omitempty"`
}

// previewCandidate is the candidate the apply would take.
type previewCandidate struct {
	Title    string  `json:"title"`
	Author   string  `json:"author"`
	Series   string  `json:"series"`
	Position string  `json:"position"`
	Source   string  `json:"source"`
	Score    float64 `json:"score"`
	ASIN     string  `json:"asin,omitempty"`
	Subtitle string  `json:"subtitle,omitempty"`
	Narrator string  `json:"narrator,omitempty"`
	// DurationSec is the source's runtime (0 = the source gave none).
	DurationSec int `json:"duration_sec,omitempty"`
}

// bulkApplyPreviewRow is one book's line in the report.
type bulkApplyPreviewRow struct {
	BookID    string             `json:"book_id"`
	Book      *previewBook       `json:"book,omitempty"`
	Candidate *previewCandidate  `json:"candidate,omitempty"`
	Verdict   string             `json:"verdict"`
	Reason    string             `json:"reason,omitempty"`
	Detail    string             `json:"detail,omitempty"`
	Gate      *applygate.Verdict `json:"gate,omitempty"`
	// Refusals lists every reason the gate refused the row for. Reason is only
	// the first one, so it cannot say whether another would still block it.
	Refusals []string `json:"refusals,omitempty"`
	// Changes is what the apply would write (after locks, and fill-only
	// unless only an owner review could land the row). Filled for blocked
	// books too, so a reviewer sees what the refusal prevented.
	Changes       []metafetch.FieldChange  `json:"changes,omitempty"`
	SkippedLocked []string                 `json:"skipped_locked,omitempty"`
	Rename        *metafetch.RenamePreview `json:"rename,omitempty"`
	// OwnerReviewedWouldApply: the row is blocked by the certainty gate only,
	// every refusing leg is one an owner review overrides, and nothing after
	// the gate (policy, the rename) blocks it. For a preview of listed books
	// that is the single-row Apply's rule (applygate.Verdict.
	// OwnerReviewOverridable): clicking Apply on this book in the review lane
	// would apply it. For an all_cached preview it is the hashless owner
	// marker's rule (UnseenOwnerReviewOverridable), because a select-all
	// apply reaches books the lane never loaded and sends them the marker:
	// a review-only (Open Library / Google Books) candidate is not lifted,
	// so the preview does not claim it would be.
	OwnerReviewedWouldApply bool `json:"owner_reviewed_would_apply,omitempty"`
	// RowReviewOnly narrows OwnerReviewedWouldApply: the row was found by the
	// book's work folder (source folder_person_title), which only the
	// single-row Apply lifts. A review-page bulk button sends a bulk pin, so a
	// caller or lane that reads OwnerReviewedWouldApply as "a bulk apply would
	// land this" must leave a RowReviewOnly row out of the bulk.
	RowReviewOnly bool `json:"row_review_only,omitempty"`
}

// previewBulkApplyRow builds one book's row. plan is the same plan the real
// apply acts on. It reads only. unseen selects the owner-review rule
// OwnerReviewedWouldApply reports: false for the single-row Apply (a pin of
// a candidate the owner saw), true for the hashless owner marker a
// select-all apply sends (cachedApplyPlan.reviewOnlyUnseen).
func previewBulkApplyRow(svc previewService, id string, plan cachedApplyPlan, writeBack, unseen bool) bulkApplyPreviewRow {
	row := bulkApplyPreviewRow{BookID: id}
	if b := plan.Book; b != nil {
		pb := &previewBook{ID: b.ID, Title: b.Title, FilePath: b.FilePath}
		if b.Duration != nil {
			pb.DurationSec = *b.Duration
		}
		if b.Narrator != nil {
			pb.Narrator = *b.Narrator
		}
		if b.Author != nil {
			pb.Author = b.Author.Name
		}
		if b.Series != nil {
			pb.Series = b.Series.Name
		}
		if b.SeriesPositionRaw != nil {
			pb.Position = *b.SeriesPositionRaw
		} else if b.SeriesSequence != nil {
			pb.Position = strconv.Itoa(*b.SeriesSequence)
		}
		row.Book = pb
	}
	if c := plan.Candidate; c != nil {
		row.Candidate = &previewCandidate{Title: c.Title, Author: c.Author, Series: c.Series,
			Position: c.SeriesPosition, Source: c.Source, Score: c.Score, ASIN: c.ASIN,
			Subtitle: c.Subtitle, Narrator: c.Narrator, DurationSec: c.DurationSec}
	}
	row.Gate = plan.Gate

	switch plan.Reason {
	case "":
		row.Verdict = previewVerdictApply
	case applySkipGateBlocked:
		row.Verdict, row.Reason = previewVerdictBlocked, plan.Gate.Reason
		row.Detail = plan.Gate.Detail
		row.Refusals = plan.Gate.AllRefusals(plan.Candidate)
	case applySkipAuthorsUnreadable:
		// Not "nothing to apply": the apply would refuse this book, and a
		// retry may succeed. Blocked, so it is not read as settled.
		row.Verdict, row.Reason = previewVerdictBlocked, plan.Reason
		if plan.Err != nil {
			row.Detail = plan.Err.Error()
		}
		return row
	default:
		row.Verdict, row.Reason = previewVerdictSkipped, plan.Reason
		if plan.Err != nil {
			row.Detail = plan.Err.Error()
		}
		return row
	}

	// The options the apply of this row would use (cachedApplyPlan.applyOptions
	// states the rule): fill-only for a row the gate passes, which a pinless
	// (script or API) apply or a review-page bulk apply writes; for a row only
	// a review can land, the options its single-row approval runs with
	// (overwrite plus the override labels). A review-page bulk button lifts
	// the same refusal but stays fill-only, so it fills where this shows an
	// overwrite; a gate-passed row approved with the single-row Apply
	// overwrites where this shows a fill.
	pv, err := svc.PreviewMetadataCandidateWithOptions(id, *plan.Candidate, writeBack, plan.applyOptions())
	switch {
	case errors.Is(err, metafetch.ErrApplyPolicyBlocked):
		// ApplyMetadataCandidate would refuse too.
		row.Verdict, row.Reason, row.Detail = previewVerdictBlocked, "policy_no_metadata", err.Error()
	case err != nil:
		// Could not tell what the apply would do; never report that as "apply".
		row.Verdict, row.Reason, row.Detail = previewVerdictBlocked, "preview_failed", err.Error()
	default:
		row.Changes, row.SkippedLocked, row.Rename = pv.Changes, pv.SkippedLocked, &pv.Rename
		// The real apply refuses this book before writing (RenamePreflight,
		// same previewRename), so the dry run must not call it "apply".
		if writeBack && pv.Rename.Blocking != "" {
			row.Verdict, row.Reason, row.Detail = previewVerdictBlocked, applySkipFileWorkWouldFail, pv.Rename.Blocking
		}
	}
	// Still the gate's own reason: no later step replaced it with a refusal
	// an owner review does not lift.
	// Only on the cache path: /metadata/batch-apply-candidates takes no pin,
	// so nothing could apply the book that way.
	reviewable := plan.reviewOnly()
	if unseen {
		reviewable = plan.reviewOnlyUnseen()
	}
	row.OwnerReviewedWouldApply = reviewable && row.Reason == plan.Gate.Reason
	// The hashless marker's rule (reviewOnlyUnseen) never includes a folder
	// row, so the flag only arises under the single-row rule.
	row.RowReviewOnly = row.OwnerReviewedWouldApply && !unseen && plan.rowReviewOnly()
	return row
}

// previewResultStore is where the op writes its report.
type previewResultStore interface {
	CreateOperationResult(result *database.OperationResult) error
	database.ReviewDecisionReader
	GetOperationResults(operationID string) ([]database.OperationResult, error)
}

// previewSummarySvc is previewService plus the cached-book summaries an
// "all cached" run lists.
type previewSummarySvc interface {
	previewService
	ListCachedSummaries(ctx context.Context) ([]metafetch.MetadataCacheSummary, error)
}

// bulkApplyPreviewStore is every read the dry run makes: the metadata cache and
// the planning it feeds (cachedApplyReader, never an apply), the cached-book
// summaries, the books and their files, and the candidate-fetch results a
// previewSourceOpResults run previews.
type bulkApplyPreviewStore interface {
	previewSummarySvc
	claimBookReader
	database.ReviewDecisionReader
	GetOperationResults(operationID string) ([]database.OperationResult, error)
}

// previewReportWriter is the dry run's one write: its own report rows, filed under
// the run's own id (bulk-apply-preview writes no library state).
type previewReportWriter interface {
	CreateOperationResult(result *database.OperationResult) error
}

// bulkApplyPreviewEnv is what the shared core takes from its shell (rules R2, R10).
type bulkApplyPreviewEnv struct {
	t7Env
	Store  bulkApplyPreviewStore
	Writer previewReportWriter
}

// previewParts joins the three collaborators HEAD's shell and the dry-run tests
// hand over separately into the one store the core reads.
type previewParts struct {
	previewSummarySvc
	claimBookReader
	previewResultStore
}

// bulkApplyPreviewCore is the op body, shared by HEAD's shell and the native kind
// and separated from Server so a test can run it against fakes.
func bulkApplyPreviewCore(ctx context.Context, p bulkApplyPreviewParams, env bulkApplyPreviewEnv) error {
	opID := env.OpID
	if opID == "" {
		return fmt.Errorf("bulk-apply-preview: reporter has no op id to file results under")
	}
	svc, books := env.Store, env.Store
	writeBack := p.WriteBack == nil || *p.WriteBack
	source := p.Source
	if source == "" {
		source = previewSourceCache
	}

	ids := p.BookIDs
	var opResults map[string]CandidateResult
	switch source {
	case previewSourceCache:
		if p.AllCached {
			sums, err := svc.ListCachedSummaries(ctx)
			if err != nil {
				return fmt.Errorf("bulk-apply-preview: list cached books: %w", err)
			}
			ids = ids[:0:0]
			for _, sm := range sums {
				if sm.CandidateCount > 0 {
					ids = append(ids, sm.BookID)
				}
			}
		}
	case previewSourceOpResults:
		if p.OperationID == "" {
			return fmt.Errorf("bulk-apply-preview: source %q needs operation_id", source)
		}
		rows, err := metabatch.ReviewedResults(ctx, runrecords.Client(ctx), env.Store, p.OperationID)
		if err != nil {
			return fmt.Errorf("bulk-apply-preview: load results of %s: %w", p.OperationID, err)
		}
		opResults = make(map[string]CandidateResult, len(rows))
		var matched []string
		for _, r := range rows {
			var cr CandidateResult
			if json.Unmarshal([]byte(r.ResultJSON), &cr) != nil {
				continue
			}
			opResults[r.BookID] = cr
			if cr.Status == "matched" && cr.Candidate != nil {
				matched = append(matched, r.BookID)
			}
		}
		if len(ids) == 0 {
			ids = matched
		}
	default:
		return fmt.Errorf("bulk-apply-preview: unknown source %q", source)
	}

	// The sibling-part index covers the whole source (every row of the
	// operation, or every cached book), not the preview's id list: the apply
	// builds it the same way, so both see the same siblings for any subset.
	var claims *applygate.ClaimIndex
	var claimErr error
	if source == previewSourceOpResults {
		claims, claimErr = buildClaimIndex(ctx, keysOf(opResults), opResultClaimLoader(books, func(id string) (CandidateResult, bool, error) {
			cr, ok := opResults[id]
			return cr, ok, nil
		}))
	} else {
		claims, claimErr = cachedClaimIndex(ctx, svc, books)
	}
	if claimErr != nil {
		return fmt.Errorf("bulk-apply-preview: %w", claimErr)
	}
	if n := claims.Unreadable(); n > 0 {
		env.Log(slog.LevelWarn, "sibling-part index could not read some books; rows in a related folder or with the same ASIN are blocked for manual review",
			slog.Int("unreadable", n))
	}
	if err := writePreviewIndexRow(env.Writer, opID, claims.Unreadable()); err != nil {
		env.Log(slog.LevelWarn, "preview index row not saved",
			slog.String("error", err.Error()))
	}

	var nApply, nBlocked, nSkipped, nWriteErr, nNoMatch, nAlreadyApplied, nRetired atomic.Int64
	// One import-path read shared by every row of this dry run.
	planBooks := withCachedImportPaths(books)
	previewOne := func(_ context.Context, id string) error {
		var plan cachedApplyPlan
		if source == previewSourceOpResults {
			cr, ok := opResults[id]
			switch {
			case !ok:
				plan = cachedApplyPlan{Reason: "not_in_operation"}
			case cr.Status != "matched" || cr.Candidate == nil:
				plan = cachedApplyPlan{Reason: "status_" + cr.Status}
			default:
				plan = planOpResultApply(planBooks, id, cr, claims)
			}
		} else {
			// No pin: the dry run always reports the hard gate, and says in
			// owner_reviewed_would_apply what a reviewed Apply would do.
			plan = planCachedApply(svc, planBooks, id, claims, nil)
		}
		// The owner rejected every match for this book: it is not a
		// candidate for a bulk apply, so it gets no row and no verdict count.
		if excludedFromPreview(plan) {
			nNoMatch.Add(1)
			return nil
		}
		// An applied book keeps its cached candidates, so "all cached" now
		// lists every applied book too. The apply skips them
		// (applySkipAlreadyApplied); the preview says so in a row (verdict
		// skipped, reason already_applied) and in its own count, rather than
		// reporting them as books that would apply.
		if plan.Reason == applySkipAlreadyApplied {
			nAlreadyApplied.Add(1)
		}
		// A retired book is a skipped row too (reason book_retired), counted
		// separately so the summary says why the number is not zero.
		if plan.Reason == applySkipBookRetired {
			nRetired.Add(1)
		}
		// all_cached is the select-all preview: its apply sends the hashless
		// marker, so it reports the marker's owner-review rule.
		row := previewBulkApplyRow(svc, id, plan, writeBack, p.AllCached)
		switch row.Verdict {
		case previewVerdictApply:
			nApply.Add(1)
		case previewVerdictBlocked:
			nBlocked.Add(1)
		default:
			nSkipped.Add(1)
		}
		raw, err := json.Marshal(row)
		if err == nil {
			err = env.Writer.CreateOperationResult(&database.OperationResult{
				OperationID: opID, BookID: id, ResultJSON: string(raw), Status: row.Verdict,
			})
		}
		if err != nil {
			// A report row that failed to save must be visible, not a silent gap.
			nWriteErr.Add(1)
			env.Log(slog.LevelWarn, "preview row not saved", slog.String("book_id", id), slog.String("error", err.Error()))
		}
		return nil
	}

	// CPU/DB-bound per book (cache read, lock read, organizer path build), so
	// NumCPU workers; the rows are disjoint by book id.
	runErr := t7ForEach(ctx, env.t7Env, ids, t7ItemsOptions{
		Concurrency:   runtime.NumCPU(),
		ItemTimeout:   time.Minute,
		CollectErrors: true,
		PureLabel:     func(int, int) string { return "previewing bulk metadata apply" },
	}, previewOne)
	if runErr != nil {
		return runErr
	}
	msg := fmt.Sprintf("dry run complete: %d would apply, %d blocked, %d skipped of %d (skipped as already applied: %d; skipped as retired: %d; left out, marked no match: %d; report rows not saved: %d; sibling-part index could not read %d books)",
		nApply.Load(), nBlocked.Load(), nSkipped.Load(), len(ids)-int(nNoMatch.Load()), nAlreadyApplied.Load(), nRetired.Load(), nNoMatch.Load(), nWriteErr.Load(), claims.Unreadable())
	env.progress(len(ids), len(ids), msg)
	env.summary(bulkApplyPreviewRunSummary(int(nApply.Load()), int(nBlocked.Load()), int(nSkipped.Load()), int(nNoMatch.Load())))
	return nil
}

// bulkApplyPreviewDef is "metadata.bulk-apply-preview".
func (s *Server) bulkApplyPreviewDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              bulkApplyPreviewOpID,
		Liveness:        opsregistry.LivenessRunItems,
		Plugin:          "metadata",
		DisplayName:     "Preview Bulk Metadata Apply (dry run)",
		Description:     "Dry run of a bulk metadata apply: works out, for each book, the candidate it would take, the certainty gate's verdict, the field changes and any rename, without applying anything. The finished operation's message gives the counts.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// Requeue, not Restart: the preview holds no checkpoint state and writes
		// nothing to the library, so a run cut off by a restart is simply
		// replaced by a fresh one. Unspecified is refused by the registry, and
		// a refused registration stops the server from starting at all.
		ResumePolicy: opsregistry.ResumeRequeue,
		// Its own key: a preview never waits behind a real apply, and never
		// merges into one (it declares no MergeQueuedParams).
		ConcurrencyKey: bulkApplyPreviewOpID,
		Permissions:    []auth.Permission{auth.PermLibraryView},
		// Read-only: no CapLibraryWrite, no CapFilesWrite, and no scan
		// stand-down hold — a preview can run while a scan does.
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p bulkApplyPreviewParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("bulk-apply-preview: decode params: %w", err)
				}
			}
			svc := s.metadataFetchService
			if svc == nil {
				return fmt.Errorf("bulk-apply-preview: metadata fetch service not initialized")
			}
			results := s.Ops()
			return bulkApplyPreviewCore(ctx, p, bulkApplyPreviewEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Store:  previewParts{svc, s.storeForWiring(), results},
				Writer: results,
			})
		},
	}
}

// RegisterBulkApplyPreviewOp registers "metadata.bulk-apply-preview".
func (s *Server) RegisterBulkApplyPreviewOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bulkApplyPreviewDef())
}

// bulkApplyPreviewNative is the native books.metadata.bulk-apply-preview kind. It
// takes one worker per CPU (HEAD's `runtime.NumCPU()`, CPU/DB-bound per book) and
// is a dry run by definition: HEAD declares no write capability, so Preview and
// Live both run the same report.
func (s *Server) bulkApplyPreviewNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(bulkApplyPreviewOpID)
	c := t7Common(s.bulkApplyPreviewDef(), sched)
	c.Effects = t7Writes(ops.ResOperations)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			p, err := t7DecodeNative[bulkApplyPreviewParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			env := t7NativeEnv(rc)
			env.Items = t7NativeItems(rc, tasks.CPU())
			return struct{}{}, bulkApplyPreviewCore(runrecords.WithRun(rc.Context(), rc, s.coreTaskClient()), p, bulkApplyPreviewEnv{t7Env: env, Store: deps.Store, Writer: w})
		},
	})
}

// previewIndexRowID is the reserved op-result key under which the preview op
// saves facts about its sibling-part index. It is not a book id (book ids
// never start with "_"), and it carries no verdict, so it is never counted
// as a report row.
const previewIndexRowID = "_sibling_index"

// previewIndexRow is the payload of the previewIndexRowID row.
type previewIndexRow struct {
	UnreadableBooks int `json:"unreadable_books"`
}

// writePreviewIndexRow saves the index facts of preview op opID.
func writePreviewIndexRow(results previewReportWriter, opID string, unreadable int) error {
	raw, err := json.Marshal(previewIndexRow{UnreadableBooks: unreadable})
	if err != nil {
		return err
	}
	return results.CreateOperationResult(&database.OperationResult{
		OperationID: opID, BookID: previewIndexRowID, ResultJSON: string(raw), Status: "index",
	})
}

// enqueueBulkApplyPreview enqueues the preview op and answers 202. Shared by
// the bulk-apply endpoints' dry-run default.
func (s *Server) enqueueBulkApplyPreview(c *gin.Context, p bulkApplyPreviewParams) {
	if s.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}
	opID, err := s.opRegistry.EnqueueOp(c.Request.Context(), bulkApplyPreviewOpID, p)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue bulk apply preview", err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": gin.H{
		"op_id":   opID,
		"dry_run": true,
		"note":    "dry run: nothing was applied. The per-book report is GET /api/v1/operations/:id/results; the summary is the finished operation's message (GET /api/core/v1/tasks/runs/{id}). Send dry_run:false to apply.",
	}})
}

func bulkApplyPreviewRunSummary(apply, blocked, skipped, unmatched int) string {
	return fmt.Sprintf("%d would apply, %d blocked, %d skipped, %d without a match", apply, blocked, skipped, unmatched)
}
