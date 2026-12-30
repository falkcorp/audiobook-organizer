// file: internal/server/library_ai_parse_op.go
// guid: 60e01771-b827-4cf4-b3db-0b4b00bc9389

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// libraryAIParseParams carries one queued batch of books to AI-parse.
//
// The candidates are carried by value -- the scan that produced them is the only
// thing that knows which came out of metadata extraction with empty fields, and
// re-deriving that set later would be a different query answering a different
// question -- but each one carries its database row ID, resolved by the scan at
// enqueue time. See scanner.AIParseCandidate for why the ID is load-bearing.
//
// No books means the books owed a parse (scanner.RunAIParseForBooks), which is
// how the schedule starts it.
type libraryAIParseParams struct {
	Books []scanner.AIParseCandidate `json:"books"`
}

// libraryAIParseOpID is HEAD's def ID for the AI filename parse.
const libraryAIParseOpID = "library.ai-parse"

// libraryAIParseWriter is the one write the op makes: the AI phase parses the
// filenames with the configured LLM and fills the empty fields of the candidates'
// rows.
type libraryAIParseWriter interface {
	ParseBooks(ctx context.Context, books []scanner.AIParseCandidate, scanLog logger.Logger) (scanner.AIPhaseSummary, error)
}

// libraryAIParseEnv is what the shared core takes from its shell (rules R2, R10).
type libraryAIParseEnv struct {
	t7Env
	Writer libraryAIParseWriter
}

// libraryAIParseCore is the body of the op, shared by HEAD's shell and the native
// kind.
func libraryAIParseCore(ctx context.Context, p libraryAIParseParams, env libraryAIParseEnv) error {
	if len(p.Books) == 0 {
		env.progress(0, 1, "Looking for books still waiting for an AI answer...")
	} else {
		env.progress(0, len(p.Books), fmt.Sprintf("Parsing %d filename(s) with the configured LLM...", len(p.Books)))
	}
	// Bridge the reporter in rather than using logger.New: runAIBatchPhase
	// stamps progress per LLM batch via log.UpdateProgress, and a bare
	// StandardLogger sends those stamps to stdout where the registry
	// cannot see them. The watchdog cancels an op that reports no
	// progress for ProgressTimeout, and a 200-book batch is ~10 LLM calls
	// of up to 30s each -- comfortably past it. This phase is already on
	// record for that failure: it is why library.scan could finish its
	// entire file walk and still be canceled for inactivity.
	opLog := operations.LoggerFromReporter(env.reporter())
	summary, err := env.Writer.ParseBooks(ctx, p.Books, opLog)
	if err != nil {
		return err
	}

	if summary.Owed && summary.BooksNominated == 0 {
		env.progress(1, 1, "No books to parse")
		env.summary("no books to parse")
		return nil
	}

	// Report what actually happened, into the OPERATION record.
	//
	// Every failure inside the AI phase is a log.Warn and a nil return,
	// and LoggerFromReporter only overrides UpdateProgress and With --
	// Info/Warn go to the process log. So without this, a run that
	// aborted on batch 1 of 10 with a revoked API key finished green,
	// claiming it had parsed every filename, with the only evidence in
	// journalctl on the box.
	level := slog.LevelInfo
	// Degraded (rows discarded, nothing else wrong) is a warn-level line,
	// not a failure: the registry has no completed-with-warnings status.
	if summary.Failed() || summary.Degraded() {
		level = slog.LevelWarn
	}
	env.Log(level, summary.String())
	// The per-batch detail, one line each, into the operation record.
	// This is the material that used to exist only at the failure site
	// in ai_batch_phase.go and die there: WHICH books were in the failed
	// batch and WHAT the backend said. A run that reports "1 batch
	// failure(s)" and nothing else cannot be acted on.
	for _, line := range summary.FailureDetails() {
		env.Log(slog.LevelWarn, line)
	}
	env.progress(summary.BooksParsed+summary.BooksDiscarded, summary.BooksNominated, summary.String())

	// Failing on any failed batch or lost save, not only on an abort.
	//
	// Aborted() is AbortedPermanent || AbortedThreshold, and a
	// single-batch run whose only batch fails trips neither -- so
	// BatchesOK=0, BatchesTotal=1, BatchesFailed=1 reported COMPLETED
	// with a full green bar, dozens of times in a row, in the report
	// that prompted this. See AIPhaseSummary.Failed for why a zero
	// change count still must NOT be a failure.
	//
	// A run over the owed books is the retry itself: what it could not parse
	// stays owed and the schedule asks again, so an outage is not a failed run
	// every hour. The warn lines above carry the reason.
	if summary.Failed() && !summary.Owed {
		return fmt.Errorf("AI parsing failed: %s", summary)
	}
	env.summary(libraryAiParseOpRunSummary(summary))
	return nil
}

// headLibraryAIParseWriter is HEAD's write: the scanner's RunAIParseForBooks.
type headLibraryAIParseWriter struct{}

func (headLibraryAIParseWriter) ParseBooks(ctx context.Context, books []scanner.AIParseCandidate, scanLog logger.Logger) (scanner.AIPhaseSummary, error) {
	return scanner.RunAIParseForBooks(ctx, books, scanLog)
}

// libraryAIParseNative is the native books.library.ai-parse kind. HEAD runs it
// only live (no preview, a library-write capability), so a Preview run is
// refused. It fills the candidates' book rows from the LLM's parse.
func (s *Server) libraryAIParseNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(libraryAIParseOpID)
	c := t7Common(kind, sched, tasks.Common{
		Title:    "AI Filename Parsing",
		Help:     "Parses titles, authors, series and narrators out of filenames using the configured LLM, for books the metadata extractor could not fill in. Started with no books, it asks again about the ones no AI answered earlier.",
		Priority: tasks.PriorityLow,
		// ResumeFromZero (it was ResumeDrop until 2026-12-07): an interrupted batch
		// re-runs from the start with the same candidates. Its writes only fill
		// empty fields, so a re-run is idempotent; the cost is repeat LLM calls for
		// the books (at most 200) the cut-off run had already parsed. Dropping lost
		// work: a book organize has titled since closes the nomination gate and
		// would not come back.
		//
		// Still load-bearing for the next scan: the scan-cache skip in
		// ProcessBooksParallel returns BEFORE the nomination check, so the scan
		// WITHHOLDS the processed stamp for every book it nominates and only the AI
		// phase writes it, once a parse has actually been attempted.
		Resume: tasks.ResumeFromZero,
		// Same permission library.scan declares. Without it this op is reachable
		// by anything holding the route's blanket scan.trigger, and it is both a
		// paid-LLM trigger and a metadata write path (the params are
		// caller-supplied and the saver fills empty row fields from them).
		Perms: t7Perms(auth.PermScanTrigger),
		// Serialized against itself, and only itself. A scan can queue dozens
		// of these in a single run; with a shared key they form an orderly
		// backlog behind one worker instead of opening dozens of concurrent
		// LLM connections. This is the "just have them queue in the background"
		// behaviour, and it also keeps the inter-batch pacing in
		// ai_batch_phase.go meaningful -- pacing inside one operation is
		// pointless if twenty operations ignore each other.
		//
		// Deliberately NOT "library.scan": sharing that key would make AI
		// parsing block the next scan, which is the exact coupling being
		// removed here.
		ConcurrencyKey: tasks.Key("books." + libraryAIParseOpID),
		// 4h. One operation is aiParseEnqueueChunk (200) books, split by
		// ai_batch_phase into calls of ai_backend.parse_batch_size (default 20)
		// with a 2s delay between them: ~10 calls plus 20s of pacing at the
		// default -- minutes, not hours, against a healthy backend.
		//
		// The call count is NOT fixed, and that matters for this ceiling. A
		// CPU-only backend needs a much smaller batch to fit its per-batch
		// deadline, and 200 books at parse_batch_size=4 is 50 calls, not 10.
		// Worst case within the clamps: 50 calls x the 4m timeout ceiling is
		// still comfortably inside 4h, so the ceiling holds across the whole
		// configurable range rather than only at the default.
		Timeout: 4 * time.Hour,
		Ready:   []tasks.ReadySignal{t7SignalMemDB},
	})
	// PerItem(books): each candidate's save runs under the lock of the books
	// it may write, the book and its version group
	// (scanner.saveAIFieldsLocked).
	c.Effects = t7HeldBookWrites()
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[libraryAIParseParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, libraryAIParseCore(rc.Context(), p, libraryAIParseEnv{t7Env: t7NativeEnv(rc), Writer: w})
		},
	})
}

// wireAIParseQueue makes scans queue their AI filename parsing as
// library.ai-parse runs instead of parsing inside the scan. Unwired, nothing
// errors: every scan holds its key through a sequence of LLM round trips. That
// is what production did from the tasks flip, which stopped calling the
// registrar that used to be the only place to wire this, until wireOpRegistry
// called it directly.
//
// The enqueue context is deliberately NOT the scan's ctx. Enqueuing is a
// short database write, but the scan's context is canceled the moment the
// scan is canceled -- and a canceled scan is exactly when the last folder's
// candidates would be lost. Detaching keeps the queued work alive past the
// scan that nominated it. It also makes the start the module's own (the books
// system actor), not a child of the scan's run.
func wireAIParseQueue(start taskstart.Starter) {
	scanner.SetEnqueueAIParse(func(_ context.Context, books []scanner.AIParseCandidate) error {
		enqCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		runID, err := start.Start(enqCtx, taskstart.Request{Kind: "books.library.ai-parse", Params: libraryAIParseParams{Books: books}})
		if err != nil {
			return err
		}
		// Logged so a scan can be tied to the runs it started. Without it
		// there is no path from "this book still has no title" back to the run
		// that was supposed to fill it.
		logger.InfoCtx(context.Background(), "library.ai-parse queued",
			"op_id", runID, "books", len(books))
		return nil
	})
}

func libraryAiParseOpRunSummary(s scanner.AIPhaseSummary) string {
	msg := fmt.Sprintf("%d books parsed, %d discarded", s.BooksParsed, s.BooksDiscarded)
	if s.BooksOwed > 0 {
		msg += fmt.Sprintf(", %d still waiting for an answer", s.BooksOwed)
	}
	if s.BooksDropped > 0 {
		msg += fmt.Sprintf(", %d given up", s.BooksDropped)
	}
	return msg
}

// OwedAIParseReady reports whether the schedule should start books.library.ai-parse:
// a book is owed a parse and an endpoint may serve it now. An endpoint in a
// failure cooldown or out of quota keeps it closed, so an outage costs no run.
func (s *Server) OwedAIParseReady() (bool, error) {
	owed, err := scanner.HasOwedAIParse()
	if err != nil || !owed {
		return false, err
	}
	return s.aiLayer().FilenameParseReady()
}
