// file: internal/plugins/maintenance/author.go
// version: 1.20.0
// guid: e5f6a7b8-c9d0-1234-ef01-456789012345
// last-edited: 2026-11-19

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// maintenance.author-dedup-scan was retired into dedup.author-scan (04-P14a); its
// alias was dropped 2026-10-31 after the soak. See the survivor in
// internal/server/duplicates_ops.go.

// author-split-scan and resolve-production-authors take only a mode. Both
// ignored their params until 2026-09-25 and wrote on every run, including the
// Monday 02:00 schedule. They resolve it through opmode.ParseDryRun: dry_run
// defaults to TRUE when absent, dryRun (camelCase) is accepted as an alias, and
// sending both with different values is an error rather than a guess -- the
// same contract as author-id-repair and duration-reextract, whose comment
// records the prod run that silently previewed because of a misspelled key.

// --- author-split-scan ---

// authorSplitScanDef is the only registration of this op.
// scheduler.author-split-scan ran a second copy under its own ID and
// ConcurrencyKey until 2026-10-13 (04-P4e); it resolves here as a FormerID and
// the author_split_scan scheduler task enqueues this def with an empty body, so
// a scheduled run is a preview.
//
// The two bodies were the same algorithm, but this one carried every later fix
// and the scheduler copy lacked them: the primary-author write here skips a
// book whose primary moved off the composite meanwhile (ErrSkipBookWrite); a
// GetBookAuthors failure is counted and logged here instead of silently
// skipping the book; and "books updated" here counts only primary-author
// writes that landed, where the scheduler copy counted every relinked book.
// The survivor's behaviour is kept in all three, so nothing was ported.
//
// Permissions and Timeout are the scheduler copy's (it gated on settings.manage
// and carried 2h), so the alias neither widens who can run a deleting op nor
// shortens the budget prod runs were sized against.
//
// Neither copy used to hold the scan stand-down or declare a write set, though
// the apply rewrites author and book rows; the survivor now does both, like
// author-duplicate-merge and author-id-repair. The stand-down is taken only for
// an apply that found a composite, never for a preview, and every book checks
// the lease before its write (RunItems beats it per item).
//
// The apply runs on a bounded pool (authorSplitScanWorkers). It is partitioned
// so workers never touch the same row: the parts are found or created
// sequentially, once each; the work list is deduplicated by book ID, one item
// applying every composite substitution for its book; the pool only rewrites
// those books' credits and primary author; and the composites are deleted
// sequentially after the pool drains.
//
// ResumePolicy stays ResumeRequeue (the scheduler copy was ResumeDrop) because
// the apply is idempotent and crash-safe, so a requeue after a restart cannot
// split an author twice or lose a credit. A composite is deleted only after
// VerifyAuthorUnlinked passes, and that check re-reads
// GetBooksByAuthorIDForRelinkCore, which lists a book by its junction row OR its
// legacy AuthorID, in any state including the trash. Each book is written in ONE
// commit (ModifyBookCreditsRespectingLocks): its credits and its primary author
// move together, or not at all. A failure or crash leaves the book exactly as it
// was, still listed under the composite, so the composite survives and the rerun
// starts from the same state. A part that already exists is found by name rather
// than created again, an already-linked part is not linked again, and the commit
// skips a book that no longer names the composite
// (TestAuthorSplitScan_NoCreditLostWhenTheCommitFails,
// TestAuthorSplitScan_RequeueAfterPartialApply). A store that cannot make the one
// commit is refused, with no two-write fallback, and refused once up front
// (checked on the store) before the stand-down or any part is created
// (TestAuthorSplitScan_ApplyOnAStoreWithoutTheCreditsCommitIsRefusedBeforeAnyWrite).
// authorSplitScanHelp is the def's Description, which the native kind carries as
// its Help.
const authorSplitScanHelp = "Finds and splits composite author names (e.g. 'Smith, J. & Jones, A.'). " +
	"DRY RUN BY DEFAULT, including the scheduled run: lists each composite and its parts; " +
	"pass dry_run=false to create the parts, relink books and delete the composite."

func (p *Plugin) authorSplitScanDef() sdk.OperationDef {
	sched := "0 2 * * 1" // 02:00 every Monday
	return sdk.OperationDef{
		ID:              "maintenance.author-split-scan",
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		FormerIDs:       []string{"scheduler.author-split-scan"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Writes:          []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Author split scan",
		Description:     authorSplitScanHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-split-scan",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorSplitScan,
	}
}

// authorSplitScanWorkers is the apply's book pool size. The work is Pebble reads
// and writes on disjoint books (see authorSplitItem), not network or CPU, so a
// small fixed pool keeps the store busy without piling writers on one stripe.
const authorSplitScanWorkers = 4

// authorSplitLog is the server-log channel for the apply's failures; the op
// reporter's log reaches only the operation row.
var authorSplitLog = logger.New("maintenance")

// authorSplitComposite is a composite author found by the classification pass.
type authorSplitComposite struct {
	author database.Author
	parts  []string
}

// authorSplitPlan is a composite whose parts all resolved. newAuthors is final
// before any worker starts; workers only read it.
type authorSplitPlan struct {
	composite  database.Author
	parts      []string
	newAuthors []database.Author
	// skipDelete is set (sequentially, before the pool starts) when the
	// composite's book list could not be read, so it must not be deleted.
	skipDelete bool
}

// authorSplitItem is one book and every composite substitution it takes. A book
// credited to two composites is ONE item that applies both, so two workers can
// never rewrite the same book's credits or primary author: the pool's items are
// disjoint by book ID. Author rows are only ever created or deleted outside the
// pool (before it starts and after it has drained), so the pool shares no
// mutable state beyond the atomic counters.
type authorSplitItem struct {
	book  database.BookCore
	plans []*authorSplitPlan
}

// authorSplitRun holds the apply's shared counters. Every field is read by the
// RunItems Label closure from worker goroutines, so all are atomics.
type authorSplitRun struct {
	store  authorSplitStore
	writer authorSplitWriter
	env    t6g1Env

	attempted    atomic.Int64
	booksUpdated atomic.Int64
	relinkErrs   atomic.Int64
	// held counts books left alone because the user locked their author
	// (author_name); their credits and primary were not touched.
	held     atomic.Int64
	errCount atomic.Int64
	// heldComposites is the set of composite author ids (int) that a held book
	// still credits, so step 4 leaves them in place without counting an error.
	heldComposites sync.Map
	// wrote records that any author or book row changed, so the dedup cache is
	// dropped even when the apply stops early.
	wrote atomic.Bool
}

// relinkBook applies every substitution of one book in ONE commit: its credits
// and its primary author are written together by ModifyBookCreditsRespectingLocks,
// and the user's author lock is read inside that commit, under the book's write
// lock and both credit locks.
//
// The commit hands mutate the FRESH row and credit list, so nothing decided on
// the listing is written back: a credit list another writer changed meanwhile is
// not reverted, a book that no longer carries a composite is skipped for it, and
// a column another writer committed is not overwritten. The composite counts as
// credited if the junction names it OR the fresh row's AuthorID does: a book
// credited only through its legacy AuthorID (the default shape CreateBook leaves)
// has no junction row, and its parts must still be credited. `book` is a
// BookCore (heavy fields nil), so its ToBook() projection is never written: the
// commit re-reads the full stored row and mutate sets BOTH the new AuthorID and a
// fresh denormalized Author, so the row stays consistent (Author.ID == AuthorID),
// not preserved-stale (STOREFID W5d-1 / #1887). The primary is repointed only if
// the fresh row still names one of this book's composites; a primary moved off
// them meanwhile is left alone.
//
// A book whose user locked its author (author_name) is held WHOLE: the lock
// helper refuses the commit when the credits or the primary changed under a lock,
// so neither is written and no credit is ever put back. A lock saved after the
// listing and before the commit holds the book the same way as one saved before
// the run. Both count as held and keep every composite the book names
// (heldComposites), without an error, and a rerun settles the book once the user
// unlocks the author. A lock that cannot be read writes nothing and counts as an
// error.
//
// Because the write is one commit, a failure or crash leaves the book exactly as
// it was: still credited to its composites, still listed under them by
// GetBooksByAuthorIDForRelinkCore, so VerifyAuthorUnlinked refuses to delete a
// composite while the book names it and a rerun starts from the same state. A
// store that cannot make the one commit is refused (ErrBookCreditsUnsupported),
// with no two-write fallback.
func (r *authorSplitRun) relinkBook(it *authorSplitItem) {
	book := it.book

	applied, primaryMoved := false, false
	written, held, err := database.ModifyBookCreditsRespectingLocks(r.writer, r.store, book.ID, func(full *database.Book, credits *database.BookCreditsEdit) error {
		updated := credits.Authors
		changed := false
		for _, pl := range it.plans {
			credited := false
			role := "author"
			for _, ba := range updated {
				if ba.AuthorID == pl.composite.ID {
					credited, role = true, ba.Role
					break
				}
			}
			if !credited && (full.AuthorID == nil || *full.AuthorID != pl.composite.ID) {
				continue // the composite left this book meanwhile
			}
			var next []database.BookAuthor
			for _, ba := range updated {
				if ba.AuthorID != pl.composite.ID {
					next = append(next, ba)
				}
			}
			for _, na := range pl.newAuthors {
				linked := false
				for _, ba := range next {
					if ba.AuthorID == na.ID {
						linked = true
						break
					}
				}
				if !linked {
					next = append(next, database.BookAuthor{BookID: book.ID, AuthorID: na.ID, Role: role, Position: len(next)})
					changed = true
				}
			}
			if credited {
				changed = true
			}
			// The primary follows the composite the fresh row names.
			if full.AuthorID != nil && *full.AuthorID == pl.composite.ID {
				first := pl.newAuthors[0]
				id := first.ID
				full.AuthorID = &id
				full.Author = &first
				changed, primaryMoved = true, true
			}
			updated = next
		}
		if !changed {
			return database.ErrSkipBookWrite
		}
		credits.Authors = updated
		applied = true
		return nil
	})
	switch {
	case len(held) > 0:
		// Nothing was written, and the book still names every composite, so step 4
		// must keep them (VerifyAuthorUnlinked would refuse them and count an error
		// for a book that is merely held).
		r.held.Add(1)
		for _, pl := range it.plans {
			r.heldComposites.Store(pl.composite.ID, struct{}{})
		}
		r.env.Log(slog.LevelInfo, fmt.Sprintf("author split: book %s left as it is, its author is locked by the user", book.ID))
	case err != nil:
		r.relinkErrs.Add(1)
		r.errCount.Add(1)
		r.env.Log(slog.LevelWarn, fmt.Sprintf("author split: book %s NOT relinked: %v", book.ID, err))
		authorSplitLog.Warn("author split: book %s NOT relinked: %s", logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(err.Error()))
	case written == nil:
		r.relinkErrs.Add(1)
		r.errCount.Add(1)
		r.env.Log(slog.LevelWarn, fmt.Sprintf("author split: book %s no longer exists, not relinked", book.ID))
	case !applied:
		r.env.Log(slog.LevelInfo, fmt.Sprintf("author split: book %s left its composite authors meanwhile, not relinked", book.ID))
	default:
		r.wrote.Store(true)
		if primaryMoved {
			r.booksUpdated.Add(1)
		}
	}
}

func (p *Plugin) runAuthorSplitScan(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) (retErr error) {
	dryRun, err := opmode.ParseDryRun("maintenance.author-split-scan", raw)
	if err != nil {
		return err
	}
	env := authorSplitEnv{
		t6g1Env:              t6g1HeadEnv(reporter, !dryRun),
		Items:                t6g1HeadItems(reporter),
		Hold:                 p.t6g1HeadHold(reporter),
		InvalidateDedupCache: p.deps.InvalidateDedupCache,
	}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store, env.Writer = t6g1HeadStore{store}, t6g1HeadWriter{store}
	}
	return authorSplitScanCore(ctx, env)
}

// storeTypeName is the %T of the store an operator knows (the one the server
// built), not of the adapter this package wraps it in: the refusals name the
// store, and wrapping it for the gate must not change what they say.
func storeTypeName(s any) string {
	switch w := s.(type) {
	case t6g1HeadStore:
		return fmt.Sprintf("%T", w.OpsStore)
	case booksT6G1Store:
		return fmt.Sprintf("%T", w.src)
	}
	return fmt.Sprintf("%T", s)
}

// authorSplitScanKind is rule R3's kind for the def above.
const authorSplitScanKind = tasks.Kind("books.maintenance.author-split-scan")

// authorSplitStore is the reads the op makes.
type authorSplitStore interface {
	database.MetadataFieldStateReader
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	// CanModifyBookCredits reports whether the store commits a book's credits and
	// row together (database.BookCreditsModifier). The apply asks once, before it
	// writes anything: it is a probe, not a write, so it sits on the reads.
	CanModifyBookCredits() bool
}

// authorSplitWriter is the writes the op makes: the parts it creates, the ONE
// per-book commit (credits and primary author together) and the composite's
// delete.
type authorSplitWriter interface {
	CreateAuthor(name string) (*database.Author, error)
	database.BookCreditsRowModifier
	DeleteAuthor(id int) error
}

// authorSplitEnv is what the core takes from its shell.
type authorSplitEnv struct {
	t6g1Env
	Store  authorSplitStore
	Writer authorSplitWriter
	// Items runs the apply's book pool.
	Items t6g1ItemsFunc
	// Hold takes the library scan stand-down for the apply.
	Hold func(ctx context.Context, reason string) (t6g1Held, error)
	// InvalidateDedupCache drops the duplicate-author cache after a write.
	InvalidateDedupCache func()
}

// authorSplitScanParallelism is the apply's book pool (authorSplitScanWorkers).
func authorSplitScanParallelism() tasks.Parallelism {
	return tasks.Fixed(authorSplitScanWorkers, "Pebble reads and writes on disjoint books; a small fixed pool keeps the store busy without piling writers on one stripe")
}

// authorSplitNativeParams are the native kind's params: none. HEAD's dry_run is the run's mode
// here, so a key for it is refused, not dropped (t6g1RefuseModeKeys).
type authorSplitNativeParams struct{}

// UnmarshalJSON refuses the keys the run's mode replaces.
func (p *authorSplitNativeParams) UnmarshalJSON(b []byte) error {
	return t6g1RefuseModeKeys(b)
}

// authorSplitScanNative is the native kind. Preview is the dry run (reads
// only); Live applies.
func (p *Plugin) authorSplitScanNative(deps t6g1Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g1Common(authorSplitScanKind, sched)
	c.Title = "Author split scan"
	c.Help = strings.Replace(authorSplitScanHelp, "DRY RUN BY DEFAULT, including the scheduled run: lists each composite and its parts; pass dry_run=false to", "PREVIEW BY DEFAULT: a run started in preview mode lists each composite and its parts; start it in live mode to", 1)
	// metadata_cache and indexes: every path of this kind re-authors books through
	// ModifyBookCredits (the per-book commit) or ModifyBook (inside DeleteAuthor,
	// MergeDeleteAuthor and MoveCredits),
	// whose shared row (kinds_resources.go) also stamps the metadata cache stale on an
	// identity change and stages the ident: rows (`indexes`).
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResAuthors)), tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes)))
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.author-split-scan")
	c.Timeout = 2 * time.Hour
	return tasks.Task(authorSplitScanKind, tasks.TaskSpec[authorSplitNativeParams, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, _ authorSplitNativeParams) (struct{}, error) {
			if err := t6g1RefuseUnwired(rc, authorSplitScanKind, deps.cacheWires(false)...); err != nil {
				var zero struct{}
				return zero, err
			}
			base := t6g1NativeEnv(rc)
			items := t6g1NativeItems(rc, authorSplitScanParallelism())
			writer, err := t6g1WriterOf(deps, rc, authorSplitScanKind, func(ws t6g1Writers) authorSplitWriter { return ws.AuthorSplit })
			if err != nil {
				var zero struct{}
				return zero, err
			}
			env := authorSplitEnv{
				t6g1Env:              base,
				Writer:               writer,
				Items:                items,
				Hold:                 t6g1NativeHold(rc, base, items, deps.StandDownKey),
				InvalidateDedupCache: deps.InvalidateDedupCache,
			}
			if deps.Stores.AuthorSplit != nil {
				env.Store = deps.Stores.AuthorSplit
			}
			return struct{}{}, authorSplitScanCore(rc.Context(), env)
		},
	})
}

// authorSplitScanCore is the body of runAuthorSplitScan from the store check
// on; env.Live is the apply switch (dry_run=false).
func authorSplitScanCore(ctx context.Context, env authorSplitEnv) (retErr error) {
	dryRun := !env.Live
	store := env.Store
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("Starting author split scan (dry_run=%v)", dryRun))

	authors, err := store.GetAllAuthors()
	if err != nil {
		return fmt.Errorf("failed to get authors: %w", err)
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("Scanning %d authors for composite names...", len(authors)))

	// Classification: pure name splitting, no store call, so it stays one loop.
	total := len(authors)
	prog := sdk.NewProgress(t6g1ProgressSink{fn: env.Progress}, total)
	prog.Start(fmt.Sprintf("Scanning %d authors for composite names...", total))
	var composites []authorSplitComposite
	for i, author := range authors {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if parts := dedup.SplitCompositeAuthorName(author.Name); len(parts) > 1 {
			composites = append(composites, authorSplitComposite{author: author, parts: parts})
		}
		if (i+1)%200 == 0 {
			prog.StepN(i+1, fmt.Sprintf("Checked %d/%d authors", i+1, total))
		}
	}

	if dryRun {
		return previewAuthorSplit(ctx, store, env.t6g1Env, prog, composites)
	}
	if len(composites) == 0 {
		resultMsg := "Split 0 composite authors, updated 0 books (0 errors, 0 books not relinked)"
		env.Log(slog.LevelInfo, resultMsg)
		prog.Done(resultMsg)
		return nil
	}

	// A store that cannot commit a book's credits and row together would refuse
	// every book AFTER step 1 had created each composite's parts, leaving author
	// rows nothing credits. Ask once, before the stand-down is taken and before
	// any write, so the run refuses with nothing to undo. The capability is the
	// store's: the writer's ModifyBookCredits delegates to this same store
	// (t6g1HeadWriter), and a probe method on the writer interface is not an
	// option because that interface lists writes only
	// (TestT6G1Kinds_WriterResourceMapCoversEveryWriterMethod). The probe is
	// CanModifyBookCredits on the reads, as CanMergeDelete is for the merge: a
	// store that is only reads (the one the native kind is given) has no write
	// to resolve the capability from.
	if !store.CanModifyBookCredits() {
		return fmt.Errorf("author-split-scan apply refused before writing anything: %w: store is %s", database.ErrBookCreditsUnsupported, storeTypeName(store))
	}

	// The apply rewrites author and book rows, so the library scan stands down
	// for it, as it does for author-duplicate-merge and author-id-repair. It is
	// taken only now that a composite exists: a pass that finds nothing to split
	// must not park a running scan. RunItems beats the lease per book and stops
	// before the next write once it is lost.
	hold, sdErr := env.Hold(ctx, "maintenance.author-split-scan apply")
	if sdErr != nil {
		return sdErr
	}
	defer func() { retErr = hold.Finish(retErr) }()
	// The hold rebinds the context (canceled when the lease is lost) and the
	// progress/log/pool the write phase reports through.
	ctx, env.t6g1Env, env.Items = hold.Ctx, hold.Env, hold.Items

	run := &authorSplitRun{store: store, writer: env.Writer, env: env.t6g1Env}
	// Any row written means the duplicate-author cache is stale, including when
	// the apply stops early (cancel, Timeout, lost lease).
	defer func() {
		if run.wrote.Load() {
			env.InvalidateDedupCache()
		}
	}()

	// Step 1, sequential: find or create each composite's parts, exactly once.
	// Doing it here, not in the pool, is what keeps two composites that share a
	// part ("A & B" and "A & C") from both creating "A".
	var plans []*authorSplitPlan
	for _, c := range composites {
		if cerr := hold.Checkpoint(); cerr != nil {
			return fmt.Errorf("author-split-scan stopped before creating the parts of %q: %w", c.author.Name, cerr)
		}
		var newAuthors []database.Author
		partFailed := false
		for _, name := range c.parts {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			existing, gerr := store.GetAuthorByName(name)
			if gerr == nil && existing != nil {
				newAuthors = append(newAuthors, *existing)
				continue
			}
			created, cerr := env.Writer.CreateAuthor(name)
			if errors.Is(cerr, database.ErrImplausibleAuthorName) {
				// A junk part ("read by narrator" split out of
				// "Stephen King, read by narrator") is dropped on
				// purpose: it was never a credit worth keeping.
				continue
			}
			if cerr != nil {
				run.errCount.Add(1)
				partFailed = true
				env.Log(slog.LevelWarn, fmt.Sprintf("Failed to create author %q: %v", name, cerr))
				continue
			}
			run.wrote.Store(true)
			newAuthors = append(newAuthors, *created)
		}
		// Every real part must resolve, or the composite is left alone. The
		// relink below REPLACES the composite credit with newAuthors and the
		// composite row is then deleted, so a store error on one part would
		// silently drop that person's credit from every book. Only a part
		// the creation gate refuses (database.ErrImplausibleAuthorName) is
		// dropped, because it was junk rather than a person.
		if partFailed || len(newAuthors) == 0 {
			continue
		}
		plans = append(plans, &authorSplitPlan{composite: c.author, parts: c.parts, newAuthors: newAuthors})
	}

	// Step 2, sequential: the work list, deduplicated by book ID. ForRelink
	// includes the trash: DeleteAuthor below sweeps trashed books' junction rows
	// too, so a trashed book skipped here would lose its credit.
	var items []*authorSplitItem
	byBook := make(map[string]*authorSplitItem)
	for _, pl := range plans {
		// Listing falls back to a Pebble scan when memdb is incomplete, and the
		// parts are already created, so the lease is checked per composite here
		// too.
		if cerr := hold.Checkpoint(); cerr != nil {
			return fmt.Errorf("author-split-scan stopped before listing books of %q: %w", pl.composite.Name, cerr)
		}
		books, lerr := store.GetBooksByAuthorIDForRelinkCore(pl.composite.ID)
		if lerr != nil {
			run.errCount.Add(1)
			pl.skipDelete = true
			env.Log(slog.LevelWarn, fmt.Sprintf("Failed to get books for author %q: %v", pl.composite.Name, lerr))
			continue
		}
		for _, b := range books {
			it := byBook[b.ID]
			if it == nil {
				it = &authorSplitItem{book: b}
				byBook[b.ID] = it
				items = append(items, it)
			}
			it.plans = append(it.plans, pl)
		}
	}

	// Step 3, the pool: one item per book, disjoint by book ID.
	runErr := env.Items(ctx, len(items), t6g1ItemsOptions{
		Concurrency: authorSplitScanWorkers,
		Label: func(i, n int) string {
			return fmt.Sprintf("Book %d/%d (%d primary authors updated, %d errors)", i+1, n, run.booksUpdated.Load(), run.errCount.Load())
		},
	}, func(_ context.Context, i int) error {
		if env.Canceled() {
			return context.Canceled
		}
		run.attempted.Add(1)
		run.relinkBook(items[i])
		return nil
	})
	if runErr != nil {
		env.Log(slog.LevelWarn, fmt.Sprintf("Stopped after %d of %d books: %v", run.attempted.Load(), len(items), runErr))
		return fmt.Errorf("author-split-scan stopped after %d of %d books: %w", run.attempted.Load(), len(items), runErr)
	}

	// Step 4, sequential: delete each composite, only once nothing still credits
	// it. Every per-book failure above is logged and skipped, so the composite
	// may still be credited, and deleting it then would erase that credit.
	splitCount := 0
	for _, pl := range plans {
		if pl.skipDelete {
			continue
		}
		if cerr := hold.Checkpoint(); cerr != nil {
			return fmt.Errorf("author-split-scan stopped before deleting composite %q: %w", pl.composite.Name, cerr)
		}
		// A book the user locked still credits the composite, on purpose: that is
		// the expected state, not an error. Splitting it later is one run after
		// the user unlocks the author.
		if _, held := run.heldComposites.Load(pl.composite.ID); held {
			env.Log(slog.LevelInfo, fmt.Sprintf("Composite author %q left in place: a book credited to it has its author locked by the user", pl.composite.Name))
			continue
		}
		if verr := database.VerifyAuthorUnlinked(store, pl.composite.ID); verr != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Composite author %q NOT deleted: %v", pl.composite.Name, verr))
			run.errCount.Add(1)
		} else if derr := env.Writer.DeleteAuthor(pl.composite.ID); derr != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Failed to delete composite author %q: %v", pl.composite.Name, derr))
			run.errCount.Add(1)
		} else {
			splitCount++
			run.wrote.Store(true)
			env.Log(slog.LevelInfo, fmt.Sprintf("Split %q → %v", pl.composite.Name, pl.parts))
		}
	}

	resultMsg := fmt.Sprintf("Split %d composite authors, updated %d books (%d errors, %d books not relinked due to credit-list errors, %d books left alone: author locked by the user)",
		splitCount, run.booksUpdated.Load(), run.errCount.Load(), run.relinkErrs.Load(), run.held.Load())
	env.Log(slog.LevelInfo, resultMsg)
	prog.Done(resultMsg)
	return nil
}

// previewAuthorSplit is the dry run: reads only, no CreateAuthor, SetBookAuthors,
// ModifyBook or DeleteAuthor, and no scan stand-down. Every composite is logged
// with its parts, because the splitter is known to cut titles into "authors" and
// the list is what an operator reviews before passing dry_run=false. It loops
// over the composites alone (a short list next to the library) and costs two
// indexed reads each, so it stays sequential.
func previewAuthorSplit(ctx context.Context, store authorSplitStore, env t6g1Env, prog *sdk.Progress, composites []authorSplitComposite) error {
	errCount := 0
	wouldSplit, wouldCreate, wouldRelink := 0, 0, 0
	for _, c := range composites {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		missing := 0
		for _, name := range c.parts {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if existing, lerr := store.GetAuthorByName(name); lerr != nil || existing == nil {
				missing++
			}
		}
		books, berr := store.GetBooksByAuthorIDForRelinkCore(c.author.ID)
		if berr != nil {
			errCount++
			env.Log(slog.LevelWarn, fmt.Sprintf("Failed to get books for author %q: %v", c.author.Name, berr))
			continue
		}
		wouldSplit++
		wouldCreate += missing
		wouldRelink += len(books)
		env.Log(slog.LevelInfo, fmt.Sprintf("Would split %q (id %d) → %q (%d new authors, %d books)",
			c.author.Name, c.author.ID, c.parts, missing, len(books)))
	}
	resultMsg := fmt.Sprintf("DRY RUN: would split %d composite authors, create %d authors, relink %d books (%d errors); "+
		"pass dry_run=false to write", wouldSplit, wouldCreate, wouldRelink, errCount)
	env.Log(slog.LevelInfo, resultMsg)
	prog.Done(resultMsg)
	return nil
}

// --- resolve-production-authors ---

// resolveProductionAuthorsDef is the only registration of this op.
// scheduler.resolve-production-authors ran a second copy under its own ID and
// ConcurrencyKey until 2026-10-11 (04-P4d); it resolves here as a FormerID and
// the resolve_production_authors scheduler task enqueues this def.
//
// The copies were not twins. The scheduler copy's apply re-fetched metadata by
// title for every book credited to a production company; this def's apply
// resolved nothing (its loop only reported progress) and only invalidated the
// dedup cache. The fetching body moved here, so an apply under either ID does
// the work the scheduler copy did.
//
// Permissions and Timeout are the scheduler copy's (it gated on settings.manage
// and carried 2h), so the alias neither widens who can run a writing op nor
// shortens the budget prod runs were sized against. ResumePolicy is ResumeRequeue
// (it was the scheduler copy's ResumeDrop until 2026-12-07): the work list is
// rebuilt from current credits, so a book resolved before the restart no longer
// lists under a production company and is skipped, and the fetch writes are
// fill-only. The cost of a re-run is one more provider lookup for each book that
// did not resolve (entities.resolve-production-author re-runs for the same reason).
//
// Capabilities are the ones scheduler.metadata-upgrade declares for the same
// fetch path: the title search queries the whole metadata source chain
// (Audible among the providers), and candidate scoring calls the embedding
// scorer, an OpenAI-backed client, when metadata_scoring.embedding_enabled is
// on. The scheduler copy's network.openai was right; this def's
// network.generic alone under-declared it.
//
// Writes: neither copy declared a write set, which made the dispatcher's
// write-set gate skip the op. The apply rewrites book rows (fill-only fields
// and the author credit join), can create author rows for the credits it
// resolves and series rows for the series it fills, so it declares those three
// tables, as the author ops in this plugin (author-id-repair, author-path-link)
// declare theirs: it then waits for, rather than interleaves with, another
// running writer of the same rows.
// resolveProductionAuthorsHelp is the def's Description, which the native kind
// carries as its Help.
const resolveProductionAuthorsHelp = "Resolves real authors for production company entries using external metadata. " +
	"DRY RUN BY DEFAULT, including the scheduled run: counts the books it would re-fetch; " +
	"pass dry_run=false to fetch and write."

func (p *Plugin) resolveProductionAuthorsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.resolve-production-authors",
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		FormerIDs:       []string{"scheduler.resolve-production-authors"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Resolve production company authors",
		Description:     resolveProductionAuthorsHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.resolve-production-authors",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Schedule:        nil,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead, sdk.CapLibraryWrite,
			sdk.CapNetworkAudible, sdk.CapNetworkGeneric, sdk.CapNetworkOpenAI,
		},
		Writes: []sdk.Resource{sdk.ResBooks, sdk.ResAuthors, sdk.ResSeries},
		Run:    p.runResolveProductionAuthors,
	}
}

const (
	// resolveProductionAuthorsDefaultWorkers is the apply's book pool when
	// metadata_scoring.bulk_fetch_workers is unset: the default the bulk
	// metadata fetch uses for the same provider-bound work
	// (server.defaultBulkFetchWorkers).
	resolveProductionAuthorsDefaultWorkers = 4
	// resolveProductionAuthorsMaxWorkers caps a configured value, as
	// metafetch.asin-backfill caps its book pool.
	resolveProductionAuthorsMaxWorkers = 8
)

// resolveProductionAuthorsWorkers is the apply's book pool size. Network-bound,
// so deliberately below NumCPU: each fetch already fans out over the metadata
// source chain (source_fanout_workers per book), and every provider has its own
// token bucket in internal/metadata/providerhttp, so the buckets are the rate
// limit and the pool only keeps them busy.
func resolveProductionAuthorsWorkers() int {
	w := config.Snapshot().MetadataScoring.BulkFetchWorkers
	if w <= 0 {
		w = resolveProductionAuthorsDefaultWorkers
	}
	return min(w, resolveProductionAuthorsMaxWorkers)
}

func (p *Plugin) runResolveProductionAuthors(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) (retErr error) {
	dryRun, err := opmode.ParseDryRun("maintenance.resolve-production-authors", raw)
	if err != nil {
		return err
	}
	env := resolveProductionEnv{
		t6g1Env:              t6g1HeadEnv(reporter, !dryRun),
		Items:                t6g1HeadItems(reporter),
		Hold:                 p.t6g1HeadHold(reporter),
		InvalidateDedupCache: p.deps.InvalidateDedupCache,
		Fetch:                t6g1HeadFetcher{p.deps},
		Workers:              resolveProductionAuthorsWorkers(),
	}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
	}
	return resolveProductionAuthorsCore(ctx, env)
}

// resolveProductionAuthorsKind is rule R3's kind for the def above.
const resolveProductionAuthorsKind = tasks.Kind("books.maintenance.resolve-production-authors")

// resolveProductionStore is the reads the op makes.
type resolveProductionStore interface {
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetBooksByAuthorIDWithRoleCore(authorID int) ([]database.BookCore, error)
}

// t6g1MetadataFetcher is the metadata fetch the apply runs per book. The fetch
// applies what it finds (fill-only book fields, the author credit join, series
// rows), so the native fetcher is built per run over that run's writer
// (t6g1Deps.NewMetadataFetcher): its writes do not go around the gate.
type t6g1MetadataFetcher interface {
	// HasService reports whether the metadata fetch service is wired.
	HasService() bool
	// FetchByTitle re-fetches the book's metadata by title and applies it,
	// returning the author id the book now has.
	FetchByTitle(ctx context.Context, bookID string) (*int, error)
}

// resolveProductionEnv is what the core takes from its shell. The op's writes
// are the fetcher's: the core itself writes nothing, so it has no writer.
type resolveProductionEnv struct {
	t6g1Env
	Store resolveProductionStore
	Fetch t6g1MetadataFetcher
	// Items runs the apply's book pool.
	Items t6g1ItemsFunc
	// Workers is the pool size (resolveProductionAuthorsWorkers).
	Workers int
	// Hold takes the library scan stand-down for the apply.
	Hold func(ctx context.Context, reason string) (t6g1Held, error)
	// InvalidateDedupCache drops the duplicate-author cache after a fetch ran.
	InvalidateDedupCache func()
}

// resolveProductionAuthorsParallelism is the apply's book pool: network-bound,
// sized by metadata_scoring.bulk_fetch_workers.
func resolveProductionAuthorsParallelism() tasks.Parallelism {
	return tasks.Fixed(resolveProductionAuthorsWorkers(), "network-bound metadata fetches; each provider has its own token bucket, the pool only keeps them busy")
}

// resolveProductionNativeParams are the native kind's params: none. HEAD's dry_run is the run's mode
// here, so a key for it is refused, not dropped (t6g1RefuseModeKeys).
type resolveProductionNativeParams struct{}

// UnmarshalJSON refuses the keys the run's mode replaces.
func (p *resolveProductionNativeParams) UnmarshalJSON(b []byte) error {
	return t6g1RefuseModeKeys(b)
}

// resolveProductionAuthorsNative is the native kind. Preview counts the books;
// Live fetches and writes.
func (p *Plugin) resolveProductionAuthorsNative(deps t6g1Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g1Common(resolveProductionAuthorsKind, sched)
	c.Title = "Resolve production company authors"
	c.Help = strings.Replace(resolveProductionAuthorsHelp, "DRY RUN BY DEFAULT, including the scheduled run: counts the books it would re-fetch; pass dry_run=false to fetch and write.", "PREVIEW BY DEFAULT: a run started in preview mode counts the books it would re-fetch; start it in live mode to fetch and write.", 1)
	// The fetch is metafetch's apply (see autoMatchTranscribedNative for the
	// trace): book, credits, segment titles, change record (metadata_change:
	// rows, the books resource), the fetched-metadata cache (metadata_cache) and
	// the field-state snapshot (field_states). The book writes also stage the
	// ident: rows (indexes: the shared ModifyBook, CreateBook and DeleteBook
	// rows, kinds_resources.go). operations is declared for the file-work path,
	// not the apply: the organizer's undo journal writes through the gated store
	// (CreateOperationChange, DeleteOperationState).
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResAuthors)), tasks.Res("books", string(ops.ResSeries)),
		tasks.Res("books", string(ops.ResBookFiles)), tasks.Res("books", string(ops.ResOperations)), tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResFieldStates)),
		tasks.Res("books", string(ops.ResIndexes)))
	// FromZero after a restart: see the def's doc comment (resolved books leave the
	// work list; repeat provider lookups only for unresolved ones).
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.resolve-production-authors")
	c.Timeout = 2 * time.Hour
	return tasks.Task(resolveProductionAuthorsKind, tasks.TaskSpec[resolveProductionNativeParams, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, _ resolveProductionNativeParams) (struct{}, error) {
			if err := t6g1RefuseUnwired(rc, resolveProductionAuthorsKind, deps.cacheWires(false)...); err != nil {
				var zero struct{}
				return zero, err
			}
			base := t6g1NativeEnv(rc)
			items := t6g1NativeItems(rc, resolveProductionAuthorsParallelism())
			env := resolveProductionEnv{
				t6g1Env:              base,
				Items:                items,
				Hold:                 t6g1NativeHold(rc, base, items, deps.StandDownKey),
				InvalidateDedupCache: deps.InvalidateDedupCache,
				Workers:              resolveProductionAuthorsWorkers(),
			}
			if deps.NewMetadataFetcher != nil {
				env.Fetch = deps.NewMetadataFetcher(rc.Writer())
			} else {
				env.Fetch = t6g1NoFetcher{}
			}
			if deps.Stores.ResolveProduction != nil {
				env.Store = deps.Stores.ResolveProduction
			}
			return struct{}{}, resolveProductionAuthorsCore(rc.Context(), env)
		},
	})
}

// resolveProductionAuthorsCore is the body of runResolveProductionAuthors from
// the store check on; env.Live is the apply switch (dry_run=false).
func resolveProductionAuthorsCore(ctx context.Context, env resolveProductionEnv) (retErr error) {
	dryRun := !env.Live
	store := env.Store
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	if !dryRun && !env.Fetch.HasService() {
		// The apply is a metadata fetch per book. Without the service it would
		// resolve nothing and report success, which is the silent no-op this
		// def used to be.
		return fmt.Errorf("metadata fetch service not initialized")
	}
	env.Log(slog.LevelInfo, fmt.Sprintf("Starting production author resolution (dry_run=%v)", dryRun))

	authors, err := store.GetAllAuthors()
	if err != nil {
		return fmt.Errorf("failed to get authors: %w", err)
	}

	var prodAuthors []database.Author
	for _, a := range authors {
		if dedup.IsProductionCompany(a.Name) {
			prodAuthors = append(prodAuthors, a)
		}
	}

	env.Log(slog.LevelInfo, fmt.Sprintf("Found %d production company authors", len(prodAuthors)))
	total := len(prodAuthors)
	lookupFailed := 0
	prog := sdk.NewProgress(t6g1ProgressSink{fn: env.Progress}, total)
	prog.Start(fmt.Sprintf("Listing books for %d production companies", total))

	// The work list, built sequentially: production companies are few and each
	// costs one indexed read. A book credited to two production companies is
	// listed ONCE, so the apply pool below works on disjoint items and two
	// workers can never fetch-and-apply the same book row at the same time.
	var bookIDs []string
	seen := make(map[string]bool)
	listRetired := 0
	for i, author := range prodAuthors {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if env.Canceled() {
			return context.Canceled
		}
		books, err := store.GetBooksByAuthorIDWithRoleCore(author.ID)
		if err != nil {
			lookupFailed++
			env.Log(slog.LevelWarn, fmt.Sprintf("Could not list books for production company %q (id %d): %v", author.Name, author.ID, err))
			prog.StepN(i+1, fmt.Sprintf("Listed %d/%d production companies", i+1, total))
			continue
		}
		listed := 0
		for _, b := range books {
			if seen[b.ID] {
				continue
			}
			seen[b.ID] = true
			// A retired book (trashed, or merged into another book) is left out
			// of the work list: the fetch refuses it, so the dry run must not
			// promise it and the apply must not spend a provider call on it.
			// Counted once, whichever company lists it.
			if b.IsRetired() {
				listRetired++
				continue
			}
			bookIDs = append(bookIDs, b.ID)
			listed++
		}
		if dryRun {
			env.Log(slog.LevelInfo, fmt.Sprintf("Would re-fetch metadata for %d books credited to %q (id %d)",
				listed, author.Name, author.ID))
		}
		prog.StepN(i+1, fmt.Sprintf("Listed %d/%d production companies", i+1, total))
	}

	if dryRun {
		// The fetch applies as well as searches, so the dry run never calls
		// it; it counts the books instead.
		resultMsg := fmt.Sprintf("DRY RUN: would re-fetch metadata for %d books across %d production companies "+
			"(%d retired books left out); pass dry_run=false to write", len(bookIDs), total, listRetired)
		env.Log(slog.LevelInfo, resultMsg)
		prog.Done(resultMsg)
		return nil
	}
	if len(bookIDs) == 0 {
		// Nothing to fetch: finish without taking the scan stand-down, which
		// would park a running scan for no write.
		resultMsg := fmt.Sprintf("Resolved 0 books across %d production companies (no books to re-fetch, %d companies' book lists unreadable, %d retired books skipped)",
			total, lookupFailed, listRetired)
		env.Log(slog.LevelInfo, resultMsg)
		prog.Done(resultMsg)
		return nil
	}

	// Metadata is never applied during a library scan: hold the scan stand-down
	// before the first fetch (each one applies), as maintenance.metadata-refresh
	// and scheduler.metadata-upgrade do. A running scan does not make the op
	// refuse: the acquire asks it to park and waits, and the op fails only if it
	// never parks. RunItems renews the lease per book and stops before the next
	// fetch once it is lost; the hold's ctx, which every fetch runs under, is
	// cancelled then too, so an in-flight fetch stops searching and refuses its
	// write if the loss lands before its apply starts. A loss that lands during
	// the apply itself can still complete that one book's write.
	hold, sdErr := env.Hold(ctx, "maintenance.resolve-production-authors apply")
	if sdErr != nil {
		return sdErr
	}
	defer func() { retErr = hold.Finish(retErr) }()
	// The hold rebinds the context (canceled when the lease is lost) and the
	// progress/log/pool the write phase reports through.
	ctx, env.t6g1Env, env.Items = hold.Ctx, hold.Env, hold.Items

	// Counters are atomics: the fetch callback and the Label closure both run
	// inside RunItems' worker goroutines.
	var attempted, resolved, fetchFailed, retiredSkipped atomic.Int64
	// Every fetch that ran may have rewritten a book's author credit, so the
	// dedup cache is invalidated whenever one ran, including when the apply
	// stops early (cancel, Timeout, lost lease): the books fetched before the
	// stop keep their new credits.
	defer func() {
		if attempted.Load() > 0 {
			env.InvalidateDedupCache()
		}
	}()

	runErr := env.Items(ctx, len(bookIDs), t6g1ItemsOptions{
		Concurrency: env.Workers,
		Label: func(i, n int) string {
			return fmt.Sprintf("Book %d/%d (%d resolved, %d fetches failed)", i+1, n, resolved.Load(), fetchFailed.Load())
		},
	}, func(itemCtx context.Context, i int) error {
		bookID := bookIDs[i]
		if env.Canceled() {
			return context.Canceled
		}
		attempted.Add(1)
		newAuthorID, fetchErr := env.Fetch.FetchByTitle(itemCtx, bookID)
		if fetchErr != nil {
			if ctx.Err() != nil {
				// The op stopped (cancel, Timeout, lost lease), not this book.
				return context.Cause(ctx)
			}
			if errors.Is(fetchErr, metafetch.ErrBookRetired) {
				// A retired book is not fetched: a skip, not a failed fetch.
				retiredSkipped.Add(1)
				return nil
			}
			fetchFailed.Add(1)
			return nil
		}
		if newAuthorID == nil {
			return nil
		}
		if newAuthor, _ := store.GetAuthorByID(*newAuthorID); newAuthor != nil && !dedup.IsProductionCompany(newAuthor.Name) {
			resolved.Add(1)
		}
		return nil
	})

	resultMsg := fmt.Sprintf("Resolved %d books across %d production companies (%d fetches failed, %d companies' book lists unreadable, %d retired books skipped)",
		resolved.Load(), total, fetchFailed.Load(), lookupFailed, int64(listRetired)+retiredSkipped.Load())
	if runErr != nil {
		env.Log(slog.LevelWarn, fmt.Sprintf("Stopped after %d of %d books: %s: %v", attempted.Load(), len(bookIDs), resultMsg, runErr))
		return runErr
	}
	env.Log(slog.LevelInfo, resultMsg)
	prog.Done(resultMsg)
	return nil
}
