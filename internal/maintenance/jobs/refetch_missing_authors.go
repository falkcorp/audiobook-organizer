// file: internal/maintenance/jobs/refetch_missing_authors.go
// guid: a1000012-0000-0000-0000-000000000012

package jobs

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
)

func init() { maintenance.Register(&refetchMissingAuthorsJob{}) }

type refetchMissingAuthorsJob struct{}

type rma_params struct {
	DryRun bool `json:"dry_run"`
}

func (j *refetchMissingAuthorsJob) ID() string       { return "refetch-missing-authors" }
func (j *refetchMissingAuthorsJob) Name() string     { return "Refetch Missing Authors" }
func (j *refetchMissingAuthorsJob) Category() string { return "library" }
func (j *refetchMissingAuthorsJob) Description() string {
	return "Re-reads author info from file tags (album_artist > artist > composer) for books where the author field is empty."
}
func (j *refetchMissingAuthorsJob) DefaultParams() any { return &rma_params{DryRun: true} }
func (j *refetchMissingAuthorsJob) CanResume() bool    { return true }

func (j *refetchMissingAuthorsJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	opID := maintenance.OperationIDFromCtx(ctx)

	var linker tagAuthorStore // resolved at the first book that is written

	// Load all books without an author. Core-typed: the filter/lookup below
	// only needs AuthorID/ID/Title/FilePath, all Core-safe fields; the actual
	// writeback hydrates a full row (see below) so it never wipes Author/Series.
	allBooks, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("GetAllBooksCore: %w", err)
	}

	// Filter to only books with no author.
	var books []database.BookCore
	for i := range allBooks {
		if allBooks[i].AuthorID == nil {
			books = append(books, allBooks[i])
		}
	}

	slog.Info("refetch-missing-authors / books have no author", "opID", opID, "books_count", len(books), "allBooks_count", len(allBooks))

	// Load all book files upfront to avoid N+1 queries.
	allFiles, err := store.GetAllBookFilesCore()
	if err != nil {
		return fmt.Errorf("GetAllBookFilesCore: %w", err)
	}
	filesByBook := make(map[string][]database.BookFileCore, len(allFiles))
	for i := range allFiles {
		f := &allFiles[i]
		filesByBook[f.BookID] = append(filesByBook[f.BookID], *f)
	}

	reporter.SetTotal(len(books))

	// Filename-only test (which of this book's files is its audio), so it
	// follows supported_extensions rather than a private 6-entry list.
	audioExts := config.SupportedExtensionSet()

	filled := 0
	skipped := 0
	errors := 0
	lockHeld := 0

	for i := range books {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		b := &books[i]
		reporter.Increment()

		if i%100 == 0 && i > 0 {
			slog.Info("refetch-missing-authors progress / (filled, skipped, errors)", "opID", opID, "i", i, "books_count", len(books), "filled", filled, "skipped", skipped, "errors", errors)
		}

		if lockErr := booklock.Do(ctx, []string{b.ID}, func() error {
			// Pick the first audio file for this book.
			var audioPath string
			for _, f := range filesByBook[b.ID] {
				if f.FilePath == "" || f.Missing {
					continue
				}
				if audioExts[strings.ToLower(fileExt(f.FilePath))] {
					audioPath = f.FilePath
					break
				}
			}

			// Fall back to the book's own FilePath if no book_files row was found.
			if audioPath == "" && b.FilePath != "" && audioExts[strings.ToLower(fileExt(b.FilePath))] {
				audioPath = b.FilePath
			}

			if audioPath == "" {
				slog.Warn("no audio file for book (), skipping", "bookID", b.ID, "bookTitle", b.Title)
				skipped++
				return nil
			}

			// Read tags from disk using taglib.
			// Tag priority: ALBUMARTIST > ARTIST > COMPOSER (composer = narrator in audiobooks).
			tags, readErr := metadata.ReadRawTags(audioPath)
			if readErr != nil {
				slog.Error("failed to read tags for", "audioPath", audioPath, "readErr", readErr)
				errors++
				return nil
			}

			getRaw := func(keys ...string) string {
				for _, k := range keys {
					if vs, ok := tags[strings.ToUpper(k)]; ok {
						for _, v := range vs {
							v = strings.TrimSpace(v)
							if v != "" {
								return v
							}
						}
					}
				}
				return ""
			}

			// ALBUMARTIST is the author (owner decision 2026-09-14). There is no
			// guard for an ALBUMARTIST that holds the narrator: only da064ef4c
			// wrote that, and its fix c81b39801 shipped in the same push, while a
			// guard drops the real author of a book its author narrates.
			authorName := getRaw("ALBUMARTIST", "ALBUM_ARTIST", "ALBUM ARTIST")
			if authorName == "" {
				authorName = getRaw("ARTIST")
			}
			if authorName == "" {
				authorName = getRaw("COMPOSER")
			}

			if authorName == "" {
				slog.Warn("no author found in tags for book ()", "bookID", b.ID, "bookTitle", b.Title)
				skipped++
				return nil
			}
			// A junk tag ("read by narrator", "Track01", "14 BBY") is no author,
			// the same as an empty one. Gated before the lookup so an existing
			// junk row is not linked either.
			cleaned, why := personname.PrepareAuthorNameForCreation(authorName)
			if why != "" {
				logger.New("refetch-missing-authors").Warn("book %s: tag author %q is not a plausible name (%s); leaving it authorless",
					b.ID, logger.SanitizeLogValue(authorName), why)
				skipped++
				return nil
			}
			authorName = cleaned

			if dryRun {
				slog.Info("[dry] would set author for book", "authorName", authorName, "bookID", b.ID, "bookTitle", b.Title)
				filled++
				return nil
			}

			// The primary author and the co-author credits are written in ONE commit
			// (linkTagAuthors), so a store that cannot make it is refused here, once,
			// before the first resolve could create an author row for a book that
			// then fails, and not after hours of per-book failures. A preview and a
			// run with nothing to write never reach this and need no capability.
			if linker == nil {
				var cerr error
				if linker, cerr = tagAuthorStoreFor(store); cerr != nil {
					return cerr
				}
			}
			switch outcome, lerr := linkTagAuthors(linker, b.ID, authorName); outcome {
			case "gone":
				skipped++
				return nil
			case tagAuthorsCombined:
				logger.New("refetch-missing-authors").Warn("book %s: tag author %q joins existing authors the splitter will not split; leaving it authorless",
					b.ID, logger.SanitizeLogValue(authorName))
				skipped++
				return nil
			case tagAuthorsHeld:
				logger.New("refetch-missing-authors").Warn("book %s: author is locked by the user; leaving it authorless", b.ID)
				lockHeld++
				return nil
			case tagAuthorsFailed:
				slog.Error("failed to set author for book", "authorName", authorName, "bookID", b.ID, "err", lerr)
				errors++
				return nil
			}

			slog.Info("refetch-missing-authors set author on book", "opID", opID, "authorName", authorName, "bookID", b.ID, "bookTitle", b.Title)
			filled++
			return nil
		}); lockErr != nil {
			return lockErr
		}

	}

	summary := fmt.Sprintf("refetch-missing-authors complete: total=%d filled=%d skipped=%d lockHeld=%d errors=%d dryRun=%v",
		len(books), filled, skipped, lockHeld, errors, dryRun)
	slog.Info(summary)
	slog.Info("", "opID", opID, "summary", summary)
	return nil
}

// Outcomes of linkTagAuthors.
const (
	tagAuthorsLinked   = "linked"
	tagAuthorsCombined = "combined"
	tagAuthorsFailed   = "failed"
	// tagAuthorsHeld: the user locked the book's author, so none was linked.
	tagAuthorsHeld = "held"
)

// tagAuthorStore is what linkTagAuthors reads and writes. The one write it
// makes to a book is ModifyBookCredits, which commits the row and the credit
// lists together; the author rows it may create go through authorcredit.Store.
type tagAuthorStore interface {
	authorcredit.Store
	database.MetadataFieldStateReader
	database.BookCreditsRowModifier
}

// tagAuthorWriter is a job's store plus the credits commit it may or may not
// offer (maintenance.JobStore does not list ModifyBookCredits).
type tagAuthorWriter struct {
	authorcredit.Store
	database.MetadataFieldStateReader
	database.BookCreditsRowModifier
}

// tagAuthorStoreFor adapts a job's store for linkTagAuthors, or refuses with
// database.ErrBookCreditsUnsupported when neither the store nor anything in its
// decorator chain can write a book's row and credits as one commit. There is no
// two-write fallback: that fallback is the window this exists to close.
func tagAuthorStoreFor(store maintenance.JobStore) (tagAuthorStore, error) {
	m, ok := database.AsCapability[database.BookCreditsModifier](store)
	if !ok {
		return nil, fmt.Errorf("refetch-missing-authors: %w: store is %T", database.ErrBookCreditsUnsupported, store)
	}
	return tagAuthorWriter{Store: store, MetadataFieldStateReader: store, BookCreditsRowModifier: m}, nil
}

// linkTagAuthors finds or creates the author records a tag names and links
// them to the book. A tag naming several people is split only into authors
// that already exist (authorcredit.Resolve); otherwise the whole tag is looked
// up and created when missing, as before. A combined tag whose pieces are all
// different existing authors is no author (tagAuthorsCombined).
//
// The primary and the co-author credits are ONE commit
// (database.ModifyBookCreditsRespectingLocks): it re-reads the full row and the
// credit lists under the book's write lock and sets only AuthorID, Author and the
// credit list, so a column another writer commits while the tags were being read
// from disk is not reverted (audit A1#15). "Still has no author" is decided on
// the fresh row: one filled meanwhile is kept, and then no co-author is added
// either. A failure or crash leaves the book exactly as it was, authorless with
// no credits, so a rerun finds it again; with two commits a book could be left
// with a primary and no co-authors, which no later run repairs because it no
// longer looks authorless.
//
// A book whose author the user locked is tagAuthorsHeld and is left authorless.
// The lock is read BEFORE the resolve, because the resolve can create author
// rows and a refused link would leave them behind; the same lock is read again
// inside the commit, which is the check that decides, since the first read is
// only advisory. A lock read that fails is tagAuthorsFailed with nothing written.
//
// KNOWN RESIDUAL: the resolve can still create one author row (authorcredit's
// MintAuthor, its step 5) before the commit. If the commit is then held by a lock
// saved after the advisory read, skipped because the book got an author
// meanwhile, or fails, that row stays, credited to nothing. Deleting it is not
// safe with the store's primitives: DeleteAuthor removes credits and repoints
// books, so it could strip a credit a concurrent writer gave the same row. Closing
// it needs a store primitive that deletes an author only while nothing references
// it; see TODO.md.
func linkTagAuthors(store tagAuthorStore, bookID, authorName string) (string, error) {
	locks, lerr := database.LoadFieldLocks(store, bookID)
	if lerr != nil {
		return tagAuthorsFailed, fmt.Errorf("book %s NOT written: %w", bookID, lerr)
	}
	if locks.Locked(database.FieldKeyAuthorName) {
		return tagAuthorsHeld, nil
	}
	authors, err := authorcredit.ResolveBook(store, bookID, authorName, authorcredit.PrepareGate)
	if stderrors.Is(err, authorcredit.ErrCombinedCredit) {
		return tagAuthorsCombined, nil
	}
	if err != nil {
		return tagAuthorsFailed, err
	}
	if len(authors) == 0 {
		return tagAuthorsFailed, fmt.Errorf("no author resolved from %q", authorName)
	}
	primary := authors[0]
	retired := false
	full, held, err := database.ModifyBookCreditsRespectingLocks(store, store, bookID, func(cur *database.Book, credits *database.BookCreditsEdit) error {
		if retired = cur.IsRetired(); retired {
			return database.ErrSkipBookWrite
		}
		if cur.AuthorID != nil {
			return database.ErrSkipBookWrite
		}
		id := primary.ID
		cur.AuthorID = &id
		cur.Author = &primary
		if len(authors) > 1 {
			// Add-only: the credits are the fresh ones the commit read.
			next, changed := authorcredit.AddCredits(credits.Authors, bookID, cur.AuthorID, authors)
			if changed {
				credits.Authors = next
			}
		}
		return nil
	})
	if err != nil {
		return tagAuthorsFailed, fmt.Errorf("update book: %w", err)
	}
	if len(held) > 0 {
		return tagAuthorsHeld, nil
	}
	// Trashed or merged away since the list was read: as good as gone.
	if full == nil || retired {
		return "gone", nil
	}
	return tagAuthorsLinked, nil
}

// fileExt returns the lowercase file extension including the leading dot.
func fileExt(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '.' {
			return strings.ToLower(path[i:])
		}
		if path[i] == '/' {
			break
		}
	}
	return ""
}

// Policy: ResumeRestart. CanResume() is true and this job checkpoints nothing,
// so a resume re-runs it; ResumeRestart is what allows that to happen at all.
//
// SCOPE: this makes the declaration correct, and correct is only consulted on
// one path. resumeAfterStartup takes its candidates from ListActiveOperationsV2
// (the opv2:act: index = queued|running), and every clean shutdown writes a
// status that deletes that key -- so a job stopped by a deploy is invisible to
// the sweep whatever its policy says, and only a hard kill leaves a row it can
// act on. That gap is pre-existing, affects every v2 op, and is tracked in
// todo.d/20260823-v2-resume-sweep-is-blind-to-interrupted-rows.md. Declaring
// ResumeDrop here would additionally throw the run away on the one path that
// does work.
//
// This was ResumeDrop until 2026-08-23, on the reasoning that a dry_run:true job
// could not take ResumeRequeue because server.resumeV2Op re-enqueues with nil
// params, under which DryRun resolves to false and a preview runs for real. That
// reasoning no longer applies, on two independent grounds. First, resumeV2Op is
// unreachable for maintenance: its one caller is fed from GetInterruptedOperations
// (v1 rows) and dispatches only when opRegistry.Def(op.Type) resolves, but v1
// maintenance rows are typed "maintenance:<job>" while v2 defs are
// "maintenance.<job>", and RegisterOp rejects ids containing ":". Second, and
// decisively, ResumeRestart never requeues at all — it updates the existing row
// in place, so Params (dry_run included) is preserved by construction rather than
// reconstructed. TestResume_PreservesParamsAcrossRestartAndRequeue pins that.
//
// ResumeDrop was not a no-op choice: until the v1 op minter was retired, these
// jobs were resumed by server.resumeLegacyOp's default branch off the v1 row, so
// the declared policy never had to be correct. That branch is gone, and without
// this a job advertising CanResume() would silently never resume.
func (j *refetchMissingAuthorsJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.RestartPolicy()
}
