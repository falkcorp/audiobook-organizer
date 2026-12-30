// file: internal/plugins/maintenance/late_files_fixer_test.go
// guid: 75161bbb-f639-48d9-bfaf-544dd5af0478

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

// lfHost is the server's LateFileAdder over the fixture. The books of a version
// group read as 200 hours old, because the store stamps a new book with now.
type lfHost struct{ *database.PebbleStore }

func (h lfHost) GetBooksByVersionGroup(id string) ([]database.Book, error) {
	books, err := h.PebbleStore.GetBooksByVersionGroup(id)
	old := time.Now().Add(-200 * time.Hour)
	for i := range books {
		books[i].CreatedAt = &old
	}
	return books, err
}

func (h lfHost) PlanLateFiles(ctx context.Context, id string) (*organizer.LateFiles, error) {
	return organizer.NewService(h).PlanLateFiles(ctx, id)
}

func (h lfHost) AddLateFiles(ctx context.Context, id string) (int, error) {
	return organizer.NewService(h).AddLateFiles(ctx, id, logger.New("test"))
}

type lfLibrary struct {
	t                    *testing.T
	st                   *database.PebbleStore
	root, downloads      string
	hidden, listed       string
	author               int
	fixer                *lateFilesFixer
	beforeCopy, afterOne time.Time
}

func newLFLibrary(t *testing.T) *lfLibrary {
	t.Helper()
	prev := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(prev) })
	// The files hold text, so their bytes stand for their audio.
	t.Cleanup(organizer.SetLateAudioHashForTesting(func(_ context.Context, path string) (string, error) {
		body, err := os.ReadFile(path)
		return string(body), err
	}))
	l := &lfLibrary{t: t, root: t.TempDir(), downloads: t.TempDir(), hidden: "organized_source", listed: "organized"}
	libroot.SetForTest(t, l.root)
	config.ReplaceForTest(config.Config{
		FolderNamingPattern: "{author}/{title}", FileNamingPattern: "{title} - {track:02d}",
		OrganizationStrategy: "copy", SupportedExtensions: []string{".mp3"},
	})
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	st.WaitForWarmup()
	st.UseMemDB = true
	a, err := st.CreateAuthor("Some Author")
	require.NoError(t, err)
	l.st, l.author = st, a.ID
	l.beforeCopy, l.afterOne = time.Now().Add(-201*time.Hour), time.Now().Add(-199*time.Hour)
	l.fixer = newLateFilesFixer(&Plugin{deps: fakeDeps{store: st, late: lfHost{st}}})
	return l
}

func (l *lfLibrary) file(id, book, path string, disc, track int, at time.Time) {
	l.t.Helper()
	require.NoError(l.t, os.MkdirAll(filepath.Dir(path), 0o755))
	body := fmt.Sprintf("%s disc %d track %d", book[1:], disc, track)
	require.NoError(l.t, os.WriteFile(path, []byte(body), 0o644))
	f := &database.BookFile{ID: id, BookID: book, FilePath: path, OriginalFilename: filepath.Base(path), FileSize: int64(len(body)),
		DiscNumber: disc, TrackNumber: track, FileHash: body, OriginalFileHash: body, CreatedAt: at}
	require.NoError(l.t, f.SetMeasuredDuration(600))
	require.NoError(l.t, l.st.CreateBookFile(f))
}

// book adds a hidden original of two discs with two files each ("o"+title) and
// its library copy ("c"+title), which has the given discs.
func (l *lfLibrary) book(title string, discs ...int) {
	l.t.Helper()
	group, yes, no := "g"+title, true, false
	from, dir := filepath.Join(l.downloads, title), filepath.Join(l.root, "Some Author", title)
	for _, b := range []*database.Book{
		{ID: "o" + title, FilePath: from, LibraryState: &l.hidden, IsPrimaryVersion: &no},
		{ID: "c" + title, FilePath: dir, LibraryState: &l.listed, IsPrimaryVersion: &yes},
	} {
		b.Title, b.AuthorID, b.VersionGroupID = title, &l.author, &group
		_, err := l.st.CreateBook(b)
		require.NoError(l.t, err)
	}
	require.NoError(l.t, l.st.RecordPathChange(&database.BookPathChange{BookID: "c" + title, OldPath: from, NewPath: dir, ChangeType: "organize"}))
	has := map[int]bool{}
	n := 0
	for _, d := range discs {
		has[d] = true
		for track := 1; track <= 2; track++ {
			n++
			l.file(fmt.Sprintf("c%s%d", title, n), "c"+title, filepath.Join(dir, fmt.Sprintf("%s - %02d.mp3", title, n)), d, track, l.beforeCopy)
		}
	}
	for d := 1; d <= 2; d++ {
		at := l.afterOne
		if has[d] {
			at = l.beforeCopy
		}
		for track := 1; track <= 2; track++ {
			l.file(fmt.Sprintf("o%s%d%d", title, d, track), "o"+title, filepath.Join(from, fmt.Sprintf("CD %d", d), fmt.Sprintf("%02d.mp3", track)), d, track, at)
		}
	}
}

func (l *lfLibrary) plan() (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), l.fixer, nil, repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	rows := map[string]repairs.Row{}
	for _, r := range res.Rows {
		rows[r.RowID] = r
	}
	return res, rows
}

func (l *lfLibrary) apply(res *repairs.PlanResult, ids ...string) *repairs.ApplyResult {
	l.t.Helper()
	w := repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-lf")
	out, err := repairrun.Apply(context.Background(), l.fixer, res, "plan-lf", ids, repairrun.Deps{Guard: l.st, Writer: w, OpID: "op-lf"})
	require.NoError(l.t, err)
	return out
}

func TestLateFilesFixer(t *testing.T) {
	l := newLFLibrary(t)
	l.book("Whole", 1, 2)
	l.book("Start", 2)
	l.book("End", 1)
	l.book("Later", 1)
	l.book("Trimmed", 1)
	// Its second disc is the first one again, and no row of the copy has a hash.
	l.book("Twice", 1)
	for i := 1; i <= 2; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(l.downloads, "Twice", "CD 2", fmt.Sprintf("%02d.mp3", i)),
			fmt.Appendf(nil, "Twice disc 1 track %d", i), 0o644))
		_, err := l.st.ModifyBookFile("cTwice", fmt.Sprintf("cTwice%d", i), func(f *database.BookFile) error {
			f.FileHash, f.OriginalFileHash = "", ""
			return nil
		})
		require.NoError(t, err)
	}
	require.NoError(t, l.st.DeleteBookFile("cTrimmed1"))

	res, rows := l.plan()
	require.Len(t, rows, 5, "a complete copy is not listed")
	require.Equal(t, lfClassBefore, rows["oStart"].Class)
	require.Equal(t, "2", rows["oStart"].Proposed["renamed"])
	require.Equal(t, lfClassAfter, rows["oEnd"].Class)
	require.Equal(t, "End - 03.mp3, End - 04.mp3", rows["oEnd"].Proposed["added"])
	require.Equal(t, []string{"oEnd", "cEnd"}, rows["oEnd"].BookIDs)
	require.Equal(t, lfSkipHeld, rows["oTrimmed"].Skipped)
	require.Contains(t, rows["oTrimmed"].SkipReason, "has 1 files, but was made from 2")
	require.Equal(t, lfSkipHeld, rows["oTwice"].Skipped)
	require.Contains(t, rows["oTwice"].SkipReason, "same recording")

	// Changed between the plan and the apply: refused, nothing written.
	require.NoError(t, l.st.DeleteBookFile("cLater1"))
	out := l.apply(res, "oStart", "oEnd", "oLater")
	require.Equal(t, 2, out.Applied, "%+v", out)
	for title, want := range map[string]int{"Start": 4, "End": 4, "Later": 1, "Trimmed": 1} {
		files, err := l.st.GetBookFiles("c" + title)
		require.NoError(t, err)
		require.Len(t, files, want, title)
		if want < 4 {
			continue
		}
		database.SortBookFilesForPlay(files)
		for i, f := range files {
			body, err := os.ReadFile(f.FilePath)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%s disc %d track %d", title, i/2+1, i%2+1), string(body))
			require.Equal(t, fmt.Sprintf("%s - %02d.mp3", title, i+1), filepath.Base(f.FilePath))
		}
		originals, err := l.st.GetBookFiles("o" + title)
		require.NoError(t, err)
		require.Len(t, originals, 4)
	}
	_, rows = l.plan()
	require.NotContains(t, rows, "oStart")
	require.NotContains(t, rows, "oEnd")
}
