// file: internal/plugins/maintenance/junk_title_chapters_test.go
// guid: 15b99043-cca6-4766-a4ee-d2681167f4ac

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

type chapterFixture struct {
	t  *testing.T
	st *database.PebbleStore
	f  *junkTitleFixer
}

func newChapterFixture(t *testing.T) *chapterFixture {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return &chapterFixture{t: t, st: st, f: newJunkTitleFixer(&Plugin{deps: fakeDeps{store: st}, standDownWait: noWait})}
}

// book adds a book in dir whose files carry the titles, and returns its id and
// its file ids in track order.
func (c *chapterFixture) book(title, dir string, titles ...string) (string, []string) {
	c.t.Helper()
	b, err := c.st.CreateBook(&database.Book{Title: title, FilePath: dir, Format: "mp3"})
	require.NoError(c.t, err)
	ids := make([]string, len(titles))
	for i, name := range titles {
		ids[i] = fmt.Sprintf("%s-f%d", b.ID, i+1)
		require.NoError(c.t, c.st.CreateBookFile(&database.BookFile{ID: ids[i], BookID: b.ID, TrackNumber: i + 1, TrackCount: len(titles),
			FilePath: fmt.Sprintf("%s/%02d.mp3", dir, i+1), Format: "mp3", FileSize: 1000, Title: name}))
	}
	return b.ID, ids
}

// rows are the book's file rows by id.
func (c *chapterFixture) rows(bookID string) map[string]database.BookFile {
	c.t.Helper()
	files, err := c.st.GetBookFiles(bookID)
	require.NoError(c.t, err)
	out := map[string]database.BookFile{}
	for _, f := range files {
		f.UpdatedAt = f.CreatedAt
		out[f.ID] = f
	}
	return out
}

func (c *chapterFixture) plan(list ...givenChapterNames) *repairs.PlanResult {
	c.t.Helper()
	raw, err := json.Marshal(junkTitleParams{Chapters: list})
	require.NoError(c.t, err)
	res, err := repairs.RunPlan(context.Background(), c.f, raw, repairs.PlanDeps{Guard: c.st}, &fakeReporter{})
	require.NoError(c.t, err)
	return res
}

func (c *chapterFixture) apply(res *repairs.PlanResult, opID string, ids ...string) *repairs.ApplyResult {
	c.t.Helper()
	plan := roundTripPlan(c.t, res)
	w := repairs.NewWriter(c.st, c.st, c.f.ID(), "bulk_update", "repairs-").WithJournal(c.st, c.st, opID).WithFieldStates(c.st)
	out, err := repairs.RunApply(context.Background(), c.f, &plan, "plan-1", ids, false,
		repairs.ApplyDeps{Guard: c.st, OpID: opID, Writer: w}, &fakeReporter{})
	require.NoError(c.t, err)
	return out
}

// Only the listed titles change, in the database, for an iTunes book too, and
// the revert puts every one back.
func TestJunkTitleFixer_GivenChapters(t *testing.T) {
	c := newChapterFixture(t)
	a, af := c.book("Wool", "/lib/A/Wool", "Wool - 1_3", "Wool - 2_3", "Wool - 3_3")
	b, bf := c.book("Dust", "/mnt/data/books/itunes/Dust", "Dust - 1_2", "")
	who, wf := c.book("Storm Warning", "/lib/Big Finish/Storm Warning", "Storm Warning - 1_2", "Storm Warning - 2_2")
	moved, mf := c.book("Shift", "/lib/A/Shift", "Shift - 1_2", "Renamed by hand")
	done, df := c.book("Sand", "/lib/A/Sand", "Prologue")
	beforeA, beforeB, beforeMoved := c.rows(a), c.rows(b), c.rows(moved)

	res := c.plan(
		givenChapterNames{a, []givenChapter{{af[0], "Wool - 1_3", "Prologue"}, {af[2], "Wool - 3_3", "The \"End\""}}},
		givenChapterNames{b, []givenChapter{{bf[0], "Dust - 1_2", "One"}, {bf[1], "", "Two"}}},
		givenChapterNames{who, []givenChapter{{wf[0], "Storm Warning - 1_2", "Part One"}}},
		givenChapterNames{moved, []givenChapter{{mf[0], "Shift - 1_2", "One"}, {mf[1], "Shift - 2_2", "Two"}}},
		givenChapterNames{done, []givenChapter{{df[0], "Sand - 1_1", "Prologue"}}},
		givenChapterNames{"nope", []givenChapter{{"x", "a", "b"}}},
	)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{a: "", b: "", who: repairs.SkipOwnerManual, moved: junkSkipTitleMoved,
		done: junkSkipNotJunk, "nope": junkSkipGone}, skipped)

	out := c.apply(res, "op-chapters", a, b)
	require.Equal(t, 2, out.Applied, "outcomes %v", out.ByOutcome)
	wantA, wantB := c.rows(a), c.rows(b)
	for id, title := range map[string]string{af[0]: "Prologue", af[2]: `The "End"`} {
		f := beforeA[id]
		require.Equal(t, title, wantA[id].Title)
		f.Title = title
		require.Equal(t, f, wantA[id], "only the title changes")
	}
	require.Equal(t, beforeA[af[1]], wantA[af[1]])
	require.Equal(t, []string{"One", "Two"}, []string{wantB[bf[0]].Title, wantB[bf[1]].Title})
	require.Equal(t, beforeMoved, c.rows(moved))
	book, err := c.st.GetBookByID(a)
	require.NoError(t, err)
	require.Equal(t, "Wool", book.Title)

	rev, err := audiobooks.NewRevertService(c.st).RevertOperation("op-chapters")
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, beforeA, c.rows(a))
	require.Equal(t, beforeB, c.rows(b))
}

// An apply that stopped halfway goes on: the row is still the planned one, and
// only the files left are written.
func TestJunkTitleFixer_GivenChaptersResume(t *testing.T) {
	c := newChapterFixture(t)
	id, fs := c.book("Wool", "/lib/A/Wool", "Wool - 1_2", "Wool - 2_2")
	res := c.plan(givenChapterNames{id, []givenChapter{{fs[0], "Wool - 1_2", "One"}, {fs[1], "Wool - 2_2", "Two"}}})
	_, err := c.st.ModifyBookFile(id, fs[0], func(f *database.BookFile) error { f.Title = "One"; return nil })
	require.NoError(t, err)
	out := c.apply(res, "op-resume", id)
	require.Equal(t, 1, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, "Two", c.rows(id)[fs[1]].Title)

	// A title changed by someone else since the plan stops the row.
	id2, fs2 := c.book("Dust", "/lib/A/Dust", "Dust - 1_1")
	res = c.plan(givenChapterNames{id2, []givenChapter{{fs2[0], "Dust - 1_1", "One"}}})
	_, err = c.st.ModifyBookFile(id2, fs2[0], func(f *database.BookFile) error { f.Title = "Mine"; return nil })
	require.NoError(t, err)
	require.Zero(t, c.apply(res, "op-changed", id2).Applied)
	require.Equal(t, "Mine", c.rows(id2)[fs2[0]].Title)
}

func TestParseGivenChapters(t *testing.T) {
	for _, raw := range []string{"", "null", "{}", `{"chapters":[]}`, `{"titles":[{"book_id":"a","from":"1 - B","to":"B"}]}`} {
		got, err := parseGivenChapters(json.RawMessage(raw))
		require.NoError(t, err, raw)
		require.Empty(t, got, raw)
	}
	for name, raw := range map[string]string{
		"both":       `{"titles":[{"book_id":"a","from":"1 - B","to":"B"}],"chapters":[{"book_id":"a","files":[{"file_id":"f","from":"x","to":"y"}]}]}`,
		"no book":    `{"chapters":[{"files":[{"file_id":"f","from":"x","to":"y"}]}]}`,
		"no files":   `{"chapters":[{"book_id":"a","files":[]}]}`,
		"no file id": `{"chapters":[{"book_id":"a","files":[{"from":"x","to":"y"}]}]}`,
		"blank":      `{"chapters":[{"book_id":"a","files":[{"file_id":"f","from":"x","to":" "}]}]}`,
		"no change":  `{"chapters":[{"book_id":"a","files":[{"file_id":"f","from":"x","to":"x"}]}]}`,
		"book twice": `{"chapters":[{"book_id":"a","files":[{"file_id":"f","from":"x","to":"y"}]},{"book_id":"a","files":[{"file_id":"g","from":"x","to":"y"}]}]}`,
		"file twice": `{"chapters":[{"book_id":"a","files":[{"file_id":"f","from":"x","to":"y"},{"file_id":"f","from":"x","to":"z"}]}]}`,
		"unknown":    `{"chapters":[{"book_id":"a","file":[]}]}`,
	} {
		_, err := parseGivenChapters(json.RawMessage(raw))
		require.Error(t, err, name)
	}
}
