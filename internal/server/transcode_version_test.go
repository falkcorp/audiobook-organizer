// file: internal/server/transcode_version_test.go
// guid: 2f8a6d19-7c4e-4b35-a1d0-9e3b5c7f2a68

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

func transcodeOutput(t *testing.T, root, name string) string {
	t.Helper()
	p := filepath.Join(root, "Author", name+".m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte("m4b"), 0o644))
	return p
}

func noLog(string, string) {}

// The transcode of a group's primary: the organized output takes the role
// and every other member is explicit false.
func TestRecordTranscodedVersion_OutputOfPrimaryIsCrowned(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true"})
	other := f.Book(t, vptest.Spec{ID: "other", Group: "g", Primary: "nil"})
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	nb, inPlace, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)
	require.False(t, inPlace)
	f.RequireSinglePrimary(t, "g", nb.ID)
	require.Equal(t, "false", f.Flag(t, orig))
	require.Equal(t, "false", f.Flag(t, other))
	files, err := f.S.GetBookFiles(nb.ID)
	require.NoError(t, err)
	require.Len(t, files, 1, "the output gets its own book_file row")
}

// The transcode of a non-primary member leaves the group's healthy primary
// alone: before 2026-09-24 the output was written as a second primary.
func TestRecordTranscodedVersion_OutputOfNonPrimaryKeepsIncumbent(t *testing.T) {
	f := vptest.New(t)
	inc := f.Book(t, vptest.Spec{ID: "inc", Group: "g", Primary: "true"})
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "false"})
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	nb, _, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g", inc)
	require.Equal(t, "false", f.Flag(t, nb.ID))
}

// An output that cannot be shown (the original sits outside the library, so
// the output is not organized) does not take the primary.
func TestRecordTranscodedVersion_IneligibleOutputIsNotCrowned(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true", Outside: true})
	lib := f.Book(t, vptest.Spec{ID: "lib", Group: "g", Primary: "false"})
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	nb, _, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, t.TempDir(), "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g", lib)
	require.Equal(t, "false", f.Flag(t, nb.ID))
}

// The M4B record is the original re-encoded, not a new book: it carries the
// original's date added, so it does not land on AudioBooth's Recently Added
// shelf. Its own created_at stays the transcode time.
func TestRecordTranscodedVersion_OutputKeepsTheOriginalsDateAdded(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true"})
	added := time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)
	_, err := f.S.ModifyBook(orig, func(b *database.Book) error { b.AddedAt = &added; return nil })
	require.NoError(t, err)
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	nb, inPlace, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)
	require.False(t, inPlace)
	got, err := f.S.GetBookByID(nb.ID)
	require.NoError(t, err)
	require.NotNil(t, got.AddedAt, "the M4B record inherits a date added")
	require.True(t, got.AddedAt.Equal(added), "AddedAt = %v, want the original's %v", got.AddedAt, added)
	require.True(t, got.CreatedAt.After(added), "its own created_at is the transcode time")
}

// The M4B record is the same book re-encoded, so it carries the original's
// ordered author credits, co-authors included; AuthorID alone would credit
// only the primary. The row is re-addressed to the new book id.
func TestRecordTranscodedVersion_OutputCarriesTheOriginalsOrderedAuthorCredits(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true"})
	bruce, err := f.S.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	selina, err := f.S.CreateAuthor("Selina Kyle")
	require.NoError(t, err)
	_, err = f.S.ModifyBook(orig, func(b *database.Book) error { b.AuthorID = &bruce.ID; return nil })
	require.NoError(t, err)
	require.NoError(t, f.S.SetBookAuthors(orig, []database.BookAuthor{
		{BookID: orig, AuthorID: selina.ID, Role: "co-author", Position: 1},
		{BookID: orig, AuthorID: bruce.ID, Role: "author", Position: 0},
	}))
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	nb, _, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)

	got, err := f.S.GetBookAuthors(nb.ID)
	require.NoError(t, err)
	require.Equal(t, []database.BookAuthor{
		{BookID: nb.ID, AuthorID: bruce.ID, Role: "author", Position: 0},
		{BookID: nb.ID, AuthorID: selina.ID, Role: "co-author", Position: 1},
	}, got, "the output has the original's credits in order, addressed to itself")
}

// creditsReadFails is a store whose read of the original's author credits
// fails, as a transient store error would.
type creditsReadFails struct{ *database.PebbleStore }

func (creditsReadFails) GetBookAuthors(string) ([]database.BookAuthor, error) {
	return nil, errors.New("credits read failed")
}

// A failed read of the original's credits does not fail the transcode record,
// but it is not "the original has none" either: the record is created without
// credits and a warning says so, because crediting AuthorID would credit a book
// whose original's guards may hold it, and nothing here can tell.
func TestRecordTranscodedVersion_UnreadableCreditsWarnAndCreditNobody(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true"})
	bruce, err := f.S.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	selina, err := f.S.CreateAuthor("Selina Kyle")
	require.NoError(t, err)
	_, err = f.S.ModifyBook(orig, func(b *database.Book) error { b.AuthorID = &bruce.ID; return nil })
	require.NoError(t, err)
	require.NoError(t, f.S.SetBookAuthors(orig, []database.BookAuthor{
		{BookID: orig, AuthorID: bruce.ID, Role: "author", Position: 0},
		{BookID: orig, AuthorID: selina.ID, Role: "co-author", Position: 1},
	}))
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	var warns []string
	logf := func(level, msg string) {
		if level == "warn" {
			warns = append(warns, msg)
		}
	}
	nb, _, err := recordTranscodedVersion(context.Background(), creditsReadFails{f.S}, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, logf)
	require.NoError(t, err)

	require.Len(t, warns, 1)
	require.Contains(t, warns[0], "author credits")
	require.Contains(t, warns[0], "credits read failed")
	got, err := f.S.GetBookAuthors(nb.ID)
	require.NoError(t, err)
	require.Empty(t, got, "no credit is derived from AuthorID when the original's credits could not be read")
}

// A hands-off original (the credits backfill's guards hold it, so its credit
// row is empty although AuthorID names a creditable author) gives the M4B
// record no credit either: the record is the same book, and CreateBook
// crediting AuthorID would give it one its original does not have.
func TestRecordTranscodedVersion_OriginalWithNoCreditsGivesTheOutputNone(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true"})
	bruce, err := f.S.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	_, err = f.S.ModifyBook(orig, func(b *database.Book) error { b.AuthorID = &bruce.ID; return nil })
	require.NoError(t, err)
	require.NoError(t, f.S.SetBookAuthors(orig, nil))
	got, err := f.S.GetBookAuthors(orig)
	require.NoError(t, err)
	require.Empty(t, got, "test setup: the original's credit row is empty")
	b, err := f.S.GetBookByID(orig)
	require.NoError(t, err)

	nb, _, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)

	got, err = f.S.GetBookAuthors(nb.ID)
	require.NoError(t, err)
	require.Empty(t, got, "the output must not be credited what its original is not")
}

// The M4B record is the same book: a transcode must not show a hidden one.
func TestRecordTranscodedVersion_OutputKeepsWhoMaySeeTheOriginal(t *testing.T) {
	f := vptest.New(t)
	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true"})
	yes := true
	b, err := f.S.ModifyBook(orig, func(b *database.Book) error {
		b.HiddenFromOthers, b.SharedWith = true, []string{"u1"}
		b.Explicit, b.ExplicitSetBy = &yes, database.ExplicitSetByOwner
		return nil
	})
	require.NoError(t, err)

	nb, _, err := recordTranscodedVersion(context.Background(), f.S, b, "",
		transcodeOutput(t, f.Root, "orig-out"), 128, f.Root, noLog)
	require.NoError(t, err)
	got, err := f.S.GetBookByID(nb.ID)
	require.NoError(t, err)
	require.True(t, got.HiddenFromOthers)
	require.Equal(t, &yes, got.Explicit)
	require.Equal(t, database.ExplicitSetByOwner, got.ExplicitSetBy)
	require.Equal(t, []string{"u1"}, got.SharedWith)
}
