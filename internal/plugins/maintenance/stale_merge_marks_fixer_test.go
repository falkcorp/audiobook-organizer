// file: internal/plugins/maintenance/stale_merge_marks_fixer_test.go
// guid: a08ca201-d959-4a22-a653-5b4c8ecc5241

package maintenance

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// smLibrary builds marked books one at a time over a real store and real files.
type smLibrary struct {
	t   *testing.T
	st  *database.PebbleStore
	dir string
	n   int
}

func newSMLibrary(t *testing.T) *smLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return &smLibrary{t: t, st: st, dir: t.TempDir()}
}

// smBook is a book as a case describes it: group "" is no version group, secs 0
// is no file at all.
type smBook struct {
	group, state string
	primary      bool
	secs         int
	trashed      bool
	mark         string
}

func (l *smLibrary) add(c smBook) string {
	l.t.Helper()
	l.n++
	path := filepath.Join(l.dir, "book"+string(rune('a'+l.n))+".m4b")
	b, err := l.st.CreateBook(&database.Book{Title: "Batman: Hush", FilePath: path, Format: "m4b"})
	require.NoError(l.t, err)
	if c.secs > 0 {
		require.NoError(l.t, os.WriteFile(path, []byte("audio"), 0o600))
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path, FileSize: 5, Duration: new(c.secs)}))
	}
	_, err = l.st.ModifyBook(b.ID, func(cur *database.Book) error {
		cur.LibraryState, cur.IsPrimaryVersion = &c.state, &c.primary
		cur.VersionGroupID, cur.MergedIntoBookID, cur.MarkedForDeletion = nil, nil, nil
		if c.group != "" {
			cur.VersionGroupID = &c.group
		}
		if c.mark != "" {
			cur.MergedIntoBookID = &c.mark
		}
		if c.trashed {
			cur.MarkedForDeletion = &c.trashed
		}
		return nil
	})
	require.NoError(l.t, err)
	return b.ID
}

func (l *smLibrary) book(id string) *database.Book {
	l.t.Helper()
	b, err := l.st.GetBookByID(id)
	require.NoError(l.t, err)
	require.NotNil(l.t, b)
	return b
}

func (l *smLibrary) plan(f *staleMergeMarksFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st})
	require.NoError(l.t, err)
	byID := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	return res, byID
}

func (l *smLibrary) fixer() *staleMergeMarksFixer {
	return newStaleMergeMarksFixer(&Plugin{deps: fakeDeps{store: l.st}})
}

func TestStaleMergeMarks_Classification(t *testing.T) {
	const hour = 3600
	listed := smBook{state: "organized", primary: true, secs: 10 * hour}
	source := smBook{state: "organized_source", secs: 10 * hour}
	for name, tc := range map[string]struct {
		target smBook
		// group is the listed book's version group; mod changes the listed book.
		group       string
		mod         func(*smBook)
		class, held string
	}{
		"target in the trash":           {target: smBook{state: "deleted", trashed: true, secs: hour}, class: smClassTargetGone},
		"a fragment of a trashed book":  {target: smBook{state: "deleted", trashed: true, secs: 10 * hour}, mod: func(b *smBook) { b.secs = hour }, class: smClassTargetGone, held: smSkipShorter},
		"older copy in its own group":   {target: smBook{group: "g", state: source.state, secs: 10 * hour}, group: "g", class: smClassOwnGroup},
		"target in its group, no files": {target: smBook{group: "g", state: source.state}, group: "g", class: smClassOwnGroup},
		"a fragment of its target":      {target: smBook{group: "g", state: source.state, secs: 10 * hour}, group: "g", mod: func(b *smBook) { b.secs = hour }, class: smClassOwnGroup, held: smSkipShorter},
		"target listed too":             {target: listed, class: smClassBothListed, held: smSkipBothListed},
		"target in another group":       {target: smBook{group: "h", state: source.state, secs: hour}, group: "g", class: smClassElsewhere, held: smSkipElsewhere},
		"target unlisted, no group":     {target: source, class: smClassElsewhere, held: smSkipElsewhere},
		"no file on disk, target trash": {target: smBook{state: "deleted", trashed: true}, mod: func(b *smBook) { b.secs = 0 }, class: smClassTargetGone, held: smSkipNoAudio},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			x := listed
			x.group, x.mark = tc.group, l.add(tc.target)
			if tc.mod != nil {
				tc.mod(&x)
			}
			id := l.add(x)
			_, rows := l.plan(l.fixer())
			require.Len(t, rows, 1, "only the listed marked book is a row")
			assert.Equal(t, tc.class, rows[id].Class)
			assert.Equal(t, tc.held, rows[id].Skipped, rows[id].SkipReason)
			if tc.held != "" {
				assert.Nil(t, rows[id].Proposed)
			}
		})
	}
}

// A trashed target says nothing about a third copy: when the group has another
// listed member, the two are a duplicate pair and the mark waits for a person.
func TestStaleMergeMarks_ThirdListedCopyHolds(t *testing.T) {
	l := newSMLibrary(t)
	target := l.add(smBook{group: "g", state: "deleted", trashed: true})
	other := l.add(smBook{group: "g", state: "organized", primary: true, secs: 60})
	id := l.add(smBook{group: "g", state: "organized", primary: true, secs: 60, mark: target})
	_, rows := l.plan(l.fixer())
	assert.Equal(t, smSkipBothListed, rows[id].Skipped)
	assert.Equal(t, other, rows[id].Current["other_listed"])
}

func TestStaleMergeMarks_LoopAndUnlistedAndMissing(t *testing.T) {
	l := newSMLibrary(t)
	gone := l.add(smBook{state: "organized", primary: true, secs: 60, mark: "01NOSUCHBOOK"})
	unlisted := l.add(smBook{state: "organized_source", secs: 60, mark: gone})
	loop := l.add(smBook{state: "organized", primary: true, secs: 600})
	back := l.add(smBook{state: "organized_source", secs: 60, mark: loop})
	_, err := l.st.ModifyBook(loop, func(b *database.Book) error { b.MergedIntoBookID = &back; return nil })
	require.NoError(t, err)

	_, rows := l.plan(l.fixer())
	assert.Empty(t, rows[gone].Skipped, rows[gone].SkipReason)
	assert.Equal(t, smSkipLoop, rows[loop].Skipped)
	assert.NotContains(t, rows, unlisted, "a marked book Audiobookshelf does not list is a real merge loser, not a row")
}

// A file replaced by other audio is not this book's audio. One a tag write
// moved by a few bytes is, and the row says so.
func TestStaleMergeMarks_FileSizeChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		size int
		held string
	}{
		"other audio": {size: smSizeSlack + 6, held: smSkipNotOnDisk},
		"a tag write": {size: smSizeSlack + 5},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			id := l.add(smBook{state: "organized", primary: true, secs: 60, mark: "01NOSUCHBOOK"})
			require.NoError(t, os.WriteFile(l.book(id).FilePath, make([]byte, tc.size), 0o600))
			_, rows := l.plan(l.fixer())
			require.Equal(t, tc.held, rows[id].Skipped, rows[id].SkipReason)
			if tc.held == "" {
				assert.Contains(t, rows[id].Flags, smFlagSizeDrift)
				assert.Equal(t, repairs.RiskReview, rows[id].Risk)
			}
		})
	}
}

// A second listed copy that no mark and no version group joins to the book is
// still a duplicate pair, and which one to keep is a person's choice.
func TestStaleMergeMarks_UnlinkedListedCopyHolds(t *testing.T) {
	l := newSMLibrary(t)
	other := l.add(smBook{group: "h", state: "organized", primary: true, secs: 36000})
	id := l.add(smBook{group: "g", state: "organized", primary: true, secs: 35900, mark: "01NOSUCHBOOK"})
	_, rows := l.plan(l.fixer())
	assert.Equal(t, smSkipBothListed, rows[id].Skipped)
	assert.Equal(t, smClassBothListed, rows[id].Class)
	assert.Contains(t, rows[id].SkipReason, other)
}

// Apply clears the mark and nothing else, and the operation's revert puts it
// back. A held row handed to it is not written.
func TestStaleMergeMarks_ApplyAndRevert(t *testing.T) {
	l := newSMLibrary(t)
	f := l.fixer()
	target := l.add(smBook{state: "deleted", trashed: true})
	id := l.add(smBook{state: "organized", primary: true, secs: 60, mark: target})
	other := l.add(smBook{state: "organized", primary: true, secs: 600})
	pair := l.add(smBook{state: "organized", primary: true, secs: 600, mark: other})
	before := l.book(id)
	require.True(t, before.IsRetired())
	res, _ := l.plan(f)

	const opID = "op-sm"
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairrun.Apply(context.Background(), f, res, "plan-1", []string{id, pair}, repairrun.Deps{Guard: l.st, Writer: w, OpID: opID})
	require.NoError(t, err)
	require.Equal(t, 1, out.Applied, "%v", out.ByOutcome)

	after := l.book(id)
	assert.Nil(t, after.MergedIntoBookID, "nil, not a pointer to an empty string")
	assert.False(t, after.IsRetired())
	assert.True(t, database.ABSLibraryFilter().Matches(after))
	assert.Equal(t, before.FilePath, after.FilePath)
	assert.Equal(t, other, *l.book(pair).MergedIntoBookID, "a duplicate pair is left to a person")
	assert.True(t, l.book(target).IsSoftDeleted(), "the target stays in the trash")

	_, err = audiobooks.NewRevertService(l.st).RevertOperation(opID)
	require.NoError(t, err)
	require.NotNil(t, l.book(id).MergedIntoBookID)
	assert.Equal(t, target, *l.book(id).MergedIntoBookID)
}

// A book merged again, or unlisted, after the plan is refused.
func TestStaleMergeMarks_ChangedSincePlan(t *testing.T) {
	l := newSMLibrary(t)
	f := l.fixer()
	id := l.add(smBook{state: "organized", primary: true, secs: 60, mark: "01NOSUCHBOOK"})
	_, rows := l.plan(f)
	fresh, err := f.Replan(context.Background(), nil, rows[id], &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, rows[id].Fingerprint, fresh.Fingerprint, "an unchanged book re-plans the same")

	for name, mod := range map[string]func(*database.Book){
		"merged again": func(b *database.Book) { s := "01ANOTHERBOOK"; b.MergedIntoBookID = &s },
		"unlisted":     func(b *database.Book) { no := false; b.IsPrimaryVersion = &no },
	} {
		_, err := l.st.ModifyBook(id, func(b *database.Book) error { mod(b); return nil })
		require.NoError(t, err)
		w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-"+name)
		require.ErrorIs(t, f.Apply(context.Background(), w, fresh), repairs.ErrChangedSincePlan, name)
		require.NotNil(t, l.book(id).MergedIntoBookID, name)
	}
}

// addTones puts one more one-second file per tone on a book.
// A tone is a frequency in Hz; "+" after it writes a title tag, which changes
// the file but not its audio.
func (l *smLibrary) addTones(id string, tones ...string) {
	l.t.Helper()
	tooltest.RequireAll(l.t, "ffmpeg")
	for _, tone := range tones {
		l.n++
		path := filepath.Join(l.dir, "part"+strconv.Itoa(l.n)+".mp3")
		hz, tagged := strings.CutSuffix(tone, "+")
		args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=duration=1:frequency=" + hz}
		if tagged {
			args = append(args, "-metadata", "title=A title written later")
		}
		out, err := exec.Command("ffmpeg", append(args, path)...).CombinedOutput()
		require.NoError(l.t, err, string(out))
		info, err := os.Stat(path)
		require.NoError(l.t, err)
		require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, FileSize: info.Size(), Duration: new(1)}))
	}
}

// Audio held twice is counted once on both sides: a merge target that repeats
// its tracks is not longer than the clean copy, and a fragment that repeats its
// own is not as long as the full book.
func TestStaleMergeMarks_RepeatedAudioCountsOnce(t *testing.T) {
	const twice = "2 file(s) of the target repeat the audio of another of its files"
	for name, tc := range map[string]struct {
		target, own []string
		held        string
		evidence    string
	}{
		"target repeats its tracks":             {target: []string{"300", "400", "300", "400"}, own: []string{"300", "400"}, evidence: twice},
		"target repeats them with other tags":   {target: []string{"300", "400", "300+", "400+"}, own: []string{"300", "400"}, evidence: twice},
		"other audio of the same length counts": {target: []string{"300", "400", "500", "600"}, own: []string{"300", "400"}, held: smSkipShorter},
		"a fragment repeats its tracks":         {target: []string{"300", "400", "500", "600"}, own: []string{"300", "400", "300+", "400+"}, held: smSkipShorter},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSMLibrary(t)
			target := l.add(smBook{state: "deleted", trashed: true})
			l.addTones(target, tc.target...)
			id := l.add(smBook{state: "organized", primary: true, mark: target})
			l.addTones(id, tc.own...)
			_, rows := l.plan(l.fixer())
			assert.Equal(t, tc.held, rows[id].Skipped, rows[id].SkipReason)
			if tc.evidence != "" {
				assert.Contains(t, rows[id].Evidence, tc.evidence)
			}
		})
	}
}

// "Monster" is not a copy of "We Hunt Monsters 8": the letters of one title are
// in the other, the word is not. The lengths are close by chance.
func TestStaleMergeMarks_WordInsideAnotherIsNotTheSameTitle(t *testing.T) {
	l := newSMLibrary(t)
	other := l.add(smBook{group: "h", state: "organized", primary: true, secs: 48180})
	id := l.add(smBook{group: "g", state: "organized", primary: true, secs: 48510, mark: "01NOSUCHBOOK"})
	for bookID, title := range map[string]string{other: "Monster", id: "We Hunt Monsters 8"} {
		_, err := l.st.ModifyBook(bookID, func(cur *database.Book) error {
			cur.Title = title
			return nil
		})
		require.NoError(t, err)
	}
	_, rows := l.plan(l.fixer())
	assert.Empty(t, rows[id].Skipped, rows[id].SkipReason)
	assert.Equal(t, map[string]string{staleMergeMarkField: ""}, rows[id].Proposed)
}
