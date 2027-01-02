// file: internal/plugins/maintenance/version_group_primary_repair.go
// guid: 1cfccfec-8289-4d6a-8e2f-8a935d9ca4a5

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/mediacore/tasks"
)

// --- version-group-primary-repair ---
//
// WHY THIS EXISTS. On 2026-09-23 prod had 2,788 version groups with no
// explicit primary and 4,821 with two or more (version-group-primary-report).
// Organize creates the library copy as non-primary when the group already has
// one; delete and merge paths then remove that primary without passing the
// flag on; several writers set true without demoting the rest; nothing
// enforces one primary per group. ABS lists only an organized primary, so both
// shapes hide or double books.
//
// This op repairs both shapes with versionprimary.Elect, the one rule for
// which copy is primary (m4b with chapters > m4b without > metadata > other
// formats; only a member ABS can show may win; a group whose better copy is
// only outside the library is HELD).
//
// Candidates are groups whose live members do not carry exactly one explicit
// true, or whose effective count (nil counts as primary, as the memdb index
// and the library list read it) is not exactly one. A group with one explicit
// true and every other live member explicit false is a candidate only when
// that primary's files are gone and another member can be listed.
//
// Guards:
//   - Groups with a member whose path or series is Doctor Who / Big Finish /
//     Torchwood are skipped whole and reported (skipped_owner_manual), before
//     any ranking. A group whose decision would write a member with a file
//     under books/itunes/** is skipped the same way (skipped_itunes); one whose
//     iTunes member keeps its flag is repaired.
//   - DRY RUN by default. Only an explicit dry_run:false (or the older
//     apply:true) writes; omitting both previews. The report lists every candidate group: each
//     member's state, tier and where its chapter count came from, metadata
//     score, files present or missing, merge target; the decision and its
//     reason; the fields carry-over would fill and the conflicts it would not.
//   - Apply needs explicit group_ids. It is never refused because a
//     library.scan is running (owner ruling 2026-09-27): it holds the scan
//     stand-down, which pauses a running scan at a checkpoint and resumes it
//     on release. A lapsed lease hard-aborts the
//     remaining groups. A dry run takes no stand-down.
//   - Held groups are never written.
//   - Each group's members are re-read right before the writes. If the member
//     set, a flag, a merge target or a library state changed since the group
//     was planned (earlier in the SAME run; a dry run's plan is not carried
//     into a later apply), the group is skipped as changed_since_plan. Every
//     ModifyBook re-checks the same columns under the row lock.
//   - The winner is written first, then the others are demoted, so a failure
//     part way leaves a visible double rather than a hidden zero.
//   - Carry-over fills only the winner's EMPTY fields (owner decision
//     2026-09-24), through database.ApplyRespectingLocks so a field the user
//     locked stays as it is. The donor is not touched.
//   - Every changed field, is_primary_version included, gets a metadata
//     history row AFTER the write it describes, one batch id per book, so
//     "undo last apply" on a book reverts this op's change to it. If a row
//     cannot be recorded, an apply_incomplete marker is written so undo
//     refuses the batch rather than half-reverting it. The writes and the
//     history go through repairs.Writer, the same writer the Repairs lane's
//     adapter of this op (version_group_primary_fixer.go) uses.
//   - No file I/O except a stat of each active file and an ffprobe header
//     read of single m4b/m4a files. No tags are written, nothing is moved,
//     no book_file row is touched.
//
// CONCURRENCY: the shell's item pool (vgPrimaryRepairParallelism: 4 workers), one
// item per group.
// ffprobe is I/O-bound, and each group's members belong to that group only,
// so no two workers ever read-modify-write the same book.

const (
	vgRepairWorkers = 4
	// vgRepairDetailLimit caps the per-group detail in the result. It is set
	// above the ~7,600 broken groups prod had on 2026-09-23, so a full dry
	// run lists every group; the totals always cover all of them.
	vgRepairDetailLimit = 10000
	vgRepairSource      = "version-group-primary-repair"
	// vgRepairChangeType is the history change_type of this op's rows.
	vgRepairChangeType = "bulk_update"
	// vgRepairBatchPrefix starts every history batch id this op writes.
	vgRepairBatchPrefix = "vgpr-"
)

// Apply outcomes.
const (
	vgOutcomeApplied          = "applied"
	vgOutcomeChangedSincePlan = "changed_since_plan"
	vgOutcomePartial          = "partial_changed_since_plan"
	vgOutcomeFailed           = "failed"
)

var (
	errVGRepairStandDownLost = errors.New("version-group-primary-repair: scan stand-down lease lost; remaining work abandoned")
	errVGChangedSincePlan    = errors.New("version-group-primary-repair: row changed since the group was planned")
)

type vgPrimaryRepairParams struct {
	// DryRun: only an explicit false writes. Omitted or true previews. dryRun
	// (camelCase) is accepted as an alias; sending both with different values
	// is refused by opmode.ResolveDryRun, never guessed at.
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	// Apply is the older spelling of dry_run:false, kept for callers that
	// already send it. apply:true with dry_run:true (or dryRun:true) is refused.
	Apply bool `json:"apply"`
	// GroupIDs limits the run to these version groups. Required for a write.
	GroupIDs []string `json:"group_ids"`
	// Limit caps how many candidate groups are planned (after sorting by
	// group id, so a limited run is repeatable). 0 means no cap.
	Limit int `json:"limit,omitempty"`
	// noDetailCap keeps every group in the report instead of the first
	// vgRepairDetailLimit. Set only by the Repairs-lane adapter, whose plan
	// must hold every row for paging. Unexported: not an op param.
	noDetailCap bool
}

// resolveWrite folds dry_run and apply into one answer.
func (p vgPrimaryRepairParams) resolveWrite() (bool, error) {
	dry, err := opmode.ResolveDryRun("maintenance.version-group-primary-repair", p.DryRun, p.DryRunCamel)
	if err != nil {
		return false, err
	}
	stated := p.DryRun != nil || p.DryRunCamel != nil
	if stated && dry && p.Apply {
		return false, fmt.Errorf("version-group-primary-repair: apply:true contradicts dry_run:true; send one")
	}
	// !dry implies the mode was stated: an omitted mode resolves to preview.
	return p.Apply || !dry, nil
}

type vgRepairGroupReport struct {
	GroupID string `json:"version_group_id"`
	versionprimary.Decision
	// ExplicitTrue / EffectivePrimaries are counted over live members as
	// read when the group was planned.
	ExplicitTrue       int                       `json:"explicit_true"`
	EffectivePrimaries int                       `json:"effective_primaries"`
	CarryOver          *versionprimary.CarryPlan `json:"carry_over,omitempty"`
	// DemotedIDs are the members a write sets explicit false: every other
	// live member not already false, then DemoteNonLive. Filled at plan time
	// so the dry run shows them.
	DemotedIDs []string `json:"demoted_ids,omitempty"`
	// SkipReason explains a skipped_* / refused_* decision.
	SkipReason string `json:"skip_reason,omitempty"`
	// MergedLoserAmongPrimaries: two or more members are explicit true and
	// one of them carries a merge target (a merge LOSER). A merge survivor
	// carries no marker on its row, so a double caused by a survivor is not
	// detected here; this is a lower bound on merge-caused doubles.
	MergedLoserAmongPrimaries bool `json:"merged_loser_among_primaries,omitempty"`
	ChapterCountUnknown       bool `json:"chapter_count_unknown,omitempty"`
	// RevivedID is the merge loser a revive_merged_copy decision un-merges
	// and crowns; RevivedFrom is the survivor it was merged into.
	RevivedID   string `json:"revived_book_id,omitempty"`
	RevivedFrom string `json:"revived_from_book_id,omitempty"`
	// StaleMerge is the book the elected winner is still marked as merged
	// into, though that book is in the trash or gone. The winning write clears
	// the mark: a main copy that keeps it counts as retired (Book.IsRetired).
	StaleMerge string `json:"stale_merged_into_book_id,omitempty"`
	// Leftover* name, for leftover_merged_elsewhere, the member whose
	// organized copy was merged into another group's book.
	LeftoverBookID        string `json:"leftover_book_id,omitempty"`
	LeftoverTargetBookID  string `json:"leftover_target_book_id,omitempty"`
	LeftoverTargetGroupID string `json:"leftover_target_group_id,omitempty"`
	// DemoteNonLive are merge losers still flagged primary that apply sets
	// explicit false, after the group's live primary is written.
	DemoteNonLive []string `json:"demote_nonlive,omitempty"`
	// planned is the member rows the group was planned from, for the
	// adapter's row fields and fingerprint and for write's changed check.
	// Not serialized.
	planned []database.Book
	// NonLiveKept are merge losers still flagged primary in a group with no
	// live primary to hand over to (held / leftover). They are left: ABS
	// does not filter merge losers, so demoting one could hide the only copy
	// it lists.
	NonLiveKept []string `json:"nonlive_kept_no_live_primary,omitempty"`
	Outcome     string   `json:"outcome,omitempty"`
	Error       string   `json:"error,omitempty"`
	// err is the error behind Error, kept as a value so the Repairs-lane
	// adapter can return it with its chain (tasks.ErrFenced above
	// all: a stringified one settles the row as failed and a resume never
	// finishes it). wrote counts the book writes write() made before it.
	err   error
	wrote int
	// leftover is the member versionprimary.ElectWhole passed over without
	// proof: the row goes to review.
	leftover string
}

type vgRepairReport struct {
	DryRun        bool `json:"dry_run"`
	TotalBooks    int  `json:"total_books"`
	GroupsScanned int  `json:"groups_scanned"`
	Candidates    int  `json:"candidates"`
	// ZeroExplicit / MultiExplicit split the candidates by explicit trues;
	// NilOnly are candidates with exactly one explicit true whose effective
	// count is off only because of nil flags.
	ZeroExplicit  int `json:"candidates_zero_explicit"`
	MultiExplicit int `json:"candidates_multi_explicit"`
	NilOnly       int `json:"candidates_nil_only"`
	// MergeOnly are candidates whose live members are already right; only a
	// merge loser (same-group, or still counted primary) makes them one.
	MergeOnly int `json:"candidates_merge_only"`
	// BrokenMain are candidates with one primary whose files are gone while
	// another member has all of its own.
	BrokenMain int `json:"candidates_broken_main"`
	// MultiPrimary / NoPrimary restate MultiExplicit / ZeroExplicit under the
	// names version-group-primary-report uses. The report counts every
	// non-deleted member; this op counts live members only, and also takes
	// nil-only and merge-only groups, so the totals differ from it.
	MultiPrimary int `json:"multi_primary"`
	NoPrimary    int `json:"no_primary"`
	// Limit / LimitedOut: candidates past params.limit were not planned.
	Limit      int `json:"limit,omitempty"`
	LimitedOut int `json:"limited_out,omitempty"`
	// Planned counts groups a write would change (writable decisions);
	// SkippedByReason counts the rest by hold reason or decision kind.
	Planned         int            `json:"planned"`
	SkippedByReason map[string]int `json:"skipped_by_reason"`
	// Requested ids that named no group, or a group that is not a candidate.
	RequestedUnmatched     []string       `json:"requested_unmatched,omitempty"`
	RequestedNotCandidate  []string       `json:"requested_not_candidate,omitempty"`
	ByDecision             map[string]int `json:"by_decision"`
	ByHoldReason           map[string]int `json:"by_hold_reason"`
	ContentNotMetadataBest int            `json:"content_winner_not_metadata_winner"`
	WithCarryOverFills     int            `json:"groups_with_carry_over_fills"`
	WithCarryOverConflicts int            `json:"groups_with_carry_over_conflicts"`
	MergeLoserGroups       int            `json:"multi_primary_groups_with_merged_loser"`
	// NonLivePrimary* count groups where a member that is NOT live (a merge
	// loser whose survivor is alive) is still an effective primary. This op
	// neither counts nor demotes such members ("every other LIVE member"),
	// so these groups can stay double after an apply. Counted here so the
	// totals reconcile with version-group-primary-report, which counts every
	// non-deleted member.
	NonLivePrimaryGroups int      `json:"groups_with_nonlive_effective_primary"`
	NonLivePrimaryBooks  int      `json:"nonlive_effective_primary_books"`
	NonLivePrimarySample []string `json:"nonlive_effective_primary_sample,omitempty"`
	ChapterUnknownGroups int      `json:"groups_with_unknown_chapter_count"`
	// NonLiveDemoteBooks / NonLiveKeptBooks split the non-live effective
	// primaries of the ranked groups: demoted on apply, or left because the
	// group has no live primary.
	NonLiveDemoteBooks int `json:"nonlive_demote_books"`
	NonLiveKeptBooks   int `json:"nonlive_kept_no_live_primary_books"`
	Errors             int `json:"errors"`
	// Apply only.
	Applied          int    `json:"applied"`
	ChangedSincePlan int    `json:"changed_since_plan"`
	Partial          int    `json:"partial_changed_since_plan"`
	ApplyFailed      int    `json:"apply_failed"`
	FieldsFilled     int    `json:"fields_filled"`
	HistoryFailed    int    `json:"history_rows_failed"`
	Aborted          string `json:"aborted,omitempty"`
	// Groups is the per-group detail, ordered by group id, capped at
	// vgRepairDetailLimit.
	Groups          []vgRepairGroupReport `json:"groups"`
	GroupsTruncated bool                  `json:"groups_truncated,omitempty"`
}

func (r *vgRepairReport) summary() string {
	s := fmt.Sprintf("dry_run=%v books=%d groups=%d candidates=%d (zero_explicit=%d multi_explicit=%d nil_only=%d merge_only=%d) "+
		"decisions=%v holds=%v content_not_metadata_best=%d carry_fills=%d carry_conflicts=%d "+
		"merged_loser=%d nonlive_primary_groups=%d nonlive_demote=%d nonlive_kept=%d chapter_unknown=%d errors=%d applied=%d changed_since_plan=%d partial=%d "+
		"apply_failed=%d fields_filled=%d history_failed=%d",
		r.DryRun, r.TotalBooks, r.GroupsScanned, r.Candidates, r.ZeroExplicit, r.MultiExplicit, r.NilOnly, r.MergeOnly,
		r.ByDecision, r.ByHoldReason, r.ContentNotMetadataBest, r.WithCarryOverFills, r.WithCarryOverConflicts,
		r.MergeLoserGroups, r.NonLivePrimaryGroups, r.NonLiveDemoteBooks, r.NonLiveKeptBooks, r.ChapterUnknownGroups, r.Errors, r.Applied, r.ChangedSincePlan, r.Partial,
		r.ApplyFailed, r.FieldsFilled, r.HistoryFailed)
	if r.Aborted != "" {
		s += " ABORTED: " + r.Aborted
	}
	return s
}

// vgPrimaryRepairHelp is the definition's description, HEAD's and the native
// kind's.
const vgPrimaryRepairHelp = "Repairs version groups with no primary, more than one, or one whose files are gone while another copy is whole, using the shared primary rule: " +
	"only a live, organized copy with all its files present under the library root can be primary, " +
	"ranked m4b with chapters > m4b without > metadata > other formats. Groups whose better copy is " +
	"outside the library, or with no such copy, are held and never written. The winner's EMPTY fields " +
	"are filled from the best-metadata copy; nothing is overwritten. Groups where a copy in books/itunes/** would change, and " +
	"Doctor Who / Big Finish / Torchwood groups, are skipped and reported. DRY-RUN BY DEFAULT: only dry_run=false " +
	"(or apply=true) writes; a write needs group_ids, pauses a running library.scan through the scan " +
	"stand-down (waiting until it parks) instead of refusing, and records metadata history after each " +
	"write. limit caps the groups planned."

// vgPrimaryRepairKind is the native kind of this definition (R3: books. plus the
// HEAD id).
var vgPrimaryRepairKind = t6g7KindFor("maintenance.version-group-primary-repair")

// vgCandidateCounts is a group's primary tally over its live members, plus
// the two merge-loser shapes whose live members can look correct:
// nonLivePrimary (a loser still counted primary, which ABS lists) and
// sameGroupLoser (a member merged into another member of its own group, the
// backwards MATCH-4 merge, whose loser MATCH-4 wrote explicit false).
type vgCandidateCounts struct {
	live, explicitTrue, effective  int
	nonLivePrimary, sameGroupLoser bool
	// mainID is a live member with an explicit true. brokenMain: it is the only
	// one, its files are gone, and another member can be listed (vgFindBrokenMains).
	mainID     string
	brokenMain bool
}

func (c vgCandidateCounts) candidate() bool {
	return (c.live > 0 && (c.explicitTrue != 1 || c.effective != 1)) || c.nonLivePrimary || c.sameGroupLoser || c.brokenMain
}

func normalizeGroupIDs(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// vgPrimaryStores are the two stores versionGroupPrimaryRepair reads and writes.
// The operation passes its deps; the fixer passes the stores the shell bound
// (FixerStores), so the repair body never decides where its stores come from.
type vgPrimaryStores interface {
	OpsStore() OpsStore
	VersionPrimaryStore() VersionPrimaryStore
}

// versionGroupPrimaryRepairIn runs the repair with the run env mkEnv builds
// for the resolved mode, and standDown for a live apply's write phase (nil
// refuses to apply). HEAD's op passes its Reporter's env; the fixer's Plan, a
// dry run, passes its repairs.Reporter's (t6g7RepairsEnv) and no stand-down.
func versionGroupPrimaryRepairIn(ctx context.Context, st vgPrimaryStores, params vgPrimaryRepairParams, rootDir string,
	prober versionprimary.ChapterProber, mkEnv func(live bool) t6g7Env,
	standDown func(ctx context.Context, reason string) (t6g7Hold, error)) (*vgRepairReport, error) {
	store := st.OpsStore()
	vps := st.VersionPrimaryStore()
	if store == nil || vps == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	write, werr := params.resolveWrite()
	if werr != nil {
		return nil, werr
	}
	params.Apply = write
	env := vgPrimaryRepairEnv{
		t6g7Env: mkEnv(write),
		Store:   vgPrimaryHeadReads{OpsStore: store, ChapterReader: vps},
		RootDir: rootDir,
		Prober:  prober,
	}
	if write {
		env.Writer = vgPrimaryHeadWriter{BookModifier: store, HistoryRecorder: vps}
		env.StandDown = standDown
	}
	return versionGroupPrimaryRepairCore(ctx, params, env)
}

// vgApplierStore is what planning and applying one group read: the group's
// members and their files, one book (the merge-target check and the liveness
// probe) and the field locks (ApplyRespectingLocks). The fixers' OpsStore
// satisfies it too.
type vgApplierStore interface {
	GetBooksByVersionGroup(groupID string) ([]database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookByID(id string) (*database.Book, error)
	database.MetadataFieldStateReader
}

// vgPrimaryRepairReads is every read the repair makes: the group reads, plus the
// book list the census runs over, the series names for the manual-only guard and
// the chapter table (the election's fallback signal). Nothing here writes.
type vgPrimaryRepairReads interface {
	vgApplierStore
	GetAllBooksCoreComplete(limit, offset int) ([]database.BookCore, error)
	GetAllSeries() ([]database.Series, error)
	database.ChapterReader
}

// vgPrimaryRepairWriter is every write the repair makes: repairs.Writer's two
// inputs, the book row (ModifyBook, inside which the write check and the write
// are one step) and the metadata history row recorded for each changed field.
type vgPrimaryRepairWriter interface {
	repairs.BookModifier
	repairs.HistoryRecorder
}

// vgPrimaryHeadReads is HEAD's read side: the operations store and the chapter
// table of the version-primary store.
type vgPrimaryHeadReads struct {
	OpsStore
	database.ChapterReader
}

// vgPrimaryHeadWriter is HEAD's write side: ModifyBook on the operations store,
// history on the version-primary store.
type vgPrimaryHeadWriter struct {
	repairs.BookModifier
	repairs.HistoryRecorder
}

// vgPrimaryRepairEnv is what the core takes from its shell.
type vgPrimaryRepairEnv struct {
	t6g7Env
	// Store reads the library.
	Store vgPrimaryRepairReads
	// Writer writes it; nil unless the run applies.
	Writer vgPrimaryRepairWriter
	// RootDir is the library root: only a member under it can be primary.
	RootDir string
	// Prober counts a file's chapters; nil means the chapter table alone decides.
	Prober versionprimary.ChapterProber
}

// vgPrimaryRepairParallelism is the group pool (vgRepairWorkers). HEAD set it
// explicitly because RunItems defaults to one worker.
func vgPrimaryRepairParallelism() tasks.Parallelism {
	return tasks.Fixed(vgRepairWorkers, "ffprobe and store reads are I/O-bound and each group's members belong to that group only, so no two workers write the same book; a small fixed pool keeps the disk busy")
}

// versionGroupPrimaryRepairNative is the native kind. Preview is the dry run and
// Live the apply, so the params keep group_ids and limit and refuse the mode
// keys; a Live run needs group_ids and takes the scan stand-down.
func (p *Plugin) versionGroupPrimaryRepairNative(deps t6g7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g7Common(vgPrimaryRepairKind, sched)
	c.Title = "Version-group primary repair"
	c.Help = vgPrimaryRepairHelp
	// PreviewReads: the dry run is measured to write nothing
	// (maintenance_previews_write_nothing_test.go).
	c.Effects = tasks.Writes(t6g7Res(resources.Union(t6WriterResources["ModifyBook"], t6WriterResources["RecordMetadataChange"])...)...).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes)).PreviewReads()
	// FromZero after a restart: groups already correct are not candidates and each
	// flag write is guarded by a changed-since-plan check.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.version-group-primary-repair")
	c.Timeout = 2 * time.Hour
	return tasks.Task(vgPrimaryRepairKind, tasks.TaskSpec[json.RawMessage, *vgRepairReport]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (*vgRepairReport, error) {
			params, err := t6g7DecodeNative[vgPrimaryRepairParams](vgPrimaryRepairKind, raw)
			if err != nil {
				return nil, err
			}
			for _, d := range []struct {
				name string
				set  bool
			}{{"Store", deps.Store != nil}, {"RootDir", deps.RootDir != nil}, {"ChapterProber", deps.ChapterProber != nil}} {
				if err := t6g7NeedDep(vgPrimaryRepairKind, d.name, d.set); err != nil {
					return nil, err
				}
			}
			live := rc.Mode() == tasks.ModeLive
			params.Apply = live
			env := vgPrimaryRepairEnv{
				t6g7Env: t6g7NativeEnv(rc),
				Store:   deps.Store,
				RootDir: deps.RootDir(),
			}
			// HEAD's run wrapper: no ffprobe is a warning and the chapter table
			// decides, not a failure.
			prober, perr := deps.ChapterProber()
			if perr != nil {
				env.Log(slog.LevelWarn, fmt.Sprintf(
					"version-group-primary-repair: ffprobe unavailable (%v); chapter counts come from the chapter table", perr))
				prober = nil
			}
			env.Prober = prober
			if live {
				w, err := t6g7NewWriter(vgPrimaryRepairKind, deps, rc)
				if err != nil {
					return nil, err
				}
				env.Writer = w
				env.StandDown = t6g7NativeStandDown(rc, deps.StandDownKey)
			}
			return versionGroupPrimaryRepairCore(rc.Context(), params, env)
		},
	})
}

// versionGroupPrimaryRepairCore is the repair both shells run. params.Apply is
// already resolved (HEAD: resolveWrite; native: the run's mode), the stores and
// the writer come from env, and the core reaches the library only through
// them: reads through env.Store, writes through env.Writer (nil unless the run
// writes).
func versionGroupPrimaryRepairCore(ctx context.Context, params vgPrimaryRepairParams, env vgPrimaryRepairEnv) (*vgRepairReport, error) {
	store := env.Store
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	requested := normalizeGroupIDs(params.GroupIDs)
	report := &vgRepairReport{DryRun: !params.Apply, ByDecision: map[string]int{}, ByHoldReason: map[string]int{},
		SkippedByReason: map[string]int{}}
	if params.Apply && len(requested) == 0 {
		return report, fmt.Errorf("version-group-primary-repair: apply needs explicit group_ids; run the dry run and pick them from its report")
	}
	if params.Apply && env.OpID == "" {
		return report, fmt.Errorf("version-group-primary-repair: no operation id; refusing to apply")
	}
	if params.Apply && env.Writer == nil {
		return report, fmt.Errorf("version-group-primary-repair: no writer for an apply; nothing written")
	}
	log := env.Logger

	env.Progress(0, 3, "Listing books…")
	// One consistent snapshot; the Complete variant refuses a memdb known to
	// be missing rows, which would make a group look short.
	books, err := store.GetAllBooksCoreComplete(0, 0)
	if err != nil {
		return report, fmt.Errorf("list books: %w", err)
	}
	report.TotalBooks = len(books)
	byID := make(map[string]*database.BookCore, len(books))
	for i := range books {
		byID[books[i].ID] = &books[i]
	}
	snapAlive := vgHeldByLiveBook(func(id string) (vgMergeLink, error) {
		b := byID[id]
		if b == nil {
			return vgMergeLink{}, nil
		}
		return vgMergeLink{true, b.IsSoftDeleted(), mcDeref(b.MergedIntoBookID)}, nil
	})
	groupOf := make(map[string]string, len(books))
	for i := range books {
		if books[i].VersionGroupID != nil {
			groupOf[books[i].ID] = *books[i].VersionGroupID
		}
	}
	counts := map[string]*vgCandidateCounts{}
	nonLive := map[string]bool{}
	for i := range books {
		b := &books[i]
		if b.VersionGroupID == nil || *b.VersionGroupID == "" || b.IsSoftDeleted() {
			continue
		}
		c := counts[*b.VersionGroupID]
		if c == nil {
			c = &vgCandidateCounts{}
			counts[*b.VersionGroupID] = c
		}
		if !versionprimary.ElectableRow(b.IsSoftDeleted(), b.MergedIntoBookID, snapAlive) {
			if database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
				nonLive[*b.VersionGroupID] = true
				c.nonLivePrimary = true
				report.NonLivePrimaryBooks++
			}
			if groupOf[*b.MergedIntoBookID] == *b.VersionGroupID {
				c.sameGroupLoser = true
			}
			continue
		}
		c.live++
		if b.IsPrimaryVersion != nil && *b.IsPrimaryVersion {
			c.explicitTrue++
			c.mainID = b.ID
		}
		if database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
			c.effective++
		}
	}
	report.GroupsScanned = len(counts)
	report.NonLivePrimaryGroups = len(nonLive)
	for gid := range nonLive {
		report.NonLivePrimarySample = append(report.NonLivePrimarySample, gid)
	}
	sort.Strings(report.NonLivePrimarySample)
	if len(report.NonLivePrimarySample) > 200 {
		report.NonLivePrimarySample = report.NonLivePrimarySample[:200]
	}

	loader := versionprimary.Loader{Files: store, Chapters: store, RootDir: env.RootDir, Probe: env.Prober}
	if err := vgFindBrokenMains(ctx, store, loader, counts, requested); err != nil {
		return report, err
	}
	var work []string
	if len(requested) > 0 {
		for _, gid := range requested {
			c, ok := counts[gid]
			switch {
			case !ok:
				report.RequestedUnmatched = append(report.RequestedUnmatched, gid)
			case !c.candidate():
				report.RequestedNotCandidate = append(report.RequestedNotCandidate, gid)
			default:
				work = append(work, gid)
			}
		}
	} else {
		for gid, c := range counts {
			if c.candidate() {
				work = append(work, gid)
			}
		}
		sort.Strings(work)
	}
	report.Candidates = len(work)
	for _, gid := range work {
		switch c := counts[gid]; {
		case c.explicitTrue == 0:
			report.ZeroExplicit++
		case c.explicitTrue > 1:
			report.MultiExplicit++
		case c.brokenMain:
			report.BrokenMain++
		case c.effective == 1:
			report.MergeOnly++
		default:
			report.NilOnly++
		}
	}
	report.MultiPrimary, report.NoPrimary = report.MultiExplicit, report.ZeroExplicit
	// The limit applies after the census above, so candidates and the
	// multi/no-primary counts stay whole-library totals in a limited run.
	if params.Limit > 0 && len(work) > params.Limit {
		report.Limit, report.LimitedOut = params.Limit, len(work)-params.Limit
		work = work[:params.Limit]
	}
	log.Info("version-group-primary-repair candidates", "apply", params.Apply, "candidates", len(work),
		"requested", len(requested), "unmatched", len(report.RequestedUnmatched), "not_candidate", len(report.RequestedNotCandidate))
	if len(work) == 0 {
		env.Progress(3, 3, "nothing to repair — "+report.summary())
		return report, nil
	}

	// Series names for the Doctor Who / Big Finish / Torchwood guard. A read
	// failure stops the run: without the names the guard cannot see a
	// manual-only book whose path does not say so.
	allSeries, err := store.GetAllSeries()
	if err != nil {
		return report, fmt.Errorf("list series: %w", err)
	}
	seriesNames := make(map[int]string, len(allSeries))
	for _, s := range allSeries {
		seriesNames[s.ID] = s.Name
	}
	a := &vgApplier{store: store, apply: params.Apply, seriesNames: seriesNames, paths: repairs.NewPathResolver()}
	var hold t6g7Hold
	if params.Apply {
		a.writer = repairs.NewWriter(env.Writer, env.Writer, vgRepairSource, vgRepairChangeType, vgRepairBatchPrefix)
		// Never refused for a running scan (owner ruling 2026-09-27): the
		// stand-down pauses it, and a scan that will not park yet is waited
		// out, not treated as a failure. Only the op's own cancel/timeout
		// ends the wait. A shell with no interlock refuses: a core that
		// writes never runs without one.
		if env.StandDown == nil {
			return report, fmt.Errorf("version-group-primary-repair: no scan stand-down; nothing written: no interlock configured")
		}
		h, sdErr := env.StandDown(ctx, "version-group-primary-repair apply")
		if sdErr != nil {
			return report, fmt.Errorf("version-group-primary-repair: no scan stand-down; nothing written: %w", sdErr)
		}
		if h.Release != nil {
			defer h.Release()
		}
		hold = h
	}

	var (
		mu      sync.Mutex
		groups  []vgRepairGroupReport
		lost    atomic.Bool
		planned atomic.Int64
	)
	env.Progress(1, 3, fmt.Sprintf("Ranking %d groups…", len(work)))
	runErr := env.Items(ctx, vgPrimaryRepairParallelism(), len(work), t6g7ItemsOptions{
		Collect: true,
		// Label runs inside the workers: it reads only the atomic. (HEAD's pool
		// only; the native pool's label is pure and drops it.)
		Label: func(i, total int) string {
			return fmt.Sprintf("Groups %d/%d", planned.Load(), total)
		},
	}, func(gctx context.Context, i int) error {
		gid := work[i]
		defer planned.Add(1)
		if lost.Load() {
			return nil
		}
		if params.Apply && hold.Lost != nil && hold.Lost() {
			lost.Store(true)
			return nil
		}
		g := a.planAndApply(gctx, loader, gid)
		if !params.noDetailCap {
			// The op's report never uses the member rows; drop them so a
			// whole-library dry run does not hold every book until it ends.
			g.planned = nil
		}
		mu.Lock()
		groups = append(groups, g)
		mu.Unlock()
		return nil
	})

	sort.Slice(groups, func(i, j int) bool { return groups[i].GroupID < groups[j].GroupID })
	for i := range groups {
		report.tally(&groups[i])
	}
	if len(groups) > vgRepairDetailLimit && !params.noDetailCap {
		groups, report.GroupsTruncated = groups[:vgRepairDetailLimit], true
	}
	report.Groups = groups
	report.FieldsFilled = int(a.fieldsFilled.Load())
	if a.writer != nil {
		report.HistoryFailed = a.writer.HistoryFailed()
	}
	if lost.Load() {
		report.Aborted = errVGRepairStandDownLost.Error()
		env.Progress(3, 3, report.summary())
		return report, errVGRepairStandDownLost
	}
	if runErr != nil {
		return report, runErr
	}
	prefix := "DRY RUN (nothing written) — "
	if params.Apply {
		prefix = "APPLIED — "
	}
	log.Info("version-group-primary-repair complete", "summary", report.summary())
	env.Progress(3, 3, prefix+report.summary())
	return report, nil
}

func (r *vgRepairReport) tally(g *vgRepairGroupReport) {
	if g.Error != "" && g.Kind == "" {
		r.Errors++
		r.SkippedByReason["error"]++
		return
	}
	r.ByDecision[g.Kind]++
	if k := vgSkipKey(g); k != "" {
		r.SkippedByReason[k]++
	} else {
		r.Planned++
	}
	if g.HoldReason != "" {
		r.ByHoldReason[g.HoldReason]++
	}
	if g.WinnerID != "" && g.MetadataBestID != "" && g.WinnerID != g.MetadataBestID {
		r.ContentNotMetadataBest++
	}
	if g.CarryOver != nil && len(g.CarryOver.Fills) > 0 {
		r.WithCarryOverFills++
	}
	if g.CarryOver != nil && len(g.CarryOver.Conflicts) > 0 {
		r.WithCarryOverConflicts++
	}
	if g.MergedLoserAmongPrimaries {
		r.MergeLoserGroups++
	}
	r.NonLiveDemoteBooks += len(g.DemoteNonLive)
	r.NonLiveKeptBooks += len(g.NonLiveKept)
	if g.ChapterCountUnknown {
		r.ChapterUnknownGroups++
	}
	switch g.Outcome {
	case vgOutcomeApplied:
		r.Applied++
	case vgOutcomeChangedSincePlan:
		r.ChangedSincePlan++
	case vgOutcomePartial:
		r.Partial++
	case vgOutcomeFailed:
		r.ApplyFailed++
	}
}

// vgApplier plans and (on apply) writes one group at a time. Workers share it;
// its counters are atomics and it holds no per-group state.
type vgApplier struct {
	store vgApplierStore
	apply bool
	// writer is the one write path (ModifyBook + history). Nil on a dry run.
	writer *repairs.Writer
	// seriesNames resolves SeriesID for the owner-manual guard. Read-only
	// after construction.
	seriesNames map[int]string
	// paths memoizes the guard's symlink resolution per folder for the run.
	// Safe for concurrent use; nil resolves afresh per book.
	paths *repairs.PathResolver

	fieldsFilled atomic.Int64
}

// vgMemberKey is what must not change between planning and writing.
type vgMemberKey struct {
	primary, mergedInto, state string
	softDeleted                bool
}

func vgKeyOf(b *database.Book) vgMemberKey {
	k := vgMemberKey{primary: storedPrimaryFlag(b.IsPrimaryVersion), softDeleted: b.IsSoftDeleted()}
	if b.MergedIntoBookID != nil {
		k.mergedInto = *b.MergedIntoBookID
	}
	if b.LibraryState != nil {
		k.state = *b.LibraryState
	}
	return k
}

func vgKeys(members []database.Book) map[string]vgMemberKey {
	out := make(map[string]vgMemberKey, len(members))
	for i := range members {
		out[members[i].ID] = vgKeyOf(&members[i])
	}
	return out
}

func sameVGKeys(a, b map[string]vgMemberKey) bool {
	if len(a) != len(b) {
		return false
	}
	for id, k := range a {
		if b[id] != k {
			return false
		}
	}
	return true
}

// planAndApply plans one group and, on an apply run, writes a writable
// decision. The op calls it per group; the Repairs-lane adapter calls
// planGroup and write separately, around the framework's fingerprint check.
func (a *vgApplier) planAndApply(ctx context.Context, loader versionprimary.Loader, gid string) vgRepairGroupReport {
	g := a.planGroup(ctx, loader, gid)
	if !a.apply || g.Error != "" || !vgWritable(g.Kind) {
		return g
	}
	// The first plan discovers the lock set. Replan under it and retry if
	// membership grew before acquisition. Never acquire a second set while held.
	for {
		ids := make([]string, 0, len(g.planned))
		for _, b := range g.planned {
			ids = append(ids, b.ID)
		}
		release, err := booklock.Hold(ctx, ids...)
		if err != nil {
			g.Outcome, g.err, g.Error = vgOutcomeFailed, err, err.Error()
			return g
		}
		prior := vgKeys(g.planned)
		g = a.planGroup(ctx, loader, gid)
		if g.Error != "" || !vgWritable(g.Kind) {
			release()
			return g
		}
		grew := false
		for _, b := range g.planned {
			if _, ok := prior[b.ID]; !ok {
				grew = true
				break
			}
		}
		if grew {
			release()
			continue
		}
		defer release()
		a.write(gid, g.planned, &g)
		break
	}
	return g
}

// planGroup reads one group and decides it. Read-only.
func (a *vgApplier) planGroup(ctx context.Context, loader versionprimary.Loader, gid string) vgRepairGroupReport {
	g := vgRepairGroupReport{GroupID: gid}
	members, err := a.store.GetBooksByVersionGroup(gid)
	if err != nil {
		g.Error = "read group: " + err.Error()
		return g
	}
	g.planned = members
	kind, why, itunes, gerr := vgGroupGuard(a.store, a.seriesNames, a.paths, members)
	if gerr != nil {
		g.Error = "guard: " + gerr.Error()
		return g
	} else if kind != "" {
		g.Kind, g.SkipReason, g.Reason = kind, why, why
		return g
	}
	alive := vgStoreAlive(a.store)
	ms, err := loader.LoadMembers(ctx, members, alive)
	if err != nil {
		g.Error = "load signals: " + err.Error()
		return g
	}
	g.Decision, g.leftover = versionprimary.ElectWhole(ms)
	byID := make(map[string]*database.Book, len(members))
	for i := range members {
		byID[members[i].ID] = &members[i]
	}
	multi := 0
	mergeAmongPrimaries := false
	for _, m := range g.Members {
		if m.ChapterSource == versionprimary.ChapterSourceUnknown {
			g.ChapterCountUnknown = true
		}
		if m.StoredPrimary == "true" && m.MergedInto != "" {
			mergeAmongPrimaries = true
		}
		if m.StoredPrimary == "true" {
			multi++
		}
		if !m.Live {
			continue
		}
		if m.StoredPrimary == "true" {
			g.ExplicitTrue++
		}
		if m.StoredPrimary != "false" {
			g.EffectivePrimaries++
		}
	}
	g.MergedLoserAmongPrimaries = multi > 1 && mergeAmongPrimaries
	if err := a.classifyMerged(ms, alive, byID, &g); err != nil {
		g.Error = err.Error()
		return g
	}
	if g.WinnerID != "" && g.MetadataBestID != "" && g.MetadataBestID != g.WinnerID {
		cp := versionprimary.PlanCarryOver(byID[g.WinnerID], byID[g.MetadataBestID])
		g.CarryOver = &cp
	}
	if vgWritable(g.Kind) && g.Kind != vgDecisionDemoteNonLive {
		if w := byID[g.WinnerID]; w == nil || w.LibraryState == nil || *w.LibraryState != "organized" {
			g.SkipReason = fmt.Sprintf("winner %s is not an organized book; refusing to demote organized members for it", g.WinnerID)
			g.Kind, g.Reason, g.CarryOver = vgDecisionRefuseNotOrganized, g.SkipReason, nil
			return g
		}
	}
	if vgWritable(g.Kind) {
		for _, m := range g.Members {
			if m.BookID != g.WinnerID && m.Live && m.StoredPrimary != "false" {
				g.DemotedIDs = append(g.DemotedIDs, m.BookID)
			}
		}
		g.DemotedIDs = append(g.DemotedIDs, g.DemoteNonLive...)
		if w := byID[g.WinnerID]; g.Kind == versionprimary.DecisionElect && w != nil && mcDeref(w.MergedIntoBookID) != "" {
			g.StaleMerge = *w.MergedIntoBookID
			g.Reason += fmt.Sprintf("; the new main copy was merged into %s, which is in the trash or gone, so that mark is cleared", g.StaleMerge)
		}
		g.Reason += vgBrokenReason(ms, g.WinnerID, g.leftover)
	}
	vgITunesGuard(itunes, &g)
	return g
}

// vgMergeLink is what following a merge needs of one book.
type vgMergeLink struct {
	found, trashed bool
	mergedInto     string
}

// vgHeldByLiveBook answers, for a merge target, whether a live book holds what
// was merged into it: the target itself, or, when that is in the trash, the
// live book its own merges end at. A loser whose survivor was later merged into
// today's main copy and trashed is thus still merged, not free to be crowned.
//
// Past a trashed target, only a book that is not itself merged ends the chain:
// a ring that leads back to the loser holds nothing. A read error counts as
// live, which keeps the loser ineligible: the group is then left as it is
// rather than crowning a book that may still be merged away.
func vgHeldByLiveBook(get func(id string) (vgMergeLink, error)) func(string) bool {
	return func(id string) bool {
		seen := map[string]bool{}
		for first := true; id != "" && !seen[id]; first = false {
			seen[id] = true
			b, err := get(id)
			if err != nil {
				return true
			}
			if !b.found {
				return false
			}
			if !b.trashed && (first || b.mergedInto == "") {
				return true
			}
			id = b.mergedInto
		}
		return false
	}
}

// vgStoreAlive is vgHeldByLiveBook over point reads.
func vgStoreAlive(store interface {
	GetBookByID(id string) (*database.Book, error)
}) func(string) bool {
	return vgHeldByLiveBook(func(id string) (vgMergeLink, error) {
		b, err := store.GetBookByID(id)
		if err != nil || b == nil {
			return vgMergeLink{}, err
		}
		return vgMergeLink{true, b.IsSoftDeleted(), mcDeref(b.MergedIntoBookID)}, nil
	})
}

// write applies one elect, revive or demote_nonlive decision. Winner first
// (for a revive, its merge is cleared in the same write), then the live
// demotions, then the non-live ones: a failure part way leaves a visible
// double rather than a hidden zero, and a non-live copy ABS still lists is
// only demoted once the live primary is in place.
func (a *vgApplier) write(gid string, planned []database.Book, g *vgRepairGroupReport) {
	fail := func(err error) {
		g.Outcome, g.err, g.Error = vgOutcomeFailed, err, err.Error()
	}
	fresh, err := a.store.GetBooksByVersionGroup(gid)
	if err != nil {
		fail(fmt.Errorf("re-read group: %w", err))
		return
	}
	plannedKeys := vgKeys(planned)
	if !sameVGKeys(plannedKeys, vgKeys(fresh)) {
		g.Outcome = vgOutcomeChangedSincePlan
		return
	}
	var donor *database.Book
	if g.CarryOver != nil {
		for i := range fresh {
			if fresh[i].ID == g.MetadataBestID {
				donor = &fresh[i]
			}
		}
	}

	// Winner: explicit true plus carry-over (and, for a revive, the cleared
	// merge). A demote_nonlive group's winner is already right.
	if g.Kind != vgDecisionDemoteNonLive {
		filled, err := a.modify(g.WinnerID, plannedKeys[g.WinnerID], true, donor, g.Kind == vgDecisionRevive || g.StaleMerge != "")
		if err != nil {
			if errors.Is(err, errVGChangedSincePlan) {
				g.Outcome = vgOutcomeChangedSincePlan
			} else {
				fail(fmt.Errorf("write winner %s: %w", g.WinnerID, err))
			}
			return
		}
		g.wrote++
		a.fieldsFilled.Add(int64(filled))
	}

	// Every other live member, then every non-live one still counted
	// primary: explicit false.
	for i, id := range g.DemotedIDs {
		if _, err := a.modify(id, plannedKeys[id], false, nil, false); err != nil {
			switch {
			case errors.Is(err, errVGChangedSincePlan) && i == 0 && g.Kind == vgDecisionDemoteNonLive:
				g.Outcome = vgOutcomeChangedSincePlan
			case errors.Is(err, errVGChangedSincePlan):
				g.Outcome = vgOutcomePartial
			default:
				fail(fmt.Errorf("demote %s: %w", id, err))
			}
			return
		}
		g.wrote++
	}
	g.Outcome = vgOutcomeApplied
}

// modify sets one member's flag (and, for the winner, fills its empty fields
// from donor) through the repairs.Writer, which runs the change inside
// ModifyBook and records a history row for every field it changed.
// clearMerge sets merged_into_book_id to nil, not "": the MATCH-4 hash index
// (memdb_metadata_hash.go) treats any non-nil value as merged. The vgKeyOf
// check has already confirmed it still names the planned survivor.
// Returns the number of carried fields written.
func (a *vgApplier) modify(bookID string, want vgMemberKey, primary bool, donor *database.Book, clearMerge bool) (int, error) {
	if a.writer == nil {
		return 0, fmt.Errorf("version-group-primary-repair: no writer; refusing to write %s", bookID)
	}
	changed, err := a.writer.Modify(bookID, func(row *database.Book) error {
		if vgKeyOf(row) != want {
			return errVGChangedSincePlan
		}
		if donor != nil {
			if _, lerr := database.ApplyRespectingLocks(a.store, row, func(b *database.Book) {
				versionprimary.ApplyCarryOver(b, donor)
			}); lerr != nil {
				return lerr
			}
		}
		flag := primary
		row.IsPrimaryVersion = &flag
		if clearMerge {
			row.MergedIntoBookID = nil
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	carried := 0
	for _, f := range changed {
		if f != "is_primary_version" && f != "merged_into_book_id" {
			carried++
		}
	}
	return carried, nil
}
