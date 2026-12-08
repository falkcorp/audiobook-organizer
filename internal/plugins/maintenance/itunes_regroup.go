// file: internal/plugins/maintenance/itunes_regroup.go
// version: 1.35.1
// guid: 5e6f7a8b-9c0d-1e2f-3a4b-5c6d7e8f9a0b
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/itunes"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"
)

// CONS-FRAG-HEAL: the iTunes importer historically grouped tracks with an
// artist+album key (PR #1528 fixed it forward). Existing books accreted under the
// old key are both FRAGMENTED (anthologies split per story) and OVER-MERGED
// (empty-album tracks collapsed by artist). This op re-groups them IN PLACE to the
// books the fixed importer would produce — preserving enrichment / version groups
// / manual edits — instead of delete+reimport (which the canary proved tombstones
// PIDs and blocks recreation; see .claude/notes/itunes-heal-canary-findings.md).
//
// It is computed as a frozen, deterministic, exclusive-claim plan (one existing
// book targets at most one group) so dry-run == apply and over-merges actually
// split. Groups whose moves would change a version group's membership, the
// files of a version-group member other than a non-primary iTunes edition
// receiving its own album's tracks, or the files of a library-folder copy
// (any book with a row under RootDir, or organized) are skipped
// (itunesservice.entanglement holds the exact rule). Trashed and merged-away
// books are never a target or a source, and Doctor Who / Big Finish /
// Torchwood (applygate.BookManualOnly) are never touched; a book whose
// owner-manual check could not be done is not touched either, and only the
// groups holding it are skipped. The apply
// re-reads each group's books and re-runs the same rule just before writing
// it (itunesservice.RegroupPlan.Recheck).
//
// What the apply writes: book rows (CreateBook for a fresh target, a Title-only
// ModifyBook, DeleteBook for books left with no files and no ext-ids),
// book_file rows (MoveBookFilesToBook* re-points the row's book_id; the row's
// file_path is unchanged), and itunes external-id mappings. It never touches a
// file on disk, never writes tags, and never reads or writes the ITL or iTunes
// XML beyond parsing the XML read-only in Phase 1.

type itunesRegroupParams struct {
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool  `json:"dryRun,omitempty"`
	DryRunSnake *bool  `json:"dry_run,omitempty"`
	XMLPath     string `json:"xmlPath"`
}

func (p *Plugin) itunesRegroupDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:      "itunes.regroup",
		Preview: sdk.PreviewSpec{Params: itunesRegroupParams{}},
		// Renamed 2026-09-25 (naming audit class 8): every iTunes op lives in itunes.*, whichever Go package implements it.
		FormerIDs:   []string{"maintenance.itunes-regroup"},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Re-group fragmented/over-merged iTunes books in place",
		Description: "Re-groups existing iTunes-imported books to match the FIXED importer grouping (CONS-FRAG): consolidates fragmented anthologies/chapter-parts and splits over-merged books, in place via per-PID external-id + BookFile reassignment (database rows only; no file on disk, tag, or ITL is touched), preserving enrichment and version groups. A group is skipped when its moves would take files out of a version-group member or a library-folder copy, or add them to a library-folder copy, a group's primary or an ambiguous group; a non-primary iTunes edition may receive its own album's ungrouped fragments. Trashed/merged books and Doctor Who / Big Finish / Torchwood are never touched; each group is re-checked on fresh rows just before it is written. Default dry-run reports the plan and how many groups the 2026-10-01 rule change unblocks; set dryRun=false to apply.",
		// ResumeRequeue: the plan is rebuilt from a fresh snapshot and each group re-checked
		// before writing, so groups already applied show up as already correct.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "itunes.regroup",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         120 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runITunesRegroup,
	}
}

// itunesRegroupKind is the native kind of itunes.regroup (F5-10).
const itunesRegroupKind tasks.Kind = "books.itunes.regroup"

// regroupReporter is the two reporter calls the regroup's snapshot and apply
// make. Both engines reach it through regroupEnv.reporter (the env's Log and
// Progress), never through sdk.Reporter directly: sdk.Reporter's methods return
// an error, these do not, because progress and log reporting is best effort
// here. regroupEnvReporter is the one place the env's callbacks, which drop a
// reporter's error as HEAD's calls did, are bound to it.
type regroupReporter interface {
	Log(level slog.Level, msg string)
	UpdateProgress(done, total int, msg string)
}

// t6g5RegroupStateProbe answers whether a book carries users' listening state (the
// probe merge.NewUserStateProbe lists the users once for).
type t6g5RegroupStateProbe interface {
	Has(bookID string) (bool, error)
}

// t6g5RegroupUserState is the user-state operations the empty-book delete makes,
// narrowed to exactly them (it mirrors icUserState): a native run's writer
// implements it through the run's fenced writer, so the delete cannot reach
// the merge store's other methods (SetUserBookState, SetRaw and the rest)
// around the fence.
type t6g5RegroupUserState interface {
	// NewUserStateProbe lists the users once and returns the probe for the
	// delete pass (merge.NewUserStateProbe).
	NewUserStateProbe() (t6g5RegroupStateProbe, error)
	// CarryStateThenHardDelete carries every user's state from doomedID onto
	// keepID and runs del, in one hold of the merge lock
	// (merge.CarryStateThenHardDelete).
	CarryStateThenHardDelete(keepID, doomedID string, precheck, del func() error) error
	// HardDeleteWithoutUserState runs del under the merge lock, refusing when the
	// book has acquired user state (merge.HardDeleteWithoutUserState).
	HardDeleteWithoutUserState(bookID string, del func() error) error
}

// itunesRegroupReader is the reads the regroup makes.
type itunesRegroupReader interface {
	itunesRegroupSnapshotReader
	regroupBookReader
	// The canonical-title write reads the survivor's field locks.
	database.MetadataFieldStateReader
	regroupManualOnlyReader
	database.RetiredBookFileReader
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
	// LibraryReadPath is the configured iTunes library path (HEAD:
	// config.AppConfig.ITunes.LibraryReadPath), the default for xmlPath.
	LibraryReadPath() string
}

// itunesRegroupWriter is the writes the regroup makes.
type itunesRegroupWriter interface {
	regroupBookMutator
	regroupFileMover
	itunesBookCreator
	itunesExternalIDReassigner
	// The empty-book delete carries listening state through the merge
	// user-state store (HEAD: Deps.MergeUserStateStore), by these three calls
	// only.
	t6g5RegroupUserState
}

// regroupNativeStore is the run's store over a reader and a writer: the
// itunesRegroupStore the apply takes, with the retired-row reader the delete
// guard needs.
type regroupNativeStore struct {
	itunesRegroupReader
	itunesRegroupWriter
}

// regroupEnv is what the regroup's core needs from its engine.
type regroupEnv struct {
	t6g5Base
	// RootDir is the library root.
	RootDir string
	// NewStore returns the run's store and the user-state lookup for the delete
	// pass, refusing a run whose wiring is incomplete.
	NewStore func() (regroupCoreStore, func(itunesRegroupStore) t6g5RegroupUserState, error)
}

// regroupCoreStore is what the core holds: the apply's store and the
// snapshot's reads.
type regroupCoreStore interface {
	itunesRegroupStore
	itunesRegroupSnapshotReader
}

// regroupEnvReporter is a regroupReporter over the env.
type regroupEnvReporter struct{ env t6g5Base }

func (r regroupEnvReporter) Log(level slog.Level, msg string) { r.env.Log(level, msg) }
func (r regroupEnvReporter) UpdateProgress(done, total int, msg string) {
	r.env.Progress(done, total, msg)
}

func (e regroupEnv) reporter() regroupReporter { return regroupEnvReporter{e.t6g5Base} }

// runITunesRegroup is the v2 shell: HEAD's decode, dry-run resolution and
// "database not initialized" check, then the shared core.
func (p *Plugin) runITunesRegroup(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params itunesRegroupParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("itunes.regroup", params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	env := regroupEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, !dryRun),
		RootDir:  config.Snapshot().RootDir,
		NewStore: func() (regroupCoreStore, func(itunesRegroupStore) t6g5RegroupUserState, error) {
			rstore, err := newRegroupRunStore(store, p.deps.BookTagReader())
			return rstore, p.t6g5RegroupUserStateFor, err
		},
	}
	return itunesRegroupCore(ctx, params, env)
}

// itunesRegroupKind builds the native kind. Writes found: book rows (CreateBook,
// UpdateBook, ModifyBook, DeleteBook, RecomputeBookAggregates), book_file rows
// (MoveBookFilesToBook, MoveBookFilesToBookBulk), the itunes external-id
// mappings (ReassignExternalID) and the users' listening state the empty-book
// delete carries (t6g5RegroupUserState); HEAD declares only capabilities. The dry-run
// keys are refused, the mode is the run's.
func (p *Plugin) itunesRegroupKind(deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	// authors, field_states, embeddings and metadata_cache: DeleteBook removes the
	// book's author links, its field-state row, its embedding and dedup candidates
	// and its metadata cache with the book row; UpdateBook and ModifyBook stamp
	// the cache stale on an identity change. Traced per method in the seams note.
	eff := tasks.Writes(tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResBookFiles)),
		tasks.Res("books", string(ops.ResExternalIDs)), tasks.Res("books", string(ops.ResUserState)),
		tasks.Res("books", string(ops.ResAuthors)), tasks.Res("books", string(ops.ResFieldStates)),
		tasks.Res("books", string(ops.ResEmbeddings)), tasks.Res("books", string(ops.ResMetadataCache)),
		// sync_identity: CarryStateThenHardDelete follows the emptied fragment's sync id
		// onto the target (MintOrGetSyncID, RecordSyncMerge): sync_item: / sync_alias_use rows.
		tasks.Res("books", string(ops.ResSyncIdentity)),
		// indexes: DeleteBook, ModifyBook and UpdateBook stage the ident: rows, the
		// identification driver's derived state; `indexes` owns that family
		// (kinds_resources.go).
		tasks.Res("books", string(ops.ResIndexes)))
	return tasks.Task(itunesRegroupKind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: t6g5Common(p.itunesRegroupDef(), itunesRegroupKind, eff, sched),
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			var params itunesRegroupParams
			if err := t6g5DecodeParams(itunesRegroupKind, raw, &params, t6g5ModeKeys...); err != nil {
				return struct{}{}, err
			}
			base, err := t6g5NativeBase(itunesRegroupKind, rc, deps, true)
			if err != nil {
				return struct{}{}, err
			}
			env := regroupEnv{
				t6g5Base: base,
				RootDir:  base.Store.RootDir(),
				NewStore: func() (regroupCoreStore, func(itunesRegroupStore) t6g5RegroupUserState, error) {
					return regroupNativeStore{base.Store, base.Writer},
						func(itunesRegroupStore) t6g5RegroupUserState { return base.Writer }, nil
				},
			}
			return struct{}{}, itunesRegroupCore(rc.Context(), params, env)
		},
	})
}

// itunesRegroupCore is the shared body of both shells. The mode is env.Live;
// params' dry-run keys are not read.
func itunesRegroupCore(ctx context.Context, params itunesRegroupParams, env regroupEnv) error {
	dryRun := !env.Live
	xmlPath := strings.TrimSpace(params.XMLPath)
	if xmlPath == "" {
		xmlPath = strings.TrimSpace(env.Store.LibraryReadPath())
	}
	if xmlPath == "" {
		return fmt.Errorf("no iTunes XML path: set params.xmlPath or itunes.library_read_path")
	}
	// Without a root the planner cannot tell a library-folder copy from an
	// iTunes copy (BookMeta.HasLibraryFile would read false everywhere), and
	// that is the check keeping iTunes rows out of library copies. Refuse
	// rather than plan blind -- the dry run too, since its report would
	// count groups the apply must not touch.
	rootDir := strings.TrimSpace(env.RootDir)
	if rootDir == "" {
		return fmt.Errorf("itunes.regroup: root_dir is not configured; cannot tell library copies apart")
	}
	if dryRun {
		env.Log(slog.LevelInfo, "DRY RUN — no changes will be written")
	}

	env.Progress(0, 4, "Phase 1/4: parsing iTunes library…")
	lib, err := itunes.ParseLibrary(xmlPath)
	if err != nil {
		return fmt.Errorf("parse library %q: %w", xmlPath, err)
	}
	groups := itunesservice.GroupLibraryForHeal(lib)

	rstore, userState, err := env.NewStore()
	if err != nil {
		return err
	}

	env.Progress(1, 4, fmt.Sprintf("Phase 2/4: snapshotting DB for %d target groups…", len(groups)))
	snap, err := buildRegroupSnapshot(ctx, rstore, rootDir, env.reporter())
	if err != nil {
		return err
	}

	env.Progress(2, 4, "Phase 3/4: planning…")
	plan := itunesservice.PlanRegroup(groups, snap)

	checkFailed := regroupCheckFailedBooks(snap)
	summary := fmt.Sprintf(
		"groups=%d already-correct=%d consolidate=%d entangled-skipped=%d manual-only-skipped=%d manual-check-failed-skipped=%d (books=%d) library-title-kept=%d fresh-books=%d delete-empty=%d | PIDs resolved=%d unresolved=%d | %s",
		plan.TotalGroups, plan.AlreadyCorrect, plan.Consolidated, plan.EntangledSkipped, plan.ManualOnlySkipped,
		plan.ManualCheckFailedSkipped, len(checkFailed), plan.LibraryTitleKept,
		plan.FreshBooks, len(plan.DeleteBooks), plan.PIDsResolved, plan.PIDsUnresolved,
		regroupRuleDelta(plan))
	env.Log(slog.LevelInfo, "PLAN: "+summary)
	if len(checkFailed) > 0 {
		env.Log(slog.LevelWarn, fmt.Sprintf(
			"owner-manual check could not be done for %d book(s); %d group(s) holding them were skipped (first ids: %s)",
			len(checkFailed), plan.ManualCheckFailedSkipped, strings.Join(firstN(checkFailed, 20), ", ")))
	}
	env.Log(slog.LevelInfo, fmt.Sprintf(
		"RULE CHANGE (2026-10-01): %s | legacy-rule-skipped=%d | skips by reason: %s | unblocked examples: %s",
		regroupRuleDelta(plan), plan.LegacyEntangledSkipped, regroupSkipReasons(plan),
		strings.Join(plan.UnblockedExamples, "; ")))
	env.Log(slog.LevelInfo, fmt.Sprintf(
		"COMPLETENESS: complete-groups=%d partial-groups=%d (missing some tracks) single-file-in-multitrack-album=%d",
		plan.CompleteGroups, plan.PartialGroups, plan.SingleFileChapterBooks))
	env.Log(slog.LevelInfo, fmt.Sprintf(
		"SINGLE-FILE BY DURATION: <15min(true chapter/clip)=%d  15-90min(ambiguous)=%d  >=90min(COMPLETE book, false alarm)=%d | short examples: %s",
		plan.SFCShort, plan.SFCMid, plan.SFCLong, strings.Join(plan.SFCExamples, "; ")))

	if dryRun {
		examples := regroupExamples(plan, 8)
		env.Log(slog.LevelInfo, "DRY RUN examples: "+strings.Join(examples, " | "))
		env.Progress(4, 4, "DRY RUN — "+summary)
		return regroupCheckFailedErr(plan, true)
	}

	env.Progress(3, 4, "Phase 4/4: applying plan…")
	applied, err := t6g5ApplyRegroupPlan(ctx, rstore, plan, rootDir, env.reporter(), userState)
	if err != nil {
		return joinRegroupErrs(err, regroupCheckFailedErr(plan, false))
	}
	final := "APPLIED — " + summary
	if n := len(applied.StateCarriedUnlisted); n > 0 {
		final += fmt.Sprintf(" | state carried to a book ABS does not list: %d (see op log)", n)
	}
	if n := len(applied.SkippedTargetNotListed); n > 0 {
		final += fmt.Sprintf(" | kept (listed, with listening state, no listed target): %d (see op log)", n)
	}
	env.Progress(4, 4, final)
	return regroupCheckFailedErr(plan, false)
}

// regroupCheckFailedErr is the run's end status for the groups the planner
// skipped because a book in them could not be owner-manual checked: every
// other group was planned (and, on an apply, applied), and the run says so
// the way a recheck read failure does -- an error at the end, not an abort at
// the start.
//
// It keys on the skipped GROUPS, not on the snapshot's check-failed books:
// the snapshot checks every live book in the library, so one bad credit row
// on a book in no heal group would otherwise fail every run although nothing
// was withheld. That book count stays in the Warn log. The dry run
// and the apply share this one rule, so the same plan ends with the same
// status in either mode.
func regroupCheckFailedErr(plan itunesservice.RegroupPlan, dryRun bool) error {
	if plan.ManualCheckFailedSkipped == 0 {
		return nil
	}
	verb := "skipped"
	if dryRun {
		verb = "would be skipped"
	}
	return fmt.Errorf("itunes.regroup: owner-manual check failed for a book in %d group(s); those groups %s (see op log)",
		plan.ManualCheckFailedSkipped, verb)
}

// joinRegroupErrs ends an apply that failed AND skipped check-failed groups
// with one single-line error naming both. errors.Join separates with a
// newline, which the op's error_message shows as two lines; "; " keeps it on
// one. Both stay matchable with errors.Is/As. A nil side returns the other
// unchanged (a nil applyErr would otherwise format as "%!w(<nil>)").
func joinRegroupErrs(applyErr, checkErr error) error {
	if checkErr == nil {
		return applyErr
	}
	if applyErr == nil {
		return checkErr
	}
	return fmt.Errorf("%w; %w", applyErr, checkErr)
}

// regroupCheckFailedBooks lists, sorted, the snapshot's books whose
// owner-manual check could not be done.
func regroupCheckFailedBooks(snap itunesservice.Snapshot) []string {
	var ids []string
	for id, b := range snap.Books {
		if b.ManualCheckFailed {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// t6g5RegroupUserStateFor is where the empty-book delete reads users' listening state
// and carries it to the regrouped book: the wired merge user-state store, else
// the run's store when it can (a bare PebbleStore in tests). nil fails the
// delete closed.
func (p *Plugin) t6g5RegroupUserStateFor(store itunesRegroupStore) t6g5RegroupUserState {
	if p.deps != nil {
		if um := p.deps.MergeUserStateStore(); um != nil {
			return icMergeUserState{um}
		}
	}
	if r, ok := database.AsCapability[merge.UserProgressMerger](store); ok {
		return icMergeUserState{r}
	}
	return nil
}

// regroupStateTarget is the applied target a deleted book's users' state
// goes to, among the targets of the applied groups that took its files
// (targets maps a plan group index to the book its files went to; a fresh
// book's id exists only once the apply created it). A target ABS lists
// (listed: database.ABSLibraryFilter) is preferred over one it does not, so
// the state lands where the user can see it; within that, the group that
// took the most of the book's files, ties to the earlier group. isListed
// says whether the chosen target is listed. "" when no applied group took
// any of its files. A listed() read error is returned: whether the state
// would land where the user can see it is then unknown, and the caller
// keeps the book.
func regroupStateTarget(plan itunesservice.RegroupPlan, targets map[int]string, bookID string, listed func(id string) (bool, error)) (target string, isListed bool, err error) {
	bestN := 0
	for gi, a := range plan.Groups {
		t, ok := targets[gi]
		if !ok || t == bookID {
			continue
		}
		n := 0
		for _, m := range a.Moves {
			if m.From == bookID {
				n++
			}
		}
		if n == 0 {
			continue
		}
		l, lerr := listed(t)
		if lerr != nil {
			return "", false, lerr
		}
		if target == "" || (l && !isListed) || (l == isListed && n > bestN) {
			target, isListed, bestN = t, l, n
		}
	}
	return target, isListed, nil
}

// regroupTargetListed reports whether id is a book ABS lists
// (database.ABSLibraryFilter). A read error is returned, not read as "not
// listed": the delete loop decides on this whether a listed book's users'
// state may move, and until 2026-10-05 a failed read of the DOOMED book
// made it look unlisted, so its state could be carried onto a book ABS does
// not list. Every caller now refuses the delete on an error (fail closed).
func regroupTargetListed(store itunesRegroupStore) func(id string) (bool, error) {
	return func(id string) (bool, error) {
		b, err := store.GetBookByID(id)
		if err != nil {
			return false, fmt.Errorf("read %s to check whether ABS lists it: %w", id, err)
		}
		return database.ABSLibraryFilter().Matches(b), nil
	}
}

// regroupApplyReport is what t6g5ApplyRegroupPlan reports beyond its log lines,
// for the run's final status message.
type regroupApplyReport struct {
	// StateCarriedUnlisted names the deleted books whose users' state was
	// carried to a target ABS does not list (no applied target that took
	// their files is listed; a fresh target is created with no library
	// state). The state is kept, not dropped, but it is not visible in ABS
	// until that book is organized and made its group's primary.
	StateCarriedUnlisted []string
	// SkippedTargetNotListed names the books with users' listening state
	// that were NOT deleted because ABS lists them and no applied target that
	// took their files is listed (skipped_target_not_listed): carrying the
	// state would move it off a book the user can see onto one they cannot,
	// the rule reconcile.CleanupDuplicateVersionGroups applies
	// (SkippedKeepNotListed). A book ABS does not list either way is still
	// carried, and reported in StateCarriedUnlisted.
	SkippedTargetNotListed []string
}

// errRegroupTargetNotListed: the regroup's delete would move a listed book's
// users' state onto a target ABS does not list.
var errRegroupTargetNotListed = errors.New("the book is listed by ABS and its state target is not")

// newRegroupRunStore composes the run's store. Both readers are wiring
// preconditions of the run, refused here and not left to a nil-reader fallback
// downstream: regroupRunStore EMBEDS them, so a nil one still makes a non-nil
// interface value and the first call on it would panic.
//
//   - The owner-manual check reads each book's tags, which OpsStore does not
//     carry (applygate.BookManualOnly refuses a nil reader itself, but cannot
//     see the hole through the embed; the snapshot's bulk GetBookTagsByBookIDs
//     and the recheck's GetBookTagsDetailed would panic on it).
//   - The delete pass asks database.CheckBookOwnsNoFiles, which needs the
//     retired-row reader; without it no delete could be checked.
func newRegroupRunStore(store OpsStore, tags BookTagReader) (regroupRunStore, error) {
	if tags == nil {
		return regroupRunStore{}, fmt.Errorf("itunes.regroup: no book-tag reader for the owner-manual check")
	}
	retired, ok := database.AsCapability[database.RetiredBookFileReader](store)
	if !ok {
		return regroupRunStore{}, fmt.Errorf("itunes.regroup: the store cannot list book_file rows including retired ones, so no delete could be checked")
	}
	return regroupRunStore{OpsStore: store, BookTagReader: tags, RetiredBookFileReader: retired}, nil
}

// regroupRunStore is the run's store: OpsStore plus the tag reads the
// owner-manual check makes (BookTagReader, its own accessor because OpsStore
// is at the interfacebloat cap) plus the retired-row reader that
// database.CheckBookOwnsNoFiles needs for the delete pass (the question
// DeleteBook asks, retired rows included). Embedding OpsStore hides every
// capability of the store behind it, so the reader is composed in statically,
// like the tag reader. The method sets do not overlap.
type regroupRunStore struct {
	OpsStore
	BookTagReader
	database.RetiredBookFileReader
}

// itunesRegroupSnapshotReader is what buildRegroupSnapshot reads: the shared
// regroup snapshot reader plus every series row, every author row, every
// live book's tags in one call, and the author-credit reads, so the
// whole-book owner-manual check (applygate.BookManualOnly) runs without a
// per-book file, series, tag or author-row read.
type itunesRegroupSnapshotReader interface {
	regroupSnapshotReader
	GetAllSeries() ([]database.Series, error)
	GetAllAuthors() ([]database.Author, error)
	GetBookTagsByBookIDs(bookIDs []string) (map[string][]string, error)
	database.BookAuthorReader
}

// regroupSnapshotFiles serves the snapshot's bulk GetAllBookFilesCore read to
// the owner-manual check (applygate.ManualOnlyFilesReader) without copying
// it. It holds only an int32 index per live row into the slice the snapshot
// already read; GetBookFiles builds that book's []database.BookFile (the
// three fields the check reads, plus the ids) per call, and the caller drops
// it when the check returns.
//
// It replaced a map of one database.BookFile (792 B, larger than the 624 B
// BookFileCore it was copied from) per live row, held for the whole check
// pass: about 240 MB at 308k rows and 590 MB at 742k, before append's slack,
// on a host with OOM history. The index costs 4 B per row plus one slice
// header and map entry per book.
type regroupSnapshotFiles struct {
	rows   []database.BookFileCore
	byBook map[string][]int32
}

// newRegroupSnapshotFiles indexes rows by book, keeping only rows whose book
// keep reports true (the snapshot's live books). nBooks sizes the index map
// (the snapshot passes its book count, an upper bound on the kept books) so
// it is not grown by rehashing as rows are added.
func newRegroupSnapshotFiles(rows []database.BookFileCore, nBooks int, keep func(bookID string) bool) (regroupSnapshotFiles, error) {
	if len(rows) > math.MaxInt32 {
		return regroupSnapshotFiles{}, fmt.Errorf("%d book_file rows exceed the snapshot's int32 index", len(rows))
	}
	r := regroupSnapshotFiles{rows: rows, byBook: make(map[string][]int32, nBooks)}
	for i := range rows {
		if keep(rows[i].BookID) {
			r.byBook[rows[i].BookID] = append(r.byBook[rows[i].BookID], int32(i))
		}
	}
	return r, nil
}

// GetBookFiles builds bookID's rows with what the owner-manual check reads
// (applygate.BulkManualOnlyGuard: the path and the two transcribed fields).
func (r regroupSnapshotFiles) GetBookFiles(bookID string) ([]database.BookFile, error) {
	idx := r.byBook[bookID]
	if len(idx) == 0 {
		return nil, nil
	}
	out := make([]database.BookFile, len(idx))
	for j, i := range idx {
		f := &r.rows[i]
		out[j] = database.BookFile{ID: f.ID, BookID: f.BookID, FilePath: f.FilePath,
			TranscribedTitle: f.TranscribedTitle, TranscribedAuthor: f.TranscribedAuthor}
	}
	return out, nil
}

// regroupAuthorReader serves the owner-manual check's author-credit reads in
// the snapshot: the book's credits (GetBookAuthors) from the store, one point
// read per book, and each credited author row from the snapshot's one
// GetAllAuthors read. An id the bulk read did not return -- a merged-away
// author whose tombstone redirects, or a row created since -- falls back to
// the store's GetAuthorByID, so the map can only save reads, never drop a
// credit.
type regroupAuthorReader struct {
	store database.BookAuthorReader
	byID  map[int]*database.Author
}

func (r regroupAuthorReader) GetBookAuthors(bookID string) ([]database.BookAuthor, error) {
	return r.store.GetBookAuthors(bookID)
}

func (r regroupAuthorReader) GetAuthorByID(id int) (*database.Author, error) {
	if a, ok := r.byID[id]; ok {
		return a, nil
	}
	return r.store.GetAuthorByID(id)
}

// regroupSeriesReader serves series rows from the snapshot's GetAllSeries.
type regroupSeriesReader map[int]*database.Series

func (r regroupSeriesReader) GetSeriesByID(id int) (*database.Series, error) { return r[id], nil }

// regroupTagsReader serves the bulk GetBookTagsByBookIDs result to the
// owner-manual check, which only reads BookTag.Tag.
type regroupTagsReader map[string][]string

func (r regroupTagsReader) GetBookTagsDetailed(bookID string) ([]database.BookTag, error) {
	tags := r[bookID]
	out := make([]database.BookTag, len(tags))
	for i, t := range tags {
		out[i] = database.BookTag{BookID: bookID, Tag: t}
	}
	return out, nil
}

// regroupManualOnly is the planner's BookMeta.ManualOnly for one book: the
// whole-book owner-manual check. The snapshot and the apply-time recheck both
// call it, with readers over the rows each of them read, so the two can only
// disagree when the data changed between them.
func regroupManualOnly(r applygate.ManualOnlyReaders, b *database.Book) (bool, error) {
	held, _, err := applygate.BookManualOnly(r, b)
	if err != nil {
		return false, fmt.Errorf("owner-manual check of %s: %w", b.ID, err)
	}
	return held, nil
}

// buildRegroupSnapshot reads the immutable DB state the planner reasons over via
// bulk in-memory scans — all books once, all book files once, all series once —
// instead of tens of thousands of per-PID / per-book point queries (which made
// the dry-run take >10min on a 65K/308K library). The file scan yields
// PID→location directly from BookFile.ITunesPersistentID, so no per-PID
// lookups are needed. No mutation.
//
// Only LIVE books (not soft-deleted, not merged away) enter snap.Books, and
// only their files enter snap.PIDLoc: the book scan can omit a trashed book
// while the file scan still returns its rows, and a PID on such a row must
// never make that book a target or a source. Version-group membership still
// counts every scanned member, so the incumbent rule sees the whole group.
func buildRegroupSnapshot(ctx context.Context, store itunesRegroupSnapshotReader, rootDir string, reporter regroupReporter) (itunesservice.Snapshot, error) {
	snap := itunesservice.Snapshot{
		PIDLoc: make(map[string]itunesservice.PIDLoc),
		Books:  make(map[string]itunesservice.BookMeta),
	}

	seriesRows, err := store.GetAllSeries()
	if err != nil {
		return snap, fmt.Errorf("GetAllSeries: %w", err)
	}
	seriesByID := make(regroupSeriesReader, len(seriesRows))
	for i := range seriesRows {
		seriesByID[seriesRows[i].ID] = &seriesRows[i]
	}
	authorRows, err := store.GetAllAuthors()
	if err != nil {
		return snap, fmt.Errorf("GetAllAuthors: %w", err)
	}
	authorsByID := make(map[int]*database.Author, len(authorRows))
	for i := range authorRows {
		authorsByID[authorRows[i].ID] = &authorRows[i]
	}

	// Pass 1: all books → per-book rows + version-group membership.
	books := make(map[string]*database.Book)
	live := make(map[string]bool)                  // book id -> eligible: scanned, not soft-deleted, not merged away
	notTrashed := make(map[string]bool)            // book id -> scanned and not soft-deleted (merge-survivor liveness)
	vgMembers := make(map[string][]*database.Book) // version-group id -> members, scan (book-ID) order
	vgLegacyNonPrimary := make(map[string]bool)    // version-group id -> has a member not explicitly true (legacy rule)
	const page = 1000
	afterID := ""
	scanned := 0
	for {
		if ctx.Err() != nil {
			return snap, ctx.Err()
		}
		batch, err := store.GetAllBooksFullFrom(afterID, page)
		if err != nil {
			return snap, fmt.Errorf("GetAllBooksFullFrom afterID=%q: %w", afterID, err)
		}
		if len(batch) == 0 {
			break
		}
		for i := range batch {
			b := &batch[i]
			books[b.ID] = b
			live[b.ID] = regroupEligible(b)
			notTrashed[b.ID] = !b.IsSoftDeleted()
			if b.VersionGroupID != nil && *b.VersionGroupID != "" {
				vg := *b.VersionGroupID
				vgMembers[vg] = append(vgMembers[vg], b)
				if b.IsPrimaryVersion == nil || !*b.IsPrimaryVersion {
					vgLegacyNonPrimary[vg] = true
				}
			}
		}
		scanned += len(batch)
		afterID = batch[len(batch)-1].ID
		reporter.UpdateProgress(1, 4, fmt.Sprintf("Phase 2/4: scanned %d books…", scanned))
		if len(batch) < page {
			break
		}
	}

	// Pass 2: all book files of LIVE books → PID→location + per-book facts.
	files, err := store.GetAllBookFilesCore()
	if err != nil {
		return snap, fmt.Errorf("GetAllBookFilesCore: %w", err)
	}
	// Live rows only, on purpose. A retired row keeps its PID (provenance for the
	// undo) and is keyed under its holder, so a PIDLoc entry for it would make the
	// holder look like the current home of that track: the planner would pick the
	// holder as a target, retitle it from the track's album and plan moves out of
	// it. Left out, the PID reads as unresolved, and the planner never mints or
	// retitles a book for it (an unresolved PID only counts toward the group's
	// partial/complete tally). GetAllBookFilesCore already skips retired rows;
	// the filter keeps this right for a reader that does not.
	files = liveCores(files)
	facts := make(map[string]*regroupFileFacts, len(books))
	moFiles, err := newRegroupSnapshotFiles(files, len(books), func(id string) bool { return live[id] })
	if err != nil {
		return snap, err
	}
	for i := range files {
		f := &files[i]
		if !live[f.BookID] {
			continue
		}
		ff := facts[f.BookID]
		if ff == nil {
			ff = &regroupFileFacts{}
			facts[f.BookID] = ff
		}
		pid := strings.TrimSpace(f.ITunesPersistentID)
		ff.add(f.FilePath, pid, rootDir)
		if pid != "" {
			snap.PIDLoc[pid] = itunesservice.PIDLoc{FileID: f.ID, BookID: f.BookID}
		}
	}

	// Every version group's incumbent primary, over ALL its members (a library
	// copy holding no iTunes PID still decides which member is primary).
	// alive is a merge survivor's liveness for ElectableRow: not trashed, as
	// in version_group_primary_repair and reconcile. It is deliberately NOT
	// live (eligible), which also drops merged-away books: in a chain
	// L->S->T that would read S as dead and make L electable again.
	//
	// versionprimary.Incumbent answers an in-group member's liveness from the
	// member row itself (!IsSoftDeleted), which is the same row notTrashed was
	// built from, so routing those through it instead of alive changes
	// nothing. The members are copied per group (Incumbent takes values) and
	// dropped after: the rows themselves are already held in books.
	alive := func(id string) bool { return notTrashed[id] }
	incumbent := make(map[string]string, len(vgMembers))
	for vg, ptrs := range vgMembers {
		members := make([]database.Book, len(ptrs))
		for i, m := range ptrs {
			members[i] = *m
		}
		if inc := versionprimary.Incumbent(members, alive); inc != nil {
			incumbent[vg] = inc.ID
		}
	}

	// The whole-book owner-manual check for every live book. Files, series,
	// author rows and tags are served from the bulk reads (one call each); the
	// book's credits are the one per-book read (GetBookAuthors, a point get)
	// since the store has no bulk credit read. Run on a NumCPU worker pool
	// (CLAUDE.md: a per-item DB read over the whole library). Each worker
	// writes only its own slots of manual and failed, so no lock is needed.
	//
	// A read failure fails that BOOK, not the snapshot: it is marked
	// ManualCheckFailed and the planner skips only the groups holding it
	// (fail closed per group, as the apply-time recheck does), so one bad
	// credit row cannot stop the run for the whole library.
	liveIDs := make([]string, 0, len(books))
	for id := range books {
		if live[id] {
			liveIDs = append(liveIDs, id)
		}
	}
	sort.Strings(liveIDs)
	tagMap, err := store.GetBookTagsByBookIDs(liveIDs)
	if err != nil {
		return snap, fmt.Errorf("GetBookTagsByBookIDs: %w", err)
	}
	mo := applygate.ManualOnlyReaders{Files: moFiles, Series: seriesByID,
		Authors: regroupAuthorReader{store: store, byID: authorsByID}, Tags: regroupTagsReader(tagMap)}
	manual := make([]bool, len(liveIDs))
	failed := make([]error, len(liveIDs))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(runtime.NumCPU())
	for i, id := range liveIDs {
		eg.Go(func() error {
			if err := ectx.Err(); err != nil {
				return err
			}
			manual[i], failed[i] = regroupManualOnly(mo, books[id])
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return snap, err
	}
	const logFailures = 20
	nFailed := 0
	for i := range failed {
		if failed[i] == nil {
			continue
		}
		if nFailed < logFailures {
			reporter.Log(slog.LevelWarn, fmt.Sprintf("owner-manual check failed; groups holding %s will be skipped: %v", liveIDs[i], failed[i]))
		}
		nFailed++
	}
	if nFailed > logFailures {
		reporter.Log(slog.LevelWarn, fmt.Sprintf("owner-manual check failed for %d more book(s) (not listed)", nFailed-logFailures))
	}

	for i, id := range liveIDs {
		b := books[id]
		vg := ""
		if b.VersionGroupID != nil {
			vg = *b.VersionGroupID
		}
		ff := facts[id]
		if ff == nil {
			ff = &regroupFileFacts{}
		}
		meta := regroupBookMeta(b, ff, incumbent[vg], vgLegacyNonPrimary[vg], manual[i])
		meta.ManualCheckFailed = failed[i] != nil
		snap.Books[id] = meta
	}
	reporter.UpdateProgress(2, 4, fmt.Sprintf("Phase 2/4: snapshot ready (%d books, %d PID locations)", len(snap.Books), len(snap.PIDLoc)))
	return snap, nil
}

// regroupEligible: the book may be a regroup target or source -- not
// soft-deleted and not merged into another book.
func regroupEligible(b *database.Book) bool {
	return !b.IsSoftDeleted() && (b.MergedIntoBookID == nil || *b.MergedIntoBookID == "")
}

// regroupFileFacts is what the planner needs from one book's book_file rows.
// The full snapshot and the apply-time recheck both build it through add, so
// the two predicates read the same facts.
type regroupFileFacts struct {
	count       int
	withoutPID  int
	libraryFile bool // a row (missing or not) under the root, outside the frozen iTunes tree
	nonITunes   bool // a row outside the frozen iTunes tree (anywhere)
}

func (ff *regroupFileFacts) add(path, pid, rootDir string) {
	ff.count++
	if pid == "" {
		ff.withoutPID++
	}
	// Same library-copy test as itunes.clone-into-library, except a missing
	// row counts too: this decides a refusal, so it errs toward refusing.
	// Both sides are filepath.Clean'd first, as versionprimary's signals do:
	// IsWithin compares raw strings, so a root spelled "/library/./" or
	// "/library/" (or a row path with "//" or "./") would otherwise miss
	// every library copy and let iTunes rows be poured into one. A symlinked
	// root spelling is not resolved here (no filesystem access in the
	// planner); entanglement's organized-target refusal is the backstop.
	clean := filepath.Clean(path)
	inITunes := pathutil.UnderFrozenITunesTree(clean)
	if !inITunes {
		ff.nonITunes = true
	}
	if rootDir != "" && pathutil.IsWithin(clean, filepath.Clean(rootDir)) && !inITunes {
		ff.libraryFile = true
	}
}

// regroupBookMeta assembles the planner's view of one live book. incumbent is
// the ID of its version group's incumbent primary ("" = none or ungrouped).
// manualOnly is regroupManualOnly's answer for the book.
func regroupBookMeta(b *database.Book, ff *regroupFileFacts, incumbent string, legacyNonPrimary bool, manualOnly bool) itunesservice.BookMeta {
	vg := ""
	if b.VersionGroupID != nil {
		vg = *b.VersionGroupID
	}
	dur := 0
	if b.Duration != nil {
		dur = *b.Duration
	}
	// An unknown creation time ranks as newest, so it never wins the
	// older-is-better tiebreak over a row whose age is known. (A nil
	// CreatedAt used to panic the whole snapshot.)
	created := int64(math.MaxInt64)
	if b.CreatedAt != nil {
		created = b.CreatedAt.Unix()
	}
	isPrimary := database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion)
	if vg != "" {
		isPrimary = incumbent == b.ID
	}
	return itunesservice.BookMeta{
		ID:                  b.ID,
		Title:               b.Title,
		IsPrimary:           isPrimary,
		FileCount:           ff.count,
		DurationSec:         dur,
		EnrichScore:         enrichScore(b),
		CreatedAtUnix:       created,
		VersionGroupID:      vg,
		GroupHasNoIncumbent: vg != "" && incumbent == "",
		LegacyEntangled:     vg != "" && legacyNonPrimary,
		HasLibraryFile:      ff.libraryFile,
		HasNonITunesFile:    ff.nonITunes,
		Organized:           b.LibraryState != nil && *b.LibraryState == "organized",
		FilesWithoutPID:     ff.withoutPID,
		ManualOnly:          manualOnly,
	}
}

// regroupRuleDelta formats the per-group rule-change delta for the summary.
func regroupRuleDelta(plan itunesservice.RegroupPlan) string {
	return fmt.Sprintf("rule-delta: unblocked=%d (legacy skipped, now consolidate) newly-blocked=%d (legacy consolidated, now skipped)",
		plan.Unblocked, plan.NewlyBlocked)
}

// regroupSkipReasons formats EntangledByReason deterministically.
func regroupSkipReasons(plan itunesservice.RegroupPlan) string {
	if len(plan.EntangledByReason) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(plan.EntangledByReason))
	for k := range plan.EntangledByReason {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, plan.EntangledByReason[k]))
	}
	return strings.Join(parts, " ")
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

// t6g5ApplyRegroupPlan executes the frozen plan: gather each group's files onto its
// target (creating a fresh book when the target was contested), set the canonical
// title, then delete books that end empty — re-asserting no files AND no ext-id
// mappings before each delete (the canary lesson: zero files ≠ zero PID mappings).
//
// Before each group is written, its target and sources are re-read and the
// plan's refusal rules re-run on the fresh rows (regroupRecheck); a group
// whose books changed since the snapshot is skipped and counted.
//
// userState is where the delete pass finds the merge user-state store (nil
// fails the delete closed).
func t6g5ApplyRegroupPlan(ctx context.Context, store itunesRegroupStore, plan itunesservice.RegroupPlan, rootDir string, reporter regroupReporter, userState func(itunesRegroupStore) t6g5RegroupUserState) (regroupApplyReport, error) {
	touched := make(map[string]bool)
	var c regroupApplyCounts
	var deleted, deleteSkipped, stateCarried, stateReappeared int
	var stateProbe t6g5RegroupStateProbe
	var stateStore t6g5RegroupUserState
	var report regroupApplyReport
	listed := regroupTargetListed(store)

	for gi, a := range plan.Groups {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		if a.Entangled || a.ManualOnly || a.ManualCheckFailed || (a.Target == "" && !a.FreshBook) {
			continue // skipped or nothing-in-DB
		}
		applyRegroupGroup(store, plan, gi, rootDir, reporter, touched, &c)
	}
	moved, titled, titleKept, created, recheckSkipped := c.moved, c.titled, c.titleKept, c.created, c.recheckSkipped
	titleLocked := c.titleLocked
	errCount := c.errCount

	// Delete projected-empty books, GUARDED: re-assert no files AND no ext-ids.
	for _, id := range plan.DeleteBooks {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}
		// "Owns no book_file rows" is the question DeleteBook asks, retired rows
		// included (database.CheckBookOwnsNoFiles). GetBookFiles skips retired
		// rows, so a book that held only retired versions read as empty here, had
		// its users' listening state carried to the target, and was then refused
		// by DeleteBook with the state already moved.
		ownsErr := database.CheckBookOwnsNoFiles(store, id, "regroup delete")
		exts, eerr := store.GetExternalIDsForBook(id)
		// Fail CLOSED: if either read errored we cannot prove the book is empty,
		// so the answer may be a misleading nil. Skip the delete rather than risk
		// removing a book that still owns files or iTunes PID ext-ids — the exact
		// canary this guard exists to prevent.
		if eerr != nil || (ownsErr != nil && !errors.Is(ownsErr, database.ErrBookOwnsFiles)) {
			deleteSkipped++
			reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: could not verify empty (files err=%v, ext-ids err=%v)", id, ownsErr, eerr))
			continue
		}
		if ownsErr != nil {
			deleteSkipped++
			reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: %v", id, ownsErr))
			continue
		}
		if len(exts) != 0 {
			deleteSkipped++
			reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: %d ext-ids remain", id, len(exts)))
			continue
		}
		// A book a user has listening state on: the delete is a hard
		// delete, so the state is first carried to the regrouped book that
		// took its files, all or nothing (merge.CarryStateBeforeHardDelete);
		// a carry that does not fully land is put back and the book kept.
		// Users are listed once per pass, through the merge user-state store
		// (OpsStore is at its interface cap); fail closed like the reads above.
		if stateProbe == nil {
			var probe t6g5RegroupStateProbe
			perr := errors.New("no user-state store wired")
			if um := userState(store); um != nil {
				stateStore = um
				probe, perr = um.NewUserStateProbe()
			}
			if perr != nil {
				deleteSkipped++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: could not list users to check their listening state: %v", id, perr))
				continue
			}
			stateProbe = probe
		}
		has, herr := stateProbe.Has(id)
		if herr != nil {
			deleteSkipped++
			reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: could not read its users' listening state: %v", id, herr))
			continue
		}
		// The final check and the delete run under one hold of the merge
		// lock (merge.CarryStateThenHardDelete / HardDeleteWithoutUserState),
		// so state that lands after the probe above refuses the delete.
		del := func() error { return store.DeleteBook(id) }
		if has {
			// Fail closed on every listed() read below: a book whose
			// listing cannot be read is kept with its state, and counted.
			listedErr := func(err error) {
				deleteSkipped++
				errCount++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: a user has listening state on it and whether ABS lists it or its target could not be read: %v; kept with its state", id, err))
			}
			target, targetListed, terr := regroupStateTarget(plan, c.targets, id, listed)
			if terr != nil {
				listedErr(terr)
				continue
			}
			if target == "" {
				deleteSkipped++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: a user has listening state on it and no applied group took its files to carry it to", id))
				continue
			}
			// A book ABS lists keeps its users' state unless the target is
			// listed too. Decided here for the skip and log, and re-checked
			// under the merge lock right before the carry (precheck), where
			// no merge can change either row first.
			skipNotListed := func(why string) {
				deleteSkipped++
				report.SkippedTargetNotListed = append(report.SkippedTargetNotListed, id)
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: ABS lists it, a user has listening state on it, and the target that took its files (%s) is not a book ABS lists%s; kept with its state", id, target, why))
			}
			doomedListed, derr := listed(id)
			if derr != nil {
				listedErr(derr)
				continue
			}
			if !targetListed && doomedListed {
				skipNotListed("")
				continue
			}
			// The owned-files check is made again under the merge lock, before
			// the carry moves anything: a retire (which takes the lock) can key
			// a row under the book after the check above, and DeleteBook would
			// then refuse it with the state already on the target.
			var ownsRefused error
			precheck := func() error {
				if err := database.CheckBookOwnsNoFiles(store, id, "regroup delete"); err != nil {
					ownsRefused = err
					return err
				}
				dl, err := listed(id)
				if err != nil {
					return err
				}
				if !dl {
					return nil
				}
				tl, err := listed(target)
				if err != nil {
					return err
				}
				if !tl {
					return errRegroupTargetNotListed
				}
				return nil
			}
			err := stateStore.CarryStateThenHardDelete(target, id, precheck, del)
			if ownsRefused != nil && errors.Is(err, merge.ErrCarryPrecheckRefused) {
				deleteSkipped++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: re-checked under the merge lock and nothing was carried; kept with its state: %v", id, ownsRefused))
				continue
			}
			if errors.Is(err, errRegroupTargetNotListed) {
				skipNotListed(" (re-checked under the merge lock)")
				continue
			}
			if errors.Is(err, merge.ErrCarryPrecheckRefused) {
				listedErr(err)
				continue
			}
			if errors.Is(err, merge.ErrStateCarryIncomplete) {
				deleteSkipped++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: its users' listening state could not be carried to %s: %v", id, target, err))
				continue
			}
			// The carry landed whether or not the delete then failed.
			stateCarried++
			switch tl, lerr := listed(target); {
			case lerr != nil:
				errCount++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("book %s: its users' listening state was carried to %s, but whether ABS lists %s could not be read: %v", id, target, target, lerr))
			case !tl:
				report.StateCarriedUnlisted = append(report.StateCarriedUnlisted, id)
				reporter.Log(slog.LevelWarn, fmt.Sprintf("book %s: its users' listening state was carried to %s, which ABS does not list (no applied target that took its files is listed); kept, not visible in ABS until %s is organized and its group's primary", id, target, target))
			}
			if err != nil {
				reporter.Log(slog.LevelWarn, fmt.Sprintf("delete %s failed: %v", id, err))
				errCount++
				continue
			}
			deleted++
			continue
		}
		if err := stateStore.HardDeleteWithoutUserState(id, del); err != nil {
			if errors.Is(err, merge.ErrUserStateCheckFailed) {
				deleteSkipped++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: could not re-check its users' listening state right before the delete: %v", id, err))
				continue
			}
			if errors.Is(err, merge.ErrUserStateOnDoomedBook) {
				deleteSkipped++
				stateReappeared++
				reporter.Log(slog.LevelWarn, fmt.Sprintf("skip delete %s: listening state found on it right before the delete: %v", id, err))
				continue
			}
			reporter.Log(slog.LevelWarn, fmt.Sprintf("delete %s failed: %v", id, err))
			errCount++
			continue
		}
		deleted++
	}

	// Recompute aggregates for every touched target.
	for id := range touched {
		if err := store.RecomputeBookAggregates(id); err != nil {
			reporter.Log(slog.LevelWarn, fmt.Sprintf("recompute %s failed: %v", id, err))
			errCount++
		}
	}

	reporter.Log(slog.LevelInfo, fmt.Sprintf(
		"APPLIED: moved=%d titled=%d library-title-kept=%d user-title-locked=%d fresh=%d deleted=%d state-carried=%d state-carried-unlisted=%d skipped-target-not-listed=%d state-reappeared=%d delete-skipped=%d recheck-skipped=%d errors=%d",
		moved, titled, titleKept, titleLocked, created, deleted, stateCarried, len(report.StateCarriedUnlisted), len(report.SkippedTargetNotListed), stateReappeared, deleteSkipped, recheckSkipped, errCount))
	if n := len(report.StateCarriedUnlisted); n > 0 {
		reporter.Log(slog.LevelWarn, fmt.Sprintf(
			"%d book(s)' listening state was carried to a book ABS does not list (first ids: %s)",
			n, strings.Join(firstN(report.StateCarriedUnlisted, 20), ", ")))
	}
	if errCount > 0 {
		return report, fmt.Errorf("%d errors during itunes-regroup (see op log)", errCount)
	}
	return report, nil
}

// regroupApplyCounts are t6g5ApplyRegroupPlan's per-group tallies.
type regroupApplyCounts struct {
	moved, titled, titleKept, created, recheckSkipped, errCount int
	// titleLocked counts survivors whose canonical title was not written because
	// the user locked their title.
	titleLocked int
	// targets maps each written group's plan index to the book its files
	// went to (regroupStateTarget).
	targets map[int]string
}

// regroupSourcesAddedAt is the date added a fresh regroup book inherits: the
// earliest of the books its moves take files from
// (database.EarliestInheritedAddedAt). A source that no longer exists is
// skipped.
func regroupSourcesAddedAt(store itunesRegroupStore, moves []itunesservice.FileMove) (*time.Time, error) {
	seen := map[string]bool{}
	var books []*database.Book
	for _, m := range moves {
		if m.From == "" || seen[m.From] {
			continue
		}
		seen[m.From] = true
		b, err := store.GetBookByID(m.From)
		if err != nil {
			return nil, err
		}
		books = append(books, b)
	}
	return database.EarliestInheritedAddedAt(books...), nil
}

// applyRegroupGroup rechecks and writes plan.Groups[gi].
//
// The target's version group lock (versionprimary.LockGroups) is held from
// before the recheck reads the group until the group's last write here, so a
// hand-off (EnsureSinglePrimary, Crown, a trash restore or a combine undo)
// cannot make the target the group's primary between the recheck that found
// it a non-primary member and the moves onto it, and no membership writer
// (each holds the group a book leaves and the one it joins) can move it in
// or out meanwhile. An ungrouped target takes the no-group sentinel instead,
// which every write moving a book into a group from none holds, so it stays
// ungrouped until this group is written.
//
// Lock order: this group lock, then the per-book write locks
// MoveBookFilesToBook(Bulk), ReassignExternalID, CreateBook and ModifyBook
// take and release internally -- the order LockGroup documents. Nothing here
// takes merge.LockMergeRMW or hands off a primary, so the non-reentrant group
// lock is never re-taken on this goroutine.
//
// The group ID is read from the target before locking and compared with the
// one the recheck reads under the lock; a target that changed groups in
// between (including joining one) is refused as changed rather than written
// under the wrong lock or none.
func applyRegroupGroup(store itunesRegroupStore, plan itunesservice.RegroupPlan, gi int, rootDir string, reporter regroupReporter, touched map[string]bool, c *regroupApplyCounts) {
	a := plan.Groups[gi]
	lockedGID := ""
	if !a.FreshBook {
		tb, err := store.GetBookByID(a.Target)
		if err != nil {
			c.recheckSkipped++
			c.errCount++
			reporter.Log(slog.LevelWarn, fmt.Sprintf("skip group %q: apply-time recheck could not read target %s: %v", a.Title, a.Target, err))
			return
		}
		if tb != nil && tb.VersionGroupID != nil {
			lockedGID = *tb.VersionGroupID
		}
		// "" takes the no-group sentinel: every write that moves a book
		// into a group from none holds it, so an ungrouped target stays
		// ungrouped until this group is written.
		defer versionprimary.LockGroups(lockedGID)()
	}

	why, keepTitle, err := regroupRecheck(store, plan, gi, rootDir, lockedGID)
	if err != nil {
		c.recheckSkipped++
		c.errCount++
		reporter.Log(slog.LevelWarn, fmt.Sprintf("skip group %q: apply-time recheck could not read its books: %v", a.Title, err))
		return
	}
	if why != "" {
		c.recheckSkipped++
		reporter.Log(slog.LevelWarn, fmt.Sprintf("skip group %q (target %s): changed since the plan, recheck refuses it as %s", a.Title, a.Target, why))
		return
	}

	target := a.Target
	if a.FreshBook {
		// The fresh book is made of files the user added with the books it
		// takes them from: it lists as added when the first of those was,
		// not as new on AudioBooth's Recently Added.
		added, err := regroupSourcesAddedAt(store, a.Moves)
		if err != nil {
			reporter.Log(slog.LevelWarn, fmt.Sprintf("create fresh book for %q: read its source books: %v", a.Title, err))
			c.errCount++
			return
		}
		nb, err := store.CreateBook(&database.Book{Title: a.Title, AddedAt: added})
		if err != nil || nb == nil {
			reporter.Log(slog.LevelWarn, fmt.Sprintf("create fresh book for %q failed: %v", a.Title, err))
			c.errCount++
			return
		}
		target = nb.ID
		c.created++
	}
	if c.targets == nil {
		c.targets = map[int]string{}
	}
	c.targets[gi] = target

	// Move this group's files in ONE batch. Each MoveBookFilesToBook call
	// recomputes both of its books, so the previous per-file loop cost two
	// full re-reads of the target's growing file set per file — an O(N^2)
	// shape on a plan that can carry thousands of moves. The bulk form pays
	// one recompute per distinct book for the whole group.
	movedOK := a.Moves
	if len(a.Moves) > 0 {
		bulk := make([]database.BookFileMove, 0, len(a.Moves))
		for _, m := range a.Moves {
			bulk = append(bulk, database.BookFileMove{FileIDs: []string{m.FileID}, SourceBookID: m.From})
		}
		bulkErr := store.MoveBookFilesToBookBulk(bulk, target)
		if errors.Is(bulkErr, database.ErrBookFileDurabilityUnknown) {
			// Everything moved (visible); only the fsync failed. The
			// per-file retry below would find the rows gone from their
			// sources and count every move as failed.
			reporter.Log(slog.LevelError, fmt.Sprintf("bulk move of %d files -> %s was written but its fsync failed (%v): durability unknown; treating it as applied", len(bulk), target, bulkErr))
			bulkErr = nil
		}
		if err := bulkErr; err != nil {
			// The bulk form is atomic, so NOTHING moved. Fall back to the
			// per-file loop rather than failing the whole group: a plan is
			// frozen ahead of the apply, so a single file that vanished in
			// between must not block every other move in the group. This is
			// the resilience the per-file loop always had; the batch is only
			// the fast path.
			reporter.Log(slog.LevelWarn, fmt.Sprintf(
				"bulk move of %d files -> %s failed (%v); retrying per file", len(bulk), target, err))
			// Fresh slice, NOT movedOK[:0] — movedOK aliases a.Moves here, and
			// truncate-then-append would rewrite the frozen plan's own backing
			// array underneath the caller.
			movedOK = make([]itunesservice.FileMove, 0, len(a.Moves))
			for _, m := range a.Moves {
				if err := store.MoveBookFilesToBook([]string{m.FileID}, m.From, target); err != nil {
					reporter.Log(slog.LevelWarn, fmt.Sprintf("move file %s %s->%s failed: %v", m.FileID, m.From, target, err))
					c.errCount++
					continue
				}
				movedOK = append(movedOK, m)
			}
		}
	}

	for _, m := range movedOK {
		if err := store.ReassignExternalID("itunes", m.PID, target); err != nil {
			reporter.Log(slog.LevelWarn, fmt.Sprintf("reassign pid %s->%s failed: %v", m.PID, target, err))
			c.errCount++
		}
		c.moved++
	}

	// Set the canonical title (fixes chapter-suffix leaks on survivors too).
	// Write only Title, under the book's write lock (ModifyBook), so a
	// column another writer commits meanwhile is not reverted (audit
	// A1#15); a survivor already carrying the canonical title is skipped.
	// A library-folder copy (planned or as re-read just now) keeps its
	// title: its metadata comes from the metadata pipeline, never from
	// an iTunes album tag. A survivor whose user locked the title keeps it too:
	// the lock is read under the same hold as the write
	// (database.ModifyBookRespectingLocks), and one that cannot be read writes
	// nothing and counts as an error.
	if keepTitle {
		c.titleKept++
		touched[target] = true
		return
	}
	retitled := false
	if written, held, err := database.ModifyBookRespectingLocks(store, store, target, func(tb *database.Book) error {
		if tb.Title == a.Title {
			return database.ErrSkipBookWrite
		}
		tb.Title = a.Title
		retitled = true
		return nil
	}); err != nil {
		reporter.Log(slog.LevelWarn, fmt.Sprintf("set title on %s failed: %v", target, err))
		c.errCount++
	} else if len(held) > 0 {
		c.titleLocked++
		reporter.Log(slog.LevelInfo, fmt.Sprintf("title of %s left as it is: locked by the user", target))
	} else if written != nil && retitled {
		c.titled++
	}
	touched[target] = true
}

// regroupRecheck re-reads plan.Groups[gi]'s target and every move source --
// each book row, its book_file rows, its series name and, for a grouped book,
// its version group's members -- builds the same BookMeta the snapshot builds
// (regroupBookMeta, regroupFileFacts) and runs plan.Recheck on it. It returns
// the refusal reason ("" = still allowed), whether the target must keep its
// title (planned KeepTitle, or the fresh target is now a library copy), or a
// read error, which the caller treats as a refusal (fail closed).
//
// lockedGID is the version group whose hand-off lock the caller holds ("" =
// none, the target was ungrouped when the caller read it). A target whose
// fresh version group differs is refused as EntangleChanged: its incumbent
// would be read without the lock that keeps it valid through the moves.
func regroupRecheck(store itunesRegroupStore, plan itunesservice.RegroupPlan, gi int, rootDir, lockedGID string) (string, bool, error) {
	a := plan.Groups[gi]
	ids := make([]string, 0, len(a.Moves)+1)
	if !a.FreshBook {
		ids = append(ids, a.Target)
	}
	for _, m := range a.Moves {
		ids = append(ids, m.From)
	}
	fresh := itunesservice.Snapshot{
		PIDLoc: make(map[string]itunesservice.PIDLoc),
		Books:  make(map[string]itunesservice.BookMeta),
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		b, err := store.GetBookByID(id)
		if err != nil {
			return "", false, fmt.Errorf("GetBookByID %s: %w", id, err)
		}
		if b == nil || !regroupEligible(b) {
			continue // left out of fresh.Books: Recheck refuses it as unknown-book
		}
		if !a.FreshBook && id == a.Target {
			gid := ""
			if b.VersionGroupID != nil {
				gid = *b.VersionGroupID
			}
			if gid != lockedGID {
				return itunesservice.EntangleChanged, a.KeepTitle, nil
			}
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return "", false, fmt.Errorf("GetBookFiles %s: %w", id, err)
		}
		ff := &regroupFileFacts{}
		for i := range files {
			pid := strings.TrimSpace(files[i].ITunesPersistentID)
			ff.add(files[i].FilePath, pid, rootDir)
			if pid != "" {
				fresh.PIDLoc[pid] = itunesservice.PIDLoc{FileID: files[i].ID, BookID: id}
			}
		}
		// The same whole-book check the snapshot made, over the rows read
		// here: these files, and the store's series, credits and tags.
		manual, err := regroupManualOnly(applygate.ManualOnlyReaders{
			Files: applygate.ManualOnlyFilesByBook{id: files}, Series: store, Authors: store, Tags: store,
		}, b)
		if err != nil {
			return "", false, err
		}
		incumbent, legacy := "", false
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			incumbent, legacy, err = regroupGroupIncumbent(store, *b.VersionGroupID, b)
			if err != nil {
				return "", false, err
			}
		}
		fresh.Books[id] = regroupBookMeta(b, ff, incumbent, legacy, manual)
	}
	keep := a.KeepTitle
	if t, ok := fresh.Books[a.Target]; ok && !a.FreshBook && itunesservice.LibraryCopy(t) {
		keep = true
	}
	return plan.Recheck(gi, fresh), keep, nil
}

// regroupGroupIncumbent reads version group vg's members and returns its
// incumbent primary and whether any member is not explicitly primary (the
// legacy-rule input). self is the book being rechecked: GetBooksByVersionGroup
// omits soft-deleted rows, so it is added if missing. A merge survivor's
// liveness is read from the store; a read error fails the recheck.
func regroupGroupIncumbent(store itunesRegroupStore, vg string, self *database.Book) (string, bool, error) {
	rows, err := store.GetBooksByVersionGroup(vg)
	if err != nil {
		return "", false, fmt.Errorf("GetBooksByVersionGroup %s: %w", vg, err)
	}
	members := make([]database.Book, 0, len(rows)+1)
	legacy, haveSelf := false, false
	for i := range rows {
		members = append(members, rows[i])
		if rows[i].IsPrimaryVersion == nil || !*rows[i].IsPrimaryVersion {
			legacy = true
		}
		haveSelf = haveSelf || rows[i].ID == self.ID
	}
	if !haveSelf {
		members = append(members, *self)
	}
	// Book-ID order, as the snapshot scans: Incumbent's "first explicit
	// true" must pick the same member in both.
	sort.Slice(members, func(i, j int) bool { return members[i].ID < members[j].ID })
	// Incumbent answers an in-group survivor's liveness from its own row; the
	// rows come from the same read, so that matches a store read. Only a
	// survivor outside the read (GetBooksByVersionGroup omits trashed rows,
	// and a survivor may sit in another group or none) reaches this closure.
	var readErr error
	alive := func(id string) bool {
		b, err := store.GetBookByID(id)
		if err != nil {
			readErr = fmt.Errorf("GetBookByID %s (merge survivor): %w", id, err)
			return false
		}
		return b != nil && !b.IsSoftDeleted() // same liveness as the snapshot's alive
	}
	inc := ""
	if m := versionprimary.Incumbent(members, alive); m != nil {
		inc = m.ID
	}
	if readErr != nil {
		return "", false, readErr
	}
	return inc, legacy, nil
}

// regroupExamples returns a few human-readable sample actions for the dry-run log.
func regroupExamples(plan itunesservice.RegroupPlan, n int) []string {
	out := make([]string, 0, n)
	for _, a := range plan.Groups {
		if len(out) >= n {
			break
		}
		switch {
		case a.ManualOnly:
			out = append(out, fmt.Sprintf("SKIP(owner-manual-only) %q", a.Title))
		case a.ManualCheckFailed:
			out = append(out, fmt.Sprintf("SKIP(owner-manual-check-failed) %q", a.Title))
		case a.Entangled:
			out = append(out, fmt.Sprintf("SKIP(entangled:%s) %q", a.EntangleReason, a.Title))
		case len(a.Moves) > 0 && a.FreshBook:
			out = append(out, fmt.Sprintf("SPLIT→fresh %q (%d files)", a.Title, len(a.Moves)))
		case len(a.Moves) > 0:
			out = append(out, fmt.Sprintf("MERGE→%s %q (%d files)", a.Target, a.Title, len(a.Moves)))
		}
	}
	return out
}
