// file: internal/plugins/maintenance/hidden_copies_fixer_test.go
// guid: 680dcd2e-33f2-4e0b-baf1-2c49654d1647

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

const hcHour = 3600

func (l *smLibrary) hidden() *hiddenCopiesFixer {
	f := newHiddenCopiesFixer(&Plugin{deps: fakeDeps{store: l.st}})
	f.root = l.dir
	f.probe = func(context.Context, string) (int, error) { return 12, nil }
	return f
}

func (l *smLibrary) planHidden(f *hiddenCopiesFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	byID := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	return res, byID
}

func (l *smLibrary) applyHidden(f *hiddenCopiesFixer, res *repairs.PlanResult, ids ...string) *repairs.ApplyResult {
	l.t.Helper()
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-hc")
	out, err := repairrun.Apply(context.Background(), f, res, "plan-hc", ids, repairrun.Deps{Guard: l.st, Writer: w, OpID: "op-hc"})
	require.NoError(l.t, err)
	return out
}

func (l *smLibrary) edit(id string, fn func(*database.Book)) {
	l.t.Helper()
	_, err := l.st.ModifyBook(id, func(b *database.Book) error { fn(b); return nil })
	require.NoError(l.t, err)
}

func (l *smLibrary) listed(id string) bool { return database.ABSLibraryFilter().Matches(l.book(id)) }

// The shapes the library has, each brought back by one apply. After it exactly
// one copy with audio is listed and a second plan finds nothing.
func TestHiddenCopies_BringsBackOneCopy(t *testing.T) {
	for name, build := range map[string]func(l *smLibrary) (win string, unlisted []string){
		"mark leads to a listed book of another group with no audio": func(l *smLibrary) (string, []string) {
			dead := l.add(smBook{group: "h", state: "organized", primary: true})
			return l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour, mark: dead}), nil
		},
		"the group's own main version has no audio": func(l *smLibrary) (string, []string) {
			dead := l.add(smBook{group: "g", state: "organized", primary: true})
			return l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour}), []string{dead}
		},
		"mark leads to an unlisted suspicious book": func(l *smLibrary) (string, []string) {
			other := l.add(smBook{group: "h", state: "suspicious", secs: 10 * hcHour})
			return l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour, mark: other}), []string{other}
		},
		"no version group, target in the trash": func(l *smLibrary) (string, []string) {
			gone := l.add(smBook{state: "deleted", trashed: true})
			return l.add(smBook{state: "organized", secs: 10 * hcHour, mark: gone}), nil
		},
		"the group's main version is an imported, marked copy": func(l *smLibrary) (string, []string) {
			far := l.add(smBook{group: "h", state: "imported", secs: 10 * hcHour})
			imp := l.add(smBook{group: "g", state: "imported", primary: true, secs: 10 * hcHour, mark: far})
			return l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour}), []string{imp, far}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			win, unlisted := build(l)
			for _, id := range append([]string{win}, unlisted...) {
				l.edit(id, func(b *database.Book) { h := "same-metadata"; b.MetadataSourceHash = &h })
			}
			f := l.hidden()
			res, rows := l.planHidden(f)
			require.Len(t, rows, 1)
			require.Contains(t, rows, win)
			require.Empty(t, rows[win].Skipped, rows[win].SkipReason)

			out := l.applyHidden(f, res, win)
			require.Equal(t, 1, out.Applied, "%v", out.ByOutcome)
			assert.True(t, l.listed(win))
			assert.Nil(t, l.book(win).MergedIntoBookID, "nil, not a pointer to an empty string")
			for _, id := range unlisted {
				assert.False(t, l.listed(id))
			}
			_, rows = l.planHidden(l.hidden())
			assert.Empty(t, rows, "nothing is left to bring back")
		})
	}
}

// Two hidden copies in two groups, linked only by title and author: one comes
// back, never both.
func TestHiddenCopies_OneCopyAcrossGroups(t *testing.T) {
	l := newSMLibrary(t)
	author, err := l.st.CreateAuthor("Jeph Loeb")
	require.NoError(t, err)
	var ids []string
	for _, g := range []string{"g", "h"} {
		id := l.add(smBook{group: g, state: "organized", secs: 10 * hcHour, mark: "01NOSUCHBOOK" + g})
		l.edit(id, func(b *database.Book) { b.AuthorID = &author.ID })
		ids = append(ids, id)
	}
	f := l.hidden()
	res, rows := l.planHidden(f)
	require.Len(t, rows, 1)
	require.Equal(t, 1, l.applyHidden(f, res, res.Rows[0].RowID).Applied)
	assert.NotEqual(t, l.listed(ids[0]), l.listed(ids[1]), "exactly one is listed")
}

func TestHiddenCopies_NotARow(t *testing.T) {
	l := newSMLibrary(t)
	good := l.add(smBook{group: "g", state: "organized", primary: true, secs: 10 * hcHour})
	l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour, mark: good})
	l.add(smBook{group: "h", state: "organized", secs: 10 * hcHour, mark: good})
	l.add(smBook{state: "imported", primary: true, secs: hcHour})
	l.add(smBook{state: "organized", mark: "01NOSUCHBOOK"})
	_, rows := l.planHidden(l.hidden())
	assert.Empty(t, rows, "covered by a listed copy, waiting for organize, or without audio")
}

func TestHiddenCopies_Holds(t *testing.T) {
	marked := smBook{state: "organized", secs: 10 * hcHour, mark: "01NOSUCHBOOK"}
	for name, tc := range map[string]struct {
		mod  func(*smBook)
		edit func(*database.Book)
		file []byte
		held string
	}{
		"not organized":            {mod: func(b *smBook) { b.state = "imported" }, held: hcSkipNotOrganized},
		"shorter than Audible's":   {edit: func(b *database.Book) { b.AudibleRuntimeMin = new(900) }, held: hcSkipLength},
		"holds the book twice":     {edit: func(b *database.Book) { b.AudibleRuntimeMin = new(300) }, held: hcSkipLength},
		"file of another size":     {file: []byte("other audio"), held: hcSkipNotOnDisk},
		"length matches Audible's": {edit: func(b *database.Book) { b.AudibleRuntimeMin = new(600) }},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			c := marked
			if tc.mod != nil {
				tc.mod(&c)
			}
			id := l.add(c)
			if tc.edit != nil {
				l.edit(id, tc.edit)
			}
			if tc.file != nil {
				require.NoError(t, os.WriteFile(l.book(id).FilePath, tc.file, 0o600))
			}
			_, rows := l.planHidden(l.hidden())
			require.Contains(t, rows, id)
			assert.Equal(t, tc.held, rows[id].Skipped, rows[id].SkipReason)
		})
	}
	t.Run("a piece of the listed copy that lost its files", func(t *testing.T) {
		l := newSMLibrary(t)
		dead := l.add(smBook{state: "organized", primary: true, secs: 10 * hcHour})
		files, err := l.st.GetBookFiles(dead)
		require.NoError(t, err)
		files[0].Missing = true
		require.NoError(t, l.st.UpdateBookFile(files[0].ID, &files[0]))
		piece := l.add(smBook{state: "organized", secs: hcHour, mark: dead})
		_, rows := l.planHidden(l.hidden())
		require.Contains(t, rows, piece)
		assert.Equal(t, hcSkipLength, rows[piece].Skipped)
		assert.Equal(t, hcClassDeadListed, rows[piece].Class)
	})
}

// A copy with audio that got listed after the plan, or a member of the
// winner's group that changed, stops the apply.
func TestHiddenCopies_ChangedSincePlan(t *testing.T) {
	for name, change := range map[string]func(l *smLibrary, dead, win string){
		"the listed copy got its audio back": func(l *smLibrary, dead, _ string) {
			path := l.book(dead).FilePath
			require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
			require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: dead, FilePath: path, FileSize: 5}))
		},
		"the copy was merged again": func(l *smLibrary, _, win string) {
			l.edit(win, func(b *database.Book) { s := "01ANOTHERBOOK"; b.MergedIntoBookID = &s })
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			dead := l.add(smBook{group: "h", state: "organized", primary: true})
			win := l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour, mark: dead})
			f := l.hidden()
			res, _ := l.planHidden(f)
			change(l, dead, win)
			assert.Zero(t, l.applyHidden(f, res, win).Applied)
			assert.False(t, l.listed(win))
		})
	}
}

// addTracks is a book of several files with the given lengths, titled title.
func (l *smLibrary) addTracks(title string, c smBook, secs ...int) string {
	l.t.Helper()
	c.secs = 0
	id := l.add(c)
	dir := filepath.Join(l.dir, id)
	require.NoError(l.t, os.Mkdir(dir, 0o700))
	for i, s := range secs {
		path := filepath.Join(dir, fmt.Sprintf("%02d.mp3", i))
		require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, FileSize: 5, Duration: new(s)}))
	}
	l.edit(id, func(b *database.Book) { b.Title, b.FilePath = title, dir })
	return id
}

// A copy listed under a chapter's title is the same book: bringing the hidden
// one back would list it twice.
func TestHiddenCopies_ListedUnderAnotherTitle(t *testing.T) {
	listed := smBook{group: "h", state: "organized", primary: true}
	hidden := smBook{group: "g", state: "organized", mark: "01NOSUCHBOOK"}
	for name, tc := range map[string]struct {
		title string
		secs  []int
		held  string
	}{
		"same tracks and a prologue":      {title: "Prologue 01", secs: []int{100, 3001, 2500, 4100, 3700}, held: hcSkipOtherTitle},
		"one file, title inside a longer": {title: "Ch01  The Glass Harbor", secs: []int{13400}, held: hcSkipOtherTitle},
		"title run together in a longer":  {title: "Ch01TheGlassHarbor", secs: []int{13400}, held: hcSkipOtherTitle},
		"title only starts a longer word": {title: "The Glass Harbormaster", secs: []int{13400}},
		"same length, other tracks":       {title: "Prologue 01", secs: []int{3100, 2400, 4000, 3800}},
		"same tracks among many books":    {title: "Ann Example", secs: []int{3000, 2500, 4100, 3700, 90000}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			l.addTracks(tc.title, listed, tc.secs...)
			id := l.addTracks("The Glass Harbor", hidden, 3000, 2500, 4100, 3700)
			_, rows := l.planHidden(l.hidden())
			require.Contains(t, rows, id)
			assert.Equal(t, tc.held, rows[id].Skipped, rows[id].SkipReason)
		})
	}
	t.Run("equal pieces identify nothing", func(t *testing.T) {
		l := newSMLibrary(t)
		l.addTracks("Some Other Book", listed, 3600, 3600, 3600, 1800)
		id := l.addTracks("The Glass Harbor", hidden, 3600, 3600, 3600, 1800)
		_, rows := l.planHidden(l.hidden())
		require.Contains(t, rows, id)
		assert.Empty(t, rows[id].Skipped, rows[id].SkipReason)
	})
	t.Run("two hidden copies under two titles", func(t *testing.T) {
		l := newSMLibrary(t)
		a := l.addTracks("The Glass Harbor", hidden, 3000, 2500, 4100, 3700)
		other := hidden
		other.group, other.mark = "k", "01NOSUCHEITHER"
		b := l.addTracks("Prologue 01", other, 3000, 2500, 4100, 3700)
		f := l.hidden()
		res, rows := l.planHidden(f)
		require.Len(t, rows, 2)
		assert.Empty(t, rows[a].Skipped)
		assert.Equal(t, hcSkipSecondCopy, rows[b].Skipped)
		assert.Equal(t, 1, l.applyHidden(f, res, a, b).Applied)
		assert.NotEqual(t, l.listed(a), l.listed(b), "exactly one is listed")
	})
}
