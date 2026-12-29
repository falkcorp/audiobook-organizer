// file: internal/books/store/rename_tags_test.go
// guid: c8bcdf0e-9a21-4b0b-99f2-3655118fd846

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRename_MarksTheLiveBooksForWriteBack(t *testing.T) {
	seed := func(t *testing.T) (s *PebbleStore, author *Author, series *Series, marked func() map[string]bool) {
		s = newRenameIfStore(t)
		author, err := s.CreateAuthor("Old Author")
		require.NoError(t, err)
		other, err := s.CreateAuthor("Someone Else")
		require.NoError(t, err)
		series, err = s.CreateSeries("Old Series", nil)
		require.NoError(t, err)
		ids := map[string]string{}
		mk := func(name string, authorID, seriesID *int, credits ...int) {
			b, err := s.CreateBook(&Book{Title: name, FilePath: "/lib/" + name + ".m4b", AuthorID: authorID, SeriesID: seriesID})
			require.NoError(t, err)
			ids[name] = b.ID
			rows := make([]BookAuthor, len(credits))
			for i, id := range credits {
				rows[i] = BookAuthor{BookID: b.ID, AuthorID: id, Role: "author", Position: i}
			}
			require.NoError(t, s.SetBookAuthors(b.ID, rows))
		}
		mk("primary", &author.ID, &series.ID, author.ID)
		mk("co-author", &other.ID, nil, other.ID, author.ID)
		mk("unrelated", &other.ID, nil, other.ID)
		mk("trashed", &author.ID, &series.ID, author.ID)
		_, err = s.ModifyBook(ids["trashed"], func(b *Book) error { b.MarkedForDeletion = new(true); return nil })
		require.NoError(t, err)
		return s, author, series, func() map[string]bool {
			out := map[string]bool{}
			for name, id := range ids {
				b, err := s.GetBookByID(id)
				require.NoError(t, err)
				if b.MetadataUpdatedAt != nil {
					out[name] = true
				}
			}
			return out
		}
	}
	authorBooks := map[string]bool{"primary": true, "co-author": true}
	seriesBooks := map[string]bool{"primary": true}

	for name, tc := range map[string]struct {
		rename func(s *PebbleStore, a *Author, ser *Series) error
		want   map[string]bool
	}{
		"author": {func(s *PebbleStore, a *Author, _ *Series) error { return s.UpdateAuthorName(a.ID, "New Author") }, authorBooks},
		"author checked": {func(s *PebbleStore, a *Author, _ *Series) error {
			return s.RenameAuthorChecked(a.ID, "New Author", func(*Author, int) error { return nil })
		}, authorBooks},
		"author, same name": {func(s *PebbleStore, a *Author, _ *Series) error { return s.UpdateAuthorName(a.ID, "Old Author") },
			map[string]bool{}},
		"series": {func(s *PebbleStore, _ *Author, ser *Series) error { return s.UpdateSeriesName(ser.ID, "New Series") }, seriesBooks},
		"series if": {func(s *PebbleStore, _ *Author, ser *Series) error {
			return s.RenameSeriesIf(ser.ID, "Old Series", "New Series")
		}, seriesBooks},
		"series if current": {func(s *PebbleStore, _ *Author, ser *Series) error {
			return s.RenameSeriesIfCurrent(ser.ID, "Old Series", "New Series")
		}, seriesBooks},
	} {
		t.Run(name, func(t *testing.T) {
			s, a, ser, marked := seed(t)
			require.NoError(t, tc.rename(s, a, ser))
			require.Equal(t, tc.want, marked())
		})
	}

	t.Run("refused", func(t *testing.T) {
		s, _, ser, marked := seed(t)
		require.ErrorIs(t, s.RenameSeriesIf(ser.ID, "Another", "New Series"), ErrRenameSeriesRenamedSince)
		require.Empty(t, marked())
	})
}
