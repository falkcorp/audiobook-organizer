// file: internal/plugins/maintenance/library_state_repair.go
// guid: 7c41d9e2-8b06-4f53-9a17-2e5d0b3c68af

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// --- maintenance.repair-library-state ---
//
// WHY THIS EXISTS. Audiobookshelf lists only books that are BOTH primary AND
// library_state == "organized" (internal/server/handlers/abs/browse.go:223-230,
// absItemFilterBase). A book that was organized and then had its state stamped
// back to the scanner's creation default is therefore invisible in the app while
// its files sit exactly where they belong.
//
// The stamping was real: saveBookToDatabase's merge overlaid the bare "imported"
// default onto existing rows, and because the scan root and the organized tree
// are the same directory that meant every organized book on every scan. It is
// FIXED (internal/scanner/scanner.go:4021-4023 now refuses to let the bare
// default overwrite a state already on the row), so the rows this op repairs are
// residue from before that fix and will not regress.
//
// Census on prod 2026-09-20, every row paged rather than sampled (a 400-row
// sample read 98% under libroot where offset 2000 read 54% — sampling this
// population is actively misleading):
//
//	imported         6,484 total: 5,872 under libroot, 362 iTunes, 250 elsewhere
//	suspicious       6,126 total: 5,900 under libroot,  46 iTunes, 180 elsewhere
//	organized_source   135 total:    25 under libroot,  90 iTunes,  20 elsewhere
//
// # Why this is a STATE repair and not an organize
//
// library.organize moves files and has no dry-run mode. 93% of the population
// above is already in the canonical tree, so organize is the wrong instrument
// for it: there is nothing to move. This op writes one column and touches no
// file.
//
// # The evidence gate
//
// "Was under libroot" alone is not proof a book was organized — an unorganized
// import can sit there too. OrganizedFileHash is the corroborating witness: it
// is written by the organize path and by nothing else. On prod, 5,857 of the
// 5,872 imported-under-libroot rows carry it, and 5,900 of 5,900 suspicious
// ones do. The 15 that do not are left alone rather than guessed at.
//
// So a row is repaired only when ALL hold:
//   - FilePath is under RootDir, matched on a separator boundary;
//   - FilePath is NOT under any iTunes root (books/itunes/** is hands-off, and
//     those rows are excluded by the libroot test anyway — this is belt and
//     braces, because a misconfigured RootDir would otherwise sweep them in);
//   - OrganizedFileHash is set and non-empty;
//   - LibraryState is one of the ALLOWLISTED stale states below.
//
// # Which states are repairable, and which are deliberately not
//
//   - "imported" — the bare creation default. Stale by the fixed bug. Repaired.
//   - "suspicious" — DERIVED by the MinBookSizeBytes guard (scanner.go:1453),
//     not a default, so overriding it discards a real signal the scanner
//     recorded about a small file. Repaired ONLY with include_suspicious:true,
//     which is a separate decision from clearing a stale default.
//   - "organized_source" — the correct, current state of the demoted source of
//     an organized copy (organizer/service.go:2177). NEVER repaired: the
//     organized twin is the copy that should be visible.
//   - "organized" — already right; counted as already_organized.
//   - anything else, including a nil state — left alone and counted, never
//     guessed. An allowlist, not a blocklist: a state nobody has classified
//     must not be silently rewritten to "organized".
type libraryStateRepairParams struct {
	// DryRun defaults to TRUE and is a *bool for exactly that reason: a plain
	// bool cannot tell "absent" from "false", and the safe reading of an
	// omitted field on a writing op is "do not write".
	//
	// dryRun (camelCase) is accepted as an alias; sending both with different
	// values is refused by opmode.ResolveDryRun, never guessed at.
	DryRun      *bool `json:"dry_run"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	// IncludeSuspicious widens the allowlist to the derived "suspicious" state.
	// Defaults false: see the note above on why that is a separate decision.
	IncludeSuspicious bool `json:"include_suspicious"`
	// OnlyPrimary restricts the repair to books that count as the primary
	// version, and DEFAULTS TRUE. Two reasons, one of them a cross-op hazard
	// found by the first prod dry run (2026-09-20), which reported 15,055
	// would_repair where the primary-only census had predicted 5,857:
	//
	//  1. The ABS benefit exists only for primary rows. absItemFilterBase
	//     requires primary AND organized, so repairing a NON-primary row's state
	//     makes no book visible; it only rewrites a column nobody reads.
	//  2. maintenance.repoint-version-primary selects, as its promote
	//     candidate, a NON-primary group member whose library_state is exactly
	//     "imported" (repoint_version_primary.go:522). Repairing those ~9,198
	//     rows to "organized" would silently delete that op's candidate pool —
	//     a green run here quietly breaking a different op's input.
	//
	// A *bool so an omitted field reads as the safe narrow scope.
	OnlyPrimary *bool `json:"only_primary"`
	// BookIDs, when non-empty, scopes the run to exactly those books. Anything
	// outside the list is untouched however well it matches.
	BookIDs []string `json:"book_ids"`
}

// dryRun is the effective mode. A disagreement between the two spellings is
// refused up front by runRepairLibraryState; opmode.ResolveDryRun pairs that
// error with true, so a caller that skips the check still fails toward preview.
func (p libraryStateRepairParams) dryRun() bool {
	dry, _ := opmode.ResolveDryRun("maintenance.repair-library-state", p.DryRun, p.DryRunCamel)
	return dry
}

func (p libraryStateRepairParams) onlyPrimary() bool {
	return p.OnlyPrimary == nil || *p.OnlyPrimary
}

const (
	libStateImported        = "imported"
	libStateSuspicious      = "suspicious"
	libStateOrganized       = "organized"
	libStateOrganizedSource = "organized_source"

	libraryStateRepairPageSize = 1000
)

// Outcome buckets. Every scanned row lands in exactly one, so a row that is not
// repaired is visible with a reason rather than silently absent.
const (
	lsrRepaired           = "repaired"
	lsrWouldRepair        = "would_repair"
	lsrAlreadyOrganized   = "already_organized"
	lsrNotUnderLibroot    = "not_under_libroot"
	lsrITunes             = "itunes_hands_off"
	lsrNoOrganizedHash    = "no_organized_file_hash"
	lsrOrganizedSource    = "organized_source_left_alone"
	lsrSuspiciousExcluded = "suspicious_excluded"
	lsrStateNotAllowed    = "state_not_in_allowlist"
	lsrNotPrimary         = "not_primary_version"
	lsrEmptyPath          = "empty_file_path"
	lsrChangedSinceScan   = "changed_since_scan"
	lsrWriteFailed        = "write_failed"
	lsrRowGone            = "row_gone"
)

type libraryStateRepairChange struct {
	BookID   string `json:"book_id"`
	Path     string `json:"path"`
	OldState string `json:"old_state"`
	Outcome  string `json:"outcome"`
	Detail   string `json:"detail,omitempty"`
}

type libraryStateRepairResult struct {
	DryRun            bool                       `json:"dry_run"`
	IncludeSuspicious bool                       `json:"include_suspicious"`
	OnlyPrimary       bool                       `json:"only_primary"`
	RootDir           string                     `json:"root_dir"`
	BooksScanned      int                        `json:"books_scanned"`
	SoftDeleted       int                        `json:"soft_deleted"`
	Outcomes          map[string]int             `json:"outcomes"`
	Changes           []libraryStateRepairChange `json:"changes"`
}

// libraryStateRepairReader pages the books the scope reads.
type libraryStateRepairReader interface {
	GetAllBooksCoreComplete(limit, offset int) ([]database.BookCore, error)
}

// libraryStateRepairModifier writes one book's library_state. It is a narrow
// method and not ModifyBook so the write can be stamped for what it is: the
// only column it sets is LibraryState, which trips none of ModifyBook's
// identity-change side effects (the metadata-cache stale stamp), so the method
// writes the books resource alone and this kind need not serialize against the
// metadata-cache writers.
type libraryStateRepairModifier interface {
	// SetLibraryStateOrganized moves the book from state `from` to organized,
	// re-asserting `from` and the organized-file hash on the row re-read under the
	// write lock. found is false when the row does not exist; applied is false
	// when the row's state or hash no longer qualifies (nothing is written).
	//
	// A merge redirect left on the book's Audiobookshelf item goes with the write
	// when the book is listed as its own item from here on (merge.MakeListed).
	SetLibraryStateOrganized(id, from string) (found, applied bool, err error)
}

// setLibraryStateOrganized is the guarded write behind SetLibraryStateOrganized,
// over any ModifyBook: the head writer passes the store's, a test passes its fake.
//
// The state is re-asserted INSIDE the ModifyBook closure, on the row re-read
// under the write lock, because the scope snapshot is minutes old by the time
// the last row is written and this op declares no ConcurrencyKey against the
// scan or organize paths that also write this column. A row whose state moved
// since the scan is reported as changed_since_scan and NOT clobbered.
//
// OrganizedFileHash is re-checked too: it is the evidence the whole repair
// rests on, and a row that lost it between scan and write no longer qualifies.
func setLibraryStateOrganized(modify func(id string, fn func(*database.Book) error) (*database.Book, error), id, from string) (found, applied bool, err error) {
	row, err := modify(id, func(cur *database.Book) error {
		curState := ""
		if cur.LibraryState != nil {
			curState = *cur.LibraryState
		}
		if curState != from {
			return database.ErrSkipBookWrite
		}
		if cur.OrganizedFileHash == nil || strings.TrimSpace(*cur.OrganizedFileHash) == "" {
			return database.ErrSkipBookWrite
		}
		organized := libStateOrganized
		cur.LibraryState = &organized
		applied = true
		return nil
	})
	if err != nil {
		return false, false, err
	}
	// ModifyBook returns (nil, nil) for a missing row, and (row, nil) for
	// ErrSkipBookWrite, which the applied flag tells apart from a write.
	return row != nil, applied, nil
}

// libraryStateRepairStore is what setLibraryStateOrganizedListed needs.
type libraryStateRepairStore interface {
	merge.ListedBookStore
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

// setLibraryStateOrganizedListed is setLibraryStateOrganized through
// merge.MakeListed: the write makes the book visible in Audiobookshelf, so a
// merge redirect kept while it was "imported" would now hide it or answer 404
// (issue #5727). Both shells' writers call this.
func setLibraryStateOrganizedListed(store libraryStateRepairStore, id, from string) (found, applied bool, err error) {
	err = merge.MakeListed(store, id, func(b *database.Book) {
		organized := libStateOrganized
		b.LibraryState = &organized
	}, func() (bool, error) {
		var e error
		found, applied, e = setLibraryStateOrganized(store.ModifyBook, id, from)
		return applied, e
	})
	if err != nil {
		return false, false, err
	}
	return found, applied, nil
}

// libraryStateRepairKind is the native kind of maintenance.repair-library-state (F5-10).
const libraryStateRepairKind tasks.Kind = "books.maintenance.repair-library-state"

// libraryStateRepairInput is the native kind's params: HEAD's
// libraryStateRepairParams without the mode keys (dry_run, dryRun), which the
// start request carries.
type libraryStateRepairInput struct {
	IncludeSuspicious bool     `json:"include_suspicious"`
	OnlyPrimary       *bool    `json:"only_primary"`
	BookIDs           []string `json:"book_ids"`
}

// params is HEAD's params value for the shared classifier (mode keys unset).
func (in libraryStateRepairInput) params() libraryStateRepairParams {
	return libraryStateRepairParams{IncludeSuspicious: in.IncludeSuspicious, OnlyPrimary: in.OnlyPrimary, BookIDs: in.BookIDs}
}

// libraryStateRepairEnv is what runRepairLibraryStateCore needs from its
// engine: the base, the worker pool and the root directory's reader (Store).
type libraryStateRepairEnv struct {
	t6g5Base
	Items t6g5ItemsFunc
}

func (p *Plugin) repairLibraryStateDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.repair-library-state",
		Preview:     sdk.PreviewSpec{Params: libraryStateRepairParams{}},
		Plugin:      "maintenance",
		DisplayName: "Repair stale library_state on already-organized books",
		Description: "Writes library_state=\"organized\" on books that are already under RootDir and " +
			"carry organized_file_hash but whose state was stamped back to the scanner's creation " +
			"default. Moves NO files. Never touches organized_source, iTunes paths, or a state " +
			"outside its allowlist. DEFAULT DRY RUN: pass {\"dry_run\": false} to write.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.repair-library-state",
		// Book rows, and the merge redirect of a book this makes visible
		// (merge.MakeListed). No book_file row is written.
		Writes: []sdk.Resource{sdk.ResBooks, sdk.Resource(ops.ResSyncIdentity), sdk.Resource(ops.ResUserState)},
		// ResumeRequeue: an apply interrupted by a restart re-runs from the start.
		// That is cheap and safe — a repaired row now reads "organized" and is
		// simply not selected again, which is also what makes "re-run after a
		// partial apply finishes the rest" true.
		ResumePolicy: sdk.ResumeRequeue,
		Liveness:     sdk.LivenessRunItems,
		Cancellable:  true,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runRepairLibraryState(ctx, raw, reporter)
		},
	}
}

// runRepairLibraryState is the v2 shell: HEAD's strict params decode and mode
// resolution, then the shared core.
func (p *Plugin) runRepairLibraryState(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params libraryStateRepairParams
	if err := decodeStrictParams(rawParams, &params); err != nil {
		return fmt.Errorf("repair-library-state: decode params: %w", err)
	}
	if _, err := opmode.ResolveDryRun("maintenance.repair-library-state", params.DryRun, params.DryRunCamel); err != nil {
		return err
	}
	env := libraryStateRepairEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, !params.dryRun()),
		Items:    t6g5HeadItems(reporter),
	}
	in := libraryStateRepairInput{IncludeSuspicious: params.IncludeSuspicious, OnlyPrimary: params.OnlyPrimary, BookIDs: params.BookIDs}
	res, err := runRepairLibraryStateCore(ctx, in, env)
	if err != nil {
		return err
	}
	return p.finishLibraryStateRepair(reporter, &res)
}

// libraryStateRepairKind builds the native kind. Writes: HEAD's declared
// books resource plus what a book write carries (the SetLibraryStateOrganized row
// of kinds_resources.go); the preview is HEAD's dry run.
func (p *Plugin) libraryStateRepairKind(deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	// SetLibraryStateOrganized is a ModifyBook-shaped write: the books row and what
	// a book write carries (the stale stamp, the ident: rows;
	// the shared bookW row of kinds_resources.go). The merge redirect it may remove
	// touches the survivor's sync item and the pending user-state repairs too, so
	// those two are not per item.
	eff := tasks.Writes(tasks.Res("books", string(ops.ResBooks)),
		tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes)),
		tasks.Res("books", string(ops.ResSyncIdentity)), tasks.Res("books", string(ops.ResUserState))).PerItem(t6g3Res(ops.ResBooks), t6g3Res(ops.ResMetadataCache), t6g3Res(ops.ResIndexes))
	return tasks.Task(libraryStateRepairKind, tasks.TaskSpec[json.RawMessage, libraryStateRepairResult]{
		Common: t6g5Common(p.repairLibraryStateDef(), libraryStateRepairKind, eff, sched),
		Run: func(rc *tasks.RC, raw json.RawMessage) (libraryStateRepairResult, error) {
			var in libraryStateRepairInput
			if err := t6g5DecodeStrictParams(libraryStateRepairKind, raw, &in, t6g5ModeKeys...); err != nil {
				return libraryStateRepairResult{}, err
			}
			base, err := t6g5NativeBase(libraryStateRepairKind, rc, deps, true)
			if err != nil {
				return libraryStateRepairResult{}, err
			}
			env := libraryStateRepairEnv{t6g5Base: base, Items: t6g5NativeItems(rc)}
			res, err := runRepairLibraryStateCore(rc.Context(), in, env)
			if err != nil {
				return libraryStateRepairResult{}, err
			}
			env.Progress(res.BooksScanned, max(res.BooksScanned, 1), libraryStateRepairMessage(&res))
			return res, nil
		},
	})
}

// runRepairLibraryStateCore is the shared body of both shells.
func runRepairLibraryStateCore(ctx context.Context, in libraryStateRepairInput, env libraryStateRepairEnv) (libraryStateRepairResult, error) {
	params := in.params()
	rootDir := strings.TrimRight(env.Store.RootDir(), "/")
	if strings.TrimSpace(rootDir) == "" {
		// Fail closed. With an empty root every path fails the containment test
		// and the op would report a clean "nothing to do" run, which is the
		// worst possible answer: indistinguishable from "already repaired".
		return libraryStateRepairResult{}, fmt.Errorf("repair-library-state: RootDir is empty; refusing to run")
	}
	itunesRoots, itErr := itunesProtectedRoots()
	if itErr != nil {
		return libraryStateRepairResult{}, fmt.Errorf("repair-library-state: resolve iTunes roots: %w", itErr)
	}

	res := libraryStateRepairResult{
		DryRun:            !env.Live,
		IncludeSuspicious: params.IncludeSuspicious,
		OnlyPrimary:       params.onlyPrimary(),
		RootDir:           rootDir,
		Outcomes:          map[string]int{},
	}

	scoped, err := libraryStateRepairScope(ctx, env.Store, params, rootDir, itunesRoots, &res)
	if err != nil {
		return libraryStateRepairResult{}, err
	}

	if res.DryRun {
		for i := range scoped {
			scoped[i].Outcome = lsrWouldRepair
			res.Outcomes[lsrWouldRepair]++
		}
		res.Changes = append(res.Changes, scoped...)
		return res, nil
	}

	applied := make([]libraryStateRepairChange, len(scoped))
	copy(applied, scoped)
	var mu sync.Mutex
	// Disjoint by construction: scoped holds one entry per book ID, so no two
	// workers ever write the same row.
	runErr := env.Items(ctx, len(applied), t6g5ItemsOpts{
		// Explicit: HEAD ran this with Concurrency: runtime.NumCPU() (rule R4).
		Pool: t6g5CPUPool(),
		// The label reads only its two arguments, so it is index-only and the
		// native loop carries it (PureLabel).
		PureLabel: func(i, total int) string {
			return fmt.Sprintf("repairing library_state %d/%d", i, total)
		},
	}, func(_ context.Context, i int) error {
		release, lockErr := booklock.Hold(ctx, applied[i].BookID)
		if lockErr != nil {
			return lockErr
		}
		defer release()
		out := applyLibraryStateRepair(env.Writer, applied[i])
		mu.Lock()
		res.Outcomes[out.Outcome]++
		res.Changes = append(res.Changes, out)
		mu.Unlock()
		return nil
	})
	if runErr != nil {
		return libraryStateRepairResult{}, runErr
	}
	return res, nil
}

// libraryStateRepairScope pages every live book and classifies it. Rows that
// qualify come back for the apply; every other row is counted into an outcome
// bucket here, so "not repaired" always carries a reason.
//
// GetAllBooksCoreComplete, not the memdb-served twin, because this op writes.
func libraryStateRepairScope(
	ctx context.Context,
	store libraryStateRepairReader,
	params libraryStateRepairParams,
	rootDir string,
	itunesRoots []string,
	res *libraryStateRepairResult,
) ([]libraryStateRepairChange, error) {
	wanted := map[string]bool{}
	for _, id := range params.BookIDs {
		if s := strings.TrimSpace(id); s != "" {
			wanted[s] = true
		}
	}

	var scoped []libraryStateRepairChange
	for offset := 0; ; offset += libraryStateRepairPageSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := store.GetAllBooksCoreComplete(libraryStateRepairPageSize, offset)
		if err != nil {
			return nil, fmt.Errorf("repair-library-state: list books at offset %d: %w", offset, err)
		}
		if len(page) == 0 {
			break
		}
		for i := range page {
			b := page[i]
			res.BooksScanned++
			if b.IsSoftDeleted() {
				res.SoftDeleted++
				continue
			}
			if len(wanted) > 0 && !wanted[b.ID] {
				continue
			}
			ch, keep := classifyLibraryStateRepair(b, params, rootDir, itunesRoots)
			if keep {
				scoped = append(scoped, ch)
				continue
			}
			res.Outcomes[ch.Outcome]++
		}
		if len(page) < libraryStateRepairPageSize {
			break
		}
	}
	return scoped, nil
}

// classifyLibraryStateRepair decides one book. keep=true means "repair this";
// otherwise the returned change carries the bucket that explains why not.
func classifyLibraryStateRepair(
	b database.BookCore,
	params libraryStateRepairParams,
	rootDir string,
	itunesRoots []string,
) (libraryStateRepairChange, bool) {
	state := ""
	if b.LibraryState != nil {
		state = *b.LibraryState
	}
	ch := libraryStateRepairChange{BookID: b.ID, Path: b.FilePath, OldState: state}

	switch {
	case strings.TrimSpace(b.FilePath) == "":
		ch.Outcome = lsrEmptyPath
	case state == libStateOrganized:
		ch.Outcome = lsrAlreadyOrganized
	case state == libStateOrganizedSource:
		// The demoted source of an organized copy. Its state is CORRECT; the
		// organized twin is the copy that should be visible.
		ch.Outcome = lsrOrganizedSource
	case params.onlyPrimary() && !database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion):
		// See OnlyPrimary: no ABS benefit, and repairing these deletes
		// repoint-version-primary's promote-candidate pool.
		ch.Outcome = lsrNotPrimary
	case underITunes(b.FilePath, itunesRoots):
		ch.Outcome = lsrITunes
	case !pathutil.IsWithin(b.FilePath, rootDir):
		ch.Outcome = lsrNotUnderLibroot
	case b.OrganizedFileHash == nil || strings.TrimSpace(*b.OrganizedFileHash) == "":
		// No witness that this book was ever organized. Left alone rather than
		// guessed at.
		ch.Outcome = lsrNoOrganizedHash
	case state == libStateSuspicious && !params.IncludeSuspicious:
		ch.Outcome = lsrSuspiciousExcluded
	case state == libStateImported, state == libStateSuspicious:
		return ch, true
	default:
		// Allowlist, not blocklist: an unclassified state is never rewritten.
		ch.Outcome = lsrStateNotAllowed
		ch.Detail = fmt.Sprintf("state %q is not repairable", state)
	}
	return ch, false
}

// applyLibraryStateRepair writes one row through the writer's guarded
// SetLibraryStateOrganized (see setLibraryStateOrganized for the re-assertions).
func applyLibraryStateRepair(store libraryStateRepairModifier, ch libraryStateRepairChange) libraryStateRepairChange {
	found, applied, err := store.SetLibraryStateOrganized(ch.BookID, ch.OldState)
	switch {
	case err != nil:
		ch.Outcome = lsrWriteFailed
		ch.Detail = err.Error()
	case !found:
		ch.Outcome = lsrRowGone
	case !applied:
		ch.Outcome = lsrChangedSinceScan
	default:
		ch.Outcome = lsrRepaired
	}
	return ch
}

// libraryStateRepairMessage is the run's closing progress line.
func libraryStateRepairMessage(res *libraryStateRepairResult) string {
	verb := "would repair"
	if !res.DryRun {
		verb = "repaired"
	}
	n := res.Outcomes[lsrRepaired] + res.Outcomes[lsrWouldRepair]
	return fmt.Sprintf("repair-library-state (dry_run=%t, include_suspicious=%t, only_primary=%t): scanned=%d %s=%d outcomes=%v",
		res.DryRun, res.IncludeSuspicious, res.OnlyPrimary, res.BooksScanned, verb, n, res.Outcomes)
}

func (p *Plugin) finishLibraryStateRepair(reporter sdk.Reporter, res *libraryStateRepairResult) error {
	if err := registry.ReporterSetResult(reporter, res); err != nil {
		reporter.Logger().Debug("repair-library-state: result not persisted", "err", err)
	}
	return reporter.UpdateProgress(res.BooksScanned, max(res.BooksScanned, 1), libraryStateRepairMessage(res))
}
