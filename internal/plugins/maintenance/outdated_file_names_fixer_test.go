// file: internal/plugins/maintenance/outdated_file_names_fixer_test.go
// guid: e1c5216c-c4b2-4fba-86e3-fc83fe1d868f

package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

// onLibrary is a library whose files all hold the author "Bill Finger" and the
// series "Detective Comics".
type onLibrary struct {
	st    *database.PebbleStore
	fixer *outdatedNamesFixer
	root  string
	ids   map[string]string
}

type onDeps struct {
	fakeDeps
	root string
}

func (d onDeps) RootDir() string { return d.root }

func newONLibrary(t *testing.T) *onLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	l := &onLibrary{st: st, root: filepath.Join(t.TempDir(), "library"), ids: map[string]string{}}
	l.fixer = newOutdatedNamesFixer(&Plugin{deps: onDeps{fakeDeps: fakeDeps{store: st}, root: l.root}})
	written, before := time.Now().Add(-time.Hour), time.Now().Add(-2*time.Hour)

	l.book(t, l.root, "same", "Bill Finger", "Detective Comics", &before, &written)
	l.book(t, l.root, "renamed", "Bob Kane", "Batman", &before, &written)
	l.book(t, l.root, "never", "Bob Kane", "Detective Comics", nil, nil)
	l.book(t, l.root, "waiting", "Bob Kane", "Batman", &written, &before)
	l.book(t, l.root, "held", "Bob Kane", "Batman", &before, &written)
	require.NoError(t, st.AddBookTag(l.ids["held"], policy.TagNoWriteback))
	l.book(t, filepath.Dir(l.root), "outside", "Bob Kane", "Batman", nil, nil)
	l.book(t, l.root, "trashed", "Bob Kane", "Batman", &before, &written)
	_, err = st.ModifyBook(l.ids["trashed"], func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil })
	require.NoError(t, err)
	return l
}

func (l *onLibrary) book(t *testing.T, dir, name, author, series string, edited, written *time.Time) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "fixtures", "test_sample.m4b"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, name+".m4b")
	require.NoError(t, os.WriteFile(path, data, 0o644))
	for tag, v := range map[string]string{"ARTIST": "Bill Finger", "SERIES": "Detective Comics"} {
		require.NoError(t, metadata.WriteSingleTagContextVia(tagger.WithoutBackup(context.Background()), nil, path, tag, v))
	}

	a, err := l.st.GetAuthorByName(author)
	require.NoError(t, err)
	if a == nil {
		a, err = l.st.CreateAuthor(author)
		require.NoError(t, err)
	}
	s, err := l.st.CreateSeries(series, &a.ID)
	require.NoError(t, err)
	b, err := l.st.CreateBook(&database.Book{Title: name, FilePath: path, Format: "m4b", AuthorID: &a.ID, SeriesID: &s.ID})
	require.NoError(t, err)
	require.NoError(t, l.st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, Format: "m4b"}))
	_, err = l.st.ModifyBook(b.ID, func(b *database.Book) error {
		b.MetadataUpdatedAt, b.LastWrittenAt = edited, written
		return nil
	})
	require.NoError(t, err)
	l.ids[name] = b.ID
}

func (l *onLibrary) plan(t *testing.T) (*repairs.PlanResult, map[string]repairs.Row) {
	t.Helper()
	res, err := repairrun.Plan(context.Background(), l.fixer, nil, repairrun.Deps{Guard: l.st})
	require.NoError(t, err)
	byTitle := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byTitle[r.Title] = r
	}
	return res, byTitle
}

func TestOutdatedNamesFixer_ListsTheBooksWhoseFilesHoldAnotherName(t *testing.T) {
	l := newONLibrary(t)
	_, rows := l.plan(t)
	require.Len(t, rows, 4, "not the up-to-date, the already waiting or the trashed book: %v", rows)

	r := rows["renamed"]
	require.Empty(t, r.Skipped)
	require.Equal(t, onClassRenamed, r.Class)
	require.Equal(t, map[string]string{"author": "Bill Finger", "series": "Detective Comics"}, r.Current)
	require.Equal(t, map[string]string{"author": "Bob Kane", "series": "Batman"}, r.Proposed)

	require.Empty(t, rows["never"].Skipped)
	require.Equal(t, onClassNeverWritten, rows["never"].Class)
	require.Equal(t, map[string]string{"author": "Bill Finger"}, rows["never"].Current, "only what differs")
	require.Equal(t, onSkipHeld, rows["held"].Skipped)
	require.Equal(t, onSkipOutside, rows["outside"].Skipped)
}

// The author is compared with the album artist first, so the row has to show that
// one: the artist can be right already.
func TestOutdatedNamesFixer_ShowsTheNameItCompared(t *testing.T) {
	l := newONLibrary(t)
	set := func(name, tag, v string) {
		require.NoError(t, metadata.WriteSingleTagContextVia(tagger.WithoutBackup(context.Background()), nil, filepath.Join(l.root, name+".m4b"), tag, v))
	}
	set("renamed", "ARTIST", "Bob Kane")
	set("renamed", "ALBUMARTIST", "Bill Finger")

	_, rows := l.plan(t)
	require.Equal(t, "Bill Finger", rows["renamed"].Current["author"])
	require.Equal(t, "Bob Kane", rows["renamed"].Proposed["author"])
}

// Apply writes no file: it marks the chosen books, and only those.
func TestOutdatedNamesFixer_ApplyOnlyQueuesTheChosenBooks(t *testing.T) {
	l := newONLibrary(t)
	res, _ := l.plan(t)
	path := filepath.Join(l.root, "renamed.m4b")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	w := repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-on")
	out, err := repairrun.Apply(context.Background(), l.fixer, res, "plan-1", []string{l.ids["renamed"], l.ids["held"]},
		repairrun.Deps{Guard: l.st, Writer: w, OpID: "op-on"})
	require.NoError(t, err)
	require.Equal(t, 1, out.Applied, "%v", out.ByOutcome)

	waiting := func(name string) bool {
		b, err := l.st.GetBookByID(l.ids[name])
		require.NoError(t, err)
		core := b.Core()
		return onWaiting(&core)
	}
	require.True(t, waiting("renamed"))
	require.False(t, waiting("held"))
	require.False(t, waiting("never"))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)

	_, rows := l.plan(t)
	require.NotContains(t, rows, "renamed", "it is waiting for the writer now")
}

// Issue 6069: a book whose path and record name different files is listed while
// either file holds the old name.
func TestOutdatedNamesFixer_ReadsBothCopiesOfABook(t *testing.T) {
	for _, stale := range []string{"record", "path"} {
		t.Run(stale, func(t *testing.T) {
			l := newONLibrary(t)
			l.st.WaitForWarmup()
			id := l.ids["renamed"]
			recorded, second := filepath.Join(l.root, "renamed.m4b"), filepath.Join(l.root, "second.m4b")
			data, err := os.ReadFile(recorded)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(second, data, 0o644))
			_, err = l.st.ModifyBook(id, func(b *database.Book) error { b.FilePath = second; return nil })
			require.NoError(t, err)
			fresh, old := second, recorded
			if stale == "path" {
				fresh, old = recorded, second
			}
			ctx := tagger.WithoutBackup(context.Background())
			require.NoError(t, metadata.WriteSingleTagContextVia(ctx, nil, fresh, "ARTIST", "Bob Kane"))
			require.NoError(t, metadata.WriteSingleTagContextVia(ctx, nil, fresh, "SERIES", "Batman"))

			_, rows := l.plan(t)
			require.Contains(t, rows, "renamed")
			require.Contains(t, rows["renamed"].Evidence, "file read: "+old)

			require.NoError(t, metadata.WriteSingleTagContextVia(ctx, nil, old, "ARTIST", "Bob Kane"))
			require.NoError(t, metadata.WriteSingleTagContextVia(ctx, nil, old, "SERIES", "Batman"))
			_, rows = l.plan(t)
			require.NotContains(t, rows, "renamed")
		})
	}
}

// Other punctuation or spacing of the same name is not listed.
func TestOutdatedNamesFixer_SpellingIsNoOtherName(t *testing.T) {
	l := newONLibrary(t)
	l.book(t, l.root, "spelling", "Bill  Finger.", "Detective, Comics", nil, nil)
	_, rows := l.plan(t)
	require.NotContains(t, rows, "spelling")
	require.Contains(t, rows, "never")
}
