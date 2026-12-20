// file: internal/dedup/engine_runtime_gap_test.go
// guid: 8f0c2b9e-61a4-4d7e-b3c5-2e9a7d41f6b0

// The runtime-gap and retired-book gates on upsertExactCandidate, and their
// drain-stale twins. Origin (2026-12-20): the Dupes queue showed "The Long
// Way Home" as exact 100% between a 15h 4m mp3 book and a 7h 32m m4b book.
// The pair came from the same-author-and-title rule, which never looked at a
// runtime, and the 15h book was already merged into a third book.
package dedup

import (
	"context"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestRuntimeGap(t *testing.T) {
	files := func(sec int) database.BookRuntime {
		return database.ComputeBookRuntime(nil, []database.BookFile{{Duration: database.Secs(sec)}})
	}
	cases := []struct {
		name       string
		a, b       database.BookRuntime
		refuse     bool
		noteSubstr string
	}{
		{"same length", files(27130), files(27200), false, ""},
		{"abridged-ish 15% gap judged nothing", files(36000), files(30600), false, ""},
		{"2.5x is a different recording", files(3600), files(9000), true, ""},
		{"exact double is a counted-twice book", files(27130), files(54260), false, "2x"},
		{"triple", files(3600), files(10800), false, "3x"},
		{"unknown side judges nothing", database.BookRuntime{}, files(9000), false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refuse, note := runtimeGap(tc.a, tc.b)
			if refuse != tc.refuse {
				t.Fatalf("refuse = %v, want %v (note %q)", refuse, tc.refuse, note)
			}
			if tc.noteSubstr == "" && note != "" || !strings.Contains(note, tc.noteSubstr) {
				t.Fatalf("note = %q, want containing %q", note, tc.noteSubstr)
			}
		})
	}
}

func oneFileEach(secs map[string]int) func(string) ([]database.BookFile, error) {
	return func(id string) ([]database.BookFile, error) {
		if s, ok := secs[id]; ok {
			return []database.BookFile{{ID: "F" + id, BookID: id, Duration: database.Secs(s)}}, nil
		}
		return nil, nil
	}
}

var titleAuthorEv = exactEvidence{rule: ExactRuleTitleAuthor, detail: "same author and title", raw: 0}

func TestUpsertExactCandidate_RuntimeGapDropsTitleOnlyPair(t *testing.T) {
	engine, mock, es := setupTestEngine(t)
	mock.GetBookFilesFunc = oneFileEach(map[string]int{"A": 3600, "B": 9000})
	if err := engine.upsertExactCandidate(context.Background(),
		primaryBook("A", "The Long Way Home"), primaryBook("B", "The Long Way Home"), "exact", 1.0, titleAuthorEv); err != nil {
		t.Fatal(err)
	}
	if got := pendingCandidates(t, es); len(got) != 0 {
		t.Fatalf("1h vs 2h30m title-only pair must not be exact, got %+v", got)
	}
}

func TestUpsertExactCandidate_DoubleCountedRuntimeKeptWithNote(t *testing.T) {
	engine, mock, es := setupTestEngine(t)
	mock.GetBookFilesFunc = oneFileEach(map[string]int{"A": 54260, "B": 27130})
	if err := engine.upsertExactCandidate(context.Background(),
		primaryBook("A", "The Long Way Home"), primaryBook("B", "The Long Way Home"), "exact", 1.0, titleAuthorEv); err != nil {
		t.Fatal(err)
	}
	got := pendingCandidates(t, es)
	if len(got) != 1 {
		t.Fatalf("a 2x pair is the counted-twice shape and stays for review, got %d", len(got))
	}
	ev := got[0].ScoreBreakdown.Signals[0].Evidence
	if !strings.Contains(ev, "15h 4m vs 7h 32m") || !strings.Contains(ev, "2x") {
		t.Fatalf("evidence should name the gap, got %q", ev)
	}
}

func TestUpsertExactCandidate_FileHashIgnoresRuntimeGap(t *testing.T) {
	engine, mock, es := setupTestEngine(t)
	mock.GetBookFilesFunc = oneFileEach(map[string]int{"A": 3600, "B": 9000})
	ev := exactEvidence{rule: ExactRuleFileHash, detail: "same bytes", raw: 1}
	if err := engine.upsertExactCandidate(context.Background(),
		primaryBook("A", "X"), primaryBook("B", "X"), "exact", 1.0, ev); err != nil {
		t.Fatal(err)
	}
	if got := pendingCandidates(t, es); len(got) != 1 {
		t.Fatalf("identical file content is not judged on stored runtimes, got %d", len(got))
	}
}

func TestUpsertExactCandidate_RetiredBookNotPaired(t *testing.T) {
	engine, mock, es := setupTestEngine(t)
	mock.GetBookFilesFunc = oneFileEach(map[string]int{"A": 3600, "B": 3600})
	a := primaryBook("A", "The Long Way Home")
	into := "P"
	a.MergedIntoBookID = &into
	if err := engine.upsertExactCandidate(context.Background(),
		a, primaryBook("B", "The Long Way Home"), "exact", 1.0, titleAuthorEv); err != nil {
		t.Fatal(err)
	}
	if got := pendingCandidates(t, es); len(got) != 0 {
		t.Fatalf("a merged-away book must not be paired, got %+v", got)
	}
}

func seedRuleCandidate(t *testing.T, es *database.EmbeddingStore, aID, bID, rule string) {
	t.Helper()
	if err := es.UpsertCandidate(database.DedupCandidate{
		EntityType: "book", EntityAID: aID, EntityBID: bID, Layer: "exact", Status: "pending",
		ScoreBreakdown: ExactRuleBreakdown(aID, bID, rule, "fixture", 0),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDrainStale_RuntimeGap(t *testing.T) {
	file := func(id string, sec int) []database.BookFile {
		return []database.BookFile{{ID: "F" + id, BookID: id, Duration: database.Secs(sec)}}
	}
	engine, es := setupDrainTest(t, []drainBook{
		{id: "A", title: "Same Title", files: file("A", 3600)},
		{id: "B", title: "Same Title", files: file("B", 9000)},
		{id: "C", title: "Other", files: file("C", 3600)},
		{id: "D", title: "Other", files: file("D", 9000)},
		{id: "E", title: "Doubled", files: file("E", 27130)},
		{id: "F", title: "Doubled", files: file("F", 54260)},
	})
	seedRuleCandidate(t, es, "A", "B", ExactRuleTitleAuthor)
	seedRuleCandidate(t, es, "C", "D", ExactRuleFileHash)
	seedRuleCandidate(t, es, "E", "F", ExactRuleTitleAuthor)

	res, err := engine.DrainStaleCandidates(context.Background(), "", false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.WouldPurge != 1 || res.ReasonCounts[drainReasonRuntimeGap] != 1 {
		t.Fatalf("want only the title-only 2.5x pair drained, got wouldPurge %d reasons %v", res.WouldPurge, res.ReasonCounts)
	}
}

func TestDrainStale_RetiredBook(t *testing.T) {
	into := "P"
	engine, es := setupDrainTest(t, []drainBook{
		{id: "A", title: "Same Title", duration: new(3600), mergedInto: &into},
		{id: "B", title: "Same Title", duration: new(3600)},
	})
	seedDrainCandidate(t, es, "A", "B")
	res, err := engine.DrainStaleCandidates(context.Background(), "", false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.WouldPurge != 1 || res.ReasonCounts[drainReasonRetiredBook] != 1 {
		t.Fatalf("retired bucket wrong: wouldPurge %d, reasons %v", res.WouldPurge, res.ReasonCounts)
	}
}

func TestWholeBookTitleGuards(t *testing.T) {
	if !titleNumbersConflict("008-139 ev03 a meeting at corvall", "128-139 ev03 a meeting at corval") {
		t.Error("track 8 vs track 128 must conflict")
	}
	if titleNumbersConflict("foundation 1", "foundation 01") {
		t.Error("1 and 01 are the same number")
	}
	if titleNumbersConflict("foundation", "foundation 1") {
		t.Error("a missing number is not judged here")
	}
	for _, tc := range []struct {
		a, b string
		sub  bool
	}{
		{"the darkwar saga 1", "the demonwar saga 1", true},
		{"anchorage", "whale", true},
		{"foundation", "foundation novel", false},
		{"a meeting at corvall", "a meeting at corval", false},
		{"the long way home", "the long way home", false},
	} {
		if got := titlesDifferByWordSubstitution(tc.a, tc.b); got != tc.sub {
			t.Errorf("titlesDifferByWordSubstitution(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.sub)
		}
	}
	if !titleIsAuthorName("Dan Simmons", "Dan Simmons") || titleIsAuthorName("Hyperion", "Dan Simmons") {
		t.Error("titleIsAuthorName")
	}
	if titleEvidenceRefusal("Dan Simmons", "Dan Simmons", "Dan Simmons", "Dan Simmons") == "" {
		t.Error("a title that is the author's name carries no identity")
	}
}

func TestUpsertExactCandidate_FragmentGate(t *testing.T) {
	engine, mock, es := setupTestEngine(t)
	mock.GetBookFilesFunc = oneFileEach(map[string]int{"A": 600, "B": 600})
	ctx := context.Background()
	if err := engine.upsertExactCandidate(ctx, primaryBook("A", "Chapter Book"), primaryBook("B", "Chapter Book"), "exact", 1.0, titleAuthorEv); err != nil {
		t.Fatal(err)
	}
	if got := pendingCandidates(t, es); len(got) != 0 {
		t.Fatalf("two 10-minute fragments must not pair on title, got %d", len(got))
	}
	isbn := exactEvidence{rule: ExactRuleISBNASIN, detail: "shared ASIN", raw: 1}
	if err := engine.upsertExactCandidate(ctx, primaryBook("A", "Chapter Book"), primaryBook("B", "Chapter Book"), "exact", 1.0, isbn); err != nil {
		t.Fatal(err)
	}
	if got := pendingCandidates(t, es); len(got) != 1 {
		t.Fatalf("content evidence still pairs short books, got %d", len(got))
	}
}

func TestDrainStale_FragmentAndLooseDurationTitle(t *testing.T) {
	file := func(id string, sec int) []database.BookFile {
		return []database.BookFile{{ID: "F" + id, BookID: id, Duration: database.Secs(sec)}}
	}
	engine, es := setupDrainTest(t, []drainBook{
		{id: "T1", title: "008-139 EV03 A Meeting at Corvall", files: file("T1", 600)},
		{id: "T2", title: "128-139 EV03 A Meeting at Corval", files: file("T2", 600)},
		{id: "D1", title: "The Darkwar Saga 1", files: file("D1", 52304)},
		{id: "D2", title: "The Demonwar Saga 1", files: file("D2", 52085)},
		{id: "K1", title: "Foundation", files: file("K1", 36000)},
		{id: "K2", title: "Foundation Novel", files: file("K2", 36180)},
	})
	seedRuleCandidate(t, es, "T1", "T2", ExactRuleDurationTitle)
	seedRuleCandidate(t, es, "D1", "D2", ExactRuleDurationTitle)
	seedRuleCandidate(t, es, "K1", "K2", ExactRuleDurationTitle)
	res, err := engine.DrainStaleCandidates(context.Background(), "", false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.WouldPurge != 2 || res.ReasonCounts[drainReasonFragment] != 1 || res.ReasonCounts[drainReasonDurationTitle] != 1 {
		t.Fatalf("want the track pair (fragment) and Darkwar/Demonwar drained, Foundation kept; got wouldPurge %d reasons %v", res.WouldPurge, res.ReasonCounts)
	}
}

// A book holding one whole-book file twice under two names is measured once,
// so it neither reads as 2x its twin nor trips the runtime-gap gate.
func TestRuntimeAndRows_WholeFileTwinsCountedOnce(t *testing.T) {
	engine, mock, _ := setupTestEngine(t)
	dir := "/lib/Rachel Spangler/The Long Way Home"
	mock.GetBookFilesFunc = func(string) ([]database.BookFile, error) {
		return []database.BookFile{
			{ID: "a", BookID: "A", FilePath: dir + "/Darlington Romances 1 - The Long Way Home.mp3", FileHash: "h1", FileSize: 217133125, Duration: database.Secs(27130), TrackNumber: 1},
			{ID: "b", BookID: "A", FilePath: dir + "/The Long Way Home - 01 - 01.mp3", FileHash: "h2", FileSize: 217133125, Duration: database.Secs(27130), TrackNumber: 1},
		}, nil
	}
	book := primaryBook("A", "The Long Way Home")
	book.FilePath = dir
	rt, rows, ok := runtimeAndRows(engine.bookStore, newBookRuntimeMemo(), book)
	sec, known := rt.KnownSeconds()
	if !ok || !known || sec != 27130 || rows != 1 {
		t.Fatalf("want 27130 s over 1 counted row, got %d s (known %v) over %d rows", sec, known, rows)
	}
}

// "The Crafting of Chess" (2026-12-20): a folder holding the book four times
// read 4x the runtime of the one-file copy beside it, so part-vs-whole called
// the one-file copy a part. A shared file hash means it is the whole book.
func TestPartVsWhole_SharedFileHashIsNotAPart(t *testing.T) {
	whole := func(id string) []database.BookFile {
		out := make([]database.BookFile, 0, 4)
		for i, h := range []string{"h-m4b", "h-mp3", "h-m4b-2", "h-mp3-2"} {
			sec := 43620 + 40*(i%2) // the mp3 runs 40 s longer: not whole-file twins of the m4b
			out = append(out, database.BookFile{ID: id + string(rune('0'+i)), BookID: id, Duration: database.Secs(sec), FileHash: h})
		}
		return out
	}
	engine, es := setupDrainTest(t, []drainBook{
		{id: "W", title: "The Crafting of Chess", files: whole("W")},
		{id: "P", title: "The Crafting of Chess", files: []database.BookFile{{ID: "P0", BookID: "P", Duration: database.Secs(43620), FileHash: "h-m4b"}}},
		{id: "W2", title: "Other Book", files: whole("W2")},
		{id: "P2", title: "Other Book", files: []database.BookFile{{ID: "Q0", BookID: "P2", Duration: database.Secs(3600), FileHash: "h-other"}}},
	})
	seedRuleCandidate(t, es, "W", "P", ExactRuleTitleAuthor)
	seedRuleCandidate(t, es, "W2", "P2", ExactRuleTitleAuthor)
	res, err := engine.DrainStaleCandidates(context.Background(), "", false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.WouldPurge != 1 || res.ReasonCounts[drainReasonPartVsWhole] != 1 {
		t.Fatalf("want only the pair with no shared file drained as part_vs_whole, got wouldPurge %d reasons %v", res.WouldPurge, res.ReasonCounts)
	}

	eng, mock, es2 := setupTestEngine(t)
	mock.GetBookFilesFunc = func(id string) ([]database.BookFile, error) {
		if id == "W" {
			return whole("W"), nil
		}
		return []database.BookFile{{ID: "P0", BookID: "P", Duration: database.Secs(43620), FileHash: "h-m4b"}}, nil
	}
	if err := eng.upsertExactCandidate(context.Background(), primaryBook("W", "The Crafting of Chess"), primaryBook("P", "The Crafting of Chess"), "exact", 1.0, titleAuthorEv); err != nil {
		t.Fatal(err)
	}
	if got := pendingCandidates(t, es2); len(got) != 1 {
		t.Fatalf("a one-file copy sharing a file with the whole must still pair, got %d", len(got))
	}
}

func TestDrainStale_ReasonFilter(t *testing.T) {
	into := "Z"
	file := func(id string, sec int) []database.BookFile {
		return []database.BookFile{{ID: "F" + id, BookID: id, Duration: database.Secs(sec)}}
	}
	engine, es := setupDrainTest(t, []drainBook{
		{id: "A", title: "Same Title", duration: new(3600), mergedInto: &into},
		{id: "B", title: "Same Title", duration: new(3600)},
		{id: "C", title: "Gap Title", files: file("C", 3600)},
		{id: "D", title: "Gap Title", files: file("D", 9000)},
	})
	seedDrainCandidate(t, es, "A", "B")
	seedRuleCandidate(t, es, "C", "D", ExactRuleTitleAuthor)

	if _, err := engine.DrainStaleCandidates(context.Background(), "", false, []string{"no_such_reason"}, nil); err == nil {
		t.Fatal("an unknown reason must be refused")
	}
	res, err := engine.DrainStaleCandidates(context.Background(), "", true, []string{drainReasonRetiredBook}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.WouldPurge != 1 || res.ReasonCounts[drainReasonRetiredBook] != 1 || res.Excluded[drainReasonRuntimeGap] != 1 {
		t.Fatalf("filtered apply: wouldPurge %d reasons %v excluded %v", res.WouldPurge, res.ReasonCounts, res.Excluded)
	}
	if got := pendingCandidates(t, es); len(got) != 1 || got[0].EntityAID != "C" {
		t.Fatalf("the runtime_gap pair must stay pending, got %+v", got)
	}
}
