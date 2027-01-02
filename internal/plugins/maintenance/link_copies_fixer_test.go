// file: internal/plugins/maintenance/link_copies_fixer_test.go
// guid: c5d80998-c5a0-4700-b3c4-e73dda15dc1d

package maintenance

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

type lcLibrary struct {
	*smLibrary
	labels  *fakeLabels
	authors map[string]int
}

func newLCLibrary(t *testing.T) *lcLibrary {
	return &lcLibrary{smLibrary: newSMLibrary(t), labels: &fakeLabels{}, authors: map[string]int{}}
}

// lcBook is one listed copy. The zero value is a ten-hour organized main
// version titled "Glass Harbor" by one author, in one file with no checksum.
type lcBook struct {
	group, title, author, file, hash string
	secs, seq, audible               int
	narrator, asin, mark, status     string
	hidden, trashed                  bool
	// itunes puts the files under books/itunes.
	itunes bool
	// files is how many rows hold the same checksum, 0 is one.
	files int
	// gone is how many more rows are marked missing.
	gone int
	// lens replaces secs: one file per length, without checksums.
	lens  []int
	heard string
}

func (l *lcLibrary) copy(c lcBook) string {
	l.t.Helper()
	l.n++
	if c.title == "" {
		c.title = "Glass Harbor"
	}
	if c.author == "" {
		c.author = "Ann Author"
	}
	if c.secs == 0 {
		c.secs = 10 * hcHour
	}
	if c.file == "" {
		c.file = "book.m4b"
	}
	if _, ok := l.authors[c.author]; !ok {
		a, err := l.st.CreateAuthor(c.author)
		require.NoError(l.t, err)
		l.authors[c.author] = a.ID
	}
	dir := filepath.Join(l.dir, "copy"+string(rune('a'+l.n)))
	if c.itunes {
		dir = filepath.Join(l.dir, "books", "itunes", filepath.Base(dir))
	}
	b, err := l.st.CreateBook(&database.Book{Title: c.title, FilePath: filepath.Join(dir, c.file), Format: "m4b"})
	require.NoError(l.t, err)
	for i, n := range c.lens {
		path := filepath.Join(dir, c.file, strconv.Itoa(i+1)+".mp3")
		require.NoError(l.t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, FileSize: 5, Duration: new(n)}))
	}
	if len(c.lens) > 0 {
		c.files = -1
	}
	for i := range cmp.Or(c.files, 1) {
		path := filepath.Join(dir, c.file)
		if i > 0 {
			path = filepath.Join(dir, "again"+strconv.Itoa(i)+".m4b")
		}
		require.NoError(l.t, os.MkdirAll(dir, 0o750))
		require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, FileSize: 5, FileHash: c.hash, Duration: new(c.secs)}))
	}
	for i := range c.gone {
		path := filepath.Join(dir, "gone"+strconv.Itoa(i)+".m4b")
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, FileSize: 5, Missing: true, Duration: new(600)}))
	}
	l.edit(b.ID, func(cur *database.Book) {
		opt := func(s string) *string {
			if s == "" {
				return nil
			}
			return &s
		}
		author := l.authors[c.author]
		cur.AuthorID, cur.LibraryState, cur.IsPrimaryVersion = &author, new("organized"), new(!c.hidden)
		cur.VersionGroupID, cur.MergedIntoBookID = opt(c.group), opt(c.mark)
		cur.Narrator, cur.ASIN, cur.MetadataReviewStatus = opt(c.narrator), opt(c.asin), opt(c.status)
		cur.TranscribedTitle = opt(c.heard)
		if c.seq > 0 {
			cur.SeriesSequence = &c.seq
		}
		if c.audible > 0 {
			cur.AudibleRuntimeMin = &c.audible
		}
		cur.MarkedForDeletion = new(c.trashed)
	})
	return b.ID
}

func (l *lcLibrary) link() *linkCopiesFixer {
	f := newLinkCopiesFixer(&Plugin{deps: fakeDeps{store: l.st, labels: l.labels}})
	f.root = l.dir
	f.probe = func(context.Context, string) (int, error) { return 12, nil }
	return f
}

func (l *lcLibrary) planLink(f *linkCopiesFixer) *repairs.PlanResult {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	return res
}

func (l *lcLibrary) applyLink(f *linkCopiesFixer, res *repairs.PlanResult) *repairs.ApplyResult {
	l.t.Helper()
	var ids []string
	for _, r := range res.Rows {
		ids = append(ids, r.RowID)
	}
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-lc")
	out, err := repairrun.Apply(context.Background(), f, res, "plan-lc", ids, repairrun.Deps{Guard: l.st, Writer: w, OpID: "op-lc"})
	require.NoError(l.t, err)
	return out
}

func (l *lcLibrary) listens(id string) {
	l.t.Helper()
	users, err := l.st.ListUsers()
	require.NoError(l.t, err)
	if len(users) == 0 {
		_, err := l.st.CreateUser("reader", "reader@example.com", "", "", nil, "active")
		require.NoError(l.t, err)
		users, err = l.st.ListUsers()
		require.NoError(l.t, err)
	}
	require.NoError(l.t, l.st.SetUserPosition(users[0].ID, id, "seg", 600))
}

// The joined groups end as one group with one listed copy, and a second plan
// finds nothing to do.
func TestLinkCopies_JoinsWholeGroups(t *testing.T) {
	for name, tc := range map[string]struct {
		a, b        lcBook
		class, risk string
	}{
		"identical files":                 {a: lcBook{group: "g", hash: "h"}, b: lcBook{group: "h", hash: "h"}, class: lcClassIdentical, risk: repairs.RiskLow},
		"identical files, no groups":      {a: lcBook{hash: "h"}, b: lcBook{hash: "h"}, class: lcClassIdentical, risk: repairs.RiskLow},
		"identical files, two titles":     {a: lcBook{group: "g", hash: "h"}, b: lcBook{group: "h", hash: "h", title: "Harbor of Glass", status: "matched"}, class: lcClassIdentical, risk: repairs.RiskReview},
		"same title, author and length":   {a: lcBook{group: "g"}, b: lcBook{group: "h", secs: 10*hcHour + 2}, class: lcClassSameLength, risk: repairs.RiskReview},
		"identical, one file is gone":     {a: lcBook{group: "g", hash: "h", gone: 1}, b: lcBook{group: "h", hash: "h", gone: 1}, class: lcClassIdentical, risk: repairs.RiskReview},
		"as many files, each as long":     {a: lcBook{group: "g", file: "CD", lens: []int{9000, 9100, 9200}}, b: lcBook{group: "h", file: "CD", lens: []int{9020, 9110, 9230}}, class: lcClassSameLength, risk: repairs.RiskReview},
		"a series name in one title":      {a: lcBook{group: "g", title: "Coast Saga - 8 - Glass Harbor"}, b: lcBook{group: "h"}, class: lcClassOtherTitle, risk: repairs.RiskReview},
		"a placeholder, and one ASIN":     {a: lcBook{group: "g", title: "read by narrator", asin: "B01"}, b: lcBook{group: "h", asin: "B01"}, class: lcClassOtherTitle, risk: repairs.RiskReview},
		"a placeholder, heard the title":  {a: lcBook{group: "g", title: "read by narrator", heard: "Glass Harbor by Ann Author"}, b: lcBook{group: "h"}, class: lcClassOtherTitle, risk: repairs.RiskReview},
		"one narrator of two in common":   {a: lcBook{group: "g", narrator: "Ann Reader"}, b: lcBook{group: "h", narrator: "Bo Voice & Ann Reader"}, class: lcClassSameLength, risk: repairs.RiskReview},
		"a year in only one file's name":  {a: lcBook{group: "g", file: "Glass Harbor 1.m4b"}, b: lcBook{group: "h", file: "Glass Harbor (2019).m4b"}, class: lcClassSameLength, risk: repairs.RiskReview},
		"one copy has the number, one no": {a: lcBook{group: "g", seq: 2, asin: "B01"}, b: lcBook{group: "h"}, class: lcClassSameLength, risk: repairs.RiskReview},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLCLibrary(t)
			ids := []string{l.copy(tc.a), l.copy(tc.b)}
			if tc.b.group != "" {
				ids = append(ids, l.copy(lcBook{group: tc.b.group, hidden: true, secs: 4 * hcHour}))
			}
			trashed := l.copy(lcBook{group: "h", trashed: true, title: "Another book"})
			res := l.planLink(l.link())
			require.Len(t, res.Rows, 1)
			row := res.Rows[0]
			require.Empty(t, row.Skipped, row.SkipReason)
			assert.Equal(t, tc.class, row.Class)
			assert.Equal(t, tc.risk, row.Risk)

			out := l.applyLink(l.link(), res)
			require.Equal(t, 1, out.Applied, "%v", out.ByOutcome)
			listed := 0
			for _, id := range ids {
				if l.listed(id) {
					listed++
				}
				require.NotNil(t, l.book(id).VersionGroupID)
				assert.Equal(t, *l.book(ids[0]).VersionGroupID, *l.book(id).VersionGroupID)
			}
			assert.Equal(t, 1, listed)
			assert.True(t, l.listed(row.RowID))
			assert.Equal(t, "h", *l.book(trashed).VersionGroupID, "a trashed version stays in its group")
			assert.Empty(t, l.planLink(l.link()).Rows)
		})
	}
}

// An unlisted version in the iTunes folder moves with its group and keeps its
// path. It does not hold the set.
func TestLinkCopies_MovesAnUnlistedITunesVersion(t *testing.T) {
	l := newLCLibrary(t)
	a, b := l.copy(lcBook{group: "g", status: "matched"}), l.copy(lcBook{group: "h"})
	hidden := []string{
		l.copy(lcBook{group: "g", hidden: true, itunes: true}),
		l.copy(lcBook{group: "h", hidden: true, itunes: true}),
	}
	paths := []string{l.book(hidden[0]).FilePath, l.book(hidden[1]).FilePath}

	res := l.planLink(l.link())
	require.Len(t, res.Rows, 1)
	require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
	out := l.applyLink(l.link(), res)
	require.Equal(t, 1, out.Applied, "%v", out.ByOutcome)

	assert.NotEqual(t, l.listed(a), l.listed(b))
	group := *l.book(a).VersionGroupID
	assert.Equal(t, group, *l.book(b).VersionGroupID)
	for i, id := range hidden {
		assert.Equal(t, group, *l.book(id).VersionGroupID)
		assert.False(t, l.listed(id))
		assert.Equal(t, paths[i], l.book(id).FilePath)
		assert.FileExists(t, paths[i])
	}
}

// Nothing says these are one recording, so there is no row.
func TestLinkCopies_NotARow(t *testing.T) {
	for name, b := range map[string]lcBook{
		"another author":       {group: "h", author: "Bo Other"},
		"another narrator":     {group: "h", narrator: "Bo Voice"},
		"more than 1% longer":  {group: "h", secs: 10*hcHour + 400},
		"already one group":    {group: "g"},
		"another title":        {group: "h", title: "Iron Coast"},
		"a placeholder title":  {group: "h", title: "read by narrator"},
		"the copy is hidden":   {group: "h", hidden: true},
		"the copy is in trash": {group: "h", trashed: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLCLibrary(t)
			l.copy(lcBook{group: "g", narrator: "Ann Reader"})
			l.copy(b)
			assert.Empty(t, l.planLink(l.link()).Rows)
		})
	}
	t.Run("two chapters with one title", func(t *testing.T) {
		l := newLCLibrary(t)
		l.copy(lcBook{group: "g", secs: hcHour})
		l.copy(lcBook{group: "h", secs: hcHour})
		assert.Empty(t, l.planLink(l.link()).Rows)
	})
}

func TestLinkCopies_Holds(t *testing.T) {
	for name, tc := range map[string]struct {
		a, b lcBook
		more func(l *lcLibrary, a, b string)
		held string
	}{
		"different ASINs":            {a: lcBook{asin: "B01"}, b: lcBook{asin: "B02"}, held: lcSkipASIN},
		"different series numbers":   {a: lcBook{seq: 1}, b: lcBook{seq: 2}, held: lcSkipNumber},
		"two volumes hold one file":  {a: lcBook{hash: "h", title: "Harbor 5"}, b: lcBook{hash: "h", title: "Harbor 9"}, held: lcSkipNumber},
		"two parts of one book":      {a: lcBook{file: "Part 1.m4b"}, b: lcBook{file: "Part 2.m4b"}, held: lcSkipNumber},
		"a listed iTunes copy":       {b: lcBook{itunes: true}, held: repairs.SkipITunes},
		"marked as merged":           {b: lcBook{mark: "01OTHERBOOK"}, held: lcSkipMarked},
		"every copy holds it twice":  {a: lcBook{hash: "h", files: 2}, b: lcBook{hash: "h", files: 2}, held: lcSkipNoBest},
		"half of what Audible lists": {a: lcBook{audible: 1200}, b: lcBook{audible: 1200}, held: lcSkipLength},
		"a group holds another book": {more: func(l *lcLibrary, _, _ string) {
			l.copy(lcBook{group: "h", hidden: true, title: "Iron Coast", secs: hcHour})
		}, held: lcSkipOtherBook},
		"the kept copy lacks a chapter": {a: lcBook{file: "CD", lens: []int{9000, 9100}, narrator: "Ann Reader", asin: "B01", gone: 1}, b: lcBook{file: "CD", lens: []int{9030, 9130}}, held: lcSkipIncomplete},
		"one title, minutes apart":      {b: lcBook{secs: 10*hcHour + 300}, held: lcSkipNearLength},
		"two volumes are heard":         {a: lcBook{heard: "Glass Harbor Volume 1"}, b: lcBook{heard: "Glass Harbor Vol. 2"}, held: lcSkipOtherPart},
		"two thirds of one book":        {a: lcBook{file: "Glass Harbor (2 of 3)", lens: []int{9000, 9100}}, b: lcBook{file: "Glass Harbor (3 of 3)", lens: []int{9000, 9100}}, held: lcSkipOtherPart},
		"identical, no title confirmed": {a: lcBook{hash: "h", title: "About the Author"}, b: lcBook{hash: "h"}, held: lcSkipTitle},
		"both hold every chapter twice": {a: lcBook{file: "CD", lens: []int{9000, 9000, 9100, 9100, 9200, 9200}}, b: lcBook{file: "CD", lens: []int{9000, 9000, 9100, 9100, 9200, 9200}}, held: lcSkipNoBest},
		"a hidden version is longer": {more: func(l *lcLibrary, _, _ string) {
			l.copy(lcBook{group: "h", hidden: true, secs: 12 * hcHour})
		}, held: lcSkipLonger},
		"a hidden volume is as long": {a: lcBook{title: "Harbor 5"}, b: lcBook{title: "Harbor 5"}, more: func(l *lcLibrary, _, _ string) {
			l.copy(lcBook{group: "h", hidden: true, title: "Harbor 9"})
		}, held: lcSkipOtherBook},
		"a group lists a second edition": {more: func(l *lcLibrary, _, _ string) { l.copy(lcBook{group: "h", secs: 4 * hcHour}) }, held: lcSkipOtherBook},
		"marked as not duplicates": {more: func(l *lcLibrary, a, b string) {
			l.labels.ex = []database.LabeledExample{{EntityAID: a, EntityBID: b, Label: "not_dup", LabelSource: "human"}}
		}, held: lcSkipNotDup},
		"listened to on both": {more: func(l *lcLibrary, a, b string) { l.listens(a); l.listens(b) }, held: lcSkipProgress},
		"a file is not as recorded": {a: lcBook{hash: "h"}, b: lcBook{hash: "h"}, more: func(l *lcLibrary, _, b string) {
			require.NoError(l.t, os.WriteFile(l.book(b).FilePath, []byte("other audio"), 0o600))
		}, held: lcSkipNotOnDisk},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLCLibrary(t)
			tc.a.group, tc.b.group = "g", "h"
			a, b := l.copy(tc.a), l.copy(tc.b)
			if tc.more != nil {
				tc.more(l, a, b)
			}
			res := l.planLink(l.link())
			require.Len(t, res.Rows, 1)
			assert.Equal(t, tc.held, res.Rows[0].Skipped, res.Rows[0].SkipReason)
			assert.Zero(t, l.applyLink(l.link(), res).Applied)
			assert.True(t, l.listed(a) && l.book(b).VersionGroupID != nil && *l.book(b).VersionGroupID == "h")
		})
	}
}

// A copy that holds the book twice is not kept, and the copy somebody listened
// to is, even when another ranks higher.
func TestLinkCopies_WhichCopyStays(t *testing.T) {
	t.Run("the copy that holds its file once", func(t *testing.T) {
		l := newLCLibrary(t)
		l.copy(lcBook{group: "g", hash: "h", files: 2, narrator: "Ann Reader", asin: "B01"})
		once := l.copy(lcBook{group: "h", hash: "h"})
		res := l.planLink(l.link())
		require.Len(t, res.Rows, 1)
		assert.Equal(t, once, res.Rows[0].RowID)
	})
	t.Run("the copy whose title is heard", func(t *testing.T) {
		l := newLCLibrary(t)
		l.copy(lcBook{group: "g", hash: "h", title: "About the Author", asin: "B01", narrator: "Ann Reader", heard: "Glass Harbor"})
		right := l.copy(lcBook{group: "h", hash: "h", heard: "Glass Harbor by Ann Author"})
		res := l.planLink(l.link())
		require.Len(t, res.Rows, 1)
		require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
		assert.Equal(t, right, res.Rows[0].RowID)
	})
	for name, tc := range map[string]struct{ other, right lcBook }{
		"the matched copy of two titles": {
			other: lcBook{title: "Coast Saga - 8 - Glass Harbor", narrator: "Ann Reader", asin: "B01"},
			right: lcBook{status: "matched"},
		},
		"the copy not titled by a track": {
			other: lcBook{title: "Opening Credits - Glass Harbor", narrator: "Ann Reader", asin: "B01"},
			right: lcBook{asin: "B01"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLCLibrary(t)
			tc.other.group, tc.right.group = "g", "h"
			l.copy(tc.other)
			right := l.copy(tc.right)
			res := l.planLink(l.link())
			require.Len(t, res.Rows, 1)
			require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
			assert.Equal(t, right, res.Rows[0].RowID)
		})
	}
	t.Run("the single copy beside a double one", func(t *testing.T) {
		l := newLCLibrary(t)
		l.copy(lcBook{group: "g", file: "CD", lens: []int{10 * hcHour, 10 * hcHour}, narrator: "Ann Reader", asin: "B01"})
		once := l.copy(lcBook{group: "h"})
		res := l.planLink(l.link())
		require.Len(t, res.Rows, 1)
		require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
		assert.Equal(t, once, res.Rows[0].RowID)
	})
	t.Run("a copy that only comes close holds nothing up", func(t *testing.T) {
		l := newLCLibrary(t)
		l.copy(lcBook{group: "g"})
		l.copy(lcBook{group: "h"})
		near := l.copy(lcBook{group: "i", secs: 10*hcHour + 200})
		res := l.planLink(l.link())
		require.Len(t, res.Rows, 1)
		require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
		assert.NotContains(t, res.Rows[0].BookIDs, near)
	})
	t.Run("the copy somebody listened to", func(t *testing.T) {
		l := newLCLibrary(t)
		better := l.copy(lcBook{group: "g", hash: "h", narrator: "Ann Reader", asin: "B01"})
		heard := l.copy(lcBook{group: "h", hash: "h"})
		require.Equal(t, better, l.planLink(l.link()).Rows[0].RowID)
		l.listens(heard)
		res := l.planLink(l.link())
		require.Equal(t, heard, res.Rows[0].RowID)
		assert.Contains(t, res.Rows[0].Flags, lcFlagListened)
		require.Equal(t, 1, l.applyLink(l.link(), res).Applied)
		assert.True(t, l.listed(heard))
		assert.False(t, l.listed(better))
	})
}

// Recorded checksums can be wrong, and sample a large file: the bytes decide.
func TestLinkCopies_IdenticalFilesAreReadBeforeTheWrite(t *testing.T) {
	l := newLCLibrary(t)
	a, b := l.copy(lcBook{group: "g", hash: "h"}), l.copy(lcBook{group: "h", hash: "h"})
	require.NoError(t, os.WriteFile(l.book(b).FilePath, []byte("noise"), 0o600))
	res := l.planLink(l.link())
	require.Len(t, res.Rows, 1)
	require.Empty(t, res.Rows[0].Skipped)
	assert.Zero(t, l.applyLink(l.link(), res).Applied)
	assert.True(t, l.listed(a) && l.listed(b), "nothing was written")
}

func TestLinkCopies_FlagsAShorterKeptCopy(t *testing.T) {
	l := newLCLibrary(t)
	short := l.copy(lcBook{group: "g", narrator: "Ann Reader", asin: "B01", file: "CD", lens: []int{9000, 9100}})
	l.copy(lcBook{group: "h", file: "CD", lens: []int{9040, 9140}})
	res := l.planLink(l.link())
	require.Len(t, res.Rows, 1)
	require.Equal(t, short, res.Rows[0].RowID)
	assert.Contains(t, res.Rows[0].Flags, lcFlagShorter)
}

// Two equal halves that add up to what Audible lists are one book, not two.
func TestLCPlayLength(t *testing.T) {
	for name, tc := range map[string]struct {
		lens    []int
		audible int
		secs    int
		repeats bool
	}{
		"two whole copies":         {lens: []int{11763, 11763}, secs: 11763, repeats: true},
		"two equal halves":         {lens: []int{11763, 11763}, audible: 23160, secs: 23526},
		"the book and its parts":   {lens: []int{6000, 7000, 13000}, secs: 13000, repeats: true},
		"every chapter twice":      {lens: []int{100, 100, 200, 200, 300, 300}, secs: 600, repeats: true},
		"files cut to one length":  {lens: []int{600, 600, 600, 600, 600, 600}, secs: 3600},
		"chapters of other length": {lens: []int{100, 200, 300, 400, 500, 600}, secs: 2100},
	} {
		t.Run(name, func(t *testing.T) {
			secs, repeats := lcPlayLength(tc.lens, tc.audible)
			assert.Equal(t, tc.secs, secs)
			assert.Equal(t, tc.repeats, repeats)
		})
	}
}

func TestLinkCopies_ChangedSincePlan(t *testing.T) {
	for name, change := range map[string]func(l *lcLibrary, a, b string){
		"a book joined one of the groups": func(l *lcLibrary, _, _ string) { l.copy(lcBook{group: "h", hidden: true}) },
		"a copy moved to another group": func(l *lcLibrary, _, b string) {
			l.edit(b, func(c *database.Book) { c.VersionGroupID = new("elsewhere") })
		},
		"somebody started the other copy": func(l *lcLibrary, a, b string) { l.listens(a); l.listens(b) },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLCLibrary(t)
			a, b := l.copy(lcBook{group: "g", hash: "h"}), l.copy(lcBook{group: "h", hash: "h"})
			res := l.planLink(l.link())
			require.Empty(t, res.Rows[0].Skipped)
			change(l, a, b)
			assert.Zero(t, l.applyLink(l.link(), res).Applied)
			assert.True(t, l.listed(a) && l.listed(b), "nothing was written")
		})
	}
}

// Undoing one copy from its change history lists it in its own group again.
func TestLinkCopies_HistoryRestoresTheCopy(t *testing.T) {
	l := newLCLibrary(t)
	a, b := l.copy(lcBook{group: "g", hash: "h", asin: "B01"}), l.copy(lcBook{group: "h", hash: "h"})
	require.Equal(t, 1, l.applyLink(l.link(), l.planLink(l.link())).Applied)
	require.True(t, l.listed(a))
	rows, err := l.st.GetBookChangeHistory(b, 50)
	require.NoError(t, err)
	old := map[string]string{}
	batch := map[string]bool{}
	for _, r := range rows {
		if r.PreviousValue != nil {
			old[r.Field], batch[r.BatchID] = *r.PreviousValue, true
		}
	}
	assert.Equal(t, map[string]string{"version_group_id": `"h"`, "is_primary_version": `"true"`}, old)
	assert.Len(t, batch, 1, "one undo restores both")
}
