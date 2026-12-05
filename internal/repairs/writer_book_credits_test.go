// file: internal/repairs/writer_book_credits_test.go
// version: 1.0.0
// guid: 7c1e5d3a-92b4-4f08-a6d1-3e8b0f2c5a97
// last-edited: 2026-12-04

package repairs

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// rowCreditFake is a creditFake that can also commit a book row with both credit
// lists in one step (BookCreditsRowStore), over a memStore's book rows. It
// commits only when the callback returns nil, as the real store does, and logs
// "commit:<id>" so a test can prove the journal row came before it.
type rowCreditFake struct {
	*creditFake
	s *memStore
	// narrators are the narrator junction rows by book.
	narrators map[string][]database.BookNarrator
}

func (f *rowCreditFake) ModifyBookCredits(id string, fn func(*database.Book, *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	f.s.mu.Lock()
	b, ok := f.s.books[id]
	f.s.mu.Unlock()
	if !ok {
		return nil, database.BookCreditsEdit{}, nil
	}
	cp := *b
	f.mu.Lock()
	read := database.BookCreditsEdit{Authors: append([]database.BookAuthor(nil), f.credits[id]...),
		Narrators: append([]database.BookNarrator(nil), f.narrators[id]...)}
	f.mu.Unlock()
	edit := database.BookCreditsEdit{Authors: append([]database.BookAuthor(nil), read.Authors...),
		Narrators: append([]database.BookNarrator(nil), read.Narrators...)}
	if err := fn(&cp, &edit); err != nil {
		if errors.Is(err, database.ErrSkipBookWrite) {
			return &cp, read, nil
		}
		return nil, database.BookCreditsEdit{}, err
	}
	f.s.mu.Lock()
	f.s.books[id] = &cp
	f.s.mu.Unlock()
	f.mu.Lock()
	f.credits[id] = edit.Authors
	f.narrators[id] = edit.Narrators
	f.order = append(f.order, "commit:"+id)
	f.mu.Unlock()
	out := cp
	return &out, edit, nil
}

func rowWriter(s *memStore, f *rowCreditFake) *Writer {
	return NewWriter(s, s, "junk", "bulk_update", "rp-").WithJournal(nil, f, "op-1").WithCredits(f)
}

func newRowFixture() (*memStore, *rowCreditFake) {
	s := newMemStore()
	s.add("b1", "The Long Halloween", "/lib/t.m4b", nil)
	f := &rowCreditFake{
		creditFake: &creditFake{credits: map[string][]database.BookAuthor{"b1": {{BookID: "b1", AuthorID: 7, Role: "author"}}}},
		s:          s, narrators: map[string][]database.BookNarrator{}}
	return s, f
}

// ModifyBookAndCredits: fn is handed the row and both lists as they stand, the
// undo row it returns is journaled BEFORE the one commit, row and lists land
// together, and the row's tracked fields get history marked apply_op_journaled
// (undo-last-apply must refuse a batch whose lists live only in the op journal).
func TestWriter_ModifyBookAndCredits_JournalsFirstThenOneCommit(t *testing.T) {
	s, f := newRowFixture()
	w := rowWriter(s, f)
	id := 9
	fields, err := w.ModifyBookAndCredits("b1", func(b *database.Book, c *database.BookCreditsEdit) (UndoEntry, error) {
		require.Len(t, c.Authors, 1, "fn sees the junction the commit replaces")
		require.Nil(t, b.AuthorID)
		b.AuthorID = &id
		c.Authors = []database.BookAuthor{{BookID: "b1", AuthorID: 9, Role: "author"}}
		c.Narrators = []database.BookNarrator{{BookID: "b1", NarratorID: 3, Role: "narrator"}}
		return UndoEntry{ChangeType: undo.ChangeTypeJunkAuthorCredits, Field: "book_authors", Old: "old", New: "new"}, nil
	})
	require.NoError(t, err)
	require.Contains(t, fields, "author_id")
	require.Equal(t, []string{"journal:b1", "commit:b1"}, f.order, "the undo row is journaled first, then one commit")
	got, _ := s.GetBookByID("b1")
	require.Equal(t, 9, *got.AuthorID)
	require.Equal(t, 9, f.credits["b1"][0].AuthorID)
	require.Equal(t, 3, f.narrators["b1"][0].NarratorID)
	require.Equal(t, 1, w.Writes())
	require.Equal(t, 1, w.Journaled())
	marker := ""
	for _, h := range s.history {
		if h.Field == "apply" {
			marker = h.ChangeType
		}
	}
	require.Equal(t, ChangeTypeApplyOpJournaled, marker)
}

func TestWriter_ModifyBookAndCredits_SkipRefusalAndJournalFailureWriteNothing(t *testing.T) {
	s, f := newRowFixture()
	w := rowWriter(s, f)
	fields, err := w.ModifyBookAndCredits("b1", func(*database.Book, *database.BookCreditsEdit) (UndoEntry, error) {
		return UndoEntry{}, database.ErrSkipBookWrite
	})
	require.NoError(t, err)
	require.Nil(t, fields)
	_, err = w.ModifyBookAndCredits("b1", func(*database.Book, *database.BookCreditsEdit) (UndoEntry, error) {
		return UndoEntry{}, ErrChangedSincePlan
	})
	require.ErrorIs(t, err, ErrChangedSincePlan)
	require.Empty(t, f.journal)
	require.Empty(t, f.order)
	require.Zero(t, w.Writes())

	f.failJournl = true
	id := 9
	_, err = w.ModifyBookAndCredits("b1", func(b *database.Book, c *database.BookCreditsEdit) (UndoEntry, error) {
		b.AuthorID = &id
		c.Authors = nil
		return UndoEntry{ChangeType: undo.ChangeTypeJunkAuthorCredits, Field: "book_authors"}, nil
	})
	require.ErrorIs(t, err, ErrNotJournaled)
	got, _ := s.GetBookByID("b1")
	require.Nil(t, got.AuthorID, "no journal row, no commit: the row is untouched")
	require.Len(t, f.credits["b1"], 1, "and so are the lists")
	require.Empty(t, f.order)
}

// A writer whose store cannot make the one commit refuses, with the sentinel the
// carry's callers test for; it never falls back to two writes.
func TestWriter_ModifyBookAndCredits_RefusedWithoutTheCapabilityOrWhenRestricted(t *testing.T) {
	s, _ := newRowFixture()
	plain := &creditFake{credits: map[string][]database.BookAuthor{}}
	w := NewWriter(s, s, "junk", "bulk_update", "rp-").WithJournal(nil, plain, "op-1").WithCredits(plain)
	called := false
	_, err := w.ModifyBookAndCredits("b1", func(*database.Book, *database.BookCreditsEdit) (UndoEntry, error) {
		called = true
		return UndoEntry{}, nil
	})
	require.ErrorIs(t, err, database.ErrBookCreditsUnsupported)
	require.False(t, called)

	_, f := newRowFixture()
	tw := rowWriter(s, f)
	tw.restrictToTags()
	_, err = tw.ModifyBookAndCredits("b1", func(*database.Book, *database.BookCreditsEdit) (UndoEntry, error) {
		called = true
		return UndoEntry{}, nil
	})
	require.ErrorIs(t, err, ErrTagsOnlyWriter)
	require.False(t, called)
}

// An undo row of a type undo does not classify is refused inside the callback,
// before the commit: nothing is journaled and neither the row nor the lists move.
func TestWriter_ModifyBookAndCredits_RefusesUnclassifiedChangeType(t *testing.T) {
	s, f := newRowFixture()
	w := rowWriter(s, f)
	id := 9
	_, err := w.ModifyBookAndCredits("b1", func(b *database.Book, c *database.BookCreditsEdit) (UndoEntry, error) {
		b.AuthorID = &id
		c.Authors = nil
		return UndoEntry{ChangeType: unclassifiedChangeType, Field: "book_authors", Old: "old", New: "new"}, nil
	})
	require.ErrorIs(t, err, ErrUnclassifiedChangeType)
	require.ErrorIs(t, err, ErrNotJournaled)
	got, _ := s.GetBookByID("b1")
	require.Nil(t, got.AuthorID)
	require.Len(t, f.credits["b1"], 1)
	require.Empty(t, f.journal)
	require.Zero(t, w.Writes())
}
