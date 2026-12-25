// file: internal/plugins/maintenance/junk_author_given_test.go
// guid: 4857ae39-26d8-473f-a3a6-7b790299903b

package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// A person's list is planned as given: a real person's name (the reader) is
// replaced, though no rule calls it junk, and only on the listed books. The
// revert puts the reader back and takes the lock off.
func TestJunkAuthorFixer_GivenAuthors(t *testing.T) {
	f := newJunkFixture(t)
	dickens := f.author("Charles Dickens")
	f.book(junkBookSpec{title: "Bleak House", path: "/lib/bleak", author: "Charles Dickens"})
	book := func(title, author string) string {
		return f.book(junkBookSpec{title: title, path: "/lib/" + title, author: author,
			tags: map[string]string{"artist": "Anton Lesser"}})
	}
	wrong := book("Great Expectations", "Anton Lesser")
	unlisted := book("Hard Times", "Anton Lesser")
	moved := book("Little Dorrit", "Someone Else")
	locked := book("Oliver Twist", "Anton Lesser")
	missing := book("Dombey and Son", "Anton Lesser")
	many := f.book(junkBookSpec{title: "The Pickwick Papers", path: "/lib/pickwick", author: "Anton Lesser",
		coAuthor: "Frank Muller", narratorCredit: "Simon Vance"})
	coWritten := f.book(junkBookSpec{title: "No Thoroughfare", path: "/lib/no", author: "Anton Lesser", coAuthor: "Wilkie Collins"})
	require.NoError(t, f.s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked,
		Field: database.FieldKeyAuthorName, OverrideLocked: true}))
	lesser := f.author("Anton Lesser")
	require.Empty(t, f.plan().Rows, "no rule calls these names junk")

	to := func(id, name string) givenAuthor { return givenAuthor{BookID: id, From: "Anton Lesser", To: name} }
	raw, err := json.Marshal(junkAuthorParams{Books: []givenAuthor{to(wrong, "Charles Dickens"), to(moved, "Charles Dickens"),
		to(locked, "Charles Dickens"), to(missing, "Charels Dickens"), to("nope", "Charles Dickens"),
		{BookID: many, From: "Anton Lesser", To: "Charles Dickens", SoleAuthor: true}, to(coWritten, "Charles Dickens")}})
	require.NoError(t, err)
	res, err := repairs.RunPlan(context.Background(), f.fixer, raw, repairs.PlanDeps{Guard: f.s}, &fakeReporter{})
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{wrong: "", moved: junkAuthorSkipAuthorMoved, locked: junkAuthorSkipUserLocked,
		missing: junkAuthorSkipAmbiguous, "nope": junkSkipGone, many: "", coWritten: ""}, skipped)

	plan := roundTripPlan(t, res)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairs.RunApply(context.Background(), f.fixer, &plan, "plan-1", []string{wrong, moved, locked, missing, many, coWritten}, false,
		repairs.ApplyDeps{Guard: f.s, Writer: w, OpID: junkTestOpID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 3, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, []int{dickens}, f.credits(wrong))
	require.Equal(t, dickens, *f.primary(wrong))
	require.Equal(t, []int{lesser}, f.credits(unlisted))
	require.Equal(t, []int{dickens, f.author("Simon Vance")}, f.credits(many), "the other author goes, the reader stays")
	require.Equal(t, dickens, *f.primary(many))
	require.Equal(t, []int{dickens, f.author("Wilkie Collins")}, f.credits(coWritten), "a co-author stays")
	require.Equal(t, []int{lesser}, f.credits(locked))
	authorLocked := func() bool {
		locks, err := database.LoadFieldLocks(f.s, wrong)
		require.NoError(t, err)
		return locks.Locked(database.FieldKeyAuthorName)
	}
	require.True(t, authorLocked())

	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, []int{lesser}, f.credits(wrong))
	require.Equal(t, lesser, *f.primary(wrong))
	require.False(t, authorLocked())
	require.Equal(t, []int{lesser, f.author("Frank Muller"), f.author("Simon Vance")}, f.credits(many))
	require.Equal(t, lesser, *f.primary(many))
}

func TestDecodeJunkAuthorParams_Given(t *testing.T) {
	for name, raw := range map[string]string{
		"no new name": `{"books":[{"book_id":"a","from":"B"}]}`,
		"twice":       `{"books":[{"book_id":"a","from":"B","to":"C"},{"book_id":"a","from":"B","to":"D"}]}`,
		"no change":   `{"books":[{"book_id":"a","from":"B","to":"B"}]}`,
		"mixed":       `{"author_ids":[1],"books":[{"book_id":"a","from":"B","to":"C"}]}`,
	} {
		_, err := decodeJunkAuthorParams(json.RawMessage(raw))
		require.Error(t, err, name)
	}
}

// A given list of authors is the book's whole author credit afterwards, in
// that order: every other author goes, the reader stays, and a name without a
// record gets one only when the row says so. Two rows may name the same new
// author. The revert puts everything back, the created record included.
func TestJunkAuthorFixer_GivenAuthorList(t *testing.T) {
	f := newJunkFixture(t)
	chaney := f.author("J.N. Chaney")
	const both = "J.N. Chaney, Scott Moon"
	book := func(title, author, co string) string {
		return f.book(junkBookSpec{title: title, path: "/lib/" + title, author: author, coAuthor: co, narratorCredit: "Simon Vance"})
	}
	wrongMain := book("Orion Colony", "Warrior Fleet", both)
	combined := book("Orion Uncharted", "J.N. Chaney", both)
	noCreate := book("Orion Awakened", "Warrior Fleet", "")
	gone := book("Orion Protected", "J.N. Chaney", "")
	reader := f.author("Simon Vance")
	junk, joined := f.author("Warrior Fleet"), f.author(both)

	names := []string{"J.N. Chaney", "Scott Moon"}
	raw, err := json.Marshal(junkAuthorParams{Books: []givenAuthor{
		{BookID: wrongMain, From: "Warrior Fleet", Authors: names, CreateMissing: true},
		{BookID: combined, From: both, Authors: names, CreateMissing: true},
		{BookID: noCreate, From: "Warrior Fleet", Authors: names},
		{BookID: gone, From: "Warrior Fleet", Authors: names, CreateMissing: true},
	}})
	require.NoError(t, err)
	res, err := repairs.RunPlan(context.Background(), f.fixer, raw, repairs.PlanDeps{Guard: f.s}, &fakeReporter{})
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{wrongMain: "", combined: "", noCreate: junkAuthorSkipAmbiguous, gone: junkAuthorSkipAuthorMoved}, skipped)
	require.Equal(t, "J.N. Chaney; Scott Moon", rowByID(res, wrongMain).Proposed["author"])
	require.Equal(t, "Scott Moon", rowByID(res, wrongMain).Proposed["creates"])
	none, err := f.s.GetAuthorByName("Scott Moon")
	require.NoError(t, err)
	require.Nil(t, none, "a plan creates nothing")

	plan := roundTripPlan(t, res)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairs.RunApply(context.Background(), f.fixer, &plan, "plan-1", []string{wrongMain, combined}, false,
		repairs.ApplyDeps{Guard: f.s, Writer: w, OpID: junkTestOpID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "outcomes %v", out.ByOutcome)
	moon, err := f.s.GetAuthorByName("Scott Moon")
	require.NoError(t, err)
	require.NotNil(t, moon)
	for _, id := range []string{wrongMain, combined} {
		require.Equal(t, []int{chaney, moon.ID, reader}, f.credits(id))
		require.Equal(t, chaney, *f.primary(id))
	}

	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, []int{junk, joined, reader}, f.credits(wrongMain))
	require.Equal(t, junk, *f.primary(wrongMain))
	require.Equal(t, []int{chaney, joined, reader}, f.credits(combined))
	none, err = f.s.GetAuthorByName("Scott Moon")
	require.NoError(t, err)
	require.Nil(t, none, "the created author goes with the undo")
}

// The main-author link alone may be wrong: the wrong name is in no credit and
// the list repeats the credits the book has.
func TestJunkAuthorFixer_GivenAuthorListFixesMainLink(t *testing.T) {
	f := newJunkFixture(t)
	junk, weeks, brett := f.author("The Way of Shadows Saga"), f.author("Brent Weeks"), f.author("Peter V. Brett")
	id := f.book(junkBookSpec{title: "Perfect Shadow", path: "/lib/ps", author: "The Way of Shadows Saga"})
	require.NoError(t, f.s.SetBookAuthors(id, []database.BookAuthor{
		{BookID: id, AuthorID: brett, Role: "co-author", Position: 0}, {BookID: id, AuthorID: weeks, Role: "author", Position: 1}}))
	raw, err := json.Marshal(junkAuthorParams{Books: []givenAuthor{
		{BookID: id, From: "The Way of Shadows Saga", Authors: []string{"Brent Weeks", "Peter V. Brett"}}}})
	require.NoError(t, err)
	res, err := repairs.RunPlan(context.Background(), f.fixer, raw, repairs.PlanDeps{Guard: f.s}, &fakeReporter{})
	require.NoError(t, err)
	require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
	plan := roundTripPlan(t, res)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairs.RunApply(context.Background(), f.fixer, &plan, "plan-1", []string{id}, false,
		repairs.ApplyDeps{Guard: f.s, Writer: w, OpID: junkTestOpID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 1, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, []int{weeks, brett}, f.credits(id))
	require.Equal(t, weeks, *f.primary(id))
	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, []int{brett, weeks}, f.credits(id))
	require.Equal(t, junk, *f.primary(id))
}

func TestDecodeJunkAuthorParams_GivenList(t *testing.T) {
	for name, raw := range map[string]string{
		"both forms":        `{"books":[{"book_id":"a","from":"B","to":"C","authors":["C"]}]}`,
		"sole with list":    `{"books":[{"book_id":"a","from":"B","authors":["C"],"sole_author":true}]}`,
		"empty name":        `{"books":[{"book_id":"a","from":"B","authors":["C"," "]}]}`,
		"name twice":        `{"books":[{"book_id":"a","from":"B","authors":["C","C"]}]}`,
		"only the old name": `{"books":[{"book_id":"a","from":"B","authors":["B"]}]}`,
		"no from, one name": `{"books":[{"book_id":"a","to":"C"}]}`,
		"create without it": `{"books":[{"book_id":"a","from":"B","to":"C","create_missing":true}]}`,
	} {
		_, err := decodeJunkAuthorParams(json.RawMessage(raw))
		require.Error(t, err, name)
	}
}

// A right main author named in the list stays: the list adds the co-author the
// book lacks, or puts the credits in order. A book that has the list already is
// skipped. The revert puts every credit back.
func TestJunkAuthorFixer_GivenAuthorListKeepsMain(t *testing.T) {
	f := newJunkFixture(t)
	feist, wurts, reader := f.author("Raymond E. Feist"), f.author("Janny Wurts"), f.author("Simon Vance")
	book := func(title, author, co string) string {
		return f.book(junkBookSpec{title: title, path: "/lib/" + title, author: author, coAuthor: co, narratorCredit: "Simon Vance"})
	}
	lacks := book("Daughter of the Empire", "Raymond E. Feist", "")
	creates := book("Honored Enemy", "Raymond E. Feist", "")
	swapped := book("Servant of the Empire", "Janny Wurts", "Raymond E. Feist")
	moved := book("Mistress of the Empire", "Janny Wurts", "")
	names := []string{"Raymond E. Feist", "Janny Wurts"}
	list := []givenAuthor{
		{BookID: lacks, From: names[0], Authors: names},
		{BookID: creates, From: names[0], Authors: []string{names[0], "William R. Forstchen"}, CreateMissing: true},
		{BookID: swapped, From: names[0], Authors: names},
		{BookID: moved, From: names[0], Authors: names},
	}
	before := map[string][]int{}
	for _, g := range list {
		before[g.BookID] = f.credits(g.BookID)
	}
	res := f.givenRun(list, 3)
	require.Contains(t, rowByID(res, lacks).Reason, "stays")
	require.Equal(t, junkAuthorSkipAuthorMoved, rowByID(res, moved).Skipped)
	forstchen := f.author("William R. Forstchen")
	require.Equal(t, []int{feist, wurts, reader}, f.credits(lacks))
	require.Equal(t, []int{feist, forstchen, reader}, f.credits(creates))
	require.Equal(t, []int{feist, wurts, reader}, f.credits(swapped))
	for _, id := range []string{lacks, creates, swapped} {
		require.Equal(t, feist, *f.primary(id))
	}

	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	for id, want := range before {
		require.Equal(t, want, f.credits(id))
	}
	require.Equal(t, wurts, *f.primary(swapped))

	require.NoError(t, f.s.SetBookAuthors(lacks, []database.BookAuthor{
		{BookID: lacks, AuthorID: feist, Role: "author", Position: 0}, {BookID: lacks, AuthorID: wurts, Role: "co-author", Position: 1}}))
	require.Equal(t, junkAuthorSkipSameAuthors, f.givenRunPlan(list[:1]).Rows[0].Skipped)
}

// givenRunPlan plans books as one list.
func (f *junkFixture) givenRunPlan(books []givenAuthor) *repairs.PlanResult {
	f.t.Helper()
	raw, err := json.Marshal(junkAuthorParams{Books: books})
	require.NoError(f.t, err)
	res, err := repairs.RunPlan(context.Background(), f.fixer, raw, repairs.PlanDeps{Guard: f.s}, &fakeReporter{})
	require.NoError(f.t, err)
	return res
}

// givenRun plans and applies books as one list and returns the plan.
func (f *junkFixture) givenRun(books []givenAuthor, applied int) *repairs.PlanResult {
	f.t.Helper()
	res := f.givenRunPlan(books)
	plan := roundTripPlan(f.t, res)
	ids := make([]string, 0, len(books))
	for _, g := range books {
		ids = append(ids, g.BookID)
	}
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairs.RunApply(context.Background(), f.fixer, &plan, "plan-1", ids, false,
		repairs.ApplyDeps{Guard: f.s, Writer: w, OpID: junkTestOpID}, &fakeReporter{})
	require.NoError(f.t, err)
	require.Equal(f.t, applied, out.Applied, "outcomes %v", out.ByOutcome)
	return res
}

// A book without any author takes a list with no "from"; one that has an
// author by now is skipped. The revert empties the book's credits again.
func TestJunkAuthorFixer_GivenAuthorForBookWithNone(t *testing.T) {
	f := newJunkFixture(t)
	weeks := f.author("Brent Weeks")
	bare := f.book(junkBookSpec{title: "Perfect Shadow", path: "/lib/ps", author: "Brent Weeks"})
	hasOne := f.book(junkBookSpec{title: "Shadow's Edge", path: "/lib/se", author: "Someone Else"})
	require.NoError(t, f.s.SetBookAuthors(bare, nil))
	_, err := f.s.ModifyBook(bare, func(b *database.Book) error { b.AuthorID, b.Author = nil, nil; return nil })
	require.NoError(t, err)
	require.Nil(t, f.primary(bare))

	res := f.givenRun([]givenAuthor{{BookID: bare, Authors: []string{"Brent Weeks"}}, {BookID: hasOne, Authors: []string{"Brent Weeks"}}}, 1)
	require.Equal(t, junkAuthorSkipAuthorMoved, rowByID(res, hasOne).Skipped)
	require.Equal(t, []int{weeks}, f.credits(bare))
	require.Equal(t, weeks, *f.primary(bare))
	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Empty(t, f.credits(bare))
	require.Nil(t, f.primary(bare))
}

// A pen name that is also a series name is refused as a work, unless the
// person confirms the author; a confirmed name must still have a record.
func TestJunkAuthorFixer_GivenAuthorConfirmed(t *testing.T) {
	f := newJunkFixture(t)
	pen := f.author("Shirtaloon")
	f.mkSeries("Shirtaloon", "Shirtaloon")
	plain := f.book(junkBookSpec{title: "Book One", path: "/lib/1", author: "Heath Miller"})
	confirmed := f.book(junkBookSpec{title: "Book Two", path: "/lib/2", author: "Heath Miller"})
	unknown := f.book(junkBookSpec{title: "Book Three", path: "/lib/3", author: "Heath Miller"})
	res := f.givenRun([]givenAuthor{{BookID: plain, From: "Heath Miller", To: "Shirtaloon"},
		{BookID: confirmed, From: "Heath Miller", To: "Shirtaloon", Confirmed: true},
		{BookID: unknown, From: "Heath Miller", To: "Shirtalon", Confirmed: true}}, 1)
	require.Equal(t, junkAuthorSkipAmbiguous, rowByID(res, plain).Skipped)
	require.Equal(t, junkAuthorSkipAmbiguous, rowByID(res, unknown).Skipped)
	require.Equal(t, []int{pen}, f.credits(confirmed))
}

// Of two records with the same name, the one that has books is meant; two
// with books stay ambiguous.
func TestJunkAuthorIndex_GivenTargetTwins(t *testing.T) {
	idx := &junkAuthorIndex{
		authorsByID: map[int]database.Author{1: {ID: 1, Name: "Ada Stra"}, 2: {ID: 2, Name: "Ada Stra"}},
		ownBooks:    map[int][]database.BookCore{1: {{ID: "a"}}},
	}
	b := &database.Book{ID: "x", Title: "Other"}
	got, why := idx.givenTarget("Ada Stra", givenAuthor{}, b)
	require.Empty(t, why)
	require.Equal(t, 1, got.ID)
	idx.ownBooks[2] = []database.BookCore{{ID: "b"}}
	_, why = idx.givenTarget("Ada Stra", givenAuthor{}, b)
	require.NotEmpty(t, why)
}

// The wrong name may be only the main-author link, and the right one not
// credited yet: the book ends with that credit, never with none.
func TestJunkAuthorFixer_GivenAuthorAddsMissingCredit(t *testing.T) {
	f := newJunkFixture(t)
	weeks, brett := f.author("Brent Weeks"), f.author("Peter V. Brett")
	reader := f.author("Simon Vance")
	book := func(title string, credits ...int) string {
		id := f.book(junkBookSpec{title: title, path: "/lib/" + title, author: "The Way of Shadows Saga"})
		var rows []database.BookAuthor
		for _, a := range credits {
			role := "author"
			if a == reader {
				role = "narrator"
			}
			rows = append(rows, database.BookAuthor{BookID: id, AuthorID: a, Role: role, Position: len(rows)})
		}
		require.NoError(t, f.s.SetBookAuthors(id, rows))
		return id
	}
	sole, bare, plain := book("Perfect Shadow", brett, reader), book("Shadow's Edge"), book("Beyond the Shadows", brett)
	from := "The Way of Shadows Saga"
	f.givenRun([]givenAuthor{{BookID: sole, From: from, To: "Brent Weeks", SoleAuthor: true},
		{BookID: bare, From: from, To: "Brent Weeks"}, {BookID: plain, From: from, To: "Brent Weeks"}}, 3)
	require.Equal(t, []int{weeks, reader}, f.credits(sole))
	require.Equal(t, []int{weeks}, f.credits(bare))
	require.Equal(t, []int{weeks, brett}, f.credits(plain))
	for _, id := range []string{sole, bare, plain} {
		require.Equal(t, weeks, *f.primary(id))
	}
	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, []int{brett, reader}, f.credits(sole))
	require.Empty(t, f.credits(bare))
}

// A listed book with a file under books/itunes is changed in the app only:
// the file keeps its bytes, its time and its record. Without a list the guard
// still holds such a book.
func TestJunkAuthorFixer_GivenAuthorITunesBookDatabaseOnly(t *testing.T) {
	f := newJunkFixture(t)
	weeks := f.author("Brent Weeks")
	dir := filepath.Join(t.TempDir(), "books", "itunes", "Perfect Shadow")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	file := filepath.Join(dir, "01.m4b")
	require.NoError(t, os.WriteFile(file, []byte("audio with tags"), 0o644))
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(file, old, old))
	id := f.book(junkBookSpec{title: "Perfect Shadow", path: dir, author: "The Way of Shadows Saga",
		tags: map[string]string{"artist": "The Way of Shadows Saga"}})
	record := func() []database.BookFile {
		files, err := f.s.GetBookFiles(id)
		require.NoError(t, err)
		return files
	}
	before := record()

	res := f.givenRun([]givenAuthor{{BookID: id, From: "The Way of Shadows Saga", To: "Brent Weeks"}}, 1)
	require.Empty(t, res.Rows[0].Skipped, res.Rows[0].SkipReason)
	require.Equal(t, []int{weeks}, f.credits(id))
	require.Equal(t, before, record())
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "audio with tags", string(data))
	fi, err := os.Stat(file)
	require.NoError(t, err)
	require.True(t, fi.ModTime().Equal(old), "the file was written")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	// The same kind of book, found by the rules instead of a list.
	junk := f.book(junkBookSpec{title: "Shadow's Edge", path: filepath.Join(filepath.Dir(dir), "Shadows Edge"), author: "read by narrator",
		tags: map[string]string{"artist": "Brent Weeks"}})
	require.Equal(t, repairs.SkipITunes, f.row(f.plan(), "read by narrator", junk).Skipped)
}

// A list does not lift the hold on Doctor Who, Big Finish and Torchwood.
func TestJunkAuthorFixer_GivenAuthorKeepsOwnerManualHold(t *testing.T) {
	f := newJunkFixture(t)
	f.author("Brent Weeks")
	id := f.book(junkBookSpec{title: "Storm Warning", path: "/mnt/data/books/itunes/Big Finish/Storm Warning", author: "Big Finish Audio Saga"})
	res := f.givenRunPlan([]givenAuthor{{BookID: id, From: "Big Finish Audio Saga", To: "Brent Weeks"}})
	require.Equal(t, repairs.SkipOwnerManual, res.Rows[0].Skipped)
}
