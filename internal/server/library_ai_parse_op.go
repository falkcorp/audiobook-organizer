// file: internal/server/library_ai_parse_op.go
// version: 1.5.0
// guid: 60e01771-b827-4cf4-b3db-0b4b00bc9389
// last-edited: 2026-11-18

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// libraryAIParseParams carries one queued batch of books to AI-parse.
//
// The candidates are carried by value -- the scan that produced them is the only
// thing that knows which came out of metadata extraction with empty fields, and
// re-deriving that set later would be a different query answering a different
// question -- but each one carries its database row ID, resolved by the scan at
// enqueue time. See scanner.AIParseCandidate for why the ID is load-bearing.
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
		env.progress(1, 1, "No books to parse")
		return nil
	}
	env.progress(0, len(p.Books), fmt.Sprintf("Parsing %d filename(s) with the configured LLM...", len(p.Books)))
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
	env.progress(summary.BooksParsed+summary.BooksDiscarded, len(p.Books), summary.String())

	// Failing on any failed batch or lost save, not only on an abort.
	//
	// Aborted() is AbortedPermanent || AbortedThreshold, and a
	// single-batch run whose only batch fails trips neither -- so
	// BatchesOK=0, BatchesTotal=1, BatchesFailed=1 reported COMPLETED
	// with a full green bar, dozens of times in a row, in the report
	// that prompted this. See AIPhaseSummary.Failed for why a zero
	// change count still must NOT be a failure.
	if summary.Failed() {
		return fmt.Errorf("AI parsing failed: %s", summary)
	}
	return nil
}

// headLibraryAIParseWriter is HEAD's write: the scanner's RunAIParseForBooks.
type headLibraryAIParseWriter struct{}

func (headLibraryAIParseWriter) ParseBooks(ctx context.Context, books []scanner.AIParseCandidate, scanLog logger.Logger) (scanner.AIPhaseSummary, error) {
	return scanner.RunAIParseForBooks(ctx, books, scanLog)
}

// libraryAIParseDef is HEAD's definition. Its Run is the v2 shell.
func (s *Server) libraryAIParseDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryAIParseOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "AI Filename Parsing",
		Description:     "Parses titles, authors, series and narrators out of filenames using the configured LLM, for books the metadata extractor could not fill in.",
		DefaultPriority: opsregistry.PriorityLow,
		Cancellable:     true,
		Isolate:         false,
		// ResumeDrop, and the reason is NOT that a dropped batch is free -- the
		// first version of this comment claimed the next scan would simply
		// re-nominate the same candidates, and that was false. The scan-cache
		// skip in ProcessBooksParallel returns BEFORE the nomination check, so
		// a book stamped as processed is never re-nominated no matter how empty
		// its fields are.
		//
		// What makes dropping safe is that the scan now WITHHOLDS that stamp for
		// every book it nominates, and only the AI phase writes it, once a parse
		// has actually been attempted. A dropped batch leaves its books
		// unstamped, so the next scan re-reads and re-nominates them. Delete
		// that mechanism and this policy becomes silent permanent loss.
		//
		// Bounded honestly: this covers books organize has not yet given a title
		// and an author, which is the cohort that most needs AI. A book organize
		// has already resolved closes the nomination gate and will not come
		// back; that is the ordering regression named in the PR body.
		ResumePolicy: opsregistry.ResumeDrop,
		// Same permission library.scan declares. Without it this op is reachable
		// by anything holding the route's blanket scan.trigger, and it is both a
		// paid-LLM trigger and a metadata write path (the params are
		// caller-supplied and the saver fills empty row fields from them).
		Permissions: []auth.Permission{auth.PermScanTrigger},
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
		ConcurrencyKey: libraryAIParseOpID,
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
		Capabilities: []opsregistry.Capability{
			opsregistry.CapLibraryRead,
			opsregistry.CapLibraryWrite,
			// Both, because newAIParser picks the backend from live config at
			// run time: llm_mode=local goes to the configured Ollama base URL
			// (generic), anything else goes to api.openai.com. Declaring only
			// one would fail whichever deployment chose the other.
			opsregistry.CapNetworkOpenAI,
			opsregistry.CapNetworkGeneric,
		},
		Run: func(ctx context.Context, params json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryAIParseParams
			if len(params) > 0 {
				if err := json.Unmarshal(params, &p); err != nil {
					return fmt.Errorf("decode params for library.ai-parse: %w", err)
				}
			}
			return libraryAIParseCore(ctx, p, libraryAIParseEnv{t7Env: t7HeadEnv(reporter, true), Writer: headLibraryAIParseWriter{}})
		},
	}
}

// libraryAIParseNative is the native books.library.ai-parse kind. HEAD runs it
// only live (no preview, a library-write capability), so a Preview run is
// refused. It fills the candidates' book rows from the LLM's parse. Its write set
// is booksT7ParseBooksRow, traced from scanner.RunAIParseForBooks: HEAD declared
// books alone, but the parse also creates authors and series, credits the book's
// authors, stamps the scan cache on the book and its file row, and keeps the
// model's answers in the AI result journal.
func (s *Server) libraryAIParseNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(libraryAIParseOpID)
	c := t7Common(s.libraryAIParseDef(), sched)
	c.Effects = t7Writes(booksT7ParseBooksRow()...)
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

// RegisterLibraryAIParseOp registers the "library.ai-parse" v2 OperationDef and
// wires the scanner's enqueue hook to it.
//
// Registration and wiring live together on purpose. The hook is a package-level
// variable in internal/scanner, so if it were set anywhere else a future edit
// could unregister the op and leave the hook pointing at an EnqueueOp call that
// fails for every scan -- which the scan would absorb by parsing inline, i.e.
// silently reverting to the blocking behaviour this op exists to remove.
func (s *Server) RegisterLibraryAIParseOp(reg *opsregistry.Registry) error {
	if err := reg.RegisterOp(s.libraryAIParseDef()); err != nil {
		return err
	}

	// Wire the scanner hook now that the op is registered and enqueueable.
	//
	// Registration and wiring live together on purpose. The hook is a
	// package-level variable in internal/scanner, so if it were set anywhere
	// else a future edit could unregister the op and leave the hook pointing at
	// an EnqueueOp call that fails for every scan -- which the scan absorbs by
	// parsing inline, i.e. silently reverting to the blocking behaviour this op
	// exists to remove.
	//
	// Gated on this being the server's OWN registry, because writing a process
	// global from a registration function is otherwise a trap: op_params_decode_test.go
	// and friends register every op against a zero-value &Server{} and a throwaway
	// registry, and an ungated assignment would leave the live hook pointing at a
	// dead test registry for the rest of the package's test binary.
	//
	// The skip is logged rather than silent. A future change to how server.go
	// hands registrars their registry would stop the wiring, and the only symptom
	// would be scans quietly going back to blocking on the LLM -- a regression
	// with no error anywhere. This line is what makes that visible.
	if s.opRegistry == nil || s.opRegistry != reg {
		logger.WarnCtx(context.Background(), "library.ai-parse registered without wiring the scanner enqueue hook (not the server's own registry); scans will parse AI candidates inline")
		return nil
	}
	// The enqueue context is deliberately NOT the scan's ctx. Enqueuing is a
	// short database write, but the scan's context is canceled the moment the
	// scan is canceled -- and a canceled scan is exactly when the last folder's
	// candidates would be lost. Detaching keeps the queued work alive past the
	// scan that nominated it.
	scanner.SetEnqueueAIParse(func(_ context.Context, books []scanner.AIParseCandidate) error {
		enqCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		opID, err := reg.EnqueueOp(enqCtx, libraryAIParseOpID, libraryAIParseParams{Books: books})
		if err != nil {
			return err
		}
		// Logged so a scan can be tied to the operations it spawned. Without it
		// there is no path from "this book still has no title" back to the op
		// that was supposed to fill it.
		logger.InfoCtx(context.Background(), "library.ai-parse queued",
			"op_id", opID, "books", len(books))
		return nil
	})
	return nil
}

func init() {
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterLibraryAIParseOp(reg) })
}
