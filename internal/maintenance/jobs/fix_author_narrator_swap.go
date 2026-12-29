// file: internal/maintenance/jobs/fix_author_narrator_swap.go
// guid: a1000003-0000-0000-0000-000000000003

package jobs

import (
	"context"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"log/slog"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

func init() { maintenance.Register(&fixAuthorNarratorSwapJob{}) }

type fixAuthorNarratorSwapJob struct{}

func (j *fixAuthorNarratorSwapJob) ID() string       { return "fix-author-narrator-swap" }
func (j *fixAuthorNarratorSwapJob) Name() string     { return "Fix Author/Narrator Swap" }
func (j *fixAuthorNarratorSwapJob) Category() string { return "library" }
func (j *fixAuthorNarratorSwapJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: true}
}
func (j *fixAuthorNarratorSwapJob) Description() string {
	return "Fix books where author and narrator fields are swapped"
}
func (j *fixAuthorNarratorSwapJob) CanResume() bool { return false }

func (j *fixAuthorNarratorSwapJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	const batchSize = 500
	offset := 0
	var found, applied, lockHeld, gone int

	for {
		batch, err := store.GetAllBooksCore(batchSize, offset)
		if err != nil {
			return fmt.Errorf("failed to list books: %w", err)
		}
		if len(batch) == 0 {
			break
		}

		reporter.SetTotal(offset + len(batch))

		for i := range batch {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}

			book := &batch[i]
			if book.AuthorID == nil || book.Narrator == nil || *book.Narrator == "" {
				reporter.Increment()
				continue
			}

			author, aErr := store.GetAuthorByID(*book.AuthorID)
			if aErr != nil || author == nil {
				reporter.Increment()
				continue
			}

			if !strings.EqualFold(author.Name, *book.Narrator) {
				reporter.Increment()
				continue
			}

			found++
			msg := fmt.Sprintf("Author/narrator swap detected: %s = %s", author.Name, *book.Narrator)
			reporter.Log("warn", msg, nil)
			if !dryRun {
				// Clear only AuthorID, under the book's write lock
				// (ModifyBook), so a column another writer commits between
				// the listing read and this write is not reverted (audit
				// A1#15). The decision is re-made on the fresh row: a book
				// whose author was already cleared or changed meanwhile is
				// left alone. A book whose user locked the author is left
				// alone too: the lock is read under the same hold, and an
				// unreadable lock writes nothing (the error is logged below).
				release, lockErr := booklock.Hold(ctx, book.ID)
				if lockErr != nil {
					return lockErr
				}

				live := &database.LiveBooks{BookModifier: store}
				written, held, updateErr := database.ModifyBookRespectingLocks(live, store, book.ID, func(current *database.Book) error {
					if current.Narrator == nil || !strings.EqualFold(author.Name, *current.Narrator) || current.AuthorID == nil || *current.AuthorID != *book.AuthorID {
						return database.ErrSkipBookWrite
					}
					current.AuthorID = nil
					return nil
				})
				release()
				switch {
				case len(held) > 0:
					lockHeld++
					reporter.Log("warn", fmt.Sprintf("Author left in place, field locked by user (%s): %s", strings.Join(held, ", "), book.ID), nil)
				case updateErr != nil:
					errMsg := updateErr.Error()
					slog.Error("Failed to update book", "book", book.ID, "updateErr", updateErr)
					reporter.Log("error", "Failed to update book after swap fix: "+book.ID, &errMsg)
				case written == nil || live.Retired:
					gone++
				default:
					applied++
				}
			}
			reporter.Increment()
		}

		if len(batch) < batchSize {
			break
		}
		offset += batchSize
	}

	slog.Info("Done found applied lockHeld dryRun", "found", found, "gone", gone, "applied", applied, "lockHeld", lockHeld, "dryRun", dryRun)
	return nil
}

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *fixAuthorNarratorSwapJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
