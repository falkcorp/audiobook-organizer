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
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/franchise"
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
	env := nameIdentEnv{reads: s, tags: nidNoTags{}, writer: w, items: nameIdentHeadItems(&fakeReporter{}), workers: workers}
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
	// Every other field is as it was, UpdatedAt included: a stamped write would
	// make metadata.batch-save rewrite identical tags into the book's files.
	if before.UpdatedAt == nil || after.UpdatedAt == nil || !after.UpdatedAt.Equal(*before.UpdatedAt) {
		t.Fatalf("the write moved UpdatedAt: before %v after %v", before.UpdatedAt, after.UpdatedAt)
	}
	b1, b2 := *before, *after
	b1.NameIdentifiers, b2.NameIdentifiers = nil, nil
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

func (r nidRacer) ModifyBookPreservingUpdatedAt(id string, fn func(*database.Book) error) (*database.Book, error) {
	if _, err := r.s.ModifyBook(id, func(b *database.Book) error {
		b.NameIdentifiers = &database.NameIdentifiers{ISBN13: nidISBN13("978000000001"), ISBNSource: nameident.SourceFolderName}
		return nil
	}); err != nil {
		return nil, err
	}
	return r.s.ModifyBookPreservingUpdatedAt(id, fn)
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

// nidResultReporter is fakeReporter plus a SetResult sink that is safe to call
// from the RunItems workers, so a test can read what the op persisted.
type nidResultReporter struct {
	fakeReporter
	mu     sync.Mutex
	result any
}

func (r *nidResultReporter) SetResult(v any) error {
	r.mu.Lock()
	r.result = v
	r.mu.Unlock()
	return nil
}

// The op as the registry runs it: Run called with the params a caller that sends
// nothing produces. Empty, null and {} bodies are a PREVIEW: the proposal is
// reported, nothing is stored. A live mode with no ids is refused, and a
// disagreeing dry_run/dryRun pair is refused, with nothing stored either way.
func TestNameIdentifiersBackfill_DefaultsToPreviewThroughTheOp(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	p := &Plugin{deps: fakeDeps{store: s}}
	def := p.nameIdentifiersBackfillDef()
	if def.ID != nameIdentifiersBackfillID || def.Run == nil || def.ConcurrencyKey == "" {
		t.Fatalf("def: %+v", def)
	}
	stored := func() *database.NameIdentifiers {
		got, err := s.GetBookByID(b.ID)
		if err != nil || got == nil {
			t.Fatalf("read back: %v", err)
		}
		return got.NameIdentifiers
	}

	for name, raw := range map[string]json.RawMessage{"nil": nil, "null": json.RawMessage("null"), "empty object": json.RawMessage("{}")} {
		t.Run("default preview/"+name, func(t *testing.T) {
			rep := &nidResultReporter{}
			if err := def.Run(context.Background(), raw, rep); err != nil {
				t.Fatal(err)
			}
			res, ok := rep.result.(nameIdentifiersBackfillResult)
			if !ok {
				t.Fatalf("persisted result is %T", rep.result)
			}
			if !res.DryRun || res.WouldWrite != 1 || res.Written != 0 || len(res.Rows) != 1 || res.Rows[0].BookID != b.ID {
				t.Fatalf("omitted dry_run must preview: %+v", res)
			}
			if stored() != nil {
				t.Fatal("the default run wrote NameIdentifiers")
			}
		})
	}

	for name, raw := range map[string]string{
		"live without ids":     `{"dry_run":false}`,
		"live camel no ids":    `{"dryRun":false}`,
		"dry_run/dryRun clash": `{"dry_run":true,"dryRun":false,"book_ids":["` + b.ID + `"]}`,
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			if err := def.Run(context.Background(), json.RawMessage(raw), &nidResultReporter{}); err == nil {
				t.Fatal("want a refusal")
			}
			if stored() != nil {
				t.Fatal("a refused run wrote NameIdentifiers")
			}
		})
	}

	// Explicit ids plus dry_run=false is the one way to a write, through the op too.
	// The store is resolved through the real wiring here (AsCapability on what
	// the deps hand over), and the write leaves UpdatedAt where it was.
	preRow, _ := s.GetBookByID(b.ID)
	rep := &nidResultReporter{}
	if err := def.Run(context.Background(), json.RawMessage(`{"dry_run":false,"book_ids":["`+b.ID+`"]}`), rep); err != nil {
		t.Fatal(err)
	}
	if res, _ := rep.result.(nameIdentifiersBackfillResult); res.Written != 1 || stored() == nil || stored().ASIN != nidASIN1 {
		t.Fatalf("explicit live run: %+v, stored %+v", rep.result, stored())
	}
	if postRow, _ := s.GetBookByID(b.ID); preRow.UpdatedAt == nil || postRow.UpdatedAt == nil || !postRow.UpdatedAt.Equal(*preRow.UpdatedAt) {
		t.Fatalf("the live run through the op moved UpdatedAt: before %v after %v", preRow.UpdatedAt, postRow.UpdatedAt)
	}
}

// nidOpaqueStore hides every capability of the store it wraps (it embeds the
// Store interface and does not opt into unwrapping), standing in for a store
// that cannot write without stamping UpdatedAt.
type nidOpaqueStore struct{ database.Store }

// A live run on a store without the UpdatedAt-preserving write is refused and
// writes nothing: it must never fall back to ModifyBook, which stamps UpdatedAt.
// The preview is unaffected, since it writes nothing.
func TestNameIdentifiersBackfill_LiveRefusedWithoutThePreservingWrite(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	before, _ := s.GetBookByID(b.ID)
	def := (&Plugin{deps: fakeDeps{store: nidOpaqueStore{s}}}).nameIdentifiersBackfillDef()

	if err := def.Run(context.Background(), json.RawMessage(`{"dry_run":false,"book_ids":["`+b.ID+`"]}`), &nidResultReporter{}); err == nil {
		t.Fatal("a live run on a store without ModifyBookPreservingUpdatedAt must be refused")
	}
	after, _ := s.GetBookByID(b.ID)
	if after.NameIdentifiers != nil || !after.UpdatedAt.Equal(*before.UpdatedAt) {
		t.Fatalf("the refused run wrote: %+v updated %v -> %v", after.NameIdentifiers, before.UpdatedAt, after.UpdatedAt)
	}

	rep := &nidResultReporter{}
	if err := def.Run(context.Background(), nil, rep); err != nil {
		t.Fatalf("the preview needs no write capability: %v", err)
	}
	if res, _ := rep.result.(nameIdentifiersBackfillResult); !res.DryRun || res.WouldWrite != 1 {
		t.Fatalf("preview: %+v", rep.result)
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

// nidSynth serves a synthetic library through the Complete listing (paged like
// the store's, optionally returning every book twice, as a walk over a library
// that changes between pages can) and synthetic book_file rows, so a test can
// run a library-scale walk without writing thousands of rows. Everything else
// (authors, series, books) falls through to the empty store underneath.
type nidSynth struct {
	*database.PebbleStore
	cores []database.BookCore
}

func nidSynthLibrary(s *database.PebbleStore, n int, twice bool) nidSynth {
	var cores []database.BookCore
	for i := range n {
		c := database.BookCore{ID: fmt.Sprintf("nid-%05d", i), Title: fmt.Sprintf("Batman: Issue %d", i)}
		cores = append(cores, c)
		if twice {
			cores = append(cores, c)
		}
	}
	return nidSynth{PebbleStore: s, cores: cores}
}

func (f nidSynth) GetAllBooksCoreComplete(limit, offset int) ([]database.BookCore, error) {
	if offset >= len(f.cores) {
		return nil, nil
	}
	return f.cores[offset:min(offset+limit, len(f.cores))], nil
}

func (f nidSynth) GetBookFiles(id string) ([]database.BookFile, error) {
	var i int
	if _, err := fmt.Sscanf(id, "nid-%d", &i); err != nil {
		return f.PebbleStore.GetBookFiles(id)
	}
	return []database.BookFile{{BookID: id, FilePath: fmt.Sprintf("/lib/Issue %d/Issue B0SYN%05d.m4b", i, i)}}, nil
}

// A whole-library preview with more proposals than the cap: the sample is drawn
// from ALL proposals, so it spans the id range instead of being the lowest ids
// that survived the cap.
func TestNameIdentifiersBackfill_SampleSpansProposalsBeyondTheCap(t *testing.T) {
	const n = 2 * nameIdentProposalCap
	lib := nidSynthLibrary(newRepairPebble(t), n, false)
	res, err := nidRun(t, nidEnv(lib, nil, 8), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != n || res.WouldWrite != n || len(res.Rows) != nameIdentProposalCap || res.ProposalsDropped != n-nameIdentProposalCap {
		t.Fatalf("scanned %d would_write %d rows %d dropped %d", res.Scanned, res.WouldWrite, len(res.Rows), res.ProposalsDropped)
	}
	if len(res.SampleBookIDs) != nameIdentSampleSize {
		t.Fatalf("sample has %d ids, want %d", len(res.SampleBookIDs), nameIdentSampleSize)
	}
	for i, id := range res.SampleBookIDs {
		if want := fmt.Sprintf("nid-%05d", i*n/nameIdentSampleSize); id != want {
			t.Fatalf("sample[%d] = %s, want %s (an even spread over all %d proposals)", i, id, want, n)
		}
	}
	// The spread reaches past the last row the capped list kept.
	if last := res.Rows[len(res.Rows)-1].BookID; res.SampleBookIDs[len(res.SampleBookIDs)-1] <= last {
		t.Fatalf("the sample ends at %s, inside the capped rows (last %s): it was drawn after the cap", res.SampleBookIDs[len(res.SampleBookIDs)-1], last)
	}
}

// The preview walk reads pages by offset over a library that can change under
// it, so a book can come back twice. It is scanned, counted and proposed once.
func TestNameIdentifiersBackfill_PreviewWalkDedupesBooks(t *testing.T) {
	const n = 40
	lib := nidSynthLibrary(newRepairPebble(t), n, true)
	res, err := nidRun(t, nidEnv(lib, nil, 4), nameIdentifiersBackfillParams{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Scanned != n || res.WouldWrite != n || len(res.Rows) != n || nidSum(res) != n {
		t.Fatalf("duplicates were processed twice: %+v", res)
	}
	seen := map[string]bool{}
	for _, r := range res.Rows {
		if seen[r.BookID] {
			t.Fatalf("book %s proposed twice", r.BookID)
		}
		seen[r.BookID] = true
	}
	// The slice cursor counts distinct books too: limit 10 covers 10 books, not 5.
	sliced, err := nidRun(t, nidEnv(lib, nil, 4), nameIdentifiersBackfillParams{Limit: 10}, true)
	if err != nil || sliced.Scanned != 10 || sliced.SliceNextAfter != "nid-00009" {
		t.Fatalf("sliced: %+v %v", sliced, err)
	}
}

// nidSwitch changes the world between the live run's first read of a book and
// the fresh-row recheck right before its write. hook runs once per book, on the
// SECOND GetBookByID (the first is the run's own selection read).
type nidSwitch struct {
	*database.PebbleStore
	mu    sync.Mutex
	calls map[string]int
	hook  func(id string)
}

func (f *nidSwitch) GetBookByID(id string) (*database.Book, error) {
	f.mu.Lock()
	f.calls[id]++
	n := f.calls[id]
	f.mu.Unlock()
	if n == 2 && f.hook != nil {
		f.hook(id)
	}
	return f.PebbleStore.GetBookByID(id)
}

type nidSwitchTags struct {
	mu   sync.Mutex
	held map[string]bool
}

func (t *nidSwitchTags) hold(id string) { t.mu.Lock(); t.held[id] = true; t.mu.Unlock() }
func (t *nidSwitchTags) GetBookTagsDetailed(id string) ([]database.BookTag, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held[id] {
		return []database.BookTag{{BookID: id, Tag: franchise.FranchiseTagPrefix + franchise.DoctorWho}}, nil
	}
	return nil, nil
}

// A book that becomes manual-only-held after the run first read it (a franchise
// tag, a series, an author credit added meanwhile) is skipped by the guard on the
// fresh row, and nothing is written. Without that recheck the write lands.
func TestNameIdentifiersBackfill_HeldBetweenReadAndWriteIsSkipped(t *testing.T) {
	cases := []struct {
		name string
		// arm returns the hook that makes the book held.
		arm func(t *testing.T, s *database.PebbleStore, tags *nidSwitchTags) func(id string)
	}{
		{"franchise tag", func(t *testing.T, s *database.PebbleStore, tags *nidSwitchTags) func(string) {
			return tags.hold
		}},
		{"series", func(t *testing.T, s *database.PebbleStore, tags *nidSwitchTags) func(string) {
			sr, err := s.CreateSeries("Torchwood", nil)
			if err != nil {
				t.Fatal(err)
			}
			return func(id string) {
				if _, err := s.ModifyBook(id, func(b *database.Book) error { b.SeriesID = &sr.ID; return nil }); err != nil {
					t.Error(err)
				}
			}
		}},
		{"author credit", func(t *testing.T, s *database.PebbleStore, tags *nidSwitchTags) func(string) {
			a, err := s.CreateAuthor("Big Finish Productions")
			if err != nil {
				t.Fatal(err)
			}
			return func(id string) {
				if _, err := s.ModifyBook(id, func(b *database.Book) error { b.AuthorID = &a.ID; return nil }); err != nil {
					t.Error(err)
				}
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newRepairPebble(t)
			b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
			tags := &nidSwitchTags{held: map[string]bool{}}
			sw := &nidSwitch{PebbleStore: s, calls: map[string]int{}, hook: c.arm(t, s, tags)}
			env := nameIdentEnv{reads: sw, tags: tags, writer: s, items: nameIdentHeadItems(&fakeReporter{}), workers: 1}

			// Control: before the hook fires the book is not held, so the run reaches the recheck.
			if held, err := nameIdentGuard(env, nidBookOf(t, s, b.ID), nidFilesOf(t, s, b.ID)); err != nil || held {
				t.Fatalf("control: the book is held before the switch: held=%v err=%v", held, err)
			}

			res, err := nidRun(t, env, nameIdentifiersBackfillParams{BookIDs: []string{b.ID}}, false)
			if err != nil {
				t.Fatal(err)
			}
			if sw.calls[b.ID] < 2 {
				t.Fatalf("the fresh-row read never happened (%d GetBookByID calls)", sw.calls[b.ID])
			}
			if res.SkippedManual != 1 || res.Written != 0 || len(res.Rows) != 0 || res.WithASIN != 0 || nidSum(res) != res.Scanned {
				t.Fatalf("a book held after the first read must be skipped_manual_only: %+v", res)
			}
			if got, _ := s.GetBookByID(b.ID); got.NameIdentifiers != nil {
				t.Fatalf("a held book was written: %+v", got.NameIdentifiers)
			}
		})
	}
}

func nidBookOf(t *testing.T, s *database.PebbleStore, id string) *database.Book {
	t.Helper()
	b, err := s.GetBookByID(id)
	if err != nil || b == nil {
		t.Fatalf("read book %s: %v", id, err)
	}
	return b
}

func nidFilesOf(t *testing.T, s *database.PebbleStore, id string) []database.BookFile {
	t.Helper()
	f, err := s.GetBookFiles(id)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// filesSwitch serves a different set of book_file rows on the SECOND
// GetBookFiles of a book (the fresh read right before the write).
type filesSwitch struct {
	*database.PebbleStore
	mu    sync.Mutex
	calls map[string]int
	fresh func([]database.BookFile) []database.BookFile
}

func (f *filesSwitch) GetBookFiles(id string) ([]database.BookFile, error) {
	files, err := f.PebbleStore.GetBookFiles(id)
	f.mu.Lock()
	f.calls[id]++
	n := f.calls[id]
	f.mu.Unlock()
	if err != nil || n < 2 {
		return files, err
	}
	return f.fresh(files), nil
}

// The value written is extracted from the fresh rows the guard just cleared, not
// from the first read's: the stored value, the reported row and the counters all
// agree with the fresh rows. When the fresh rows hold no evidence (or no rows),
// nothing is written.
func TestNameIdentifiersBackfill_WritesWhatTheFreshRowsHold(t *testing.T) {
	rename := func(name string) func([]database.BookFile) []database.BookFile {
		return func(in []database.BookFile) []database.BookFile {
			out := slicesCloneFiles(in)
			for i := range out {
				out[i].FilePath = "/lib/Hush/" + name
			}
			return out
		}
	}
	cases := []struct {
		name  string
		fresh func([]database.BookFile) []database.BookFile
		// wantASIN is what must be stored ("" = nothing written) and the outcome counter that moves.
		wantASIN                 string
		wantNothing, wantNoFiles int64
	}{
		{"fresh rows name another ASIN", rename("Hush " + nidASIN2 + ".m4b"), nidASIN2, 0, 0},
		{"fresh rows hold no identifier", rename("hush.m4b"), "", 1, 0},
		{"fresh rows are gone", func([]database.BookFile) []database.BookFile { return nil }, "", 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newRepairPebble(t)
			b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
			env := nidEnv(&filesSwitch{PebbleStore: s, calls: map[string]int{}, fresh: c.fresh}, s, 1)
			res, err := nidRun(t, env, nameIdentifiersBackfillParams{BookIDs: []string{b.ID}}, false)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := s.GetBookByID(b.ID)
			if c.wantASIN == "" {
				if got.NameIdentifiers != nil || res.Written != 0 || len(res.Rows) != 0 || res.WithASIN != 0 ||
					res.NoIdentifiers != c.wantNothing || res.SkippedNoFiles != c.wantNoFiles || nidSum(res) != res.Scanned {
					t.Fatalf("nothing may be written from fresh rows with no evidence: %+v stored %+v", res, got.NameIdentifiers)
				}
				return
			}
			if res.Written != 1 || res.WithASIN != 1 || len(res.Rows) != 1 || res.Rows[0].ASIN != c.wantASIN ||
				got.NameIdentifiers == nil || got.NameIdentifiers.ASIN != c.wantASIN {
				t.Fatalf("want ASIN %s written from the fresh rows: %+v stored %+v", c.wantASIN, res, got.NameIdentifiers)
			}
		})
	}
}

func slicesCloneFiles(in []database.BookFile) []database.BookFile {
	out := make([]database.BookFile, len(in))
	copy(out, in)
	return out
}
