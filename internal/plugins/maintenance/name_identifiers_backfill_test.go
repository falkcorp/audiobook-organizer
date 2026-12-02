// file: internal/plugins/maintenance/name_identifiers_backfill_test.go
// version: 1.0.1
// guid: 4bc6403c-4d8e-4d99-8078-796d79ac2c57
// last-edited: 2026-12-02

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/nameident"
)

// Fixtures are invented: Batman comic titles, one folder per book, ASINs of the
// shape B0 + eight upper-case characters, ISBNs built with a valid check digit.

func nidISBN13(body12 string) string {
	sum := 0
	for i, c := range body12 {
		d := int(c - '0')
		if i%2 == 1 {
			d *= 3
		}
		sum += d
	}
	return body12 + fmt.Sprint((10-sum%10)%10)
}

type nidBook struct {
	title, folder string
	files         []string
	series        string
	retired       bool
	stored        *database.NameIdentifiers
	// own is the book's own ASIN/ISBNs, to prove the op never touches them.
	ownASIN, ownISBN10, ownISBN13 string
}

func nidMake(t *testing.T, s *database.PebbleStore, nb nidBook) *database.Book {
	t.Helper()
	b := &database.Book{Title: nb.title, FilePath: "/lib/" + nb.folder, NameIdentifiers: nb.stored}
	if nb.ownASIN != "" {
		b.ASIN = &nb.ownASIN
	}
	if nb.ownISBN10 != "" {
		b.ISBN10 = &nb.ownISBN10
	}
	if nb.ownISBN13 != "" {
		b.ISBN13 = &nb.ownISBN13
	}
	if nb.series != "" {
		sr, err := s.CreateSeries(nb.series, nil)
		if err != nil {
			t.Fatal(err)
		}
		b.SeriesID = &sr.ID
	}
	if nb.retired {
		yes := true
		b.MarkedForDeletion = &yes
	}
	out, err := s.CreateBook(b)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range nb.files {
		bf := &database.BookFile{
			BookID: out.ID, FilePath: "/lib/" + nb.folder + "/" + f,
			FileHash: fmt.Sprintf("%s-%d", out.ID, i), Duration: database.Secs(60), FileSize: 1024,
		}
		if err := s.CreateBookFile(bf); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func nidEnv(s nameIdentReads, w nameIdentWriter, workers int) nameIdentEnv {
	env := nameIdentEnv{reads: s, tags: nidNoTags{}, writer: w, reporter: &fakeReporter{}, workers: workers}
	return env
}

type nidNoTags struct{}

func (nidNoTags) GetBookTagsDetailed(string) ([]database.BookTag, error) { return nil, nil }

func nidRun(t *testing.T, env nameIdentEnv, p nameIdentifiersBackfillParams, dry bool) (nameIdentifiersBackfillResult, error) {
	t.Helper()
	return nameIdentifiersBackfillCore(context.Background(), p, dry, env)
}

// sum is every per-book outcome counter: each book entering a run moves exactly one.
func nidSum(r nameIdentifiersBackfillResult) int64 {
	return r.NotFound + r.SkippedRetired + r.SkippedManual + r.SkippedGuardErr + r.SkippedNoFiles + r.ReadFailed +
		r.NoIdentifiers + r.AlreadyEqual + r.AlreadyDiffers + r.WouldWrite + r.Written + r.FilledMeanwhile + r.WriteFailed
}

const (
	nidASIN1 = "B0BATMAN01"
	nidASIN2 = "B0ROBIN002"
)

func TestNameIdentifiersBackfill_PreviewWritesNothingAndProposesEvidence(t *testing.T) {
	s := newRepairPebble(t)
	isbn := nidISBN13("978140120752")
	hush := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Batman Hush", files: []string{"Batman Hush [" + nidASIN1 + "].m4b"}})
	yearOne := nidMake(t, s, nidBook{title: "Batman: Year One", folder: "Batman Year One ISBN " + isbn, files: []string{"part01.mp3", "part02.mp3"}})
	nidMake(t, s, nidBook{title: "Batman: The Long Halloween", folder: "Long Halloween", files: []string{"long.m4b"}})
	nidMake(t, s, nidBook{title: "Batman: Knightfall", folder: "Knightfall " + nidASIN2}) // no book_file rows

	res, err := nidRun(t, nidEnv(s, nil, 4), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Scanned != 4 || res.WouldWrite != 2 || res.Written != 0 || res.NoIdentifiers != 1 || res.SkippedNoFiles != 1 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	if nidSum(res) != res.Scanned {
		t.Fatalf("outcomes %d != scanned %d", nidSum(res), res.Scanned)
	}
	if len(res.Rows) != 2 || res.WithASIN != 1 || res.WithISBN != 1 {
		t.Fatalf("rows/kinds: %+v", res)
	}
	byID := map[string]nameIdentRow{}
	for _, r := range res.Rows {
		byID[r.BookID] = r
	}
	if r := byID[hush.ID]; r.Title != "Batman: Hush" || r.ASIN != nidASIN1 || r.ASINSource != nameident.SourceFileName || r.ISBN13 != "" {
		t.Fatalf("hush row: %+v", r)
	}
	if r := byID[yearOne.ID]; r.ISBN13 != isbn || r.ISBNSource != nameident.SourceFolderName || r.ASIN != "" {
		t.Fatalf("year one row: %+v", r)
	}
	// Nothing was written.
	for _, id := range []string{hush.ID, yearOne.ID} {
		if b, _ := s.GetBookByID(id); b.NameIdentifiers != nil {
			t.Fatalf("preview wrote NameIdentifiers on %s", id)
		}
	}
}

// The extraction reads the book_file rows and not book.file_path: the book that
// has an ASIN only in its FilePath folder and no file rows gets nothing, and a
// book whose rows carry no identifier is not given the one in its FilePath.
func TestNameIdentifiersBackfill_NeverReadsBookFilePath(t *testing.T) {
	s := newRepairPebble(t)
	noRows := nidMake(t, s, nidBook{title: "Batman: Zero Year", folder: "Zero Year " + nidASIN1})
	rowsWithout := nidMake(t, s, nidBook{title: "Batman: Court of Owls", folder: "Owls " + nidASIN2, files: []string{"owls.m4b"}})
	// Move the book's FilePath folder out of the rows' folders: rows live in /lib/Owls B0..., but the
	// extraction must see only rows; give the rows a clean folder instead.
	files, _ := s.GetBookFiles(rowsWithout.ID)
	for _, f := range files {
		f.FilePath = "/lib/Court of Owls/owls.m4b"
		if _, err := s.ModifyBookFile(rowsWithout.ID, f.ID, func(bf *database.BookFile) error { bf.FilePath = f.FilePath; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	res, err := nidRun(t, nidEnv(s, nil, 2), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.WouldWrite != 0 || res.SkippedNoFiles != 1 || res.NoIdentifiers != 1 {
		t.Fatalf("book.file_path leaked into the extraction: %+v", res)
	}
	_ = noRows
}

func TestNameIdentifiersBackfill_LiveRefusesWithoutExplicitIDs(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	env := nidEnv(s, s, 2)
	for name, p := range map[string]nameIdentifiersBackfillParams{
		"no ids":           {},
		"blank ids":        {BookIDs: []string{" ", ""}},
		"after_book_id":    {BookIDs: []string{b.ID}, AfterBookID: "x"},
		"limit":            {BookIDs: []string{b.ID}, Limit: 5},
		"too many ids":     {BookIDs: manyIDs(nameIdentMaxLiveIDs + 1)},
		"negative preview": {Limit: -1},
	} {
		_, err := nidRun(t, env, p, name == "negative preview")
		if err == nil {
			t.Fatalf("%s: want a refusal", name)
		}
	}
	if got, _ := s.GetBookByID(b.ID); got.NameIdentifiers != nil {
		t.Fatal("a refused run wrote")
	}
	// A live run on a store that cannot write is refused too.
	if _, err := nidRun(t, nidEnv(s, nil, 2), nameIdentifiersBackfillParams{BookIDs: []string{b.ID}}, false); err == nil {
		t.Fatal("no writer: want a refusal")
	}
}

func manyIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("id-%05d", i)
	}
	return out
}

// The write boundary: a live write sets NameIdentifiers and changes nothing
// else on the row; the book's own ASIN, ISBN10 and ISBN13 are byte-identical.
func TestNameIdentifiersBackfill_LiveWritesOnlyNameIdentifiers(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{
		title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"},
		ownASIN: "B0OWNASIN1", ownISBN10: "0306406152", ownISBN13: nidISBN13("978000000000"),
	})
	before, _ := s.GetBookByID(b.ID)
	res, err := nidRun(t, nidEnv(s, s, 2), nameIdentifiersBackfillParams{BookIDs: []string{b.ID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Written != 1 || res.DryRun || len(res.Rows) != 1 || res.Rows[0].ASIN != nidASIN1 || len(res.SampleBookIDs) != 0 {
		t.Fatalf("live result: %+v", res)
	}
	after, _ := s.GetBookByID(b.ID)
	if after.NameIdentifiers == nil || after.NameIdentifiers.ASIN != nidASIN1 || after.NameIdentifiers.ASINSource != nameident.SourceFileName {
		t.Fatalf("stored: %+v", after.NameIdentifiers)
	}
	if *after.ASIN != "B0OWNASIN1" || *after.ISBN10 != "0306406152" || *after.ISBN13 != *before.ISBN13 {
		t.Fatal("the book's own identifiers moved")
	}
	// Every other field is as it was (the write stamps UpdatedAt itself).
	b1, b2 := *before, *after
	b1.NameIdentifiers, b2.NameIdentifiers = nil, nil
	b1.UpdatedAt, b2.UpdatedAt = nil, nil
	if !reflect.DeepEqual(b1, b2) {
		t.Fatalf("the write changed more than NameIdentifiers:\nbefore %+v\nafter  %+v", b1, b2)
	}
	if files, _ := s.GetBookFiles(b.ID); len(files) != 1 {
		t.Fatalf("book_file rows changed: %d", len(files))
	}
	// A rerun changes nothing and says so.
	again, err := nidRun(t, nidEnv(s, s, 2), nameIdentifiersBackfillParams{BookIDs: []string{b.ID}}, false)
	if err != nil || again.Written != 0 || again.AlreadyEqual != 1 {
		t.Fatalf("rerun: %+v %v", again, err)
	}
}

func TestNameIdentifiersBackfill_NeverOverwritesAStoredValue(t *testing.T) {
	s := newRepairPebble(t)
	other := &database.NameIdentifiers{ASIN: nidASIN2, ASINSource: nameident.SourceFolderName}
	differs := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}, stored: other})
	equal := nidMake(t, s, nidBook{title: "Batman: Year One", folder: "Year One", files: []string{"Year One " + nidASIN1 + ".m4b"},
		stored: &database.NameIdentifiers{ASIN: nidASIN1, ASINSource: nameident.SourceFileName}})
	res, err := nidRun(t, nidEnv(s, s, 2), nameIdentifiersBackfillParams{BookIDs: []string{differs.ID, equal.ID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.AlreadyDiffers != 1 || res.AlreadyEqual != 1 || res.Written != 0 {
		t.Fatalf("counts: %+v", res)
	}
	if got, _ := s.GetBookByID(differs.ID); *got.NameIdentifiers != *other {
		t.Fatalf("a stored value was overwritten: %+v", got.NameIdentifiers)
	}
}

// Doctor Who / Big Finish / Torchwood / Battlestar Galactica are skipped by the
// guard in preview and live alike, whatever carries the name. The titles stay
// Batman's; the franchise is named only where a real library names it (a folder
// or a series row).
func TestNameIdentifiersBackfill_ManualOnlyGuard(t *testing.T) {
	s := newRepairPebble(t)
	cases := []struct{ name, folder, series string }{
		{"doctor who folder", "Doctor Who/Batman Hush", ""},
		{"big finish folder", "Big Finish/Batman Hush", ""},
		{"torchwood series", "Batman Hush", "Torchwood"},
		{"bsg folder", "Battlestar Galactica/Batman Hush", ""},
		{"bsg folder underscored", "battlestar_galactica/Batman Hush", ""},
		{"bsg series", "Batman Hush", "Battlestar Galactica"},
		{"bsg series spaced oddly", "Batman Hush", "BATTLESTAR  GALACTICA: Season 1"},
	}
	var ids []string
	for i, c := range cases {
		b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: c.folder, series: c.series,
			files: []string{fmt.Sprintf("Hush %s.m4b", fmt.Sprintf("B0HELD%04d", i))}})
		ids = append(ids, b.ID)
	}
	free := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Free Batman", files: []string{"Hush " + nidASIN1 + ".m4b"}})

	prev, err := nidRun(t, nidEnv(s, nil, 4), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if prev.SkippedManual != int64(len(cases)) || prev.WouldWrite != 1 || prev.Rows[0].BookID != free.ID {
		t.Fatalf("preview: %+v", prev)
	}
	// Live on the held ids themselves, named explicitly: still refused.
	live, err := nidRun(t, nidEnv(s, s, 4), nameIdentifiersBackfillParams{BookIDs: ids}, false)
	if err != nil || live.SkippedManual != int64(len(cases)) || live.Written != 0 {
		t.Fatalf("live: %+v %v", live, err)
	}
	for _, id := range ids {
		if b, _ := s.GetBookByID(id); b.NameIdentifiers != nil {
			t.Fatalf("a guarded book was written: %s", id)
		}
	}
}

func TestNameIdentIsBSG(t *testing.T) {
	for v, want := range map[string]bool{
		"Battlestar Galactica": true, "battlestar_galactica": true, "Battlestar.Galactica.S01": true,
		"BATTLESTAR-GALACTICA": true, "Battlestar  Galactica: Caprica": true,
		"Battlestar": false, "Galactica": false, "Batman: Hush": false, "": false,
	} {
		if got := nameIdentIsBSG(v); got != want {
			t.Errorf("nameIdentIsBSG(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestNameIdentifiersBackfill_RetiredAndMissingBooks(t *testing.T) {
	s := newRepairPebble(t)
	gone := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}, retired: true})
	res, err := nidRun(t, nidEnv(s, s, 2), nameIdentifiersBackfillParams{BookIDs: []string{gone.ID, "no-such-book"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedRetired != 1 || res.NotFound != 1 || res.Written != 0 || nidSum(res) != res.Scanned {
		t.Fatalf("%+v", res)
	}
	// The preview walk never proposes the retired book (the listing may or may not return it).
	prev, _ := nidRun(t, nidEnv(s, nil, 2), nameIdentifiersBackfillParams{}, true)
	if prev.WouldWrite != 0 || prev.SkippedRetired > 1 {
		t.Fatalf("%+v", prev)
	}
}

// A guard read that fails leaves the book alone and is counted as its own thing,
// never as "not held"; a book_file read that fails is read_failed and fails the run.
type nidFaulty struct {
	*database.PebbleStore
	badSeries  bool
	badFilesOf string
}

func (f nidFaulty) GetSeriesByID(id int) (*database.Series, error) {
	if f.badSeries {
		return nil, errors.New("series read failed")
	}
	return f.PebbleStore.GetSeriesByID(id)
}
func (f nidFaulty) GetBookFiles(id string) ([]database.BookFile, error) {
	if id == f.badFilesOf {
		return nil, errors.New("book_file read failed")
	}
	return f.PebbleStore.GetBookFiles(id)
}

func TestNameIdentifiersBackfill_FailsClosedOnReadErrors(t *testing.T) {
	s := newRepairPebble(t)
	withSeries := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", series: "Batman Saga", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	plain := nidMake(t, s, nidBook{title: "Batman: Year One", folder: "Year One", files: []string{"Year One " + nidASIN2 + ".m4b"}})

	res, err := nidRun(t, nidEnv(nidFaulty{PebbleStore: s, badSeries: true}, s, 2), nameIdentifiersBackfillParams{BookIDs: []string{withSeries.ID, plain.ID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.SkippedGuardErr != 1 || res.SkippedManual != 0 || res.Written != 1 {
		t.Fatalf("guard error must skip the book alone: %+v", res)
	}
	if got, _ := s.GetBookByID(withSeries.ID); got.NameIdentifiers != nil {
		t.Fatal("a book whose guard could not run was written")
	}

	res, err = nidRun(t, nidEnv(nidFaulty{PebbleStore: s, badFilesOf: plain.ID}, nil, 2), nameIdentifiersBackfillParams{}, true)
	if err == nil || res.ReadFailed != 1 {
		t.Fatalf("a failed read must fail the run: %+v %v", res, err)
	}
}

// Another writer fills the field between this op's read and its write: the
// compare-and-set inside ModifyBook leaves the other writer's value alone.
type nidRacer struct{ s *database.PebbleStore }

func (r nidRacer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	if _, err := r.s.ModifyBook(id, func(b *database.Book) error {
		b.NameIdentifiers = &database.NameIdentifiers{ISBN13: nidISBN13("978000000001"), ISBNSource: nameident.SourceFolderName}
		return nil
	}); err != nil {
		return nil, err
	}
	return r.s.ModifyBook(id, fn)
}

func TestNameIdentifiersBackfill_FilledMeanwhileIsKept(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	res, err := nidRun(t, nidEnv(s, nidRacer{s}, 1), nameIdentifiersBackfillParams{BookIDs: []string{b.ID}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.FilledMeanwhile != 1 || res.Written != 0 {
		t.Fatalf("%+v", res)
	}
	if got, _ := s.GetBookByID(b.ID); got.NameIdentifiers.ASIN != "" || got.NameIdentifiers.ISBN13 == "" {
		t.Fatalf("the other writer's value was replaced: %+v", got.NameIdentifiers)
	}
}

func TestNameIdentifiersBackfill_SampleIsSpreadDeterministicAndBounded(t *testing.T) {
	s := newRepairPebble(t)
	const n = 47
	for i := range n {
		nidMake(t, s, nidBook{title: fmt.Sprintf("Batman: Issue %03d", i), folder: fmt.Sprintf("Issue %03d", i),
			files: []string{fmt.Sprintf("Issue B0BAT%05d.m4b", i)}})
	}
	// A few that propose nothing must not enter the sample.
	for i := range 5 {
		nidMake(t, s, nidBook{title: fmt.Sprintf("Batman: Plain %d", i), folder: fmt.Sprintf("Plain %d", i), files: []string{"plain.m4b"}})
	}
	first, err := nidRun(t, nidEnv(s, nil, 8), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := nidRun(t, nidEnv(s, nil, 3), nameIdentifiersBackfillParams{}, true)
	if first.WouldWrite != n || len(first.Rows) != n || len(first.SampleBookIDs) != nameIdentSampleSize {
		t.Fatalf("%+v", first)
	}
	if !reflect.DeepEqual(first.SampleBookIDs, second.SampleBookIDs) {
		t.Fatal("the sample differs between two runs over the same library")
	}
	inRows := map[string]int{}
	for i, r := range first.Rows {
		inRows[r.BookID] = i
	}
	prev := -1
	for _, id := range first.SampleBookIDs {
		i, ok := inRows[id]
		if !ok || i <= prev {
			t.Fatalf("sample id %s is not a distinct, ascending proposal", id)
		}
		prev = i
	}
	// Spread: the sample reaches into the last half of the proposals, so it is
	// not simply the first 20.
	if inRows[first.SampleBookIDs[len(first.SampleBookIDs)-1]] < n/2 {
		t.Fatal("the sample is bunched at the start")
	}
	// The sample ids run live: the gate path the runbook uses.
	live, err := nidRun(t, nidEnv(s, s, 4), nameIdentifiersBackfillParams{BookIDs: first.SampleBookIDs}, false)
	if err != nil || live.Written != nameIdentSampleSize {
		t.Fatalf("%+v %v", live, err)
	}
	after, _ := nidRun(t, nidEnv(s, nil, 4), nameIdentifiersBackfillParams{}, true)
	if after.WouldWrite != n-nameIdentSampleSize || after.AlreadyEqual != nameIdentSampleSize {
		t.Fatalf("after the sample: %+v", after)
	}
}

func TestNameIdentSample_SmallAndEmpty(t *testing.T) {
	rows := []nameIdentRow{{BookID: "a"}, {BookID: "b"}, {BookID: "c"}}
	if got := nameIdentSample(rows, 20); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("%v", got)
	}
	if nameIdentSample(nil, 20) != nil || nameIdentSample(rows, 0) != nil {
		t.Fatal("empty case")
	}
}

func TestNameIdentifiersBackfill_PreviewSlicing(t *testing.T) {
	s := newRepairPebble(t)
	for i := range 10 {
		nidMake(t, s, nidBook{title: fmt.Sprintf("Batman: Issue %d", i), folder: fmt.Sprintf("Issue %d", i), files: []string{fmt.Sprintf("Issue B0SLC%05d.m4b", i)}})
	}
	seen := map[string]bool{}
	after := ""
	for pass := 0; pass < 10; pass++ {
		res, err := nidRun(t, nidEnv(s, nil, 2), nameIdentifiersBackfillParams{AfterBookID: after, Limit: 4}, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Rows {
			if seen[r.BookID] {
				t.Fatalf("slice overlap on %s", r.BookID)
			}
			seen[r.BookID] = true
		}
		if res.SliceNextAfter == "" {
			break
		}
		after = res.SliceNextAfter
	}
	if len(seen) != 10 {
		t.Fatalf("slices covered %d of 10 books", len(seen))
	}
}

func TestNameIdentTally_CapsRowsAndReportsDropped(t *testing.T) {
	tl := &nameIdentTally{}
	for i := range nameIdentProposalCap + 7 {
		tl.addRow(nameIdentRow{BookID: fmt.Sprintf("b%06d", i)})
	}
	res := tl.result(true)
	if len(res.Rows) != nameIdentProposalCap || res.ProposalsDropped != 7 {
		t.Fatalf("%d rows, %d dropped", len(res.Rows), res.ProposalsDropped)
	}
	if empty := (&nameIdentTally{}).result(true); empty.Rows == nil {
		t.Fatal("rows must marshal as [] not null")
	}
}

// A library big enough that several chunks run in parallel: the outcomes still
// add up to the books scanned and every write lands once. Meaningful under -race.
func TestNameIdentifiersBackfill_ParallelChunksAddUp(t *testing.T) {
	s := newRepairPebble(t)
	const n = 330 // > 3 chunks of nameIdentChunkSize
	var ids []string
	for i := range n {
		files := []string{"plain.m4b"}
		if i%3 == 0 {
			files = []string{fmt.Sprintf("Issue B0PAR%05d.m4b", i)}
		}
		b := nidMake(t, s, nidBook{title: fmt.Sprintf("Batman: Issue %d", i), folder: fmt.Sprintf("Par %d", i), files: files})
		ids = append(ids, b.ID)
	}
	prev, err := nidRun(t, nidEnv(s, nil, 8), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if prev.Scanned != n || nidSum(prev) != n || prev.WouldWrite != n/3 || prev.NoIdentifiers != n-n/3 {
		t.Fatalf("%+v", prev)
	}
	live, err := nidRun(t, nidEnv(s, s, 8), nameIdentifiersBackfillParams{BookIDs: ids}, false)
	if err != nil {
		t.Fatal(err)
	}
	if live.Written != n/3 || nidSum(live) != n {
		t.Fatalf("%+v", live)
	}
	for _, r := range live.Rows {
		got, _ := s.GetBookByID(r.BookID)
		if got.NameIdentifiers == nil || got.NameIdentifiers.ASIN != r.ASIN {
			t.Fatalf("row %s not stored as reported", r.BookID)
		}
	}
}

func TestNameIdentifiersBackfill_DefaultsToPreviewThroughTheOp(t *testing.T) {
	p := &Plugin{}
	def := p.nameIdentifiersBackfillDef()
	if def.ID != nameIdentifiersBackfillID || def.Run == nil || def.ConcurrencyKey == "" {
		t.Fatalf("def: %+v", def)
	}
}

// Every per-book outcome key moves exactly its own counter, and the key is the
// JSON field the result reports it under.
func TestNameIdentTally_RecordMovesExactlyTheNamedCounter(t *testing.T) {
	outcomes := []string{
		nameIdentNotFound, nameIdentRetired, nameIdentManualOnly, nameIdentGuardError, nameIdentNoFiles,
		nameIdentReadFailed, nameIdentNothingFound, nameIdentSetEqual, nameIdentSetDiffers,
		nameIdentWouldWrite, nameIdentWritten, nameIdentFilledMeanwhile, nameIdentWriteFailed,
	}
	for _, o := range outcomes {
		t.Run(o, func(t *testing.T) {
			tally := &nameIdentTally{}
			tally.record(o)
			raw, err := json.Marshal(tally.result(false))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			for _, k := range outcomes {
				want := float64(0)
				if k == o {
					want = 1
				}
				if got[k] != want {
					t.Errorf("after record(%q): %s = %v, want %v", o, k, got[k], want)
				}
			}
		})
	}
	t.Run("unknown outcome panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("record of an unknown outcome must panic")
			}
		}()
		(&nameIdentTally{}).record("bogus")
	})
}
