// file: internal/repairs/writer_declared_test.go
// guid: 2e8a5d17-c4f9-4b03-9e61-7a3d0b4c8f25

package repairs

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// declaredFixture is a Writer with every surface wired over one Pebble store,
// so a write method that got past its refusal check would really write.
func declaredFixture(t *testing.T) (*Writer, *database.PebbleStore, string) {
	t.Helper()
	st := newUSStore(t)
	b, err := st.CreateBook(&database.Book{Title: "Declared", FilePath: "/lib/declared"})
	require.NoError(t, err)
	w := NewWriter(st, st, "fx", "bulk_update", "repairs-").
		WithJournal(st, st, "op-declared").WithCredits(st).WithFieldStates(st).WithTags(st).WithUserState(st)
	return w, st, b.ID
}

// writeCalls calls each write method of the Writer that writes something
// beyond its books. A callback the method would run on a write fails the test:
// a refused method must not reach it.
func writeCalls(t *testing.T, w *Writer, book string) map[string]func() error {
	never := func() error { t.Error("a refused write ran its write"); return nil }
	loc := database.BookFileLocation{}
	next := finishedSnap("u1", book, false)
	return map[string]func() error{
		"Journal": func() error { return w.Journal(book, "metadata_update", "title", "a", "b") },
		"Step":    func() error { return w.Step(book, "metadata_update", "title", "a", "b", never) },
		"JournalStep": func() error {
			return w.JournalStep(book, UndoEntry{ChangeType: "metadata_update", Field: "title"}, never)
		},
		"JournalSteps": func() error {
			return w.JournalSteps([]BookStep{{BookID: book, Entry: UndoEntry{ChangeType: "metadata_update", Field: "title"}}},
				func() ([]bool, error) { return nil, never() })
		},
		"RecordChange":     func() error { return w.RecordChange(book, UndoEntry{ChangeType: "metadata_update", Field: "title"}) },
		"SupersedeChanges": func() error { return w.SupersedeChanges("op-other", []string{"c1"}) },
		"RepointBookFile":  func() error { return w.RepointBookFile(book, "f1", loc, loc) },
		"SetTrackNumber":   func() error { return w.SetTrackNumber(book, "f1", 1, 2) },
		"SetFileTitle":     func() error { return w.SetFileTitle(book, "f1", "a", "b") },
		"SetFileHash": func() error {
			return w.SetFileHash(book, &database.BookFile{ID: "f1", FileHash: "a"}, "b", 1)
		},
		"ClearBookFileITunesPath": func() error { return w.ClearBookFileITunesPath(book, "f1", "/old") },
		"ClearBookITunesPath":     func() error { return w.ClearBookITunesPath(book, "/old") },
		"MoveBookFiles":           func() error { return w.MoveBookFiles([]string{"f1"}, book, book+"-other") },
		"RetireVersion": func() error {
			return w.RetireVersion(RetireSpec{Shell: book + "-shell", Holder: book, VersionID: "rv1"})
		},
		"RehomeRetiredVersion": func() error { return w.RehomeRetiredVersion("rv1", book) },
		"ModifyCredits": func() error {
			_, err := w.ModifyCredits(book, func([]database.BookAuthor) ([]database.BookAuthor, UndoEntry, error) {
				return nil, UndoEntry{}, never()
			})
			return err
		},
		"ModifyBookAndCredits": func() error {
			_, err := w.ModifyBookAndCredits(book, func(*database.Book, *database.BookCreditsEdit) (UndoEntry, error) {
				return UndoEntry{}, never()
			})
			return err
		},
		"LockFields": func() error { return w.LockFields(book, database.FieldKeySeriesName) },
		"SetUserState": func() error {
			return w.SetUserState(context.Background(), "u1", book, undo.UserStateSnapshot{}, next)
		},
		"AddBookTag": func() error { _, err := w.AddBookTag(book, "franchise:x", "fx"); return err },
	}
}

// A fixer that declared none of a write method's resources is refused at that
// method, for every write method that writes beyond its books: the error is
// ErrUndeclaredWrite, nothing is journaled and nothing is written. Modify,
// which writes only the book, is not refused.
func TestWriter_RefusesAWriteItsFixerDidNotDeclare(t *testing.T) {
	w, st, book := declaredFixture(t)
	w.declare(nil)
	calls := writeCalls(t, w, book)
	for m := range writerMethodStores {
		if declaredOf(nil).allows(m) {
			continue
		}
		call, ok := calls[m]
		require.True(t, ok, "no call of %s here: add one", m)
		err := call()
		require.ErrorIs(t, err, ErrUndeclaredWrite, "%s", m)
	}
	require.Zero(t, w.Writes(), "nothing was written")
	require.Zero(t, w.Journaled(), "nothing was journaled")
	rows, err := st.GetOperationChanges("op-declared")
	require.NoError(t, err)
	require.Empty(t, rows, "no journal row was written")
	tags, err := st.GetBookTagsDetailed(book)
	require.NoError(t, err)
	require.Empty(t, tags)
	us, err := st.GetUserBookState("u1", book)
	require.NoError(t, err)
	require.Nil(t, us)

	_, err = w.Modify(book, func(b *database.Book) error { b.Title = "Still allowed"; return nil })
	require.NoError(t, err, "Modify writes only the book, which every fixer declares per item")
}

// The refusal is per resource: a fixer that declared the journal but not the
// credits journals, and is still refused the credit write; once it declares
// the credits, the same call gets past the check.
func TestWriter_DeclarationCoversExactlyItsResources(t *testing.T) {
	w, st, book := declaredFixture(t)
	w.declare([]bookres.Resource{bookres.Operations})
	require.NoError(t, w.Journal(book, "metadata_update", "title", "a", "b"))
	_, err := w.ModifyCredits(book, func(cur []database.BookAuthor) ([]database.BookAuthor, UndoEntry, error) {
		t.Error("an undeclared credit write ran")
		return cur, UndoEntry{}, nil
	})
	require.ErrorIs(t, err, ErrUndeclaredWrite)
	require.ErrorContains(t, err, string(bookres.Authors))
	err = w.LockFields(book, database.FieldKeySeriesName)
	require.ErrorIs(t, err, ErrUndeclaredWrite, "LockFields also writes field_states and user_state")

	w.declare([]bookres.Resource{bookres.Operations, bookres.Authors})
	ran := false
	_, err = w.ModifyCredits(book, func(cur []database.BookAuthor) ([]database.BookAuthor, UndoEntry, error) {
		ran = true
		return cur, UndoEntry{}, errors.New("stop here")
	})
	require.True(t, ran, "a declared credit write gets past the check")
	require.NotErrorIs(t, err, ErrUndeclaredWrite)

	rows, err := st.GetOperationChanges("op-declared")
	require.NoError(t, err)
	require.Len(t, rows, 1, "only the declared Journal wrote")
}

// A Writer never declared (the metafetch backfills', the version-group
// repair's) is not limited.
func TestWriter_UndeclaredWriterIsNotLimited(t *testing.T) {
	w, _, book := declaredFixture(t)
	require.NoError(t, w.Journal(book, "metadata_update", "title", "a", "b"))
	require.Equal(t, 1, w.Journaled())
}

// The native run declares the fixer's Writes on the run's Writer before the
// first Apply, whatever built the Writer, so a fixer's undeclared write is
// refused in a real run.
func TestRepairsKinds_RunWriterRefusesAnUndeclaredWrite(t *testing.T) {
	s := newMemStore()
	seed(s)
	kt := newKit(t, s, &trimFixer{s: s})
	rc, _ := liveRC(context.Background(), kt.kind())
	rs, err := kt.k.runState(rc)
	require.NoError(t, err)
	err = rs.writer.Journal("b1", "metadata_update", "title", "a", "b")
	require.ErrorIs(t, err, ErrUndeclaredWrite, "trimFixer declares nothing beyond its books")
}
