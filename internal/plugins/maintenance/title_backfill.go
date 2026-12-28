// file: internal/plugins/maintenance/title_backfill.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/titleutil"
	"github.com/falkcorp/mediacore/tasks"
)

// pendingUpdate holds a book whose title needs stripping. book is Core (slim)
// — Title/ID are Core-safe fields, and the actual writeback in phase 2
// hydrates a full row via GetBookByID before applying newTitle, so it never
// wipes the denormalized Author/Series on Pebble.
type pendingUpdate struct {
	book     database.BookCore
	newTitle string
}

// titleBackfillHelp is the def's Description, which the native kind carries as
// its Help.
const titleBackfillHelp = "Scans all books and removes leading chapter/track markers from Book.Title (e.g. '(76/85) Tarkin' → 'Tarkin'). Default dry-run previews changes; set dryRun=false to apply."

// titleBackfillKind is rule R3's kind for the def above.
const titleBackfillKind = tasks.Kind("books.maintenance.title-backfill")

// titleBackfillStore is the reads the scan makes.
type titleBackfillStore interface {
	// CountPrimaryBooks is the O(1) counter that gives the progress bar its total.
	CountPrimaryBooks() (int, error)
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
}

// titleBackfillWriter is the one write: the title, under the book's write lock.
type titleBackfillWriter interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

// titleBackfillEnv is what the core takes from its shell.
type titleBackfillEnv struct {
	t6g7Env
	Store  titleBackfillStore
	Writer titleBackfillWriter
}

// titleBackfillNative is the native kind. Preview is the dry run HEAD's default
// was; Live writes the stripped titles.
//
// The retitle pass runs title-repair's pool, one book an item.
func (p *Plugin) titleBackfillNative(deps t6g7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g7Common(titleBackfillKind, sched)
	c.Title = "Strip chapter prefixes from book titles"
	c.Help = titleBackfillHelp
	// ModifyBook writes the whole row: books, the metadata cache stamp, the ident
	// rows and the author join (the shared row, kinds_resources.go).
	// PreviewReads: the dry run is measured to write nothing
	// (maintenance_previews_write_nothing_test.go).
	c.Effects = tasks.Writes(t6g7Res(t6WriterResources["ModifyBook"]...)...).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes)).PreviewReads()
	// FromZero after a restart: each retitle is a compare-and-write on the old title, so
	// a re-run is the same as starting the op again by hand.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.title-backfill")
	c.Timeout = 30 * time.Minute
	return tasks.Task(titleBackfillKind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			// HEAD's only params are the dry-run switches, which the run's mode decides.
			if err := t6g7RefuseModeKeys(titleBackfillKind, raw); err != nil {
				return struct{}{}, err
			}
			live := rc.Mode() == tasks.ModeLive
			env := titleBackfillEnv{t6g7Env: t6g7NativeEnv(rc)}
			if deps.Store != nil {
				env.Store = deps.Store
			}
			if live {
				w, err := t6g7NewWriter(titleBackfillKind, deps, rc)
				if err != nil {
					return struct{}{}, err
				}
				env.Writer = w
			}
			return struct{}{}, titleBackfillCore(rc.Context(), !live, env)
		},
	})
}

// titleBackfillCore is the body of runTitleBackfill.
func titleBackfillCore(ctx context.Context, dryRun bool, env titleBackfillEnv) error {
	store := env.Store
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	if dryRun {
		env.Log(slog.LevelInfo, "DRY RUN — no changes will be written")
	}

	// Phase 1: get real total upfront — O(1) counter lookup in PebbleDB.
	// Falls back to 0 (indeterminate bar) if the count isn't available.
	totalBooks, countErr := store.CountPrimaryBooks()
	if countErr != nil || totalBooks <= 0 {
		totalBooks = 0
	}
	env.Progress(0, totalBooks, "Phase 1/2: scanning titles…")

	var scanned, skipped int
	var toUpdate []pendingUpdate

	// One limit-0 call = one consistent snapshot; offset pages over the async
	// memdb can skip or repeat rows on snapshot swap (reconcile #2443).
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("GetAllBooksCore: %w", err)
	}
	for _, book := range books {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		scanned++

		cleaned := titleutil.StripChapterPrefix(book.Title)
		switch {
		case cleaned == book.Title:
			skipped++
		case cleaned == "":
			env.Log(slog.LevelWarn, fmt.Sprintf(
				"book %s: title %q stripped to empty, skipping", book.ID, book.Title))
			skipped++
		default:
			toUpdate = append(toUpdate, pendingUpdate{book: book, newTitle: cleaned})
		}
	}
	{
		// Use real total if available; fall back to scanned so bar moves.
		total := totalBooks
		if total == 0 {
			total = scanned
		}
		env.Progress(scanned, total,
			fmt.Sprintf("Phase 1/2: scanned %d/%d — %d titles to fix", scanned, total, len(toUpdate)))
	}

	// Phase 2: apply (or preview). We now know exactly how many to change,
	// so the bar switches to changed/toChange with real percentages.
	toChange := len(toUpdate)
	if toChange == 0 {
		suffix := ""
		if dryRun {
			suffix = " (dry run)"
		}
		result := fmt.Sprintf("Scanned %d books: 0 titles need updating, %d skipped%s", scanned, skipped, suffix)
		env.Log(slog.LevelInfo, result)
		env.Progress(1, 1, result)
		env.summary("no titles need updating")
		return nil
	}

	env.Progress(0, toChange,
		fmt.Sprintf("Phase 2/2: updating %d titles…", toChange))

	// One item is one book, held by its booklock for the write, so no two workers
	// touch the same row.
	var changed, changedUnder, errCount atomic.Int64
	err = env.Items(ctx, titleRepairParallelism(), toChange, t6g7ItemsOptions{
		Label: func(i, t int) string {
			return fmt.Sprintf("Phase 2/2: updated %d/%d titles", changed.Load(), t)
		},
	}, func(ctx context.Context, i int) error {
		u := toUpdate[i]
		env.Log(slog.LevelInfo, fmt.Sprintf(
			"book %s: %q → %q", u.book.ID, u.book.Title, u.newTitle))
		if dryRun {
			changed.Add(1)
			return nil
		}
		// u.book is Core (slim); retitleBook re-reads the full row and
		// writes only Title, so nothing else on the row is disturbed.
		release, err := booklock.Hold(ctx, u.book.ID)
		if err == nil {
			defer release()
			err = retitleBook(env.Writer, u.book.ID, u.book.Title, u.newTitle)
		}
		switch {
		case err == nil:
			changed.Add(1)
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errRetitleChangedUnderneath):
			changedUnder.Add(1)
			env.Log(slog.LevelInfo, fmt.Sprintf(
				"book %s: title changed underneath, not retitled: %v", u.book.ID, err))
		default:
			errCount.Add(1)
			env.Log(slog.LevelWarn, fmt.Sprintf(
				"book %s: retitle failed: %v", u.book.ID, err))
		}
		return nil
	})
	if err != nil {
		return err
	}

	suffix := ""
	if dryRun {
		suffix = " (dry run — no writes)"
	}
	result := fmt.Sprintf("Scanned %d books: %d titles updated, %d skipped, %d changed underneath, %d errors%s",
		scanned, changed.Load(), skipped, changedUnder.Load(), errCount.Load(), suffix)
	env.Log(slog.LevelInfo, result)
	env.Progress(toChange, toChange, result)

	if n := errCount.Load(); n > 0 {
		return fmt.Errorf("%d retitle errors (see op log for details)", n)
	}
	if dryRun {
		env.summary(fmt.Sprintf("%d titles would be updated", toChange))
	} else {
		env.summary(titleBackfillRunSummary(int(changed.Load()), skipped))
	}
	return nil
}

func titleBackfillRunSummary(titles, skipped int) string {
	return fmt.Sprintf("%d titles updated, %d books skipped", titles, skipped)
}
