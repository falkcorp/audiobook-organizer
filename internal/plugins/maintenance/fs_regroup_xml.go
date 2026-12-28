// file: internal/plugins/maintenance/fs_regroup_xml.go
// guid: 7d2a9c14-3e86-4b50-9f71-2c8e0a6d4b95

// Package maintenance — op maintenance.fs-regroup-xml.
//
// Repairs the "one chapter per folder" layout (`<Book>/<Book> - N/<file>`, the
// shape internal/chaptershape recognises) in three categories. Spec and prod
// census: .claude/notes/fragment-merge-ops-2026-09-12.md.
//
//   - fragments: a real book imported as one single-file book row per chapter
//     folder. Apply moves every member's book_file rows onto one survivor,
//     creates a row only for a chapter path that has none, and soft-deletes the
//     emptied shells.
//   - duplicates: single-file rows whose files a multi-file book ALREADY owns
//     (the scan minted a second owner). Apply soft-deletes the duplicate shells
//     and leaves the owner and every book_file row as they are.
//   - chapter_folder_layout: ONE multi-file book whose files each sit in their
//     own `<Title> - N/` folder. Detection and dry-run reporting only; the apply
//     refuses (see fsLayoutApplyRefusal).
//
// Groups where some members are owned by another book and some are not
// ("mixed"), groups under the iTunes tree or a configured protected path
// ("protected"), and groups that would touch a book another group also touches
// ("overlap") are reported and never applied.
//
// Safety rules, each enforced in code below:
//   - No book_file row is ever deleted and no book is ever hard-deleted. Rows
//     are moved (MoveBookFilesToBookBulk) or created; shells go through
//     merge.SoftDeleteBook. The store slice this op uses has no delete method
//     for book_file rows at all.
//   - Default dryRun=true; an apply needs dryRun=false.
//   - Every mutation writes an OperationChange row under the op id, and an
//     apply without an op id refuses.
//   - The apply refuses while library.scan is queued or running, and holds the
//     scan stand-down for its whole write phase, aborting on a lost lease.
//   - A lookup error is never read as "no row": the group is skipped.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/chaptershape"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/itunesguard"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// Repair categories. The first two can be applied; the rest are report-only.
const (
	fsCatFragments  = "fragments"
	fsCatDuplicates = "duplicates"
	fsCatLayout     = "chapter_folder_layout"
	fsCatMixed      = "mixed"
	fsCatProtected  = "protected"
	fsCatOverlap    = "overlap"
)

// fsCategoryOrder is the order categories are reported in.
var fsCategoryOrder = []string{fsCatFragments, fsCatDuplicates, fsCatLayout, fsCatMixed, fsCatProtected, fsCatOverlap}

// Ledger change types this op writes besides metadata_update (title). The
// Activity Log revert (audiobooks.RevertService) reverses all of them but one:
// it moves a row back to the OldValue book, restores a track number, the
// survivor's path and a shell's primary flag, clears a shell's deletion mark,
// and moves each external id back, each only if the field still holds what the
// op wrote. book_file_create is record-only because undoing it would delete a
// row; the op creates a row only on the book whose path it is, so after a
// revert every row sits on the book it belongs to. See internal/undo.
const (
	fsChangeFileReassign  = undo.ChangeTypeBookFileReassign
	fsChangeFileTrack     = undo.ChangeTypeBookFileTrack
	fsChangeFileCreate    = undo.ChangeTypeBookFileCreate // record-only
	fsChangePathUpdate    = undo.ChangeTypeBookPathUpdate
	fsChangeSoftDelete    = undo.ChangeTypeBookSoftDelete
	fsChangePrimaryDemote = undo.ChangeTypeBookPrimaryDemote
	fsChangeHandOff       = undo.ChangeTypeBookPrimaryHandoff // ledger note
	// ledger note: the hand-off was refused before any write
	fsChangeHandOffRefused = undo.ChangeTypeBookPrimaryHandoffRefused
	fsChangeExtIDs         = undo.ChangeTypeExternalIDReassign
)

// fsLayoutApplyRefusal is returned when an apply asks for the layout category.
const fsLayoutApplyRefusal = "fs-regroup-xml: chapter_folder_layout apply is not implemented. " +
	"The repair moves audio on disk, and the spec (fragment-merge-ops 2026-09-12 §0, §3, §4) marks this " +
	"census PLAUSIBLE (checked file by file for one book), puts the layout repair out of this op's scope, " +
	"and asks for its own safety design (target naming and padding, book folders shared by more than one " +
	"book, undo of per-file moves). Use the dry-run report to size it"

type fsRegroupParams struct {
	// DryRun defaults true (safe). Set false to apply the plan and mutate the library.
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// Limit caps how many groups the apply path repairs in one run (0 = no cap).
	// Use limit=1 for the first canary apply before batching. An apply resumed
	// after a restart counts the groups its interrupted attempt took against
	// the same Limit (run_cap.go).
	Limit int `json:"limit"`
	// Categories restricts the apply to these categories. Empty means
	// fragments and duplicates. chapter_folder_layout makes the apply refuse.
	Categories []string `json:"categories"`

	// resume is what earlier attempts of this run spent of Limit, and how to
	// checkpoint more. Not a param: the shells fill it (run_cap.go).
	resume runcap.Resume
}

func (p fsRegroupParams) categorySet() (map[string]bool, error) {
	if len(p.Categories) == 0 {
		return map[string]bool{fsCatFragments: true, fsCatDuplicates: true}, nil
	}
	out := map[string]bool{}
	for _, c := range p.Categories {
		switch c {
		case fsCatFragments, fsCatDuplicates, fsCatLayout:
			out[c] = true
		default:
			return nil, fmt.Errorf("invalid category %q (want %s, %s or %s)", c, fsCatFragments, fsCatDuplicates, fsCatLayout)
		}
	}
	return out, nil
}

// fsRepairStore is what the planner and the apply need. It adds the ledger
// and field-lock reads to fsRegroupStore. It carries no book_file delete
// method, so the apply cannot remove a row even by mistake.
type fsRepairStore interface {
	fsRegroupStore
	// A retired shell that was its version group's primary hands the flag on
	// (fsApplier.retire).
	versionprimary.EnsureStore
	regroupSnapshotReader
	CreateOperationChange(change *database.OperationChange) error
	// A soft-delete row journaled before a write that then fails is voided.
	MarkOperationChangesReverted(operationID string, changeIDs []string) error
	database.MetadataFieldStateReader
	// A retired shell's external ids move one at a time, so each move can be
	// journaled and reversed.
	itunesExternalIDReassigner
	// The apply re-checks, under the merge lock, that no other book has taken
	// the book folder since the plan. It needs every live book at the path, as
	// the planner's bookAt index has: GetBookByFilePath reads one index key
	// that the last writer owns and that a move off the path deletes.
	LiveBookIDsAtPath(path string) ([]string, error)
	// merge.SoftDeleteBook writes the retired shell's deletion columns
	// through ModifyBook (merge.BookWriter); regroupBookMutator carries it.
}

// OpsStore() can be a decorator such as server.indexedStore was (until 07-S3), which embeds
// database.Store rather than *PebbleStore, so the op's type assertion must hold
// for the interface too or fs-regroup-xml refuses to run in prod.
var (
	_ fsRepairStore = (*database.PebbleStore)(nil)
	_ fsRepairStore = database.Store(nil)
)

// fsRegroupKind is the native kind of maintenance.fs-regroup-xml (rule R3).
const fsRegroupKind tasks.Kind = "books.maintenance.fs-regroup-xml"

// fsRegroupEnv is what the core needs from its engine (rules R2 and R10): the
// shared env plus the scan stand-down service (nil where there is no scanner,
// as HEAD's degraded caller).
type fsRegroupEnv struct {
	t6g4Base
	Scan ScanController
}

// fsRegroupNativeParams is fsRegroupParams for the native run: the mode comes
// from the start request, so dryRun, dry_run and apply are accepted only to be
// refused.
type fsRegroupNativeParams struct {
	Limit      int      `json:"limit"`
	Categories []string `json:"categories"`
	t6g4ModeKeys
}

// fsRegroupResult is the run's outcome: the plan's summary, and in an apply the
// tallies of fsRepairResult.
type fsRegroupResult struct {
	DryRun            bool   `json:"dry_run"`
	Summary           string `json:"summary"`
	Groups            int    `json:"groups"`
	RowsMoved         int    `json:"rows_moved"`
	RowsCreated       int    `json:"rows_created"`
	ShellsSoftDeleted int    `json:"shells_soft_deleted"`
	ShellsKept        int    `json:"shells_kept"`
	TitleKept         int    `json:"title_kept"`
	LedgerRows        int    `json:"ledger_rows"`
	Skipped           int    `json:"skipped"`
	Errors            int    `json:"errors"`
	HandOffsRefused   int    `json:"handoffs_refused"`
	StandDownLost     bool   `json:"stand_down_lost"`
}

// t6g4FSRegroupView is the read-write store the apply path hands to the helpers
// beneath it (merge.SoftDeleteBook, versionprimary, itunesguard, the ledger and
// field-lock helpers): the env's reads and the env's writes, nothing else.
type t6g4FSRegroupView struct {
	t6g4Store
	t6g4Writer
}

// The four methods fsRepairStore carries only because an upstream interface
// (merge.BookWriter, regroupFileMover, fsExternalIDReassigner) names them: no
// code on this op's path calls any, so they are refused rather than added to the
// writer, which holds exactly what the cores write.
func t6g4ErrFSRegroupNotWritten(method string) error {
	return fmt.Errorf("fs-regroup-xml: %s is not part of this op's write set", method)
}

func (t6g4FSRegroupView) UpdateBook(string, *database.Book) (*database.Book, error) {
	return nil, t6g4ErrFSRegroupNotWritten("UpdateBook")
}
func (t6g4FSRegroupView) DeleteBook(string) error { return t6g4ErrFSRegroupNotWritten("DeleteBook") }
func (t6g4FSRegroupView) MoveBookFilesToBook([]string, string, string) error {
	return t6g4ErrFSRegroupNotWritten("MoveBookFilesToBook")
}
func (t6g4FSRegroupView) ReassignExternalIDs(string, string) error {
	return t6g4ErrFSRegroupNotWritten("ReassignExternalIDs")
}

var _ fsRepairStore = t6g4FSRegroupView{}

// fsRegroupXMLKind is the native shell (rule R2 item 3). HEAD has a preview, so
// a preview run plans and reports and writes nothing.
func (p *Plugin) fsRegroupXMLKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(fsRegroupKind, tasks.TaskSpec[fsRegroupNativeParams, fsRegroupResult]{
		Title: "Repair chapter-per-folder books (fragments, duplicates, layout)",
		Help: "Finds books laid out one chapter per folder (<Book>/<Book> - N/<file>) and sorts them into " +
			"fragments (one book row per chapter: merged onto one survivor, shells soft-deleted), duplicates " +
			"(rows whose files another book already owns: shells soft-deleted, owner untouched) and " +
			"chapter_folder_layout (one book whose files sit in per-chapter folders: reported only). Never " +
			"deletes a book_file row, skips the iTunes tree and protected paths, journals every change. " +
			"A preview reports the per-group plan; start in live mode to apply.",
		// Declared write-set (as HEAD: dispatcher Gate 3b): this op never runs beside
		// another op that declares books or book_files, so no repoint can land
		// between its path lookup and its row create. HEAD declares books and
		// book_files; the body also repoints a shadowed external id
		// (ReassignExternalID: external_ids) and writes the undo ledger it
		// reverts from (CreateOperationChange, MarkOperationChangesReverted:
		// operations). ModifyBook (the survivor's title and path, the retired
		// shells' soft delete) also stamps the metadata cache stale on an identity
		// change and stages the ident: rows (metadata_cache, indexes: the shared
		// ModifyBook row, kinds_resources.go). FollowRetiredShell carries each
		// retired shell's listening state and sync identity onto its target
		// (user_state, sync_identity).
		Effects: tasks.Writes(t6g4Res(bookres.Books, bookres.BookFiles, bookres.ExternalIDs, bookres.Operations, bookres.MetadataCache, bookres.Indexes, bookres.UserState, bookres.SyncIdentity)...).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes)),
		Perms:   taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// HEAD: ResumeRestart. Continue: the body restores the groups an
		// interrupted apply spent against limit (run_cap.go).
		Resume:         tasks.ResumeContinue,
		Priority:       tasks.PriorityLow,
		ConcurrencyKey: tasks.Key("books.maintenance.fs-regroup-xml"),
		Timeout:        120 * time.Minute,
		// HEAD refuses an apply while a library scan is queued or running
		// (refuseWhileLibraryScanActive); natively a scan that is running holds the run.
		NotWhile: nativeScanNotWhile(),
		Schedule: sched,
		Ready:    []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in fsRegroupNativeParams) (fsRegroupResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return fsRegroupResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return fsRegroupResult{}, err
			}
			// A live apply parks the library scan around its writes (rc.StandDown over
			// the owner's scan key, the stand-down the executor renews and fences on):
			// with no key the native run refuses rather than writing beside a scan
			// (HEAD's degraded caller, which has no scanner, stays on HEAD's shell).
			// A preview writes nothing and needs none.
			if base.Live && deps.StandDownKey == "" {
				return fsRegroupResult{}, fmt.Errorf("%s: t6g4Deps.StandDownKey is not set; a live apply needs the scan stand-down", rc.Kind())
			}
			resume, err := nativeRunCap(rc)
			if err != nil {
				return fsRegroupResult{}, fmt.Errorf("%s: %w", rc.Kind(), err)
			}
			return p.runFSRegroupXMLCore(rc.Context(), fsRegroupParams{Limit: in.Limit, Categories: in.Categories, resume: resume},
				fsRegroupEnv{t6g4Base: base, Scan: &nativeScanStandDown{rc: rc, key: deps.StandDownKey}})
		},
	})
}

// runFSRegroupXMLCore is HEAD's body (rule R2 item 1) after the shell decoded
// params, resolved the mode and the store: env.Live is true exactly when HEAD's
// dryRun is false. It reads through env.Store and writes only through
// env.Writer.
func (p *Plugin) runFSRegroupXMLCore(ctx context.Context, params fsRegroupParams, env fsRegroupEnv) (fsRegroupResult, error) {
	dryRun := !env.Live
	if _, err := params.categorySet(); err != nil {
		return fsRegroupResult{}, err
	}
	reporter := env.reporter(ctx)
	plan, err := planFSRepair(ctx, env.Store, reporter, env.Each)
	if err != nil {
		return fsRegroupResult{}, err
	}
	reportFSRepairPlan(plan, dryRun, reporter)
	if dryRun {
		msg := "DRY RUN — " + plan.summary()
		env.Progress(3, 3, msg)
		return fsRegroupResult{DryRun: true, Summary: msg}, nil
	}
	var queue OpQueueReader
	if env.Store.HasOperationQueue() {
		queue = env.Store
	}
	res, err := t6g4ApplyFSRepairPlan(ctx, t6g4FSRegroupView{env.Store, env.Writer}, env.Writer, env.Scan, queue, env.Each, plan, params, reporter)
	msg := res.String()
	env.Progress(3, 3, msg)
	return fsRegroupResult{
		Summary: msg, Groups: res.Groups, RowsMoved: res.RowsMoved, RowsCreated: res.RowsCreated,
		ShellsSoftDeleted: res.ShellsSoftDeleted, ShellsKept: res.ShellsKept, TitleKept: res.TitleKept,
		LedgerRows: res.LedgerRows, Skipped: res.Skipped, Errors: res.Errors,
		HandOffsRefused: res.HandOffsRefused, StandDownLost: res.StandDownLost,
	}, err
}

// ---- plan -----------------------------------------------------------------

// fsRepairGroup is one classified item: a group of shattered rows, or one
// layout book. Every book it would mutate is in MemberIDs.
type fsRepairGroup struct {
	Category   string
	BookFolder string
	Title      string
	SurvivorID string           // fragments: the kept book; layout: the book itself
	OwnerID    string           // duplicates: the multi-file book that owns the files
	Members    []regroup.FSBook // fragments/duplicates/mixed, in chapter order
	MemberIDs  []string
	Moves      []fsLayoutMove // layout: the planned renames (never executed here)
	Rows       int            // book rows (fragments etc.) or files (layout) in the group
	Conflicts  int            // layout: planned targets already taken
	Reason     string
	// PlanRows is each member's row paths at plan time, sorted. The apply
	// skips the group when what it re-reads differs.
	PlanRows map[string][]string
}

type fsLayoutMove struct{ FileID, From, To string }

type fsRepairPlan struct {
	Groups []fsRepairGroup
	Stats  regroup.GroupStats
}

func (pl *fsRepairPlan) counts() (groups, rows map[string]int) {
	groups, rows = map[string]int{}, map[string]int{}
	for _, g := range pl.Groups {
		groups[g.Category]++
		rows[g.Category] += g.Rows
	}
	return groups, rows
}

func (pl *fsRepairPlan) summary() string {
	groups, rows := pl.counts()
	conflicts := 0
	for _, g := range pl.Groups {
		conflicts += g.Conflicts
	}
	return fmt.Sprintf("fragments: groups=%d rows=%d | duplicates: groups=%d rows=%d | "+
		"chapter_folder_layout (detection only): books=%d files=%d target-conflicts=%d | "+
		"mixed (report only): groups=%d rows=%d | protected (refused): groups=%d rows=%d | overlap (refused): groups=%d rows=%d",
		groups[fsCatFragments], rows[fsCatFragments], groups[fsCatDuplicates], rows[fsCatDuplicates],
		groups[fsCatLayout], rows[fsCatLayout], conflicts,
		groups[fsCatMixed], rows[fsCatMixed], groups[fsCatProtected], rows[fsCatProtected],
		groups[fsCatOverlap], rows[fsCatOverlap])
}

type fsFileRef struct{ ID, Path string }

// fsFileIndex is the read-only snapshot the classifiers share. It is built
// before the worker pool starts and never written after, so concurrent reads
// need no lock.
type fsFileIndex struct {
	owners  map[string][]string    // file path -> live book ids with a row at that path
	count   map[string]int         // live book id -> book_file rows
	files   map[string][]fsFileRef // live book id -> its rows
	paths   map[string]string      // live book id -> Book.FilePath
	bookAt  map[string][]string    // Book.FilePath -> live book ids at that path
	primary map[string]bool        // live book id -> IsPrimaryVersion (nil reads as primary)
	vgroup  map[string]string      // live book id -> VersionGroupID ("" when none)
}

// fsRegroupProtectedPath reports whether p is in a tree this op must not read
// or write: the frozen iTunes tree, any iTunes folder, the configured iTunes
// library folders, or a configured protected path.
func fsRegroupProtectedPath(p string) bool {
	if p == "" {
		return false
	}
	if pathutil.UnderFrozenITunesTree(p) {
		return true
	}
	clean := strings.ReplaceAll(p, "\\", "/")
	lower := strings.ToLower(clean)
	if strings.Contains(lower, "/itunes/") || strings.Contains(lower, "/itunes media/") {
		return true
	}
	under := func(root string) bool {
		root = strings.TrimSuffix(strings.ReplaceAll(root, "\\", "/"), "/")
		return root != "" && (clean == root || strings.HasPrefix(clean, root+"/"))
	}
	cfg := config.Snapshot()
	if slices.ContainsFunc(libroot.ProtectedPathList(), under) {
		return true
	}
	for _, lib := range []string{cfg.ITunes.LibraryReadPath, cfg.ITunes.LibraryITLPath} {
		if lib != "" && under(filepath.Dir(lib)) {
			return true
		}
	}
	return false
}

// planFSRepair loads the library snapshot and classifies it. Read-only. The
// classification pass runs on each (HEAD's registry.RunItems, or the native
// tasks.RunItems at the declared CPU parallelism), so the plan exists once for
// both shells and a native run's classification is its own run's loop, not an
// untracked goroutine pool beside it.
func planFSRepair(ctx context.Context, store regroupSnapshotReader, reporter sdk.Reporter, each t6g4EachFn) (*fsRepairPlan, error) {
	_ = reporter.UpdateProgress(0, 3, "Phase 1/3: scanning books…")
	bookMeta := make(map[string]*regroup.FSBook)
	titles := make(map[string]string)
	idx := &fsFileIndex{
		owners: map[string][]string{}, count: map[string]int{},
		files: map[string][]fsFileRef{}, paths: map[string]string{},
		bookAt: map[string][]string{}, primary: map[string]bool{}, vgroup: map[string]string{},
	}
	const page = 1000
	afterID := ""
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		books, err := store.GetAllBooksFullFrom(afterID, page)
		if err != nil {
			return nil, fmt.Errorf("GetAllBooksFullFrom afterID=%q: %w", afterID, err)
		}
		if len(books) == 0 {
			break
		}
		for i := range books {
			b := &books[i]
			if b.IsSoftDeleted() {
				continue // a retired row is never regrouped or counted as an owner
			}
			fsb := regroup.FSBook{
				ID:        b.ID,
				Title:     b.Title,
				FilePath:  b.FilePath,
				IsPrimary: b.IsPrimaryVersion == nil || *b.IsPrimaryVersion, // nil treated as primary
			}
			if b.AuthorID != nil {
				fsb.AuthorID = *b.AuthorID
			}
			if b.ASIN != nil {
				fsb.ASIN = strings.TrimSpace(*b.ASIN)
			}
			if b.Duration != nil {
				fsb.DurationSec = *b.Duration
			}
			fsb.EnrichScore = enrichScore(b)
			bookMeta[b.ID] = &fsb
			titles[b.ID] = b.Title
			idx.paths[b.ID] = b.FilePath
			idx.primary[b.ID] = fsb.IsPrimary
			if b.VersionGroupID != nil {
				idx.vgroup[b.ID] = *b.VersionGroupID
			}
			if b.FilePath != "" {
				idx.bookAt[b.FilePath] = append(idx.bookAt[b.FilePath], b.ID)
			}
		}
		afterID = books[len(books)-1].ID
		_ = reporter.UpdateProgress(0, 3, fmt.Sprintf("Phase 1/3: scanned %d books…", len(bookMeta)))
		if len(books) < page {
			break
		}
	}

	_ = reporter.UpdateProgress(1, 3, "Phase 2/3: indexing book files…")
	files, err := store.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("GetAllBookFilesCore: %w", err)
	}
	for i := range files {
		f := files[i]
		fsb := bookMeta[f.BookID]
		if fsb == nil {
			continue // rows under a soft-deleted or unknown book own nothing live
		}
		fsb.FileCount++
		idx.count[f.BookID]++
		idx.files[f.BookID] = append(idx.files[f.BookID], fsFileRef{ID: f.ID, Path: f.FilePath})
		if f.FilePath != "" && !slices.Contains(idx.owners[f.FilePath], f.BookID) {
			idx.owners[f.FilePath] = append(idx.owners[f.FilePath], f.BookID)
		}
	}

	all := make([]regroup.FSBook, 0, len(bookMeta))
	for _, fsb := range bookMeta {
		all = append(all, *fsb)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })

	_ = reporter.UpdateProgress(2, 3, "Phase 3/3: classifying…")
	targets, st := regroup.GroupShatteredBooks(all)

	// One job per shattered target and one per multi-file book. Targets are
	// disjoint by (book folder, prefix) and multi-file books are excluded from
	// targets, so every book lands in at most one job; each job writes only its
	// own slot of groups, and the index is read-only here.
	type job struct {
		i      int
		target *regroup.FSRegroupTarget
		bookID string
	}
	jobs := make([]job, 0, len(targets)+len(idx.count))
	for ti := range targets {
		jobs = append(jobs, job{i: len(jobs), target: &targets[ti]})
	}
	multi := make([]string, 0)
	for id, n := range idx.count {
		if n > 1 {
			multi = append(multi, id)
		}
	}
	sort.Strings(multi)
	for _, id := range multi {
		jobs = append(jobs, job{i: len(jobs), bookID: id})
	}
	groups := make([]fsRepairGroup, len(jobs))
	var done atomic.Int64
	// CPU-bound map lookups over an immutable snapshot: one worker per core
	// (t6g4CPU), every item run, errors joined.
	err = each(ctx, len(jobs), t6g4EachOpts{
		Concurrency: t6g4CPU,
		Collect:     true,
		Label: func(_, total int) string {
			return fmt.Sprintf("Phase 3/3: classified %d/%d", done.Load(), total)
		},
	}, func(_ context.Context, i int) error {
		j := jobs[i]
		if j.target != nil {
			groups[j.i] = classifyShatteredTarget(*j.target, idx)
		} else if g, ok := classifyLayoutBook(j.bookID, idx); ok {
			groups[j.i] = g
		}
		done.Add(1)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("classify: %w", err)
	}

	plan := &fsRepairPlan{Stats: st}
	for _, g := range groups {
		if g.Category != "" {
			plan.Groups = append(plan.Groups, g)
		}
	}
	markLayoutConflicts(plan, idx)
	markOverlaps(plan)
	return plan, nil
}

// memberPaths is every path a member stands for: its Book.FilePath and the
// path of each row it owns.
func memberPaths(m regroup.FSBook, idx *fsFileIndex) []string {
	out := []string{}
	if m.FilePath != "" {
		out = append(out, m.FilePath)
	}
	for _, f := range idx.files[m.ID] {
		if f.Path != "" && !slices.Contains(out, f.Path) {
			out = append(out, f.Path)
		}
	}
	return out
}

// fsSortedRowPaths is a member's row paths, sorted, so the apply can compare
// what it re-reads with what the plan saw.
func fsSortedRowPaths(rows []fsFileRef) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Path)
	}
	sort.Strings(out)
	return out
}

// classifyShatteredTarget sorts one GroupShatteredBooks target into
// fragments, duplicates, mixed or protected.
func classifyShatteredTarget(t regroup.FSRegroupTarget, idx *fsFileIndex) fsRepairGroup {
	g := fsRepairGroup{BookFolder: t.BookFolder, Title: t.Title, SurvivorID: t.SurvivorID,
		Members: t.Members, Rows: len(t.Members)}
	members := make(map[string]bool, len(t.Members))
	g.PlanRows = make(map[string][]string, len(t.Members))
	for _, m := range t.Members {
		g.MemberIDs = append(g.MemberIDs, m.ID)
		members[m.ID] = true
		g.PlanRows[m.ID] = fsSortedRowPaths(idx.files[m.ID])
	}
	// Protected first, from the DB paths alone, so nothing below (and nothing in
	// the apply) ever reads or writes that tree.
	if fsRegroupProtectedPath(t.BookFolder) {
		g.Category, g.Reason = fsCatProtected, "book folder is under the iTunes tree or a protected path"
		return g
	}
	for _, m := range t.Members {
		if slices.ContainsFunc(memberPaths(m, idx), fsRegroupProtectedPath) {
			g.Category, g.Reason = fsCatProtected, "a member path is under the iTunes tree or a protected path"
			return g
		}
	}
	if t.SurvivorID == "" {
		g.Category, g.Reason = fsCatMixed, "planner chose no survivor"
		return g
	}

	owned := 0
	owners := map[string]bool{}
	for _, m := range t.Members {
		mOwned := false
		for _, p := range memberPaths(m, idx) {
			for _, o := range idx.owners[p] {
				if !members[o] {
					owners[o] = true
					mOwned = true
				}
			}
		}
		if mOwned {
			owned++
		}
	}
	switch {
	case owned == 0:
		if reason := fsFragmentsRefusal(t, idx); reason != "" {
			g.Category, g.Reason = fsCatMixed, reason
			return g
		}
		g.Category = fsCatFragments
	case owned == len(t.Members) && len(owners) == 1:
		var owner string
		for o := range owners {
			owner = o
		}
		if idx.count[owner] < 2 {
			g.Category, g.Reason = fsCatMixed, "the outside owner "+owner+" is not a multi-file book"
			return g
		}
		for _, m := range t.Members {
			for _, p := range memberPaths(m, idx) {
				if !slices.Contains(idx.owners[p], owner) {
					g.Category, g.Reason = fsCatMixed, fmt.Sprintf("member %s has a file owner %s does not", m.ID, owner)
					return g
				}
			}
		}
		// Retiring a primary shell in favour of a non-primary owner, or across
		// version groups, would hide the book the user picked as primary.
		if !idx.primary[owner] {
			g.Category, g.Reason = fsCatMixed, "the owner "+owner+" is not the primary version"
			return g
		}
		for _, m := range t.Members {
			if vg := idx.vgroup[m.ID]; vg != "" && vg != idx.vgroup[owner] {
				g.Category, g.Reason = fsCatMixed, fmt.Sprintf("member %s is in a different version group from the owner", m.ID)
				return g
			}
		}
		g.Category, g.OwnerID = fsCatDuplicates, owner
	default:
		g.Category = fsCatMixed
		g.Reason = fmt.Sprintf("%d of %d members' files are already owned by %d other book(s)", owned, len(t.Members), len(owners))
	}
	return g
}

// fsFragmentsRefusal returns why a fragments-shaped group must not be merged,
// or "" when it can be. Each check is a shape the apply cannot repair safely,
// and applyFragments repeats them on the state it re-reads before writing:
//   - an earlier merge's survivor already sits at the book folder, so merging
//     the remaining shells again would split the book in two;
//   - a member is not the primary version, or the members span version groups;
//   - a member owns rows but none at its own path (it would get a moved row and
//     a created one);
//   - two members stand for the same file path (the survivor would get two rows
//     for one file);
//   - two paths claim the same chapter number (track numbers would collide);
//   - a member with no row has no file on disk (the op must not add a row for a
//     missing file; the library already holds tens of thousands of those);
//   - a member may be a whole book by its length (fsMaybeWholeBook): "<series>
//   - N" is also how the books of a series are named;
//   - a member has a file outside a "<prefix> - N" chapter folder: its track
//     number cannot be derived, so it would keep one that can collide. Refused
//     rather than numbered after the last chapter, which would guess where
//     bonus material belongs; such a group needs a person to look at it.
func fsFragmentsRefusal(t regroup.FSRegroupTarget, idx *fsFileIndex) string {
	if ids := idx.bookAt[t.BookFolder]; len(ids) > 0 {
		return "book " + ids[0] + " already sits at the book folder (an earlier merge's survivor); merging the rest would split the book"
	}
	pathOf := map[string]string{}
	chapter := map[int]string{}
	groups := map[string]bool{}
	for _, m := range t.Members {
		if !idx.primary[m.ID] {
			return "member " + m.ID + " is not the primary version"
		}
		if why := fsMaybeWholeBook(m.DurationSec, m.FilePath); why != "" {
			return "member " + m.ID + " " + why
		}
		if vg := idx.vgroup[m.ID]; vg != "" {
			groups[vg] = true
		}
		rows := idx.files[m.ID]
		hasOwn := false
		for _, f := range rows {
			hasOwn = hasOwn || f.Path == m.FilePath
		}
		if len(rows) > 0 && !hasOwn {
			return fmt.Sprintf("member %s owns %d row(s) but none at its own path", m.ID, len(rows))
		}
		for _, p := range memberPaths(m, idx) {
			if o, dup := pathOf[p]; dup && o != m.ID {
				return fmt.Sprintf("members %s and %s share a file path", o, m.ID)
			}
			pathOf[p] = m.ID
			_, _, n, ok := chaptershape.Parts(p)
			if !ok {
				return fmt.Sprintf("member %s has a file outside a chapter folder (its track could not be numbered)", m.ID)
			}
			if q, seen := chapter[n]; seen && q != p {
				return fmt.Sprintf("chapter %d is claimed by two paths", n)
			}
			chapter[n] = p
		}
		if !hasOwn && m.FilePath != "" {
			if _, err := os.Stat(m.FilePath); err != nil {
				return fmt.Sprintf("member %s has no row and its file is not on disk (or unreadable)", m.ID)
			}
		}
	}
	if len(groups) > 1 {
		return fmt.Sprintf("members span %d version groups", len(groups))
	}
	return ""
}

// fsMaybeWholeBook says why a single-file member of sec seconds (0: unknown) at
// path is too long to be a chapter. A member of unknown length is sized by its
// file; one not on disk is left to the checks that refuse a missing file.
func fsMaybeWholeBook(sec int, path string) string {
	var size int64
	if sec <= 0 && path != "" {
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
			size = fi.Size()
		}
	}
	return audioguard.MaybeWholeBook(sec, size, repairChapterMaxSec())
}

// classifyLayoutBook reports whether a multi-file book has every file in its
// own `<prefix> - N` folder under one book folder (chaptershape's guard), and
// plans the flat names the repair would use. ok is false when it does not.
func classifyLayoutBook(bookID string, idx *fsFileIndex) (fsRepairGroup, bool) {
	files := idx.files[bookID]
	if len(files) < 2 {
		return fsRepairGroup{}, false
	}
	type part struct {
		ref fsFileRef
		num int
	}
	var parent, normPrefix, prefix string
	nums, dirs := map[int]bool{}, map[string]bool{}
	maxNum := 0
	parts := make([]part, 0, len(files))
	for _, f := range files {
		par, pre, n, ok := chaptershape.Parts(f.Path)
		if !ok || !chaptershape.PrefixInParent(par, pre) {
			return fsRepairGroup{}, false
		}
		np := chaptershape.NormPrefix(pre)
		if parent == "" {
			parent, normPrefix, prefix = par, np, pre
		} else if par != parent || np != normPrefix {
			return fsRepairGroup{}, false
		}
		dir := filepath.Dir(f.Path)
		if nums[n] || dirs[dir] {
			return fsRepairGroup{}, false // two files per chapter folder is not this layout
		}
		nums[n], dirs[dir] = true, true
		maxNum = max(maxNum, n)
		parts = append(parts, part{f, n})
	}
	g := fsRepairGroup{Category: fsCatLayout, BookFolder: parent, Title: prefix, SurvivorID: bookID,
		MemberIDs: []string{bookID}, Rows: len(files), Reason: "detection only"}
	for _, f := range files {
		if fsRegroupProtectedPath(f.Path) {
			g.Category, g.Reason = fsCatProtected, "a file is under the iTunes tree or a protected path"
			return g, true
		}
	}
	if fsRegroupProtectedPath(idx.paths[bookID]) {
		g.Category, g.Reason = fsCatProtected, "book path is under the iTunes tree or a protected path"
		return g, true
	}
	width := max(2, len(strconv.Itoa(maxNum)))
	sort.Slice(parts, func(i, j int) bool { return parts[i].num < parts[j].num })
	for _, x := range parts {
		to := filepath.Join(parent, fmt.Sprintf("%s - %0*d%s", prefix, width, x.num, filepath.Ext(x.ref.Path)))
		g.Moves = append(g.Moves, fsLayoutMove{FileID: x.ref.ID, From: x.ref.Path, To: to})
	}
	return g, true
}

// markLayoutConflicts counts, per layout book, planned targets that another
// row already uses or another layout book also plans (23 book folders are
// shared by more than one book in the census).
func markLayoutConflicts(plan *fsRepairPlan, idx *fsFileIndex) {
	claims := map[string]int{}
	for _, g := range plan.Groups {
		if g.Category == fsCatLayout {
			for _, mv := range g.Moves {
				claims[mv.To]++
			}
		}
	}
	for i := range plan.Groups {
		g := &plan.Groups[i]
		if g.Category != fsCatLayout {
			continue
		}
		for _, mv := range g.Moves {
			if claims[mv.To] > 1 || len(idx.owners[mv.To]) > 0 {
				g.Conflicts++
			}
		}
	}
}

// markOverlaps refuses any appliable group that shares a mutated book with
// another. GroupShatteredBooks keys are disjoint, so this should never fire;
// it is the guard that lets the apply run groups in parallel.
func markOverlaps(plan *fsRepairPlan) {
	seen := map[string]int{}
	for _, g := range plan.Groups {
		if g.Category == fsCatFragments || g.Category == fsCatDuplicates {
			for _, id := range g.MemberIDs {
				seen[id]++
			}
		}
	}
	for i := range plan.Groups {
		g := &plan.Groups[i]
		if g.Category != fsCatFragments && g.Category != fsCatDuplicates {
			continue
		}
		for _, id := range g.MemberIDs {
			if seen[id] > 1 {
				g.Category, g.Reason = fsCatOverlap, "book "+id+" is in more than one group"
				break
			}
		}
	}
}

// ---- report ---------------------------------------------------------------

func fsIDList(ids []string) string {
	const maxIDs = 12
	if len(ids) <= maxIDs {
		return "[" + strings.Join(ids, " ") + "]"
	}
	return fmt.Sprintf("[%s +%d more]", strings.Join(ids[:maxIDs], " "), len(ids)-maxIDs)
}

func (g fsRepairGroup) planLine() string {
	switch g.Category {
	case fsCatFragments:
		shells := slices.DeleteFunc(slices.Clone(g.MemberIDs), func(id string) bool { return id == g.SurvivorID })
		return fmt.Sprintf("PLAN fragments folder=%q title=%q survivor=%s shells=%d %s → create a row on any "+
			"member whose own chapter path has none, move the shells' rows onto the survivor, number tracks from "+
			"the folder numbers, demote and soft-delete the emptied shells",
			g.BookFolder, g.Title, g.SurvivorID, len(shells), fsIDList(shells))
	case fsCatDuplicates:
		return fmt.Sprintf("PLAN duplicates folder=%q owner=%s shells=%d %s → soft-delete each shell; "+
			"the owner and every book_file row stay as they are", g.BookFolder, g.OwnerID, len(g.MemberIDs), fsIDList(g.MemberIDs))
	case fsCatLayout:
		first := ""
		if len(g.Moves) > 0 {
			first = fmt.Sprintf(" e.g. %q → %q", g.Moves[0].From, g.Moves[0].To)
		}
		return fmt.Sprintf("PLAN chapter_folder_layout book=%s folder=%q files=%d target-conflicts=%d%s → detection only",
			g.SurvivorID, g.BookFolder, len(g.Moves), g.Conflicts, first)
	default:
		return fmt.Sprintf("PLAN %s folder=%q rows=%d %s reason=%q → no change", g.Category, g.BookFolder, g.Rows,
			fsIDList(g.MemberIDs), g.Reason)
	}
}

// reportFSRepairPlan logs the reconciliation, per-category counts and
// examples, and (dry-run) one plan line per group.
func reportFSRepairPlan(plan *fsRepairPlan, dryRun bool, reporter sdk.Reporter) {
	st := plan.Stats
	_ = reporter.Log(slog.LevelInfo, fmt.Sprintf(
		"RECONCILE: total=%d non-primary=%d multi-file=%d not-chapter-pattern=%d chapter-candidates=%d "+
			"→ singleton-groups=%d prefix-not-in-parent=%d grouped-records=%d",
		st.TotalBooks, st.NonPrimary, st.MultiFile, st.NotChapterPattern, st.ChapterCandidates,
		st.SingletonGroups, st.PrefixNotInParent, st.GroupedRecords))
	prefix := "APPLY PLAN: "
	if dryRun {
		prefix = "DRY RUN PLAN: "
	}
	_ = reporter.Log(slog.LevelInfo, prefix+plan.summary())
	for _, cat := range fsCategoryOrder {
		var ex []fsRepairGroup
		for _, g := range plan.Groups {
			if g.Category == cat {
				ex = append(ex, g)
			}
		}
		if len(ex) == 0 {
			continue
		}
		sort.SliceStable(ex, func(i, j int) bool { return ex[i].Rows > ex[j].Rows })
		parts := make([]string, 0, 5)
		for _, g := range ex[:min(5, len(ex))] {
			parts = append(parts, fmt.Sprintf("%q (%d)", g.Title, g.Rows))
		}
		_ = reporter.Log(slog.LevelInfo, fmt.Sprintf("EXAMPLES %s: %s", cat, strings.Join(parts, " | ")))
	}
	if !dryRun {
		return
	}
	for _, cat := range fsCategoryOrder {
		for _, g := range plan.Groups {
			if g.Category == cat {
				_ = reporter.Log(slog.LevelInfo, g.planLine())
			}
		}
	}
}

// ---- apply ----------------------------------------------------------------

type fsRepairResult struct {
	Groups, RowsMoved, RowsCreated, ShellsSoftDeleted, ShellsKept, TitleKept, LedgerRows, Skipped, Errors int
	// HandOffsRefused counts retired shells whose group hand-off the iTunes
	// guard refused (it would have written an iTunes book's primary flag):
	// nothing was written and the group is left for the owner.
	HandOffsRefused int
	StandDownLost   bool
}

func (r fsRepairResult) String() string {
	return fmt.Sprintf("APPLIED — groups=%d rows-moved=%d rows-created=%d shells-soft-deleted=%d shells-kept=%d "+
		"title-kept=%d ledger-rows=%d skipped=%d errors=%d handoffs-refused=%d stand-down-lost=%v",
		r.Groups, r.RowsMoved, r.RowsCreated, r.ShellsSoftDeleted, r.ShellsKept, r.TitleKept, r.LedgerRows,
		r.Skipped, r.Errors, r.HandOffsRefused, r.StandDownLost)
}

// refuseWhileLibraryScanActive fails closed unless the queue shows no
// library.scan queued or running. The stand-down alone does not cover a scan
// that resumed after a restart, so this point-in-time check comes first (same
// shape as dedupe_book_file_rows.go). opName prefixes the error so the
// operator sees which op refused.
func refuseWhileLibraryScanActive(queue OpQueueReader, opName string) error {
	if queue == nil {
		return fmt.Errorf("%s: cannot verify no library.scan is active; refusing to apply", opName)
	}
	active, err := queue.ListActiveOperationsV2()
	if err != nil {
		return fmt.Errorf("%s: cannot list active operations; refusing to apply: %w", opName, err)
	}
	for _, op := range active {
		if op.DefID == "library.scan" && (op.Status == "running" || op.Status == "queued") {
			return fmt.Errorf("%s: library.scan is %s (op %s); refusing to apply — a scan rewrites the "+
				"rows this op changes. If that row is a stale zombie, clear it rather than bypassing this check", opName, op.Status, op.ID)
		}
	}
	return nil
}

type fsApplier struct {
	store fsRepairStore
	// follow carries each retired shell's listening state and sync identity
	// onto its target (fs_regroup_follow.go). nil keeps every shell.
	follow   fsShellFollower
	opID     string
	reporter sdk.Reporter
	logMu    sync.Mutex // reporters are not required to be goroutine-safe

	groups, moved, created, softDeleted, kept, titleKept, ledger, skipped, errs, handOffsRefused atomic.Int64
}

func (a *fsApplier) log(level slog.Level, format string, args ...any) {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	_ = a.reporter.Log(level, fmt.Sprintf(format, args...))
}

func (a *fsApplier) journal(bookID, changeType, field, oldV, newV string) {
	_, _ = a.journalRow(bookID, changeType, field, oldV, newV)
}

// journalRow is journal that also returns the row it wrote (nil on failure)
// and whether it was written, for a caller that must not go on without it.
func (a *fsApplier) journalRow(bookID, changeType, field, oldV, newV string) (*database.OperationChange, bool) {
	row := &database.OperationChange{
		OperationID: a.opID, BookID: bookID, ChangeType: changeType,
		FieldName: field, OldValue: oldV, NewValue: newV,
	}
	if err := database.RecordOperationChange(a.store, row); err != nil {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "ledger row %s for book %s failed: %v", changeType, bookID, err)
		return nil, false
	}
	a.ledger.Add(1)
	return row, true
}

// t6g4ApplyFSRepairPlan applies the fragments and duplicates groups, with the
// group loop run by each (HEAD's registry.RunItems, or the native
// tasks.RunItems), so the apply exists once for both shells. It never runs a
// layout move: asking for that category returns fsLayoutApplyRefusal. follow
// carries each retired shell's listening state; nil keeps every shell.
func t6g4ApplyFSRepairPlan(ctx context.Context, store fsRepairStore, follow fsShellFollower, scan ScanController, queue OpQueueReader,
	each func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error,
	plan *fsRepairPlan, params fsRegroupParams, reporter sdk.Reporter,
) (fsRepairResult, error) {
	var res fsRepairResult
	want, err := params.categorySet()
	if err != nil {
		return res, err
	}
	if want[fsCatLayout] {
		return res, errors.New(fsLayoutApplyRefusal)
	}
	opID := registry.ReporterOpID(reporter)
	if opID == "" {
		return res, fmt.Errorf("fs-regroup-xml: no operation id to record the undo ledger under; refusing to apply")
	}
	var work []fsRepairGroup
	for _, g := range plan.Groups {
		if (g.Category == fsCatFragments || g.Category == fsCatDuplicates) && want[g.Category] {
			work = append(work, g)
		}
	}
	// Limit counts the groups the apply takes over every attempt of the run, so
	// a resume after a restart takes only what is left (run_cap.go).
	budget := params.resume.Budget(params.Limit)
	if left, unlimited := budget.Remaining(); !unlimited && len(work) > left {
		work = work[:left]
	}
	if budget.Resumed() {
		_ = reporter.Log(slog.LevelInfo, fmt.Sprintf("fs-regroup-xml: resumed; %d group(s) already taken against limit %d, %d to apply now",
			budget.Prior(), params.Limit, len(work)))
	}
	if len(work) == 0 {
		// No gate taken: parking a days-long scan for zero writes costs for nothing.
		_ = reporter.Log(slog.LevelInfo, "fs-regroup-xml: nothing to apply")
		return res, nil
	}
	if err := refuseWhileLibraryScanActive(queue, "fs-regroup-xml"); err != nil {
		return res, err
	}
	holderID, held, release, err := acquireScanStandDownForApply(ctx, scan, reporter, "fs-regroup-xml apply")
	if err != nil {
		return res, fmt.Errorf("fs-regroup-xml: acquire scan stand-down: %w", err)
	}
	defer release()

	a := &fsApplier{store: store, follow: follow, opID: opID, reporter: reporter}
	var lost atomic.Bool
	var capErr atomic.Pointer[error] // the first run-cap checkpoint that could not be saved
	var done atomic.Int64
	// Groups are disjoint by book id (markOverlaps refuses any that are not), so
	// two workers never touch the same book. The book-row read-modify-write in
	// each group runs under the global merge.LockMergeRMW, the lock every merge
	// path shares, so that section is serial; the per-group reads and the ledger
	// writes outside it run in parallel. Making the RMW itself parallel needs
	// per-group locking in internal/merge, which is a separate design decision.
	err = each(ctx, len(work), t6g4EachOpts{
		Concurrency: t6g4CPU,
		Collect:     true,
		Label: func(_, total int) string {
			return fmt.Sprintf("repaired %d/%d groups (errors=%d)", done.Load(), total, a.errs.Load())
		},
	}, func(gctx context.Context, i int) error {
		g := work[i]
		defer done.Add(1)
		ids := []string{g.OwnerID, g.SurvivorID}
		for _, member := range g.Members {
			ids = append(ids, member.ID)
		}
		release, err := booklock.HoldGroups(gctx, a.store, ids...)
		if err != nil {
			return err
		}
		defer release()
		if lost.Load() {
			return nil
		}
		if scanStandDownLostForApply(scan, holderID, held) {
			lost.Store(true)
			return nil
		}
		if capErr.Load() != nil {
			return nil
		}
		// The group's slot of limit is spent and checkpointed before its first
		// write, so a resume never takes it again. A slot that cannot be saved
		// stops the apply: a resume could not know about the group.
		if terr := budget.Take(); terr != nil {
			capErr.CompareAndSwap(nil, &terr)
			return nil
		}
		switch g.Category {
		case fsCatFragments:
			a.applyFragments(gctx, g)
		case fsCatDuplicates:
			a.applyDuplicates(g)
		}
		return nil
	})
	res = fsRepairResult{
		Groups: int(a.groups.Load()), RowsMoved: int(a.moved.Load()), RowsCreated: int(a.created.Load()),
		ShellsSoftDeleted: int(a.softDeleted.Load()), ShellsKept: int(a.kept.Load()), TitleKept: int(a.titleKept.Load()),
		LedgerRows: int(a.ledger.Load()), Skipped: int(a.skipped.Load()), Errors: int(a.errs.Load()),
		HandOffsRefused: int(a.handOffsRefused.Load()), StandDownLost: lost.Load(),
	}
	_ = reporter.Log(slog.LevelInfo, res.String())
	switch {
	case err != nil:
		return res, fmt.Errorf("fs-regroup-xml apply: %w", err)
	case capErr.Load() != nil:
		return res, fmt.Errorf("fs-regroup-xml: stopped after %d groups: %w", res.Groups, *capErr.Load())
	case res.StandDownLost:
		return res, fmt.Errorf("fs-regroup-xml: %s after %d groups — aborted (re-run when the scan is idle)", scanStandDownLossText(scan), res.Groups)
	case res.Errors > 0:
		return res, fmt.Errorf("%d errors during fs-regroup apply (see op log)", res.Errors)
	}
	return res, nil
}

// applyFragments merges one fragments group onto its survivor.
//
// It runs under merge.LockMergeRMW and starts by re-reading every member. The
// plan is a snapshot: a group is skipped when a member has been retired, moved,
// demoted from primary, moved to another version group, or has rows other than
// the plan saw, or when a book other than the survivor now sits at the book
// folder. The shape checks the
// planner ran (fsFragmentsRefusal) are repeated on the re-read state, with the
// protected-path check on every re-read row, and nothing is written unless the
// group still passes all of them.
//
// A member with no row at its own chapter path gets one created on ITSELF,
// filling its own gap. The shells' rows, those included, then move to the
// survivor as ordinary book_file_reassign rows, which a revert moves back.
// Nothing is ever deleted.
func (a *fsApplier) applyFragments(ctx context.Context, g fsRepairGroup) {
	merge.LockMergeRMW()
	defer merge.UnlockMergeRMW()

	folder := logger.SanitizeLogValue(g.BookFolder)
	skip := func(format string, args ...any) {
		a.skipped.Add(1)
		a.log(slog.LevelWarn, "fragments %q: "+format+" — group skipped", append([]any{folder}, args...)...)
	}
	fail := func(format string, args ...any) {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "fragments %q: "+format+" — group skipped", append([]any{folder}, args...)...)
	}

	type current struct {
		book *database.Book
		rows []database.BookFile
	}
	cur := make(map[string]current, len(g.Members))
	memberOf := make(map[string]regroup.FSBook, len(g.Members))
	groups := map[string]bool{} // version groups the members are in now
	for _, m := range g.Members {
		memberOf[m.ID] = m
		b, err := a.store.GetBookByID(m.ID)
		if err != nil {
			fail("read member %s: %v", m.ID, err)
			return
		}
		if b == nil || b.IsSoftDeleted() || b.FilePath != m.FilePath {
			skip("member %s is gone, retired or moved since the plan", m.ID)
			return
		}
		if b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion {
			skip("member %s is no longer the primary version", m.ID)
			return
		}
		if vg := fsStr(b.VersionGroupID); vg != "" {
			groups[vg] = true
		}
		rows, err := a.store.GetBookFiles(m.ID)
		if err != nil {
			fail("read rows of %s: %v", m.ID, err)
			return
		}
		sec, _ := audioguard.Total(rows)
		if b.Duration != nil {
			sec = max(sec, *b.Duration)
		}
		if why := fsMaybeWholeBook(sec, b.FilePath); why != "" {
			skip("member %s %s", m.ID, why)
			return
		}
		paths := make([]string, 0, len(rows))
		for _, r := range rows {
			paths = append(paths, r.FilePath)
		}
		sort.Strings(paths)
		if !slices.Equal(paths, g.PlanRows[m.ID]) {
			skip("member %s has rows other than the plan saw", m.ID)
			return
		}
		cur[m.ID] = current{book: b, rows: rows}
	}
	if len(groups) > 1 {
		skip("members now span %d version groups", len(groups))
		return
	}
	if _, ok := cur[g.SurvivorID]; !ok {
		skip("survivor %s is not a member of the group", g.SurvivorID)
		return
	}
	// A book that took the book folder since the plan is an earlier or parallel
	// survivor; merging onto a second one would leave two live books there.
	if g.BookFolder != "" {
		at, err := a.store.LiveBookIDsAtPath(g.BookFolder)
		if err != nil {
			fail("look up the books at the book folder: %v", err)
			return
		}
		for _, id := range at {
			if id != g.SurvivorID {
				skip("book %s now sits at the book folder", id)
				return
			}
		}
	}

	pathOf := map[string]string{} // path -> the member standing for it
	chapter := map[int]string{}   // folder number -> path
	var gaps []*database.Book     // members with no row at their own path
	for _, m := range g.Members {
		c := cur[m.ID]
		paths := []string{c.book.FilePath}
		hasOwn := false
		for _, r := range c.rows {
			paths = append(paths, r.FilePath)
			hasOwn = hasOwn || r.FilePath == c.book.FilePath
		}
		if len(c.rows) > 0 && !hasOwn {
			skip("member %s owns rows but none at its own path", m.ID)
			return
		}
		for _, p := range paths {
			if p == "" {
				continue
			}
			if protected := fsRegroupProtectedPath(p); protected {
				skip("member %s now has a path under the iTunes tree or a protected path", m.ID)
				return
			}
			if o, ok := pathOf[p]; ok && o != m.ID {
				skip("members %s and %s share %q", o, m.ID, logger.SanitizeLogValue(p))
				return
			}
			pathOf[p] = m.ID
			_, _, n, parsed := chaptershape.Parts(p)
			if !parsed {
				skip("member %s has a file outside a chapter folder", m.ID)
				return
			}
			if q, seen := chapter[n]; seen && q != p {
				skip("chapter %d is claimed by two paths", n)
				return
			}
			chapter[n] = p
		}
		if !hasOwn && c.book.FilePath != "" {
			gaps = append(gaps, c.book)
		}
	}
	for _, b := range gaps {
		// A lookup error is not proof there is no row; creating one on it could
		// put a second row on the same path. The lookup is the complete one
		// (every row at the path, retired included): GetBookFileByPath filters a
		// retired row out, so a gap on a retired version's file read as free and
		// got a second, live row (the claim rule in database/iface_retired.go).
		rows, err := database.BookFileRowsAtPathForWrite(a.store, b.FilePath)
		if err != nil {
			fail("look up %q: %v", logger.SanitizeLogValue(b.FilePath), err)
			return
		}
		if held := database.RetiredClaimOnPath(rows); held != nil {
			skip("%q is held as a retired version of %s outside the group (plan is stale)", logger.SanitizeLogValue(b.FilePath), held.BookID)
			return
		}
		if len(rows) > 0 {
			skip("%q already has a row on %s outside the group (plan is stale)", logger.SanitizeLogValue(b.FilePath), rows[0].BookID)
			return
		}
		if _, err := os.Stat(b.FilePath); err != nil {
			skip("member %s has no row and its file is not on disk (or unreadable)", b.ID)
			return
		}
	}

	// 1. Fill each gap on the member whose path it is.
	moveIDs := map[string][]string{}
	for _, m := range g.Members {
		if m.ID == g.SurvivorID {
			continue
		}
		for _, r := range cur[m.ID].rows {
			moveIDs[m.ID] = append(moveIDs[m.ID], r.ID)
		}
	}
	createFailed := map[string]bool{}
	for _, b := range gaps {
		_, _, n, _ := chaptershape.Parts(b.FilePath)
		bf := &database.BookFile{
			ID:          ulid.Make().String(),
			BookID:      b.ID,
			FilePath:    b.FilePath,
			Format:      strings.TrimPrefix(strings.ToLower(filepath.Ext(b.FilePath)), "."),
			TrackNumber: n,
		}
		if sec := memberOf[b.ID].DurationSec; sec > 0 {
			_ = bf.SetMeasuredDuration(sec) // cannot fail: sec > 0
		}
		// The member was a single-file book, so its DurationSec is this
		// file's. When it had none, read the header rather than write a 0 the
		// survivor's ABS total (a sum of rows) would silently lose.
		bookfileaudio.EnsureDuration(bf, bookfileaudio.Known{}, nil)
		if err := a.store.CreateBookFile(bf); err != nil {
			createFailed[b.ID] = true
			a.errs.Add(1)
			a.log(slog.LevelWarn, "fragments %q: create row for %q: %v", folder, logger.SanitizeLogValue(b.FilePath), err)
			continue
		}
		a.created.Add(1)
		a.journal(b.ID, fsChangeFileCreate, "book_file:"+bf.ID, "", b.FilePath)
		if b.ID != g.SurvivorID {
			moveIDs[b.ID] = append(moveIDs[b.ID], bf.ID)
		}
	}

	// 2. Move the shells' rows onto the survivor.
	var moves []database.BookFileMove
	for _, m := range g.Members {
		if ids := moveIDs[m.ID]; len(ids) > 0 {
			moves = append(moves, database.BookFileMove{FileIDs: ids, SourceBookID: m.ID})
		}
	}
	if len(moves) > 0 {
		if err := a.store.MoveBookFilesToBookBulk(moves, g.SurvivorID); err != nil {
			// Nothing moved; a row just created stays on its own shell, where it
			// belongs, and no shell is retired.
			fail("move rows onto %s: %v", g.SurvivorID, err)
			return
		}
		for _, mv := range moves {
			for _, id := range mv.FileIDs {
				a.moved.Add(1)
				a.journal(g.SurvivorID, fsChangeFileReassign, "book_file:"+id, mv.SourceBookID, g.SurvivorID)
			}
		}
	}

	// 3. Track numbers from each row's own chapter folder, gaps kept. The shape
	// check above refused any group where two paths claim one number.
	survivorRecomputed := a.renumberFragmentTracks(ctx, g.SurvivorID, folder)

	a.updateSurvivor(g)

	// The survivor's rows as they are now, moved and renumbered: where each
	// shell's chapter starts in the survivor's timeline (fsShellSlice). A
	// read error leaves every slice unmappable, so no position is carried,
	// and never a wrong one.
	survivorRows, srErr := a.store.GetBookFiles(g.SurvivorID)
	if srErr != nil {
		a.log(slog.LevelWarn, "fragments %q: read survivor %s rows for the chapter offsets: %v; no positions carried", folder, g.SurvivorID, srErr)
		survivorRows = nil
	}

	// 4. Retire each shell that provably owns nothing now.
	for _, m := range g.Members {
		if m.ID == g.SurvivorID {
			continue
		}
		if createFailed[m.ID] {
			a.kept.Add(1) // its chapter path still has no row; the shell is the only pointer to it
			continue
		}
		rows, err := a.store.GetBookFiles(m.ID)
		if err != nil || len(rows) > 0 {
			// A read error counts as "still owns files": never retire a shell we
			// cannot prove is empty.
			a.kept.Add(1)
			a.log(slog.LevelWarn, "fragments %q: shell %s kept (rows=%d err=%v)", folder, m.ID, len(rows), err)
			continue
		}
		a.retire("fragments", folder, m.ID, g.SurvivorID, "merged into "+g.SurvivorID, fsShellSlice(survivorRows, m.FilePath))
	}
	// Retiring shells does not touch the survivor's rows, so when the track
	// pass already recomputed the survivor after the moves, a second recompute
	// here would re-read every row for nothing.
	if !survivorRecomputed {
		if err := a.store.RecomputeBookAggregates(g.SurvivorID); err != nil {
			a.errs.Add(1)
			a.log(slog.LevelWarn, "fragments %q: recompute %s: %v", folder, g.SurvivorID, err)
		}
	}
	a.groups.Add(1)
}

// renumberFragmentTracks sets each survivor row's TrackNumber from its own
// chapter folder and journals each row that landed. All of the rows go through
// ONE UpdateBookFiles call: per-row UpdateBookFile recomputed the survivor's
// aggregates after every row, re-reading all of its rows each time (O(n^2) on
// a many-chapter book; see duration-reextract, 2026-09-19). Liveness is
// stamped after each row.
//
// NOT cancellable mid-pass: the pass runs under context.WithoutCancel. A group
// is applied atomically under merge.LockMergeRMW, and a half-renumbered
// survivor can hold duplicate track numbers that a re-run cannot repair (the
// group no longer plans as fragments). Cancellation is honoured between
// groups, by RunItems, not inside one.
//
// Reports whether the survivor's aggregates were recomputed after its rows
// were final, so the caller can skip its own trailing recompute.
func (a *fsApplier) renumberFragmentTracks(ctx context.Context, survivorID, folder string) bool {
	ctx = context.WithoutCancel(ctx)
	rows, err := a.store.GetBookFiles(survivorID)
	if err != nil {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "fragments %q: re-read survivor rows: %v", folder, err)
		return false
	}
	var toWrite []*database.BookFile
	var oldTrack []int
	for i := range rows {
		f := &rows[i]
		if _, _, n, ok := chaptershape.Parts(f.FilePath); ok && f.TrackNumber != n {
			oldTrack = append(oldTrack, f.TrackNumber)
			f.TrackNumber = n
			toWrite = append(toWrite, f)
		}
	}
	if len(toWrite) == 0 {
		return false
	}
	rowFailed := false
	_, err = a.store.UpdateBookFiles(ctx, toWrite, func(i int, applied bool) {
		registry.TouchLiveness(a.reporter)
		f := toWrite[i]
		if !applied {
			rowFailed = true
			a.errs.Add(1)
			a.log(slog.LevelWarn, "fragments %q: set track %d on %s failed", folder, f.TrackNumber, f.ID)
			return
		}
		a.journal(survivorID, fsChangeFileTrack, "book_file:"+f.ID, strconv.Itoa(oldTrack[i]), strconv.Itoa(f.TrackNumber))
	})
	if err != nil {
		if !rowFailed {
			a.errs.Add(1) // fsync or recompute failure: no row callback counted it
		}
		a.log(slog.LevelWarn, "fragments %q: set track numbers on %s: %v", folder, survivorID, err)
		return false
	}
	return true
}

// updateSurvivor sets the survivor's title (unless the user locked it; fails
// closed on an unreadable lock set) and its folder path, and journals both.
// The caller holds merge.LockMergeRMW.
//
// The title's lock is read INSIDE the write (ModifyBook's callback runs under the
// book's write stripe), next to the compare against the title and path read
// above: a lock saved after that first read, but before the write takes the book,
// still holds the title. The lock writers (RecordUserOverrides) take
// LockMetadataState, not the book stripe, so a lock saved while the callback
// itself is running can still lose; the window is one batch, not none (see
// todo.d/2026-11-18-lock-metadata-state-order-audit.md). The path is not lockable
// and moves either way.
func (a *fsApplier) updateSurvivor(g fsRepairGroup) {
	folder := logger.SanitizeLogValue(g.BookFolder)
	b, err := a.store.GetBookByID(g.SurvivorID)
	if err != nil || b == nil || b.IsSoftDeleted() {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "fragments %q: survivor %s unreadable or retired (err=%v); title and path left as they are",
			folder, g.SurvivorID, err)
		return
	}
	oldTitle, oldPath := b.Title, b.FilePath
	wantTitle := g.Title != "" && g.Title != oldTitle
	wantPath := g.BookFolder != "" && g.BookFolder != oldPath
	if !wantTitle && !wantPath {
		return
	}
	// Write only Title and FilePath, under the book's write lock (ModifyBook),
	// so a column another writer commits meanwhile is not reverted (audit
	// A1#15). The plan was made against the title and path read above; a
	// survivor retitled or moved meanwhile is left as it is, and nothing is
	// written for it.
	var (
		changed                bool
		newTitle, newPath      string
		titleKept, locksUnread bool
		lockErr                error
	)
	written, err := a.store.ModifyBook(b.ID, func(cur *database.Book) error {
		changed, titleKept, locksUnread, lockErr = false, false, false, nil
		if cur.Title != oldTitle || cur.FilePath != oldPath {
			return database.ErrSkipBookWrite
		}
		newTitle, newPath = cur.Title, cur.FilePath
		if wantTitle {
			locks, lerr := database.LoadFieldLocks(a.store, cur.ID)
			switch {
			case lerr != nil:
				titleKept, locksUnread, lockErr = true, true, lerr
			case locks.Locked(database.FieldKeyTitle):
				titleKept = true
			default:
				newTitle = g.Title
			}
		}
		if wantPath {
			newPath = g.BookFolder
		}
		if newTitle == cur.Title && newPath == cur.FilePath {
			// The title is held and there is no path to move: nothing to write.
			return database.ErrSkipBookWrite
		}
		cur.Title, cur.FilePath = newTitle, newPath
		changed = true
		return nil
	})
	if err != nil {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "fragments %q: update survivor %s: %v", folder, b.ID, err)
		return
	}
	if written == nil {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "fragments %q: update survivor %s: book gone", folder, b.ID)
		return
	}
	if titleKept {
		a.titleKept.Add(1)
		if locksUnread {
			a.log(slog.LevelWarn, "fragments %q: title not changed, field locks unreadable: %v", folder, lockErr)
		}
	}
	if !changed {
		if !titleKept {
			a.log(slog.LevelWarn, "fragments %q: survivor %s retitled or moved underneath; title and path left as they are", folder, b.ID)
		}
		return
	}
	if newTitle != oldTitle {
		a.journal(b.ID, "metadata_update", "title", oldTitle, newTitle)
	}
	if newPath != oldPath {
		a.journal(b.ID, fsChangePathUpdate, "file_path", oldPath, newPath)
	}
}

// retire carries the shell's listening state and sync identity onto target,
// demotes and soft-deletes the shell, then moves each of its external ids to
// target, journaling every step so a revert can undo it. The shell's ids are
// read first and the shell is kept when that read fails: a PID mapping is
// never left silently on a retired book. The shell is kept, too, when its
// state cannot be carried: a retired shell's progress, bookmarks and ABS item
// id would otherwise stay on a book the purge removes. slice is where the
// shell's file starts in target's timeline (fsShellSlice). The caller holds
// merge.LockMergeRMW and both books' locks.
//
// The follow comes before the demote, as retire_into's does: a soft-delete
// that then fails leaves the shell live with its state on target, and the
// follow's journal row is what a revert puts it back from.
func (a *fsApplier) retire(kind, folder, shellID, targetID, note string, slice merge.SliceMapping) {
	exts, err := a.store.GetExternalIDsForBook(shellID)
	if err != nil {
		a.kept.Add(1)
		a.log(slog.LevelWarn, "%s %q: shell %s kept, its external ids are unreadable: %v", kind, folder, shellID, err)
		return
	}
	b, err := a.store.GetBookByID(shellID)
	if err != nil || b == nil {
		a.kept.Add(1)
		a.log(slog.LevelWarn, "%s %q: shell %s kept, unreadable (err=%v)", kind, folder, shellID, err)
		return
	}
	if a.follow == nil {
		a.kept.Add(1)
		a.log(slog.LevelWarn, "%s %q: shell %s kept, this run cannot carry its listening state", kind, folder, shellID)
		return
	}
	if err := a.follow.FollowRetiredShell(a.opID, shellID, targetID, slice); err != nil {
		a.kept.Add(1)
		a.errs.Add(1)
		a.log(slog.LevelWarn, "%s %q: shell %s kept, its listening state could not follow to %s: %v", kind, folder, shellID, targetID, err)
		return
	}
	// merge.MergeBooks demotes its losers; a retired shell left primary would
	// still compete for its version group.
	wasPrimary := b.IsPrimaryVersion == nil || *b.IsPrimaryVersion
	if wasPrimary {
		// Demote only IsPrimaryVersion, under the book's write lock
		// (ModifyBook), so a column another writer commits meanwhile is not
		// reverted (audit A1#15); a shell demoted meanwhile is not journaled
		// twice.
		prev := ""
		notPrimary := false
		demoted := false
		written, err := a.store.ModifyBook(shellID, func(cur *database.Book) error {
			if cur.IsPrimaryVersion != nil && !*cur.IsPrimaryVersion {
				return database.ErrSkipBookWrite
			}
			if cur.IsPrimaryVersion != nil {
				prev = "true"
			}
			cur.IsPrimaryVersion = &notPrimary
			demoted = true
			return nil
		})
		if err != nil {
			a.errs.Add(1)
			a.log(slog.LevelWarn, "%s %q: demote shell %s: %v — shell kept", kind, folder, shellID, err)
			return
		}
		if written == nil {
			a.kept.Add(1)
			a.log(slog.LevelWarn, "%s %q: shell %s kept, gone before demotion", kind, folder, shellID)
			return
		}
		if demoted {
			a.journal(shellID, fsChangePrimaryDemote, "is_primary_version", prev, "false")
		}
	}
	// Journal the soft-delete BEFORE it is written (repairs.Writer.Step's
	// order). The purge's undo hold finds a shell by this row, so a shell
	// soft-deleted with no row behind it is a trashed book the purge may
	// hard-delete while the regroup can no longer be reverted. When the row
	// cannot be written the shell stays live and the step fails (counted as
	// kept); a soft-delete that then fails voids the row it journaled.
	row, ok := a.journalRow(shellID, fsChangeSoftDelete, "marked_for_deletion", "", note)
	if !ok {
		a.kept.Add(1)
		a.log(slog.LevelWarn, "%s %q: shell %s kept live, its soft-delete could not be journaled", kind, folder, shellID)
		return
	}
	if err := merge.SoftDeleteBook(a.store, shellID); err != nil {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "%s %q: soft-delete %s: %v", kind, folder, shellID, err)
		// An error is not proof the write did not land (the store can commit
		// and then fail to report it). The row is the only way back for a
		// shell that IS trashed, and the purge's undo hold finds the shell by
		// it, so it is voided only when the shell reads back live: a failed
		// read, a missing row or a trashed one keeps the row (fail closed).
		// The cost of keeping a row for a shell that stayed live is a revert
		// that finds it already restored, which it handles; the cost of
		// voiding one for a trashed shell is a book the purge may hard-delete
		// with no revert path.
		cur, rerr := a.store.GetBookByID(shellID)
		switch {
		case rerr != nil:
			a.log(slog.LevelWarn, "%s %q: soft-delete row %s for %s kept: the shell could not be re-read after the error: %v", kind, folder, row.ID, shellID, rerr)
		case cur == nil:
			a.log(slog.LevelWarn, "%s %q: soft-delete row %s for %s kept: the shell is gone", kind, folder, row.ID, shellID)
		case database.IsInTrash(cur):
			a.log(slog.LevelWarn, "%s %q: soft-delete row %s for %s kept: the write landed although it returned an error", kind, folder, row.ID, shellID)
		default:
			if verr := a.store.MarkOperationChangesReverted(a.opID, []string{row.ID}); verr != nil {
				a.log(slog.LevelWarn, "%s %q: void the unwritten soft-delete row %s for %s: %v", kind, folder, row.ID, shellID, verr)
			}
		}
		return
	}
	a.softDeleted.Add(1)
	// Hand the shell's group on, or it is left with no primary. The writes
	// are not journaled (undo has no promote kind): a revert restores the
	// shell and revertBookPrimaryDemote then crowns it and demotes the rest
	// (versionprimary.Crown), so the group still ends with one primary. A
	// successful hand-off is noted (book_primary_handoff): the revert
	// re-crowns over an already-restored demote only with that evidence.
	// The hand-off never writes an iTunes book's primary flag
	// (itunesguard.MayWrite, asked under the group lock about exactly the
	// members it would write): a refusal writes nothing, is noted
	// (book_primary_handoff_refused) so the revert leaves the group's other
	// flags alone, and is counted, not an error.
	if wasPrimary && b.VersionGroupID != nil && *b.VersionGroupID != "" {
		gid := *b.VersionGroupID
		res, herr := versionprimary.EnsureSinglePrimary(context.Background(), a.store, gid,
			versionprimary.Env{RootDir: libroot.Dir(), MayWrite: itunesguard.MayWrite(a.store, gid)})
		if errors.Is(herr, versionprimary.ErrWriteRefused) {
			a.handOffsRefused.Add(1)
			a.log(slog.LevelWarn, "%s %q: primary hand-off in group %s after retiring %s refused, nothing written: %v",
				kind, folder, logger.SanitizeLogValue(gid), shellID, herr)
			a.journal(shellID, fsChangeHandOffRefused, "version_group_id", "", gid)
		} else if herr != nil {
			a.errs.Add(1)
			a.log(slog.LevelWarn, "%s %q: primary hand-off in group %s after retiring %s: %v", kind, folder,
				logger.SanitizeLogValue(*b.VersionGroupID), shellID, herr)
			if !res.WriteAttempted {
				// Failed before any write: noted like a refusal, so the
				// revert never demotes a member whose true predates the
				// regroup.
				a.journal(shellID, fsChangeHandOffRefused, "version_group_id", "", gid)
			}
		} else {
			// Crowned or kept (undo.HandOffNoteValue): the revert never
			// demotes a member whose true predates the regroup.
			a.journal(shellID, fsChangeHandOff, "version_group_id", undo.HandOffNoteValue(res.PrimaryID, res.WrotePrimary()), *b.VersionGroupID)
			if len(res.Writes) > 0 {
				a.log(slog.LevelInfo, "%s %q: group %s primary handed from %s to %s", kind, folder,
					logger.SanitizeLogValue(*b.VersionGroupID), shellID, logger.SanitizeLogValue(res.PrimaryID))
			}
		}
	}
	for _, e := range exts {
		if err := a.store.ReassignExternalID(e.Source, e.ExternalID, targetID); err != nil {
			// The id stays on the soft-deleted shell, which a revert restores.
			a.errs.Add(1)
			a.log(slog.LevelWarn, "%s %q: move external id %s/%s to %s: %v", kind, folder,
				logger.SanitizeLogValue(e.Source), logger.SanitizeLogValue(e.ExternalID), targetID, err)
			continue
		}
		a.journal(shellID, fsChangeExtIDs, "external_id:"+e.Source+"/"+e.ExternalID, shellID, targetID)
	}
}

func fsStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// applyDuplicates retires the duplicate shells of one duplicates group. The
// owner and every book_file row (the shells' included) stay where they are.
// The shells' external ids move to the owner, which owns the same files, so a
// PID that named a shell names the owner's copy; each move is journaled.
func (a *fsApplier) applyDuplicates(g fsRepairGroup) {
	merge.LockMergeRMW()
	defer merge.UnlockMergeRMW()

	folder := logger.SanitizeLogValue(g.BookFolder)
	owner, err := a.store.GetBookByID(g.OwnerID)
	if err != nil || owner == nil || owner.IsSoftDeleted() {
		a.skipped.Add(1)
		a.log(slog.LevelWarn, "duplicates %q: owner %s unreadable or gone (err=%v) — group skipped", folder, g.OwnerID, err)
		return
	}
	if owner.IsPrimaryVersion != nil && !*owner.IsPrimaryVersion {
		a.skipped.Add(1)
		a.log(slog.LevelWarn, "duplicates %q: owner %s is not the primary version — group skipped", folder, g.OwnerID)
		return
	}
	ownerRows, err := a.store.GetBookFiles(owner.ID)
	if err != nil {
		a.errs.Add(1)
		a.log(slog.LevelWarn, "duplicates %q: read owner rows: %v — group skipped", folder, err)
		return
	}
	ownerPaths := make(map[string]bool, len(ownerRows))
	for _, r := range ownerRows {
		ownerPaths[r.FilePath] = true
	}
	for _, m := range g.Members {
		shell, err := a.store.GetBookByID(m.ID)
		if err != nil || shell == nil {
			a.kept.Add(1)
			continue
		}
		if shell.IsSoftDeleted() {
			continue
		}
		if vg := fsStr(shell.VersionGroupID); vg != "" && vg != fsStr(owner.VersionGroupID) {
			a.kept.Add(1)
			a.log(slog.LevelWarn, "duplicates %q: shell %s is in a different version group from %s — kept", folder, m.ID, owner.ID)
			continue
		}
		rows, err := a.store.GetBookFiles(m.ID)
		if err != nil {
			a.kept.Add(1)
			a.log(slog.LevelWarn, "duplicates %q: read rows of %s: %v — shell kept", folder, m.ID, err)
			continue
		}
		paths := []string{shell.FilePath}
		for _, r := range rows {
			paths = append(paths, r.FilePath)
		}
		dup := true
		for _, p := range paths {
			if p != "" && (!ownerPaths[p] || fsRegroupProtectedPath(p)) {
				dup = false
				break
			}
		}
		if !dup {
			a.kept.Add(1)
			a.log(slog.LevelWarn, "duplicates %q: shell %s has a file %s does not own, or a protected path — kept", folder, m.ID, owner.ID)
			continue
		}
		a.retire("duplicates", folder, m.ID, owner.ID, "duplicate of "+owner.ID, fsShellSlice(ownerRows, shell.FilePath))
	}
	a.groups.Add(1)
}

// enrichScore counts populated enrichment fields so the planner prefers the
// richest existing book as the survivor.
func enrichScore(b *database.Book) int {
	score := 0
	nonEmpty := func(s *string) bool { return s != nil && strings.TrimSpace(*s) != "" }
	if nonEmpty(b.ISBN13) {
		score++
	}
	if nonEmpty(b.ISBN10) {
		score++
	}
	if nonEmpty(b.ASIN) {
		score++
	}
	if nonEmpty(b.Description) {
		score++
	}
	if nonEmpty(b.Narrator) {
		score++
	}
	if nonEmpty(b.Publisher) {
		score++
	}
	return score
}
