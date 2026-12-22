// file: internal/plugins/maintenance/merge_same_path_dupes.go
// guid: 31a21313-3b7f-41b3-919c-9fd48feebd6e

// Package maintenance — MERGE repair for duplicate book records that point at the
// exact same audio file.
//
// When an apply renamed a single-file book but (before the 2026-09-05 organizer
// fix) left its book_file row pointing at the old path, the next scan could not
// find the book at the new path and minted a SECOND record there. The library
// then held two book records for one physical file: the one the user applied
// metadata to, and a bare rescanned shell. Census 2026-09-05: 197 exact-file
// paths were shared by 396 book records; 44 were precisely "metadata book + bare
// shell".
//
// This op collapses those duplicates into one record via merge.Service (the same
// path the UI merge and dedup use: losers soft-deleted, external IDs reassigned,
// iTunes ITL entries cleaned, one version group). It is deliberately narrow:
//
//   - SAME EXACT FILE PATH only — never same-directory. Two records on one file
//     are unambiguously the same book. (A directory book's FilePath is a
//     directory, not an audio file, so the audio-extension filter excludes them.)
//   - HASH-CONFIRMED — the stored file hash on the shared-path row must be
//     present AND identical across every record in the group. Same path already
//     means same bytes, so this is a consistency gate: a record whose recorded
//     hash disagrees is NOT silently merged, it is flagged for review. This is
//     the check the owner asked for ("since we already calculate the sha, that
//     should be on both copies and see if that's identical as well").
//
// With "groups" the op takes an approved list instead of looking for groups
// itself, and the list may name multi-file books: see merge_same_path_groups.go.
//
// Report-only by default (a full per-group TSV is written on EVERY run); pass
// {"apply": true} to merge. A merge is destructive-ish (soft-delete), so the
// default must never write.
package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

// mergeSamePathDefaultMax bounds how many GROUPS one run will merge, so a first
// production run is a sample rather than a mass collapse. 0 in params means this.
const mergeSamePathDefaultMax = 200

// mergeSamePathPageSize bounds each GetAllBooksCore read while grouping.
const mergeSamePathPageSize = 1000

// audioExtsForMerge are the extensions whose FilePath is a single audio file
// (and therefore a safe same-file merge key). A directory book's FilePath ends
// in none of these, so it is never grouped.
var audioExtsForMerge = map[string]bool{
	".m4b": true, ".m4a": true, ".mp3": true, ".ogg": true, ".opus": true,
	".flac": true, ".aac": true, ".wma": true, ".wav": true, ".mp4": true,
}

type mergeSamePathParams struct {
	// Apply must be explicitly true to merge. Default false = report only.
	Apply bool `json:"apply"`
	// PathPrefix scopes the sweep to one tree (e.g. only the organizer's tree).
	// The match is on a folder boundary: "/lib" matches "/lib" and "/lib/…" but
	// not "/lib2/…". Empty = no filter.
	//
	// Accepted as "pathPrefix" OR "path_prefix" (the latter lands in
	// PathPrefixAlias and is folded in by decodeOpParams; both present with
	// different values is an error). Unknown keys are rejected.
	PathPrefix string `json:"pathPrefix"`
	// PathPrefixAlias is the "path_prefix" spelling of PathPrefix. Never read
	// it directly: decodeOpParams folds it into PathPrefix and clears it.
	PathPrefixAlias string `json:"path_prefix,omitempty"`
	// Max bounds merged groups per run. <=0 uses mergeSamePathDefaultMax. A run
	// resumed after a restart counts the groups its interrupted attempt took
	// against the same Max (run_cap.go).
	Max int `json:"max"`
	// ReportPath overrides where the full per-group TSV lands.
	ReportPath string `json:"reportPath,omitempty"`
	// Groups, when set, is the approved list to merge: only these books are
	// looked at, each group keeps the book it names, and multi-file books are
	// allowed (merge_same_path_groups.go). Max then defaults to the whole list.
	Groups []mergeSamePathGroup `json:"groups,omitempty"`
}

// mergeGroupDecision is one same-path group's outcome. Every group with 2+ records
// lands in exactly one bucket and is reported, so a group that is NOT merged is
// visible rather than silently dropped.
type mergeGroupDecision struct {
	Path string `json:"path"`
	// Bucket is one of: "mergeable" | "hash-mismatch" | "unverified-hash" |
	// "different-files" (a loser owns a file the primary does not hold) |
	// "read-error" | "capped" | "merged" | "refused-itunes" | "merge-failed" |
	// "changed" (a record changed or went between the plan and its merge) |
	// "held" (an approved group whose books do not pass the checks).
	Bucket    string   `json:"bucket"`
	PrimaryID string   `json:"primary_id,omitempty"`
	LoserIDs  []string `json:"loser_ids,omitempty"`
	Reason    string   `json:"reason"`
	// KeptLacks are the details a retired book has and the kept one does not
	// (approved groups only). An apply copies them first, except author and
	// series, which are only reported.
	KeptLacks []string `json:"kept_lacks,omitempty"`
}

type mergeSamePathPlan struct {
	Apply           bool `json:"apply"`
	BooksScanned    int  `json:"books_scanned"`
	SharedPaths     int  `json:"shared_paths"`      // paths held by 2+ records
	RecordsInShared int  `json:"records_in_shared"` // total records across those paths
	Mergeable       int  `json:"mergeable"`         // groups that pass the hash gate
	HashMismatch    int  `json:"hash_mismatch"`
	UnverifiedHash  int  `json:"unverified_hash"` // a record had no stored hash for the shared file
	DifferentFiles  int  `json:"different_files"` // a loser has a file besides the shared one that the primary lacks
	ReadError       int  `json:"read_error"`      // GetBookFiles failed — a store-health signal, NOT "no hash"
	Merged          int  `json:"merged"`          // groups actually merged (apply)
	RecordsMerged   int  `json:"records_merged"`  // loser records soft-deleted (apply)
	MergeFailed     int  `json:"merge_failed"`
	Held            int  `json:"held,omitempty"`       // approved groups that did not pass the checks
	KeptLacks       int  `json:"kept_lacks,omitempty"` // approved groups that pass, where a retired book has details the kept one lacks
	RefusedITunes   int  `json:"refused_itunes"`       // merge refused: a book has a file under the active iTunes library
	Changed         int  `json:"changed,omitempty"`    // a group whose records changed or went before its merge; left for the next run
	CappedAt        int  `json:"capped_at,omitempty"`  // the cap value, when it bit
	Capped          int  `json:"capped,omitempty"`     // mergeable groups deferred by the cap

	ReportPath string `json:"report_path,omitempty"`

	// Samples is a small per-bucket sample for the JSON log line.
	Samples []mergeGroupDecision `json:"samples,omitempty"`

	approved      bool // the plan is an approved list (params.Groups)
	all           []mergeGroupDecision
	bucketSampled map[string]int
}

const mergeSamplesPerBucket = 10

func (p *mergeSamePathPlan) record(d mergeGroupDecision) {
	p.all = append(p.all, d)
	if p.bucketSampled == nil {
		p.bucketSampled = map[string]int{}
	}
	if p.bucketSampled[d.Bucket] < mergeSamplesPerBucket {
		p.bucketSampled[d.Bucket]++
		p.Samples = append(p.Samples, d)
	}
}

func (p mergeSamePathPlan) summary() string {
	mode := "DRY RUN"
	if p.Apply {
		mode = "APPLIED"
	}
	if p.approved {
		return fmt.Sprintf("%s approved-groups=%d mergeable=%d capped=%d merged=%d records-merged=%d kept-lacks-details=%d | refused: held=%d read-error=%d itunes=%d merge-failed=%d changed=%d",
			mode, p.SharedPaths, p.Mergeable, p.Capped, p.Merged, p.RecordsMerged, p.KeptLacks,
			p.Held, p.ReadError, p.RefusedITunes, p.MergeFailed, p.Changed)
	}
	return fmt.Sprintf(
		"%s books=%d shared-paths=%d records-in-shared=%d mergeable=%d capped=%d merged=%d records-merged=%d | refused: hash-mismatch=%d unverified-hash=%d different-files=%d read-error=%d itunes=%d merge-failed=%d changed=%d",
		mode, p.BooksScanned, p.SharedPaths, p.RecordsInShared, p.Mergeable, p.Capped,
		p.Merged, p.RecordsMerged, p.HashMismatch, p.UnverifiedHash, p.DifferentFiles, p.ReadError, p.RefusedITunes, p.MergeFailed, p.Changed)
}

// mergeSamePathStore is the narrow read surface this op needs.
type mergeSamePathStore interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	// GroupReader (GetBookByID, GetBooksByVersionGroup) is what a merge's
	// hold of its group and their version groups reads, and the re-read of
	// the group under that hold (booklock.HoldGroups).
	booklock.GroupReader
}

// bookMergeFunc merges bookIDs into primaryID and returns the loser count.
type bookMergeFunc func(bookIDs []string, primaryID string) (int, error)

func (p *Plugin) mergeSamePathDupesDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.merge-same-path-dupes",
		Preview:     sdk.PreviewSpec{Params: mergeSamePathParams{}},
		DisplayName: "Merge duplicate books that share one audio file",
		Description: "Merges book records that point at the EXACT same audio file, when the stored " +
			"file hash matches across them, keeping the metadata-bearing record as primary. Uses the " +
			"safe merge path (soft-delete losers, reassign external IDs). Same-file only, never " +
			"same-directory. Default dry-run; pass {\"apply\": true} to merge.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.merge-same-path-dupes",
		// Declared write-set (dispatcher Gate 3b): never runs beside another op
		// that rewrites book_file rows, e.g. maintenance.fs-regroup-xml, which
		// looks a path up and then creates a row for it.
		Writes: []sdk.Resource{sdk.ResBookFiles},
		// ResumeRestart with a checkpoint (run_cap.go). Re-running is safe per
		// group — a collapsed group no longer has two live records, so it is not
		// selected again — but max (a sample, default 200) took the NEXT max
		// groups on a plain re-run, for up to twice the approved sample, and the
		// per-group report (the only full record of which losers were
		// soft-deleted) was overwritten. A resume takes what max has left and
		// appends to the interrupted attempt's report. The native kind derives
		// ResumeContinue from this (t6g5Resume).
		ResumePolicy: sdk.ResumeRestart,
		Liveness:     sdk.LivenessRunItems,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runMergeSamePathDupes(ctx, raw, reporter)
		},
	}
}

// mergeSamePathMerger is the one write the op makes: the safe merge path.
type mergeSamePathMerger interface {
	// MergeBooks merges bookIDs into primaryID under opID (the sibling-move undo
	// journal key) and returns the loser count.
	MergeBooks(opID string, bookIDs []string, primaryID string) (int, error)
	// ModifyBook and RecordMetadataChange fill the kept book of an approved group
	// (carryApprovedDetails).
	repairs.BookModifier
	repairs.HistoryRecorder
}

// mergeSamePathDupesKind is the native kind of maintenance.merge-same-path-dupes (F5-10).
const mergeSamePathDupesKind tasks.Kind = "books.maintenance.merge-same-path-dupes"

// mergeSamePathDupesEnv is what the op's cores need from their engine: the base
// and the worker pool.
type mergeSamePathDupesEnv struct {
	t6g5Base
	Items t6g5ItemsFunc
	// Resume is what earlier attempts of this run spent of Max (run_cap.go).
	Resume runcap.Resume
}

// runMergeSamePathDupes is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMergeSamePathDupes(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return fmt.Errorf("merge-same-path-dupes: %w", err)
	}
	var params mergeSamePathParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("merge-same-path-dupes: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := mergeSamePathDupesEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Items: t6g5HeadItems(reporter), Resume: resume}
	_, err = runMergeSamePathDupesCore(ctx, params, env)
	return err
}

// mergeSamePathDupesKind builds the native kind. Writes: HEAD's declared
// book_files resource and what the merge it calls writes (MergeBooks: the
// books, the external-id reroute, the losers' listening state following the
// survivor, the undo journal, the losers' sync ids and their redirects); the preview is HEAD's dry run. The params decode into
// HEAD's struct after the mode key (apply) is refused.
func (p *Plugin) mergeSamePathDupesKind(deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	eff := tasks.Writes(tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResBookFiles)),
		tasks.Res("books", string(ops.ResExternalIDs)), tasks.Res("books", string(ops.ResUserState)), tasks.Res("books", string(ops.ResOperations)),
		// sync_identity: MergeBooks mints each loser a sync id and records the redirect
		// to the survivor (MintOrGetSyncID, RecordSyncMerge, FollowMerge): sync_item: rows.
		tasks.Res("books", string(ops.ResSyncIdentity)),
		// metadata_cache and indexes: MergeBooks re-authors every member through
		// ModifyBook (the stale stamp on the cache row when the identity changes) and
		// stages the ident: rows (`indexes`, kinds_resources.go).
		// No authors: ModifyBook stages no author key since F5-18j (seams.d/F5-18j.md).
		tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes))).
		// Each merge holds its group's books and their version groups
		// (booklock.HoldGroups), so the kind waits only for those.
		PerItem(t6g3Res(ops.ResBooks), t6g3Res(ops.ResMetadataCache), t6g3Res(ops.ResIndexes))
	return tasks.Task(mergeSamePathDupesKind, tasks.TaskSpec[json.RawMessage, mergeSamePathPlan]{
		Common: t6g5Common(p.mergeSamePathDupesDef(), mergeSamePathDupesKind, eff, sched),
		Run: func(rc *tasks.RC, raw json.RawMessage) (mergeSamePathPlan, error) {
			if err := t6g5RefuseModeKeys(mergeSamePathDupesKind, raw, t6g5ModeKeys...); err != nil {
				return mergeSamePathPlan{}, err
			}
			var params mergeSamePathParams
			if err := decodeOpParams(raw, &params); err != nil {
				return mergeSamePathPlan{}, fmt.Errorf("merge-same-path-dupes: decode params: %w", err)
			}
			base, err := t6g5NativeBase(mergeSamePathDupesKind, rc, deps, true)
			if err != nil {
				return mergeSamePathPlan{}, err
			}
			resume, err := nativeRunCap(rc)
			if err != nil {
				return mergeSamePathPlan{}, fmt.Errorf("merge-same-path-dupes: %w", err)
			}
			return runMergeSamePathDupesCore(rc.Context(), params, mergeSamePathDupesEnv{t6g5Base: base, Items: t6g5NativeItems(rc), Resume: resume})
		},
	})
}

// runMergeSamePathDupesCore is the shared body of both shells. The mode is
// env.Live; params.Apply is not read.
func runMergeSamePathDupesCore(ctx context.Context, params mergeSamePathParams, env mergeSamePathDupesEnv) (mergeSamePathPlan, error) {
	log := env.Logger

	// Resolve the report path before any work: with no reportPath and no usable
	// root_dir the run must fail with nothing done, not apply and then lose its record.
	reportPath, rpErr := t6g5ReportPath(env.t6g5Base, params.ReportPath, "merge-same-path-dupes")
	if rpErr != nil {
		return mergeSamePathPlan{}, fmt.Errorf("merge-same-path-dupes: %w", rpErr)
	}

	// The report is the ONLY complete record of which losers were soft-deleted
	// (the JSON log line samples only mergeSamplesPerBucket per bucket). On an
	// apply run, prove it is writable BEFORE any merge happens: a destructive op
	// must not soft-delete records it then cannot account for. A dry run does not
	// destroy anything, so a report failure there is logged, not fatal.
	if env.Live {
		if err := preflightReportPath(reportPath); err != nil {
			return mergeSamePathPlan{}, fmt.Errorf("merge-same-path-dupes: refusing to apply — the audit report path %q is not writable: %w", reportPath, err)
		}
	}

	// Every merge journals its sibling-move undo pointer under this run.
	opID := env.OpID
	mergeFn := func(bookIDs []string, primaryID string) (int, error) {
		return env.Writer.MergeBooks(opID, bookIDs, primaryID)
	}
	plan, err := planMergeSamePathDupesVia(ctx, env.Store, mergeFn, params, env)
	if err != nil && len(plan.all) == 0 {
		return mergeSamePathPlan{}, err
	}

	// Written for a run that stopped mid-apply too (cancelled, interrupted by a
	// shutdown): the report is the only full record of the losers it did
	// soft-delete. An apply resumed after such an attempt appends to its report
	// rather than overwrite those lines (run_cap.go).
	if wErr := writeMergeReportMode(reportPath, plan.all, env.Live && env.Resume.Applied > 0); wErr != nil {
		log.Error("merge-same-path-dupes: FAILED to write the per-group report",
			"path", reportPath, "err", wErr, "groups", len(plan.all))
	} else {
		plan.ReportPath = reportPath
		log.Info("merge-same-path-dupes: per-group report written",
			"path", reportPath, "groups", len(plan.all))
	}
	if err != nil {
		return plan, err
	}

	if b, mErr := json.Marshal(plan); mErr == nil {
		log.Info("merge-same-path-dupes report (JSON)", "report", string(b))
	} else {
		log.Error("merge-same-path-dupes: could not marshal the JSON report line", "err", mErr)
	}
	if plan.ReadError > 0 {
		log.Error("merge-same-path-dupes: groups skipped because book_files could not be READ — the store may be unhealthy; "+
			"these are NOT 'no hash', they are I/O failures. Re-run once the store is healthy.",
			"groups", plan.ReadError, "report", reportPath)
	}
	if plan.HashMismatch > 0 {
		log.Warn("merge-same-path-dupes: groups REFUSED because the stored hash disagrees across records "+
			"sharing one path — these are NOT auto-merged; review the report's hash-mismatch rows.",
			"groups", plan.HashMismatch, "report", reportPath)
	}
	if plan.CappedAt > 0 {
		log.Warn("merge-same-path-dupes: more mergeable groups than the cap — run again to continue",
			"cap", plan.CappedAt, "mergeable", plan.Mergeable)
	}
	log.Info("merge-same-path-dupes complete", "summary", plan.summary())
	return plan, nil
}

// hashForPath returns the stored hash of the row that names sharedPath within one
// book, preferring the current-content FileHash and falling back to
// OriginalFileHash. Empty means the book has no hash recorded for that file.
func hashForPath(files []database.BookFile, sharedPath string) string {
	for i := range files {
		if files[i].FilePath == sharedPath {
			if h := strings.TrimSpace(files[i].FileHash); h != "" {
				return h
			}
			return strings.TrimSpace(files[i].OriginalFileHash)
		}
	}
	return ""
}

// electPrimary picks the survivor of a same-path group: the record the user has
// invested in. Order: an applied metadata match; then organized state; then a
// real (non-nil) author; then an existing primary; then the oldest record; then
// the smallest ID for a fully deterministic tie-break.
func electPrimary(group []database.BookCore) database.BookCore {
	best := group[0]
	for _, b := range group[1:] {
		if primaryBetter(b, best) {
			best = b
		}
	}
	return best
}

func primaryBetter(a, b database.BookCore) bool {
	if am, bm := isMatched(a), isMatched(b); am != bm {
		return am
	}
	if ao, bo := isOrganized(a), isOrganized(b); ao != bo {
		return ao
	}
	if aa, ba := a.AuthorID != nil, b.AuthorID != nil; aa != ba {
		return aa
	}
	if ap, bp := isPrimary(a), isPrimary(b); ap != bp {
		return ap
	}
	if a.CreatedAt != nil && b.CreatedAt != nil && !a.CreatedAt.Equal(*b.CreatedAt) {
		return a.CreatedAt.Before(*b.CreatedAt)
	}
	return a.ID < b.ID
}

func isMatched(b database.BookCore) bool {
	return b.MetadataReviewStatus != nil && *b.MetadataReviewStatus == "matched"
}
func isOrganized(b database.BookCore) bool {
	return b.LibraryState != nil && *b.LibraryState == "organized"
}
func isPrimary(b database.BookCore) bool {
	return b.IsPrimaryVersion != nil && *b.IsPrimaryVersion
}

// planMergeSamePathDupesVia plans (and, when env.Live, applies) the merge over
// the engine the env names (rule R10: it reads the store and merges through the function it is
// handed and captures nothing).
func planMergeSamePathDupesVia(ctx context.Context, store mergeSamePathStore, mergeFn bookMergeFunc, params mergeSamePathParams, env mergeSamePathDupesEnv) (mergeSamePathPlan, error) {
	log := env.Logger
	maxMerges := params.Max
	if maxMerges <= 0 {
		maxMerges = mergeSamePathDefaultMax
		if len(params.Groups) > 0 {
			maxMerges = len(params.Groups) // the list is its own cap
		}
	}
	// An apply counts the groups it takes against maxMerges over every attempt
	// of the run, so a resume after a restart takes only what is left
	// (run_cap.go). A dry run spends nothing.
	var budget *runcap.Budget
	capGroups := maxMerges
	if env.Live {
		budget = env.Resume.Budget(maxMerges)
		capGroups, _ = budget.Remaining()
		if budget.Resumed() {
			log.Info("merge-same-path-dupes: resumed; groups already taken against max",
				"spent", budget.Prior(), "max", maxMerges, "left", capGroups)
		}
	}
	log.Info("merge-same-path-dupes start", "apply", env.Live, "path_prefix", params.PathPrefix, "max", maxMerges, "approved_groups", len(params.Groups))

	if len(params.Groups) > 0 {
		plan, mergeable, err := planApprovedGroups(ctx, store, params, env)
		if err != nil {
			return mergeSamePathPlan{}, err
		}
		return applyMergeGroups(ctx, store, mergeFn, env, plan, mergeable, maxMerges, capGroups, budget)
	}

	// Group live, single-audio-file book records by their exact FilePath.
	byPath := map[string][]database.BookCore{}
	scanned := 0
	for offset := 0; ; offset += mergeSamePathPageSize {
		page, perr := store.GetAllBooksCore(mergeSamePathPageSize, offset)
		if perr != nil {
			return mergeSamePathPlan{}, fmt.Errorf("load books: %w", perr)
		}
		for i := range page {
			scanned++
			b := page[i]
			if b.IsSoftDeleted() {
				continue // a soft-deleted loser must not pull a live book into a merge
			}
			path := strings.TrimSpace(b.FilePath)
			if path == "" || !audioExtsForMerge[strings.ToLower(filepath.Ext(path))] {
				continue
			}
			if !pathPrefixMatches(path, params.PathPrefix) {
				continue
			}
			byPath[path] = append(byPath[path], b)
		}
		if len(page) < mergeSamePathPageSize {
			break
		}
	}
	plan := mergeSamePathPlan{Apply: env.Live, BooksScanned: scanned}

	// Keep only the shared paths, in a deterministic order.
	type group struct {
		path  string
		books []database.BookCore
	}
	var groups []group
	for path, books := range byPath {
		if len(books) < 2 {
			continue
		}
		plan.SharedPaths++
		plan.RecordsInShared += len(books)
		groups = append(groups, group{path: path, books: books})
	}
	sort.Slice(groups, func(a, b int) bool { return groups[a].path < groups[b].path })

	// Phase 1 — classify each group (I/O: one GetBookFiles per record). Runs on
	// the bounded worker pool rather than a serial loop (CLAUDE.md concurrency
	// rule); groups are independent and only READ here.
	type classified struct {
		g         group
		mergeable bool
		primaryID string
		loserIDs  []string
		bucket    string
		reason    string
	}
	results := make([]classified, len(groups))

	prog := t6g5NewProgress(env.t6g5Base, len(groups))
	prog.Start(fmt.Sprintf("Classifying %d shared-path group(s)…", len(groups)))

	err := env.Items(ctx, len(groups), t6g5ItemsOpts{
		Pool:      missingFileStatPool(),
		Collect:   true,
		PureLabel: func(i, t int) string { return fmt.Sprintf("Classified %d/%d groups", i+1, t) },
	}, func(_ context.Context, gi int) error {
		// groups are keyed by path (byPath), so gi is this group's slot in results.
		g := groups[gi]
		// Confirm the stored hash is present and identical across every record.
		var refHash string
		verified := true
		filesOf := make(map[string][]database.BookFile, len(g.books))
		for _, b := range g.books {
			files, ferr := store.GetBookFiles(b.ID)
			if ferr != nil {
				// A store read failure is NOT "no hash recorded" — conflating the
				// two would let an unhealthy store (every GetBookFiles failing)
				// report as a clean "nothing to merge" dry run. Its own bucket,
				// logged at Error by the caller.
				verified = false
				results[gi] = classified{g: g, bucket: "read-error",
					reason: "could not read book_files for " + b.ID + ": " + ferr.Error()}
				break
			}
			filesOf[b.ID] = files
			h := hashForPath(files, g.path)
			if h == "" {
				verified = false
				results[gi] = classified{g: g, bucket: "unverified-hash",
					reason: "record " + b.ID + " has no stored hash for the shared file"}
				break
			}
			if refHash == "" {
				refHash = h
			} else if h != refHash {
				verified = false
				results[gi] = classified{g: g, bucket: "hash-mismatch",
					reason: "stored hash disagrees across records on the same path"}
				break
			}
		}
		if !verified {
			return nil
		}
		primary := electPrimary(g.books)
		losers := make([]string, 0, len(g.books)-1)
		for _, b := range g.books {
			if b.ID != primary.ID {
				losers = append(losers, b.ID)
			}
		}
		if why := samePathLoserKeepsOtherAudio(g.books, filesOf, primary.ID); why != "" {
			results[gi] = classified{g: g, bucket: "different-files", primaryID: primary.ID, loserIDs: losers, reason: why}
			return nil
		}
		results[gi] = classified{g: g, mergeable: true, primaryID: primary.ID,
			loserIDs: losers, bucket: "mergeable", reason: "hash-confirmed same file"}
		return nil
	})
	if err != nil {
		return mergeSamePathPlan{}, fmt.Errorf("classify: %w", err)
	}

	// Tally and collect the mergeable groups (deterministic order preserved).
	var mergeable []classified
	for _, r := range results {
		switch r.bucket {
		case "hash-mismatch":
			plan.HashMismatch++
			plan.record(mergeGroupDecision{Path: r.g.path, Bucket: r.bucket, Reason: r.reason})
		case "unverified-hash":
			plan.UnverifiedHash++
			plan.record(mergeGroupDecision{Path: r.g.path, Bucket: r.bucket, Reason: r.reason})
		case "different-files":
			plan.DifferentFiles++
			plan.record(mergeGroupDecision{Path: r.g.path, Bucket: r.bucket,
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, Reason: r.reason})
		case "read-error":
			plan.ReadError++
			plan.record(mergeGroupDecision{Path: r.g.path, Bucket: r.bucket, Reason: r.reason})
		case "mergeable":
			plan.Mergeable++
			mergeable = append(mergeable, r)
		default:
			// A group that fell through classify with no bucket set (a classify
			// body that returned without filling its results slot, unreachable today) would otherwise vanish from every count
			// and the report. Make that loud rather than a silent drop.
			log.Error("merge-same-path-dupes: group classified into no bucket — REPORT THIS",
				"path", r.g.path)
			plan.record(mergeGroupDecision{Path: r.g.path, Bucket: "unclassified",
				Reason: "internal: group produced no classification"})
		}
	}

	// Every shared path must land in exactly one classification bucket. If this
	// invariant breaks, a group was silently dropped — fail loud.
	if sum := plan.HashMismatch + plan.UnverifiedHash + plan.DifferentFiles + plan.ReadError + plan.Mergeable; sum != plan.SharedPaths {
		log.Error("merge-same-path-dupes: bucket counts do not sum to shared paths — a group was dropped",
			"sum", sum, "shared_paths", plan.SharedPaths,
			"hash_mismatch", plan.HashMismatch, "unverified_hash", plan.UnverifiedHash,
			"different_files", plan.DifferentFiles, "read_error", plan.ReadError, "mergeable", plan.Mergeable)
	}

	planned := make([]plannedMerge, len(mergeable))
	for i, r := range mergeable {
		planned[i] = plannedMerge{
			path: r.g.path, primaryID: r.primaryID, loserIDs: r.loserIDs, reason: r.reason,
			recheck: func(ids []string) string {
				return recheckSamePathGroup(store, r.g.path, ids, r.primaryID)
			},
		}
	}
	return applyMergeGroups(ctx, store, mergeFn, env, plan, planned, maxMerges, capGroups, budget)
}

// plannedMerge is one group that passed the checks, and the check to repeat
// once its books are held.
type plannedMerge struct {
	path      string // the shared file; an approved group's first one
	primaryID string
	loserIDs  []string
	reason    string
	keptLacks []string
	// recheck says why the merge no longer stands, or "". ids is the primary
	// and then the losers, all held.
	recheck func(ids []string) string
	// carry, when set, runs with the books held just before the merge. Its
	// failure stops the merge.
	carry func() error
}

// applyMergeGroups caps the planned merges, and merges them when env.Live.
func applyMergeGroups(ctx context.Context, store mergeSamePathStore, mergeFn bookMergeFunc, env mergeSamePathDupesEnv,
	plan mergeSamePathPlan, mergeable []plannedMerge, maxMerges, capGroups int, budget *runcap.Budget) (mergeSamePathPlan, error) {
	log := env.Logger
	if len(mergeable) > capGroups {
		plan.CappedAt = maxMerges
		plan.Capped = len(mergeable) - capGroups
		// Record the deferred groups BEFORE truncating so the "full TSV on every
		// run" promise holds — a capped-but-mergeable group must be visible, not
		// silently absent from the report.
		reason := "mergeable but beyond this run's cap; re-run to continue"
		if budget.Resumed() {
			reason = fmt.Sprintf("mergeable but beyond this run's cap of %d (%d taken before a restart); re-run to continue",
				maxMerges, budget.Prior())
		}
		for _, r := range mergeable[capGroups:] {
			plan.record(mergeGroupDecision{Path: r.path, Bucket: "capped",
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: reason})
		}
		mergeable = mergeable[:capGroups]
	}

	if !env.Live {
		for _, r := range mergeable {
			plan.record(mergeGroupDecision{Path: r.path, Bucket: "mergeable",
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: r.reason})
		}
		log.Info("merge-same-path-dupes: DRY RUN — no records merged", "would_merge_groups", len(mergeable))
		return plan, nil
	}

	// Phase 2 — merge. SERIAL and deliberate: merge.Service soft-deletes rows and
	// rewrites version groups, so two merges must not run at once. Groups are
	// disjoint by book ID, but the merge service's own state is not proven
	// concurrency-safe, and 197 groups take milliseconds serially.
	for _, r := range mergeable {
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		// The group's slot of max is spent and checkpointed before the merge,
		// so a resume never takes it again.
		if terr := budget.Take(); terr != nil {
			return plan, fmt.Errorf("merge-same-path-dupes: %w", terr)
		}
		allIDs := append([]string{r.primaryID}, r.loserIDs...)
		// The merge runs with every record of the group and their version
		// groups held (internal/booklock), before the merge's own lock, and the
		// group is checked again under the hold: the scan and other writers of
		// those books wait for this merge, and nothing else waits for the run.
		release, lockErr := booklock.HoldGroups(ctx, store, allIDs...)
		if lockErr != nil {
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			plan.MergeFailed++
			plan.record(mergeGroupDecision{Path: r.path, Bucket: "merge-failed",
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: "lock the group's books: " + lockErr.Error()})
			log.Warn("merge-same-path-dupes: could not lock the group's books", "path", r.path, "err", lockErr)
			continue
		}
		if why := r.recheck(allIDs); why != "" {
			release()
			plan.Changed++
			plan.record(mergeGroupDecision{Path: r.path, Bucket: "changed",
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: why + "; left for the next run"})
			log.Info("merge-same-path-dupes: group changed since it was planned; skipped", "path", r.path, "why", why)
			continue
		}
		if r.carry != nil {
			if cErr := r.carry(); cErr != nil {
				release()
				plan.MergeFailed++
				plan.record(mergeGroupDecision{Path: r.path, Bucket: "merge-failed",
					PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: cErr.Error()})
				log.Warn("merge-same-path-dupes: details not copied, so not merged", "primary", r.primaryID, "err", cErr)
				continue
			}
		}
		merged, mErr := mergeFn(allIDs, r.primaryID)
		release()
		if errors.Is(mErr, merge.ErrITunesProtected) {
			plan.RefusedITunes++
			plan.record(mergeGroupDecision{Path: r.path, Bucket: "refused-itunes",
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: mErr.Error()})
			log.Warn("merge-same-path-dupes: refused, a book has a file under the active iTunes library",
				"path", r.path, "primary", r.primaryID, "err", mErr)
			continue
		}
		if mErr != nil {
			plan.MergeFailed++
			plan.record(mergeGroupDecision{Path: r.path, Bucket: "merge-failed",
				PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks, Reason: mErr.Error()})
			log.Warn("merge-same-path-dupes: merge failed", "path", r.path, "primary", r.primaryID, "err", mErr)
			continue
		}
		plan.Merged++
		plan.RecordsMerged += merged
		plan.record(mergeGroupDecision{Path: r.path, Bucket: "merged",
			PrimaryID: r.primaryID, LoserIDs: r.loserIDs, KeptLacks: r.keptLacks,
			Reason: fmt.Sprintf("merged %d loser(s) into primary", merged)})
	}
	return plan, nil
}

// recheckSamePathGroup reads the group's records again (under their hold) and
// says why the planned merge no longer stands, or "" when it does: every
// record still live and at path, the stored hashes for path still present and
// equal, and primaryID still the one electPrimary picks.
func recheckSamePathGroup(store mergeSamePathStore, path string, ids []string, primaryID string) string {
	books := make([]database.BookCore, 0, len(ids))
	filesOf := make(map[string][]database.BookFile, len(ids))
	var refHash string
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		if err != nil {
			return "could not re-read record " + id + ": " + err.Error()
		}
		if b == nil || b.IsSoftDeleted() {
			return "record " + id + " was deleted"
		}
		if strings.TrimSpace(b.FilePath) != path {
			return "record " + id + " no longer points at the shared path"
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return "could not re-read book_files for " + id + ": " + err.Error()
		}
		h := hashForPath(files, path)
		if h == "" || (refHash != "" && h != refHash) {
			return "the stored hashes for the shared file changed"
		}
		refHash = h
		filesOf[id] = files
		books = append(books, b.Core())
	}
	if electPrimary(books).ID != primaryID {
		return "a different record would now be the primary"
	}
	return samePathLoserKeepsOtherAudio(books, filesOf, primaryID)
}

// samePathLoserKeepsOtherAudio says which loser owns a file the primary does
// not hold, or "". One shared file does not make two records one book: a
// 20-file book can list the single file another record was made from, and
// merging the 20 files into it would trash the only record of the other 19.
func samePathLoserKeepsOtherAudio(books []database.BookCore, filesOf map[string][]database.BookFile, primaryID string) string {
	for i := range books {
		if books[i].ID == primaryID {
			continue
		}
		if lost := audioguard.NotHeldBy(nil, filesOf[books[i].ID], nil, filesOf[primaryID]); lost != "" {
			return "record " + books[i].ID + " also owns " + lost + ", which the primary " + primaryID + " does not hold"
		}
	}
	return ""
}

// preflightReportPath proves the report can be written before any destructive
// work: it opens the file the way the writer will (relative to a handle on its
// directory, never following a link, requiring a regular file this user owns with
// one link) and creates it if it is not there. It creates no directory: the report
// directory is made and checked by resolveReportPath before this runs. Any failure
// (directory missing, permission denied, a link planted at the name) surfaces
// here, where the caller can refuse to apply, rather than after the merges when
// the loser IDs would already be gone from the DB and unrecordable.
func preflightReportPath(path string) error {
	return library.PreflightReportFile(path, library.FileMode)
}

// writeMergeReportMode writes the per-group TSV, or appends it (appendTo) for an
// apply resumed after an interrupted attempt (run_cap.go).
func writeMergeReportMode(path string, decisions []mergeGroupDecision, appendTo bool) error {
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace
	var b strings.Builder
	b.WriteString("bucket\tpath\tprimary_id\tloser_ids\treason\tkept_lacks\n")
	for _, d := range decisions {
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%s\n",
			d.Bucket, clean(d.Path), d.PrimaryID, strings.Join(d.LoserIDs, ","), clean(d.Reason), strings.Join(d.KeptLacks, ","))
	}
	return writeReportFileResumable(path, []byte(b.String()), appendTo)
}
