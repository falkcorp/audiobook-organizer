// file: internal/plugins/maintenance/book_lock_family_test.go
// guid: 3a208ce1-0ea5-4108-8d11-222e0b364ebb

package maintenance

import (
	"context"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// waitsOnlyForHeld holds book "held", starts start("held") and start("free"),
// and checks that the free run finishes while "held" is held, the held run
// does not, and the held run finishes once "held" is released.
func waitsOnlyForHeld(t *testing.T, ctx context.Context, start func(id string) <-chan error) {
	t.Helper()
	release, err := booklock.Hold(ctx, "held")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	blocked := start("held")
	select {
	case err := <-start("free"):
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("a run on an unrelated book waited for the held book")
	}
	select {
	case err := <-blocked:
		t.Fatalf("the run on the held book did not wait for it: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	release = nil
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the run on the held book did not resume after the release")
	}
}

// Author family: author-conjunction-repair's merge holds the books its author
// is credited on, and only those.
func TestAuthorConjunctionRepairWaitsOnlyForItsBooks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waitsOnlyForHeld(t, ctx, func(id string) <-chan error {
		authors := []database.Author{
			{ID: 1, Name: "Dick Grayson"},
			{ID: 2, Name: "& Selina Kyle"},
			{ID: 3, Name: "Selina Kyle"},
		}
		primary := 1
		w := &conjRepairWrites{}
		p := newConjRepairPlugin(authors,
			map[int][]database.BookCore{2: {{ID: id, AuthorID: &primary}}},
			map[string][]database.BookAuthor{id: {
				{BookID: id, AuthorID: 1, Role: "author", Position: 0},
				{BookID: id, AuthorID: 2, Role: "author", Position: 1},
			}}, w)
		done := make(chan error, 1)
		go func() {
			err := p.runAuthorConjunctionRepair(ctx, conjRepairParams(false), &opIDReporter{id: "op-" + id})
			if err == nil && len(w.deletedAuthors) != 1 {
				t.Errorf("%s: deleted authors = %v, want the stranded one", id, w.deletedAuthors)
			}
			done <- err
		}()
		return done
	})
}

// File/tag family: tag-backfill writes a book's rows with that book held. The
// tag extractor is process-wide, so the two runs are made one after the other:
// a book that is not held is written while another is, and a held book's run
// waits until it is released.
func TestTagBackfillWaitsOnlyForItsBook(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := booklock.Hold(ctx, "held")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	free := newTagFixture(t, []database.BookFile{{ID: "one", BookID: "free", TrackNumber: 1}},
		map[string]metadata.Metadata{"one.mp3": tagMeta(3, 12, 0, 0)})
	if _, err := free.runErr(ctx, tagBackfillParams{DryRun: new(false)}); err != nil {
		t.Fatal(err)
	}
	if !free.writtenIDs()["one"] {
		t.Fatal("the unrelated book was not written while another was held")
	}

	held := newTagFixture(t, []database.BookFile{{ID: "two", BookID: "held", TrackNumber: 1}},
		map[string]metadata.Metadata{"two.mp3": tagMeta(4, 12, 0, 0)})
	done := make(chan error, 1)
	go func() {
		_, err := held.runErr(ctx, tagBackfillParams{DryRun: new(false)})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("tag-backfill wrote a held book: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if len(held.writtenIDs()) != 0 {
		t.Fatal("tag-backfill wrote the held book's rows before it was released")
	}
	release()
	release = nil
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("tag-backfill did not resume after the release")
	}
	if !held.writtenIDs()["two"] {
		t.Error("the held book was not written after its release")
	}
}

// File/tag family: the intro writes (transcribe-book-intros, transcribe-file-
// intros), extract-wav-clips' hash write-back and duration-backfill's
// unknown-rows writes hold the one book they write.
func TestIntroAndClipWritesWaitOnlyForTheirBook(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &database.MockStore{
		UpdateBookFunc: func(_ string, b *database.Book) (*database.Book, error) { return b, nil },
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			return &database.Book{ID: id}, nil
		},
		GetBookFilesFunc: func(bookID string) ([]database.BookFile, error) {
			return []database.BookFile{{ID: bookID + "-f", BookID: bookID, FilePath: "/lib/" + bookID + ".mp3"}}, nil
		},
		SetBookFileHashFunc: func(string, string) error { return nil },
		ModifyBookFileDeferAggregatesFunc: func(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
			f := &database.BookFile{ID: fileID, BookID: bookID}
			return f, fn(f)
		},
		ModifyBookFileReportingRecomputeFunc: func(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
			f := &database.BookFile{ID: fileID, BookID: bookID}
			return f, fn(f)
		},
	}
	t.Run("ModifyBook", func(t *testing.T) {
		w := heldBookModifier{ctx: ctx, w: store}
		waitsOnlyForHeld(t, ctx, func(id string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := w.ModifyBook(id, func(b *database.Book) error { return nil })
				done <- err
			}()
			return done
		})
	})
	unknownRows := heldUnknownRowsWriter{ctx: ctx, w: store}
	noop := func(*database.BookFile) error { return nil }
	t.Run("unknown-rows deferred write", func(t *testing.T) {
		waitsOnlyForHeld(t, ctx, func(id string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := unknownRows.ModifyBookFileDeferAggregates(id, id+"-f", noop)
				done <- err
			}()
			return done
		})
	})
	t.Run("unknown-rows closing write", func(t *testing.T) {
		waitsOnlyForHeld(t, ctx, func(id string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := unknownRows.ModifyBookFileReportingRecompute(id, id+"-f", noop)
				done <- err
			}()
			return done
		})
	})
	t.Run("SetBookFileHash", func(t *testing.T) {
		waitsOnlyForHeld(t, ctx, func(id string) <-chan error {
			w := heldFileHashSetter{ctx: ctx, bookID: id, path: "/lib/" + id + ".mp3", files: store, w: store}
			done := make(chan error, 1)
			go func() { done <- w.SetBookFileHash(id+"-f", "abc") }()
			return done
		})
	})
}
