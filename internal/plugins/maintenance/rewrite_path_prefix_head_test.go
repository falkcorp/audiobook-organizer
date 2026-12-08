// file: internal/plugins/maintenance/rewrite_path_prefix_head_test.go
// version: 1.0.0
// guid: 12632c2f-306e-4026-aafd-4164907770fa
// last-edited: 2026-12-07

// Package maintenance — REWRITE a stored path PREFIX across every row that
// records a location under it, after a directory was renamed or moved on disk.
//
// 🔴 THIS OP NEVER DELETES A ROW. Like maintenance.missing-file-repoint it only
// rewrites path fields, and it refuses rather than writes whenever the new path
// is not provably free and present.
//
// WHY IT EXISTS. Renaming a parent directory on disk orphans every stored path
// under it, and nothing in the codebase could repair that:
//
//   - maintenance.missing-file-repoint only derives candidates INSIDE the row's
//     own recorded directory (the track-slash flattening shape), so a renamed
//     PARENT yields "no-candidate-bytes" for every row beneath it.
//   - a library scan, the other thing that re-discovers paths, is banned in this
//     deployment (see CLAUDE.md).
//
// So a misspelled library folder is unfixable: renaming it to the correct
// spelling would strand every row under it, and leaving it misspelled keeps the
// books from matching their author. This op is the missing third route — a
// mechanical, reversible, boundary-safe prefix substitution.
//
//	old_prefix  /books/Christopher Paolin - The Inheritance Cycle
//	new_prefix  /books/Christopher Paolini - The Inheritance Cycle
//	            ↓
//	book.file_path, book.source_import_path, book_file.file_path all follow.
//
// FIELDS REWRITTEN, and why the list is these and not others. The rule is
// "where the bytes are NOW gets rewritten; where the bytes CAME FROM is
// provenance and rewriting it would falsify the record":
//
//	Book.FilePath          the book's folder (multi-file) or file (single-file).
//	Book.SourceImportPath  NOT pure provenance: CountBooksByPathPrefix reads it
//	                       as a live query input (see its declaration), so
//	                       leaving it stale after a rename breaks that count.
//	BookFile.FilePath      the per-file location.
//
// Deliberately NOT rewritten:
//
//	BookFile.DelugeOriginalPath, BookFile.OriginalFilename,
//	Book.OriginalFilename — provenance: they describe where a file came from
//	before it entered the library, which a rename inside the library does not
//	change.
//	Book.ITunesPath (deprecated), BookFile.ITunesPath — these live under the
//	iTunes root, so a correctly-scoped old_prefix never matches them. They are
//	not special-cased; the scoping already excludes them.
//
// DERIVED STATE IS NOT TOUCHED BY HAND, and that is the completeness argument.
// Every write goes through ModifyBook / ModifyBookFile, and each store-side
// commit rewrites what it owns:
//
//	book_atpath:<path>\x00<id>     updateBookLockedMode (pebble_store.go): deletes
//	                               the old key and sets the new one on a FilePath
//	                               change. Proved by TestRewritePathPrefix_Apply…
//	                               AtPathIndexFollows, which asserts
//	                               LiveBookIDsAtPath answers at the NEW path and
//	                               no longer at the old one.
//	book_path:<path>               same commit, but with a caveat worth stating
//	                               exactly: setBookPathKeyIfFree SILENTLY NO-OPS
//	                               when the target key already belongs to another
//	                               live book (it warns and leaves the key with the
//	                               incumbent, because refusing the write would
//	                               lose a book for a scan or import). So this
//	                               index follows only when the key is free. That
//	                               is not a gap for THIS op: the same condition —
//	                               another live book at the new path — is exactly
//	                               what the collision gate refuses via
//	                               LiveBookIDsAtPath before any write, so a book
//	                               this op rewrites has already been shown to have
//	                               a free path. The one way the two can disagree
//	                               is a book_atpath: index that is itself stale,
//	                               which maintenance.book-atpath-index-verify
//	                               exists to detect and the backfill to repair.
//	book_file_path:<crc32hex>      updateBookFileLocked, which drops stale
//	                               secondary indexes and writes new ones on a
//	                               path change.
//	memdb projection               UpsertBookToMemDB, in the same write path.
//	Bleve search index             the store observer (BooksChanged) re-enqueues the doc.
//	scan cache                     has NO separate keyspace: GetScanCacheMap is
//	                               built FROM book_file rows (its doc comment says
//	                               so, and forbids reading Book.FilePath), so the
//	                               cache follows the rows for free.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// dryRun is the effective mode. A disagreement between the two spellings is
// refused up front by runRewritePathPrefix; opmode.ResolveDryRun pairs that
// error with true, so a caller that skips the check (the plan tests call
// planRewritePathPrefix directly) still fails toward preview.
func (p rewritePathPrefixParams) dryRun() bool {
	dry, _ := opmode.ResolveDryRun("maintenance.rewrite-path-prefix", p.DryRun, p.DryRunCamel)
	return dry
}

// rewritePathPrefixStore is HEAD's store: every method is on database.Store, so
// no AsCapability unwrap is needed and nothing silently misses against a
// Store-embedding decorator. The core itself takes the two halves below.
type rewritePathPrefixStore interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	LiveBookIDsAtPath(path string) ([]string, error)
	rewritePathPrefixWriter
}

// rewritePathPrefixHeadBase is the reads HEAD's store answers directly.
type rewritePathPrefixHeadBase interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	LiveBookIDsAtPath(path string) ([]string, error)
}

// rewritePathPrefixHeadReads is HEAD's reads: the retired-aware list resolves
// through the store's capability (database.AllBookFilesCoreIncludingRetired),
// which fails closed.
type rewritePathPrefixHeadReads struct {
	rewritePathPrefixHeadBase
}

func (s rewritePathPrefixHeadReads) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return database.AllBookFilesCoreIncludingRetired(s.rewritePathPrefixHeadBase)
}

// rewritePathPrefixHeadEnv is the env HEAD's shell (and the tests that call the
// planner directly) hand the core.
func rewritePathPrefixHeadEnv(store rewritePathPrefixStore, scan ScanController, live bool, reporter sdk.Reporter) rewritePathPrefixEnv {
	env := rewritePathPrefixEnv{
		t6g7Env: t6g7HeadEnv(reporter, live),
		Store:   rewritePathPrefixHeadReads{store},
	}
	if live {
		env.Writer = store
		env.StandDown = t6g7HeadStandDown(scan, reporter)
	}
	return env
}

func (p *Plugin) rewritePathPrefixDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.rewrite-path-prefix",
		Preview:         sdk.PreviewSpec{Params: rewritePathPrefixParams{}},
		Plugin:          "maintenance",
		DisplayName:     "Rewrite a stored path prefix after a folder rename",
		Description:     rewritePathPrefixHelp,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.rewrite-path-prefix",
		// Declared write-set (dispatcher Gate 3b). BOTH resources: unlike
		// missing-file-repoint, which touches only book_file rows, this op also
		// rewrites Book.FilePath, so declaring only ResBookFiles would let it run
		// beside a book-writing op.
		Writes: []sdk.Resource{sdk.ResBooks, sdk.ResBookFiles},
		// ResumeRestart with a checkpoint (run_cap.go). The rewrite itself is
		// safe to re-run — a rewritten row no longer matches old_prefix, so it is
		// not selected again, and nested prefixes are refused — but max (a
		// sample, default 500) took the NEXT max books on a plain re-run, for up
		// to twice the approved sample, and the per-row report was overwritten.
		// A resume now spends only what max has left and appends its report to
		// the interrupted attempt's.
		ResumePolicy: sdk.ResumeRestart,
		Liveness:     sdk.LivenessRunItems,
		Cancellable:  true,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runRewritePathPrefix(ctx, raw, reporter)
		},
	}
}

func (p *Plugin) runRewritePathPrefix(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return fmt.Errorf("rewrite-path-prefix: %w", err)
	}
	var params rewritePathPrefixParams
	if err := decodeStrictParams(rawParams, &params); err != nil {
		return fmt.Errorf("rewrite-path-prefix: decode params: %w", err)
	}
	if _, err := opmode.ResolveDryRun("maintenance.rewrite-path-prefix", params.DryRun, params.DryRunCamel); err != nil {
		return err
	}
	if err := rewritePathPrefixCheckParams(params); err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	// Resolve the report path before any work: a run that could not record its
	// decisions must fail with nothing done, not apply and then lose its record.
	reportPath, rpErr := p.resolveReportPath(params.ReportPath, opReportFileName(reporter, "rewrite-path-prefix"))
	if rpErr != nil {
		return fmt.Errorf("rewrite-path-prefix: %w", rpErr)
	}
	env := rewritePathPrefixHeadEnv(store, p.deps, !params.dryRun(), reporter)
	env.Resume = resume
	_, err = rewritePathPrefixRun(ctx, params, reportPath, env)
	return err
}
