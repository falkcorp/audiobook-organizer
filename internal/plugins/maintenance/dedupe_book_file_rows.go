// file: internal/plugins/maintenance/dedupe_book_file_rows.go
// guid: 1c7f4b93-6a05-42e8-9d31-8b0e5a2f7c46

package maintenance

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

// dedupeBookFileRowsKind is rule R3: the native kind of maintenance.dedupe-book-file-rows.
const dedupeBookFileRowsKind tasks.Kind = "books.maintenance.dedupe-book-file-rows"

// DedupeBookFileRowsParams are the JSON parameters for the duplicate book_file
// row cleanup.
type DedupeBookFileRowsParams struct {
	// Apply, when true, deletes the redundant rows. Default false — dry run.
	// Mirrors maintenance.title-repair's convention: a destructive op must be
	// asked for explicitly, never reached by forgetting a flag.
	Apply bool `json:"apply"`
	// Limit caps how many BOOKS are processed (0 = all). Useful for a canary.
	Limit int `json:"limit,omitempty"`
	// ReportPath overrides where the per-book TSV lands. Empty means a derived
	// path under {root_dir}/.reports/. The report is written on EVERY run, dry or apply,
	// so an operator always has the census the summary line only samples.
	ReportPath string `json:"reportPath,omitempty"`
	// PruneSuperseded folds a row whose file is GONE from disk into a sibling
	// row, in the same book and the same directory, whose file is present —
	// then the ordinary keeper/salvage/delete path removes it.
	//
	// These rows are left over from an organize or rename that recorded the new
	// path without retiring the old one. They are invisible while a book plays
	// (playback streams one track, the present one) and fatal to a download,
	// which fetches EVERY track and 404s on the first absent file. They also
	// deny the whole book a duration, because the duration pass cannot resolve
	// the segment.
	//
	// Folding requires EXACTLY ONE present file in that directory. With two,
	// which of them the absent row belonged to is a guess, and this op deletes
	// rows — it does not guess. A pointer of nil means enabled; send false to
	// restrict the run to exact duplicate paths.
	PruneSuperseded *bool `json:"pruneSuperseded,omitempty"`
	// BookIDs scopes the run: when non-empty, ONLY these books are visited, by
	// every mode, and Limit caps within them. Empty means the whole library.
	BookIDs []string `json:"book_ids,omitempty"`
	// CrossFolder enables the cross-folder purge, off by default: a row whose
	// file is MISSING is deleted when EXACTLY ONE present row in the same book
	// has the same basename (case-sensitive) and the same size_bytes, neither
	// path is under books/itunes/**, and an os.Stat at apply time confirms the
	// row's path is still absent and the twin's path still exists at that size.
	// It rides the ordinary keeper path, so the twin is salvaged from the row,
	// inherits its fingerprint windows, and the book's aggregates are
	// recomputed. See dedupe_book_file_rows_crossfolder.go.
	CrossFolder bool `json:"cross_folder,omitempty"`
	// RemoveRowIDs switches the op to remove-named-rows mode INSTEAD of the
	// sweep: each named row is removed when another present row in its book has
	// an identical file hash, or when ConfirmedDuplicate is set. Only the row is
	// removed; the file on disk is never touched. Preview unless Apply.
	RemoveRowIDs []string `json:"remove_row_ids,omitempty"`
	// ConfirmedDuplicate lets RemoveRowIDs remove a row with no hash twin. It
	// asserts a human has established the row is a duplicate (e.g. by
	// transcription); the op cannot check that claim, so it is never a default.
	ConfirmedDuplicate bool `json:"confirmed_duplicate,omitempty"`
	// WrongFile makes RemoveRowIDs remove rows that point at another book's
	// audio, INSTEAD of duplicates: the file at the row's path does not have the
	// row's recorded size, and another row of the book has a file that does. It is
	// the one mode that removes a row under books/itunes/**: only the row goes.
	// See dedupe_book_file_rows_wrongfile.go.
	WrongFile bool `json:"wrong_file,omitempty"`
	// WrongFileProof, keyed by row id, proves a WrongFile removal by content for
	// a row whose recorded size is absent or not the right file's.
	WrongFileProof map[string]WrongFileProof `json:"wrong_file_proof,omitempty"`
	// RestoreFromOp puts rows this op deleted back, INSTEAD of every other mode:
	// the id of the run that deleted them, with RestoreRowIDs naming the rows.
	RestoreFromOp string   `json:"restore_from_op,omitempty"`
	RestoreRowIDs []string `json:"restore_row_ids,omitempty"`
	// SkipPaths names audio files that no row names and that scans must leave
	// alone, INSTEAD of every other mode: files whose rows were taken off a book
	// before removals recorded that themselves. UnskipPaths takes files off that
	// list again. Neither touches a row or a file.
	SkipPaths   []string `json:"skip_paths,omitempty"`
	UnskipPaths []string `json:"unskip_paths,omitempty"`
}

// bookScope returns the trimmed, de-duplicated, sorted book_ids scope, or nil
// when the run is library-wide.
func (p DedupeBookFileRowsParams) bookScope() []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range p.BookIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// pruneSupersededEnabled reports the PruneSuperseded setting, default true.
func (p DedupeBookFileRowsParams) pruneSupersededEnabled() bool {
	return p.PruneSuperseded == nil || *p.PruneSuperseded
}

// dupGroup is one (book, file_path) that has more than one row.
type dupGroup struct {
	bookID   string
	filePath string
	rowIDs   []string // every row for this path, keeper first after ranking
}

// dupeReportRow is one affected book's line in the per-book TSV.
type dupeReportRow struct {
	BookID   string
	Title    string
	Rows     int  // book_file rows with a non-empty path
	Distinct int  // distinct file paths among them
	DupRows  int  // Rows - Distinct: what a full apply would remove
	DupHasFP bool // at least one REDUNDANT row carries an AcoustID fingerprint
}

// rankKeeper orders rows so the BEST-EVIDENCED row sorts first and therefore
// survives.
//
// 🔴 THE ORDER HERE IS DATA-LOSS-CRITICAL. This repo has already shipped bugs
// that wiped AcoustIDFingerprint (see the UpdateBookFile fingerprint-wipe
// incident). Deleting the wrong twin would destroy a fingerprint that took a
// full-file decode to produce, and nothing downstream would report it — the book
// would simply stop matching in dedup.
//
// Preference order, most to least important:
//  1. has an AcoustID fingerprint  — expensive to recompute, impossible to guess
//  2. has a non-zero duration      — the field this whole cleanup exists to fix
//  3. has a file hash              — used by integrity checks
//  4. lexicographically smallest ID — arbitrary but STABLE, so a dry run and the
//     apply that follows it choose the same keeper
//
// present, when non-nil, maps a file path to whether it exists on disk. A row
// whose file is PRESENT outranks every absent row regardless of the evidence
// the absent one carries — an absent row cannot be the survivor, because the
// survivor is the one a download and a duration probe have to be able to open.
// Its evidence is not lost: mergeMissingFields salvages every field the keeper
// lacks before the absent rows are deleted.
//
// nil (or a path missing from the map) disables the check, which is the
// same-path case: every row in that group shares one path, so presence cannot
// discriminate between them.
func rankKeeper(files []database.BookFile, present map[string]bool) []database.BookFile {
	out := append([]database.BookFile(nil), files...)
	isPresent := func(f database.BookFile) int {
		if present == nil {
			return 0
		}
		if present[f.FilePath] {
			return 1
		}
		return 0
	}
	score := func(f database.BookFile) (int, int, int) {
		fp, dur, hash := 0, 0, 0
		if len(f.AcoustIDFingerprint) > 0 {
			fp = 1
		}
		if _, known := f.DurationSec(); known {
			dur = 1
		}
		if strings.TrimSpace(f.FileHash) != "" {
			hash = 1
		}
		return fp, dur, hash
	}
	sort.SliceStable(out, func(i, j int) bool {
		if pi, pj := isPresent(out[i]), isPresent(out[j]); pi != pj {
			return pi > pj
		}
		fi, di, hi := score(out[i])
		fj, dj, hj := score(out[j])
		if fi != fj {
			return fi > fj
		}
		if di != dj {
			return di > dj
		}
		if hi != hj {
			return hi > hj
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// mergeMissingFields fills fields the keeper lacks from the twins about to be
// deleted, and reports whether anything was salvaged.
//
// Strictly additive: a field the keeper already has is never touched, so the
// merge can only ever recover data, never degrade it. The twins are scanned in
// ranked order, so the best-evidenced donor is consulted first.
func mergeMissingFields(keeper database.BookFile, twins []database.BookFile) (database.BookFile, bool) {
	changed := false
	for i := range twins {
		t := twins[i]
		if _, keeperKnown := keeper.DurationSec(); !keeperKnown {
			if sec, ok := t.DurationSec(); ok && keeper.SetMeasuredDuration(sec) == nil {
				changed = true
			}
		}
		// The print, its encoding version and its measured duration move as
		// ONE unit: copying only the bytes would put the twin's (possibly
		// legacy-era) print under the keeper's version — garbage certified
		// current — or strand a current print under version 0.
		if len(keeper.AcoustIDFingerprint) == 0 && len(t.AcoustIDFingerprint) > 0 {
			keeper.AcoustIDFingerprint = t.AcoustIDFingerprint
			keeper.AcoustIDFPVersion = t.AcoustIDFPVersion
			keeper.AcoustIDFingerprintDurationSec = t.AcoustIDFingerprintDurationSec
			changed = true
		}
		if strings.TrimSpace(keeper.FileHash) == "" && strings.TrimSpace(t.FileHash) != "" {
			keeper.FileHash = t.FileHash
			changed = true
		}
		if keeper.FileSize <= 0 && t.FileSize > 0 {
			keeper.FileSize = t.FileSize
			changed = true
		}
		// Duration alone (no print on the keeper) is the "has a print"
		// proxy; fill it only together with a print, above.
	}
	return keeper, changed
}

// dedupeBookFileRowsResult is the run's tallies. HEAD folds them into one summary
// line; the native run also returns them.
type dedupeBookFileRowsResult struct {
	// RemoveNamedOnly marks a remove_row_ids or restore_from_op run, which reports through its own
	// summary line and carries no sweep tallies.
	RemoveNamedOnly bool   `json:"remove_named_only,omitempty"`
	RowsScanned     int    `json:"rows_scanned"`
	BooksAffected   int    `json:"books_affected"`
	RedundantRows   int    `json:"redundant_rows"`
	SupersededRows  int    `json:"superseded_rows"`
	SupersededBooks int    `json:"superseded_books"`
	Deleted         int    `json:"deleted"`
	WouldDelete     int    `json:"would_delete"`
	Salvaged        int    `json:"salvaged"`
	Recomputed      int    `json:"recomputed"`
	Failed          int    `json:"failed"`
	ReportPath      string `json:"report_path,omitempty"`
}

// dedupeBookFileRowsEnv is what the core needs from its engine (rules R2 and R10).
type dedupeBookFileRowsEnv struct {
	t6g4Base
}

// t6g4DedupeRowsView is the one value the remove_row_ids helpers take as their
// t6g4DedupeRowsStore: reads through the env's store, writes through its writer.
type t6g4DedupeRowsView struct {
	t6g4Store
	t6g4Writer
}

// dedupeBookFileRowsNativeParams is DedupeBookFileRowsParams for the native run:
// the same fields, except the mode keys are only refusal markers (a live run
// applies, a preview reports).
type dedupeBookFileRowsNativeParams struct {
	Limit              int                       `json:"limit,omitempty"`
	ReportPath         string                    `json:"reportPath,omitempty"`
	PruneSuperseded    *bool                     `json:"pruneSuperseded,omitempty"`
	BookIDs            []string                  `json:"book_ids,omitempty"`
	CrossFolder        bool                      `json:"cross_folder,omitempty"`
	RemoveRowIDs       []string                  `json:"remove_row_ids,omitempty"`
	ConfirmedDuplicate bool                      `json:"confirmed_duplicate,omitempty"`
	WrongFile          bool                      `json:"wrong_file,omitempty"`
	WrongFileProof     map[string]WrongFileProof `json:"wrong_file_proof,omitempty"`
	RestoreFromOp      string                    `json:"restore_from_op,omitempty"`
	RestoreRowIDs      []string                  `json:"restore_row_ids,omitempty"`
	SkipPaths          []string                  `json:"skip_paths,omitempty"`
	UnskipPaths        []string                  `json:"unskip_paths,omitempty"`
	t6g4ModeKeys
}

// dedupeBookFileRowsKind is the native shell (rule R2 item 3). HEAD has a
// preview, so a preview run reads and reports and deletes nothing. DependsOn
// library.scan carries over as NotWhile, mapped by rule R3 (books.library.scan)
// and joined by books.library.scan-full, the full sweep's own kind that shares the
// scan's body and key (05-tasks 5T.8.2 rename map rule 4): a full sweep rewrites
// the same rows this run deletes.
func (p *Plugin) dedupeBookFileRowsKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(dedupeBookFileRowsKind, tasks.TaskSpec[dedupeBookFileRowsNativeParams, dedupeBookFileRowsResult]{
		Title: "De-duplicate book_file rows",
		Help:  "Finds books holding MORE THAN ONE book_file row for the same file_path and removes the redundant rows, then recomputes the book's aggregates. Duplicated rows inflate a book's total duration and file size by the duplication factor. Optional: book_ids scopes the run; cross_folder:true also deletes a missing row whose basename and size match exactly one present row in the same book; remove_row_ids removes named rows that have an identical-hash present twin (or confirmed_duplicate:true), or with wrong_file:true named rows whose file is other audio while another row of the book holds the right file (proven by the recorded size, or by wrong_file_proof:{row id:{file_hash,keeper_row_id,keeper_hash}}); restore_from_op with restore_row_ids puts back rows an earlier run deleted. A file that stays on disk after its row is removed is left alone by later scans; skip_paths lists more such files and unskip_paths lets scans see files again. A preview (the default) reports what it would remove and deletes nothing; start in live mode to delete.",
		// Declared write-set: never runs beside another op that rewrites
		// book_file rows, e.g. maintenance.fs-regroup-xml. HEAD declares
		// book_files only; the body also recomputes the book's aggregates
		// (RecomputeBookAggregates: books), carries a deleted row's
		// fingerprint windows to its twin (CarryOverFingerprintWindows:
		// fingerprint_index), repoints a deleted row's ABS sync file to its
		// twin (RepointSyncFile: sync_identity) and journals each deletion for
		// undo (CreateOperationChange: operations).
		// It also writes the per-book and per-row decisions TSVs under the
		// library root (files: bytes on disk, written outside the writer).
		// The file-row methods it calls recompute the books aggregate, so the row also carries
		// the rest of the ModifyBook row: metadata_cache, indexes (THE RULE, internal/maintenance/resources).
		Effects: tasks.Writes(t6g4Res(bookres.BookFiles, bookres.Books, bookres.MetadataCache, bookres.Indexes, bookres.FingerprintIndex, bookres.SyncIdentity, bookres.Operations, bookres.Files)...).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes)),
		Perms:   taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// HEAD is ResumeRestart with no checkpoint (a restartWithoutCheckpoint entry in
		// internal/arch: a removed duplicate row no longer matches the selection), so the 05-tasks mapping is
		// ResumeFromZero, not Continue (a resumed run re-enters Run from the top).
		Resume:          tasks.ResumeFromZero,
		Priority:        tasks.PriorityLow,
		ConcurrencyKey:  tasks.Key("books.maintenance.dedupe-book-file-rows"),
		Timeout:         2 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		NotWhile:        []tasks.Kind{"books.library.scan", "books.library.scan-full"},
		Schedule:        sched,
		Ready:           []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in dedupeBookFileRowsNativeParams) (dedupeBookFileRowsResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return dedupeBookFileRowsResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return dedupeBookFileRowsResult{}, err
			}
			return p.runDedupeBookFileRowsCore(rc.Context(), DedupeBookFileRowsParams{
				Apply: base.Live, Limit: in.Limit, ReportPath: in.ReportPath, PruneSuperseded: in.PruneSuperseded,
				BookIDs: in.BookIDs, CrossFolder: in.CrossFolder, RemoveRowIDs: in.RemoveRowIDs,
				ConfirmedDuplicate: in.ConfirmedDuplicate, WrongFile: in.WrongFile, WrongFileProof: in.WrongFileProof,
				RestoreFromOp: in.RestoreFromOp, RestoreRowIDs: in.RestoreRowIDs,
				SkipPaths: in.SkipPaths, UnskipPaths: in.UnskipPaths,
			}, dedupeBookFileRowsEnv{t6g4Base: base})
		},
	})
}

// runDedupeBookFileRowsCore is HEAD's body (rule R2 item 1) after the shell decoded
// params and resolved the store. It reads through env.Store and changes a row,
// a fingerprint window, the undo journal or a book aggregate only through env.Writer.
func (p *Plugin) runDedupeBookFileRowsCore(ctx context.Context, params DedupeBookFileRowsParams, env dedupeBookFileRowsEnv) (dedupeBookFileRowsResult, error) {
	store, w := env.Store, env.Writer
	if err := params.checkNamedModes(); err != nil {
		return dedupeBookFileRowsResult{}, err
	}
	if err := params.checkScanSkipModes(); err != nil {
		return dedupeBookFileRowsResult{}, err
	}
	// Resolve the report path before any work: with no reportPath and no usable
	// root_dir the run must fail with nothing done, not apply and then lose its record.
	reportMode := "dryrun"
	if params.Apply {
		reportMode = "apply"
	}
	reportPath, rpErr := t6g4ReportPath(env.Store, params.ReportPath, "dedupe-book-file-rows-"+reportMode+".tsv")
	if rpErr != nil {
		return dedupeBookFileRowsResult{}, fmt.Errorf("dedupe-book-file-rows: %w", rpErr)
	}
	// The "-decisions.tsv" file is written beside the report, so it is held to the
	// same rule before any work: a link planted at its name is refused here, not
	// found after an apply.
	if _, rpErr = t6g4ReportPath(env.Store, decisionsReportPath(reportPath), ""); rpErr != nil {
		return dedupeBookFileRowsResult{}, fmt.Errorf("dedupe-book-file-rows: decisions report: %w", rpErr)
	}
	log := env.Logger()
	scope := params.bookScope()
	log.Info("dedupe-book-file-rows: starting", "apply", params.Apply, "limit", params.Limit,
		"book_ids", len(scope), "cross_folder", params.CrossFolder, "remove_row_ids", len(params.RemoveRowIDs))

	// 🔴 FAIL CLOSED. A library.scan rewrites the same book_file rows this op
	// deletes, so a concurrent scan can resurrect a row we just collapsed or
	// mutate the keeper mid-flight. Applies refuse; a dry run is read-only and is
	// allowed through so an operator can still take the census during a scan.
	//
	// This is a POINT-IN-TIME check, not a lock: a scan enqueued one second later
	// is not caught. DependsOn (dedupeBookFileRowsDef) narrows that window at
	// dispatch. The op is not scan-proof; it is scan-aware.
	if params.Apply {
		if !store.HasOperationQueue() {
			return dedupeBookFileRowsResult{}, fmt.Errorf("dedupe-book-file-rows: cannot verify no library.scan is active; refusing to apply")
		}
		active, aerr := store.ListActiveOperationsV2()
		if aerr != nil {
			// Fail CLOSED: an unreadable queue is not proof of an idle queue.
			return dedupeBookFileRowsResult{}, fmt.Errorf("dedupe-book-file-rows: cannot list active operations; refusing to apply: %w", aerr)
		}
		for _, op := range active {
			if op.DefID == "library.scan" && (op.Status == "running" || op.Status == "queued") {
				// A ZOMBIE 'running' ROW WITH NO LIVE HANDLE ALSO LANDS HERE, and
				// that is the safe direction — say so, or the next operator reads
				// this as the op being broken instead of the queue being stale.
				return dedupeBookFileRowsResult{}, fmt.Errorf(
					"dedupe-book-file-rows: library.scan is %s (op %s); refusing to apply — a running scan "+
						"rewrites the rows this op deletes. If that scan is a stale/zombie row with no live "+
						"handle, clear it before re-running rather than bypassing this check",
					op.Status, op.ID)
			}
		}
	}

	if params.RestoreFromOp != "" {
		return dedupeBookFileRowsResult{RemoveNamedOnly: true}, p.finishRestoreNamedRows(t6g4DedupeRowsView{store, w}, params, reportPath, env.reporter(ctx))
	}

	if len(params.SkipPaths)+len(params.UnskipPaths) > 0 {
		return dedupeBookFileRowsResult{RemoveNamedOnly: true}, p.finishScanSkipPaths(t6g4DedupeRowsView{store, w}, params, env.OpID, reportPath, env.reporter(ctx))
	}

	// PASS 1 — cheap. The Core projection is a memdb read, so it is fast enough
	// to sweep the whole library, and file_path is all we need to FIND duplicates.
	//
	// It is deliberately NOT used to DECIDE anything: the Core projection does not
	// carry AcoustIDFingerprint, so choosing a keeper from it would be choosing
	// blind on the one field we must not lose.
	cores, err := store.GetAllBookFilesCore()
	if err != nil {
		return dedupeBookFileRowsResult{}, fmt.Errorf("scan book_files: %w", err)
	}
	// Captured ONCE, outside any worker: every journal row this run writes is
	// tagged with the same operation id so GetOperationChanges(opID) returns the
	// whole deletion set. ReporterOpID degrades to "" for a reporter that cannot
	// say (a fake, by design) — that is a WARN, never a refusal: the rows still
	// carry the full BookFile in OldValue and stay reachable via GetBookChanges.
	opID := env.OpID
	if opID == "" {
		log.Warn("dedupe-book-file-rows: no operation id; journal rows will be uncorrelated")
	}

	// remove_row_ids runs INSTEAD of the sweep: it is an explicit, named-row
	// removal and must not quietly bring a library-wide dedupe along with it.
	if len(params.RemoveRowIDs) > 0 {
		return dedupeBookFileRowsResult{RemoveNamedOnly: true}, p.finishRemoveNamedRows(t6g4DedupeRowsView{store, w}, params, cores, opID, reportPath, env.reporter(ctx))
	}

	inScope := make(map[string]bool, len(scope))
	for _, id := range scope {
		inScope[id] = true
	}
	byBookPath := map[string][]string{}
	for i := range cores {
		c := cores[i]
		if c.BookID == "" || strings.TrimSpace(c.FilePath) == "" {
			// Orphan (empty BookID) and pathless rows are not this op's. No other op
			// owns the pathless ones either: orphan-book-files-cleanup tests only
			// BookID == "". Tracked in TODO.md as "Pathless book_file rows".
			continue
		}
		if len(inScope) > 0 && !inScope[c.BookID] {
			continue // book_ids scope: nothing outside it is even counted
		}
		key := c.BookID + "\x00" + c.FilePath
		byBookPath[key] = append(byBookPath[key], c.ID)
	}

	affected := map[string][]dupGroup{} // bookID -> duplicate groups
	dupRows := 0
	for key, ids := range byBookPath {
		if len(ids) < 2 {
			continue
		}
		parts := strings.SplitN(key, "\x00", 2)
		g := dupGroup{bookID: parts[0], filePath: parts[1], rowIDs: ids}
		affected[g.bookID] = append(affected[g.bookID], g)
		dupRows += len(ids) - 1
	}

	// Books that hold no exact-duplicate path but DO hold two or more distinct
	// paths in one directory: the only shape a superseded row can take, since
	// folding is same-directory by definition. Without this the sweep never
	// looks at them — the reported book had one real file and one leftover row
	// under DIFFERENT names, so it matched no duplicate-path group at all and
	// was invisible to this op.
	//
	// The candidate test costs nothing: byBookPath's keys are already one per
	// distinct (book, path), so counting them per directory needs no extra
	// read. Deciding which of those rows is actually absent is a stat, and it
	// happens per book in the pool below. This op runs on the server, where the
	// library is a local filesystem.
	supersededCandidates := 0
	if params.pruneSupersededEnabled() {
		perBookDir := map[string]int{}
		for key := range byBookPath {
			parts := strings.SplitN(key, "\x00", 2)
			if len(parts) != 2 {
				continue
			}
			perBookDir[parts[0]+"\x00"+filepath.Dir(parts[1])]++
		}
		for key, n := range perBookDir {
			if n < 2 {
				continue
			}
			bookID, _, _ := strings.Cut(key, "\x00")
			if _, ok := affected[bookID]; !ok {
				affected[bookID] = nil // visited for folding only
				supersededCandidates++
			}
		}
	}

	// Cross-folder candidates: a book where one basename sits at two or more
	// distinct paths — the only shape a cross-folder twin can take. Like the
	// same-folder candidates above this costs no extra read; which of those
	// paths is actually absent is decided by a stat per book in the pool.
	crossFolderCandidates := 0
	if params.CrossFolder {
		perBookBase := map[string]int{}
		for key := range byBookPath {
			parts := strings.SplitN(key, "\x00", 2)
			if len(parts) != 2 {
				continue
			}
			perBookBase[parts[0]+"\x00"+filepath.Base(parts[1])]++
		}
		for key, n := range perBookBase {
			if n < 2 {
				continue
			}
			bookID, _, _ := strings.Cut(key, "\x00")
			if _, ok := affected[bookID]; !ok {
				affected[bookID] = nil // visited for cross-folder purging only
				crossFolderCandidates++
			}
		}
	}

	// A scoped run visits EVERY scoped book that has rows, not only those the
	// cheap candidate filters above picked out: an owner who names a book is
	// owed a decision (and a skip reason) for each missing row in it, which a
	// book with no candidate shape would otherwise never get.
	//
	// A scoped book that holds no book_file rows at all is almost certainly a
	// typo in the request; say so rather than let it vanish into "0 affected".
	scopedOnly := 0
	if len(scope) > 0 {
		hasRows := map[string]bool{}
		for key := range byBookPath {
			hasRows[strings.SplitN(key, "\x00", 2)[0]] = true
		}
		for _, id := range scope {
			if !hasRows[id] {
				env.Log(slog.LevelWarn, fmt.Sprintf("dedupe-book-file-rows: book_ids entry %s has no book_file rows with a path", id))
				continue
			}
			if _, ok := affected[id]; !ok {
				affected[id] = nil
				scopedOnly++
			}
		}
	}

	bookIDs := make([]string, 0, len(affected))
	for id := range affected {
		bookIDs = append(bookIDs, id)
	}
	sort.Strings(bookIDs) // deterministic order so runs are comparable
	if params.Limit > 0 && len(bookIDs) > params.Limit {
		bookIDs = bookIDs[:params.Limit]
	}

	log.Info("dedupe-book-file-rows: scan complete",
		"total_rows", len(cores),
		"books_affected", len(affected),
		"redundant_rows", dupRows)

	env.Log(slog.LevelInfo, fmt.Sprintf(
		"%d book(s) hold duplicate book_file rows (%d redundant rows); %d more visited for superseded-row folding; %d more for cross-folder purging; %d more because book_ids named them",
		len(affected)-supersededCandidates-crossFolderCandidates-scopedOnly, dupRows, supersededCandidates,
		crossFolderCandidates, scopedOnly))

	// 🔒 Counters are touched by every worker — see the pool below. A single mutex
	// is right here: contention is negligible against per-book DB work, and the
	// alternative (five atomics plus a locked slice) buys nothing but subtlety.
	var mu sync.Mutex
	var deleted, wouldDelete, failed, recomputed, salvaged int
	// Superseded rows folded into a present sibling, and the books holding
	// them. Reported separately from exact duplicates: they are a different
	// defect with a different cause (an organize that recorded the new path
	// without retiring the old one) and an operator reading a dry run needs to
	// see which of the two a number came from.
	var supersededRows, supersededBooks int
	var examples []string
	var reportRows []dupeReportRow // appended by every worker: always under mu
	// Per-row cross-folder decisions (would delete, skipped, deleted, failed):
	// appended by every worker, always under mu.
	var decisions []bookFileRowDecision
	// Per-row decisions are tracked for a cross-folder or a scoped run: those
	// are the runs an owner approves row by row. A library-wide exact-duplicate
	// sweep keeps its per-book report only, rather than logging every row.
	trackRows := params.CrossFolder || len(scope) > 0

	// PASS 2 — per affected book only, so the expensive full-fidelity read is paid
	// for the handful of books that need it rather than the whole library.
	//
	// ⚡ PARALLEL BY BOOK. This was a plain sequential `for range bookIDs`, which
	// CLAUDE.md's concurrency rule forbids for a whole-library loop doing per-item
	// DB work — and the first full production run proved why: ~1.7 minutes per book
	// meant 176 books could not finish inside the op's own 2-hour timeout.
	//
	// 🔑 SAFE BECAUSE THE PARTITION IS DISJOINT. Every unit of work is one bookID,
	// and a book_file row belongs to exactly one book, so two workers can never
	// touch the same row, the same keeper decision, or the same
	// RecomputeBookAggregates target. This is the partition-into-disjoint-sets case
	// the concurrency rule calls for, NOT a naive fan-out over shared state.
	//
	// RunItems also fixes the liveness problem properly: it stamps UpdateProgress as
	// each book COMPLETES, via a monotonic atomic counter that stays ordered even
	// when books finish out of order. The stuck-op watchdog therefore sees progress
	// on every completion rather than once per sequential step.
	eachOpts := t6g4EachOpts{
		Concurrency: t6g4CPU,
		// Collect: a single failing book must not abandon the other 175.
		// Per-book failures are already counted and logged above, and the callback
		// returns nil for them, so this mainly governs cancellation semantics.
		Collect: true,
		PureLabel: func(i, total int) string {
			return fmt.Sprintf("book %d/%d", i+1, total)
		},
	}
	// The width the loop declares (CPU() at both shells), capped at the books:
	// HEAD's min(runtime.NumCPU(), len(bookIDs)) read through the same Parallelism.
	workers := t6g4WorkersFor(eachOpts, len(bookIDs))
	log.Info("dedupe-book-file-rows: processing books in parallel",
		"books", len(bookIDs), "workers", workers)

	// opID was captured once, before PASS 1, so every worker tags its journal
	// rows with the same operation id.
	runErr := env.Each(ctx, len(bookIDs), eachOpts, func(ctx context.Context, bookIdx int) error {
		bookID := bookIDs[bookIdx]
		// GetBookFiles reads Pebble directly (raw prefix iteration), NOT memdb, so
		// AcoustIDFingerprint is present and un-stripped here. That is exactly why
		// the keeper decision happens in this pass and not the previous one.
		release, lockErr := booklock.Hold(ctx, bookID)
		if lockErr != nil {
			return lockErr
		}
		defer release()
		files, ferr := store.GetBookFiles(bookID)
		if ferr != nil {
			mu.Lock()
			failed++
			mu.Unlock()
			log.Warn("dedupe-book-file-rows: GetBookFiles failed", "book_id", bookID, "err", ferr)
			// nil, not the error: one unreadable book must not abort the sweep.
			return nil
		}
		byPath := map[string][]database.BookFile{}
		for fi := range files {
			f := files[fi]
			if strings.TrimSpace(f.FilePath) == "" {
				continue
			}
			byPath[f.FilePath] = append(byPath[f.FilePath], f)
		}
		totalRows := 0
		for _, rs := range byPath {
			totalRows += len(rs)
		}

		// Presence is read ONCE per distinct path, before any folding, and the
		// same map is handed to rankKeeper below so the keeper decision and the
		// folding decision can never disagree about which files exist.
		present := make(map[string]bool, len(byPath))
		for path := range byPath {
			fi, serr := os.Stat(path)
			present[path] = serr == nil && fi.Mode().IsRegular()
		}

		// Fold superseded rows into their surviving sibling. Only within one
		// directory, and only where that directory holds EXACTLY ONE present
		// file: with two, which of them an absent row belonged to is a guess.
		supersededHere := 0
		if params.pruneSupersededEnabled() {
			byDir := map[string][]string{}
			for path := range byPath {
				byDir[filepath.Dir(path)] = append(byDir[filepath.Dir(path)], path)
			}
			for _, paths := range byDir {
				var here, gone []string
				for _, path := range paths {
					if present[path] {
						here = append(here, path)
					} else {
						gone = append(gone, path)
					}
				}
				if len(here) != 1 || len(gone) == 0 {
					continue
				}
				// Deterministic: a book with several absent rows must fold them
				// in a fixed order so two runs produce the same report.
				sort.Strings(gone)
				for _, g := range gone {
					supersededHere += len(byPath[g])
					byPath[here[0]] = append(byPath[here[0]], byPath[g]...)
					delete(byPath, g)
				}
			}
		}
		if supersededHere > 0 {
			mu.Lock()
			supersededRows += supersededHere
			supersededBooks++
			mu.Unlock()
		}

		// Cross-folder purge: a MISSING row left after the same-folder fold is
		// moved into the group of its ONE present same-basename, same-size twin,
		// so the ordinary keeper path below handles it exactly like any other
		// redundant row — present outranks absent (the twin keeps), salvage,
		// window carry-over, journal, batched delete, recompute. crossRows
		// remembers which donors arrived this way, because those alone need the
		// apply-time re-stat.
		crossRows := map[string]bookFileRowDecision{}
		if params.CrossFolder {
			var candidates []database.BookFile
			for path, rows := range byPath {
				if !present[path] {
					candidates = append(candidates, rows...)
				}
			}
			purges, skips := planCrossFolderPurges(bookID, candidates, files, present)
			for _, d := range purges {
				var stay []database.BookFile
				for _, r := range byPath[d.Path] {
					if r.ID == d.RowID {
						byPath[d.TwinPath] = append(byPath[d.TwinPath], r)
					} else {
						stay = append(stay, r)
					}
				}
				if len(stay) == 0 {
					delete(byPath, d.Path)
				} else {
					byPath[d.Path] = stay
				}
				crossRows[d.RowID] = d
			}
			if len(skips) > 0 {
				mu.Lock()
				decisions = append(decisions, skips...)
				mu.Unlock()
			}
		}
		// Decisions for every row queued for deletion in this book (when rows
		// are tracked), so each outcome is reported once the batched delete has
		// run.
		var queuedDecisions []bookFileRowDecision

		distinct := len(byPath)
		dupHasFP := false

		changedThisBook := false
		// Redundant row IDs accumulate here and are deleted in ONE batch call after
		// the group loop, instead of one DeleteBookFile per row.
		//
		// 🔴 THE SALVAGE WRITE BELOW MUST NOT JOIN THIS BATCH. Rescued keeper fields
		// have to be COMMITTED BEFORE their donor rows are deleted, and the whole
		// point of the "if the salvage write fails, skip this group" escape is that
		// the donors are still there to try again from. Folding the salvage into an
		// atomic delete batch silently removes that escape: the group would either
		// commit both or neither, which sounds safer but actually means a keeper
		// whose salvage write failed can no longer be repaired from its twins on the
		// next run, because "neither" is indistinguishable from "nothing to do".
		// Losing a duration is recoverable; losing it while also deleting the only
		// other copy is not. That asymmetry is why the two commits stay separate and
		// ordered. This is the repo's dominant incident class (fingerprint /
		// Author / Series wipes on write-back) — do not "simplify" this.
		//
		// Accumulating across groups keeps that ordering STRONGER, not weaker: every
		// salvage in this book commits before any donor in this book is deleted, and
		// a group whose salvage failed simply never enters the accumulator.
		//
		// pendingRows holds the SAME rows as pendingDeletes, in the same order,
		// because a delete has to be journaled with its whole content and an ID
		// alone cannot be replayed back into a row. The two are appended together
		// in one place below, AFTER the salvage-failure escape — appending
		// anywhere else desynchronises them and would journal a row that was
		// never deleted (or worse, delete one that was never journaled).
		var pendingDeletes []string
		var pendingRows []database.BookFile
		for path, rows := range byPath {
			if len(rows) < 2 {
				continue
			}
			ranked := rankKeeper(rows, present)
			keeper, redundant := ranked[0], ranked[1:]

			// Cross-folder donors: a preview records them; an apply re-stats both
			// paths NOW, immediately before any write for this group, and drops
			// a donor whose evidence no longer holds. Filtering happens before
			// the salvage, so a dropped donor contributes nothing to the keeper.
			// A group whose salvage or window carry-over fails is left intact;
			// its donors' decisions, already queued below, are then reported
			// as failed and un-queued so the book's outcome stays truthful.
			groupQueuedStart := len(queuedDecisions)
			failGroupQueued := func(reason string) {
				mu.Lock()
				for _, d := range queuedDecisions[groupQueuedStart:] {
					d.Action, d.Reason = decisionFailed, reason
					decisions = append(decisions, d)
				}
				mu.Unlock()
				queuedDecisions = queuedDecisions[:groupQueuedStart]
			}
			if len(crossRows) > 0 {
				var kept []database.BookFile
				for _, r := range redundant {
					d, isCross := crossRows[r.ID]
					switch {
					case !isCross:
						kept = append(kept, r)
					case !params.Apply:
						mu.Lock()
						decisions = append(decisions, d)
						mu.Unlock()
						kept = append(kept, r)
					default:
						if ok, why := verifyCrossFolderPurge(d, crossFolderApplyStat); !ok {
							d.Action, d.Reason = decisionSkip, why
							mu.Lock()
							decisions = append(decisions, d)
							mu.Unlock()
							continue
						}
						kept = append(kept, r)
						queuedDecisions = append(queuedDecisions, d)
					}
				}
				redundant = kept
				if len(redundant) == 0 {
					continue
				}
			}
			// Every OTHER redundant row — an exact duplicate of the keeper's
			// path, or a same-folder fold — gets a decision too when rows are
			// tracked, so a scoped or cross-folder preview is the complete list
			// of what the matching apply deletes, not just the cross-folder part.
			if trackRows {
				for _, r := range redundant {
					if _, isCross := crossRows[r.ID]; isCross {
						continue
					}
					d := bookFileRowDecision{Mode: decisionModeSameFolder, Action: decisionWouldDelete,
						BookID: bookID, RowID: r.ID, Path: r.FilePath, Size: r.FileSize,
						TwinRowID: keeper.ID, TwinPath: keeper.FilePath}
					if r.FilePath == keeper.FilePath {
						d.Mode = decisionModeExactDuplicate
					}
					if params.Apply {
						queuedDecisions = append(queuedDecisions, d)
					} else {
						mu.Lock()
						decisions = append(decisions, d)
						mu.Unlock()
					}
				}
			}
			// Read BEFORE mergeMissingFields, which may copy a twin's fingerprint
			// onto the keeper: the report column is about the rows being removed.
			for ri := 0; ri < len(redundant) && !dupHasFP; ri++ {
				dupHasFP = len(redundant[ri].AcoustIDFingerprint) > 0
			}

			// 🔴 MERGE, DON'T JUST PICK. Ranking alone chooses a whole ROW, so a
			// keeper that carries a fingerprint but no duration silently loses the
			// duration held by one of its twins.
			//
			// This was originally written up as an observed loss on "The Trapped Mind
			// Project", which read 0.00h after its 130 rows were collapsed. That was
			// WRONG and is retracted: the book's entire audio is a 13.5-second,
			// 91,958-byte MP3, the surviving row matches the file exactly, and 0.00h
			// is simply what 13 seconds renders as. A later full-library dry run
			// confirmed it — "would salvage fields on 0 keepers" across all 194 books.
			//
			// The guard stays because the hazard is real even though this was not an
			// instance of it. Treat it as defence, not as a fix for a known incident.
			//
			// So salvage every field the keeper is missing before its twins are
			// deleted. Only ever FILLS empty fields — a value the keeper already has
			// always wins, so this can never overwrite good data with worse.
			merged, changed := mergeMissingFields(keeper, redundant)
			keeper = merged

			mu.Lock()
			if len(examples) < 10 {
				examples = append(examples, fmt.Sprintf("%s: %d rows for %q (keeping %s)",
					bookID, len(rows), shortPath(path), keeper.ID))
			}
			mu.Unlock()

			if !params.Apply {
				mu.Lock()
				wouldDelete += len(redundant)
				if changed {
					salvaged++
				}
				mu.Unlock()
				continue
			}

			// Persist the salvaged fields BEFORE deleting the donors. If the write
			// fails we skip this group entirely rather than delete rows whose data
			// was never rescued — losing a duration is recoverable, losing it while
			// also deleting the only copy is not.
			if changed {
				if uerr := w.UpdateBookFile(keeper.ID, &keeper); uerr != nil {
					mu.Lock()
					failed++
					mu.Unlock()
					log.Warn("dedupe-book-file-rows: could not persist salvaged fields; leaving this group intact",
						"book_id", bookID, "keeper", keeper.ID, "err", uerr)
					failGroupQueued("could not persist salvaged fields: " + uerr.Error())
					continue
				}
				mu.Lock()
				salvaged++
				mu.Unlock()
			}

			// Move the donors' fingerprint windows onto the keeper BEFORE the
			// donors are queued: DeleteBookFilesByIDs cascades a row's windows,
			// so a donor deleted first takes its windows with it. The rows are
			// the same file, so the windows describe the keeper too; the
			// keeper's own window wins on a slot collision.
			//
			// ONE call per group, so the keeper is resolved at most once. A
			// group whose donors hold no windows (every group until windows are
			// computed) is a strict no-op in the store — no keeper lookup, no
			// error — so this can only skip a group that actually has windows to
			// lose. Such a failure leaves the whole group intact, like a failed
			// salvage; the next run retries.
			donorRefs := make([]database.FingerprintWindowRef, 0, len(redundant))
			for ri := range redundant {
				donorRefs = append(donorRefs, database.FileWindowRef(redundant[ri].ID))
			}
			if _, cerr := w.CarryOverFingerprintWindows(donorRefs, database.FileWindowRef(keeper.ID)); cerr != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				log.Warn("dedupe-book-file-rows: could not carry fingerprint windows to the keeper; leaving this group intact",
					"book_id", bookID, "keeper", keeper.ID, "donors", len(redundant), "err", cerr)
				failGroupQueued("could not carry fingerprint windows to the twin: " + cerr.Error())
				continue
			}

			// Repoint each donor's ABS sync file onto the keeper BEFORE the donors
			// are queued. A sync file names one book_file row (CurrentFileID), and
			// the ABS stream route answers 404 "no_bookfile_row" for a sync file
			// whose row is gone, so a phone app that downloaded or streams a donor's
			// ino would lose that track after the delete. The donors are the same
			// file as the keeper, so the keeper is the right target: this is the
			// REPOINT the never-delete rule asks for, applied to the one thing that
			// references a book_file row by id. A failure leaves the group intact,
			// like a failed window carry-over; the next run retries.
			repointFailed := false
			for ri := range redundant {
				if rerr := w.RepointSyncFile(bookID, redundant[ri].ID, keeper.ID); rerr != nil {
					mu.Lock()
					failed++
					mu.Unlock()
					log.Warn("dedupe-book-file-rows: could not repoint a sync file to the keeper; leaving this group intact",
						"book_id", bookID, "keeper", keeper.ID, "donor", redundant[ri].ID, "err", rerr)
					failGroupQueued("could not repoint the sync file to the twin: " + rerr.Error())
					repointFailed = true
					break
				}
			}
			if repointFailed {
				continue
			}

			// Salvage and window carry-over for this group are committed; its
			// donors may now be queued.
			for ri := range redundant {
				pendingDeletes = append(pendingDeletes, redundant[ri].ID)
				pendingRows = append(pendingRows, redundant[ri])
			}
		}

		// Report row for this book, built from the Pebble read above so it
		// describes the same rows the keeper decision saw. Recorded in dry runs and
		// applies alike, before any delete, so an apply's report says what it
		// FOUND, not what survived. A failed title lookup leaves the title empty:
		// the report is diagnostic and must never abort a book.
		if totalRows > distinct {
			title := ""
			if b, berr := store.GetBookByID(bookID); berr == nil && b != nil {
				title = b.Title
			}
			mu.Lock()
			reportRows = append(reportRows, dupeReportRow{
				BookID: bookID, Title: title, Rows: totalRows, Distinct: distinct,
				DupRows: totalRows - distinct, DupHasFP: dupHasFP,
			})
			mu.Unlock()
		}

		// One batched delete for the whole book. DeleteBookFilesByIDs decides every
		// refusal over the whole call before it commits anything, so a book of up to
		// 64 queued rows goes entirely or not at all. A larger one commits in chunks
		// and a later chunk can still fail (a row changed or moved after the check),
		// leaving the earlier chunks deleted: journalAndDeleteBookFiles then returns
		// the ids that are gone, and only those are reported deleted, counted and
		// recomputed. The rows that survive are re-read and collapsed by the next
		// run, so the failure costs a re-run and nothing else.
		if len(pendingDeletes) > 0 {
			// Journal first, then one batched delete — journalAndDeleteBookFiles
			// holds the ordering rationale. A failure may leave some of this
			// book's queued rows deleted (the chunks that committed) and the
			// rest intact; gone names the former. The op is idempotent, so the
			// cost is one more run, and one book's failure must not abandon the
			// others.
			gone, derr := journalAndDeleteBookFiles(w, opID, bookID, pendingRows)
			serr := skipRemovedFilesInScans(w, opID, pendingRows, gone)
			if serr != nil {
				log.Warn("dedupe-book-file-rows: the next scan may add this book's removed files again", "book_id", bookID, "err", serr)
			}
			mu.Lock()
			if derr != nil {
				failed++
			}
			if serr != nil {
				failed++
			}
			deleted += len(gone)
			for _, d := range queuedDecisions {
				if derr == nil || gone[d.RowID] {
					d.Action = decisionDeleted
				} else {
					d.Action, d.Reason = decisionFailed, derr.Error()
				}
				decisions = append(decisions, d)
			}
			mu.Unlock()
			if derr != nil {
				log.Warn("dedupe-book-file-rows: journal or batched delete failed; the rows not listed as deleted are intact",
					"book_id", bookID, "rows", len(pendingDeletes), "deleted", len(gone), "err", derr)
			}
			changedThisBook = len(gone) > 0
		}

		// Totals are a plain sum over the surviving rows, so they are only correct
		// once the redundant rows are gone — recompute AFTER deleting, per book.
		// Safe to do inside a worker: this book's rows belong to no other worker.
		//
		// This LOOKS redundant now that DeleteBookFilesByIDs already notifies once
		// per affected book, and it is nearly free rather than actually redundant:
		// RecomputeBookAggregates early-returns when neither Duration nor FileSize
		// changed, which is exactly the state the batch delete just left the book
		// in. Keep it anyway — it is what feeds the `recomputed` counter this op
		// reports, and it is the only recompute that happens on the paths where the
		// batch delete was skipped. Removing it would silently zero a counter the
		// op's output is read for.
		if params.Apply && changedThisBook {
			if rerr := w.RecomputeBookAggregates(bookID); rerr != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				log.Warn("dedupe-book-file-rows: RecomputeBookAggregates failed",
					"book_id", bookID, "err", rerr)
			} else {
				mu.Lock()
				recomputed++
				mu.Unlock()
			}
		}
		// No explicit progress call: RunItems stamps UpdateProgress as each book
		// completes, using a monotonic counter that stays ordered even when books
		// finish out of order. That is also what keeps the stuck-op watchdog fed.
		return nil
	})
	res := dedupeBookFileRowsResult{
		RowsScanned: len(cores), BooksAffected: len(affected), RedundantRows: dupRows,
		SupersededRows: supersededRows, SupersededBooks: supersededBooks,
		Deleted: deleted, WouldDelete: wouldDelete, Salvaged: salvaged, Recomputed: recomputed,
		Failed: failed, ReportPath: reportPath,
	}
	if runErr != nil && ctx.Err() != nil {
		// Cancelled or timed out. Everything already committed stays correct — books
		// are independent and the op is idempotent — so report and let a re-run
		// pick up the remainder rather than pretending the work was lost.
		log.Warn("dedupe-book-file-rows: cancelled", "deleted", deleted, "books", len(bookIDs))
		return res, ctx.Err()
	}
	if runErr != nil {
		log.Warn("dedupe-book-file-rows: some books failed", "err", runErr)
	}

	// Per-book census. Workers finish out of order, so sort by book ID: the
	// file has to be diffable between a dry run and the apply that follows it.
	sort.Slice(reportRows, func(i, j int) bool { return reportRows[i].BookID < reportRows[j].BookID })
	// A Limit-capped run covers only the processed subset; say so, or a canary
	// report reads as the whole census. Books whose GetBookFiles failed have no
	// row either, so report rows and books_affected can legitimately differ.
	limited := len(bookIDs) < len(affected)
	reportNote := fmt.Sprintf("report: %s (%d books)", reportPath, len(reportRows))
	if werr := writeDupeRowsReport(reportPath, reportRows); werr != nil {
		log.Warn("dedupe-book-file-rows: could not write report", "path", reportPath, "err", werr, "rows", len(reportRows))
		reportNote = "report: FAILED to write " + reportPath
	} else {
		log.Info("dedupe-book-file-rows: wrote report", "path", reportPath, "rows", len(reportRows),
			"books_processed", len(bookIDs), "books_affected", len(affected), "limited", limited)
	}
	if limited {
		reportNote += fmt.Sprintf(", limit %d of %d affected books", len(bookIDs), len(affected))
	}
	crossNote := ""
	if trackRows {
		crossNote = " | rows: " + p.emitRowDecisions(decisions, decisionsReportPath(reportPath), env.reporter(ctx))
	}

	verb := fmt.Sprintf("would delete %d (would salvage fields on %d keepers)", wouldDelete, salvaged)
	if params.Apply {
		verb = fmt.Sprintf("deleted %d (salvaged fields on %d keepers, recomputed %d books)",
			deleted, salvaged, recomputed)
	}
	// ⚠️ Operational note, learned the hard way on the first canary: the corrected
	// totals are NOT visible until memdb catches up. Immediately after an apply the
	// list projection still reported the pre-delete duration and file count, and a
	// service restart was what surfaced the (already correct) values. Say so, or
	// the next operator concludes the op did nothing.
	summary := fmt.Sprintf(
		"dedupe-book-file-rows: %d rows scanned, %d books affected, %d redundant rows, "+
			"%d superseded rows in %d books (file gone, one present sibling in the same folder), %s, failed %d "+
			"| %s%s | NOTE: corrected totals may not appear until memdb refreshes (restart) | e.g. %s",
		len(cores), len(affected), dupRows, supersededRows, supersededBooks, verb, failed, reportNote, crossNote,
		strings.Join(examples, "; "))
	env.Log(slog.LevelInfo, summary)
	env.Progress(len(bookIDs), len(bookIDs), summary)
	return res, nil
}

// writeDupeRowsReport dumps EVERY affected book and its duplication shape as a
// TSV. Written on dry runs as well as applies: the dry run is the artifact an
// owner approves an apply from, and a log line capped at ten examples is not
// that. Zero rows still writes the header, so "ran and found nothing" is
// distinguishable from "did not run". Shaped after writeReapReport.
func writeDupeRowsReport(path string, rows []dupeReportRow) error {
	// Titles are user data; a tab or newline would silently shift columns.
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace
	var b strings.Builder
	b.WriteString("book_id\ttitle\trows\tdistinct\tdup_rows\thas_fingerprint_on_dupe\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "%s\t%s\t%d\t%d\t%d\t%t\n",
			clean(r.BookID), clean(r.Title), r.Rows, r.Distinct, r.DupRows, r.DupHasFP)
	}
	return library.WriteReportFile(path, []byte(b.String()), library.FileMode)
}

// shortPath trims a long path to its last two segments for log readability.
func shortPath(p string) string {
	parts := strings.Split(p, "/")
	if len(parts) <= 2 {
		return p
	}
	return ".../" + strings.Join(parts[len(parts)-2:], "/")
}
