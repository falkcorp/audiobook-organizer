// file: internal/plugins/maintenance/dedup_triage_test.go
// version: 1.6.0
// guid: 8f9a0b1c-2d3e-4f50-a6b7-c8d9e0f12345
// last-edited: 2026-12-07

package maintenance

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

// An exact row whose recorded rule is a content match (identical bytes, shared
// ISBN/ASIN, shared metadata record) is genuine, never a purgeable title_leak,
// even though its provenance signal carries no confidence.
func TestClassifyCandidate_Genuine_ExactContentRule(t *testing.T) {
	for _, rule := range []string{dedup.ExactRuleFileHash, dedup.ExactRuleISBNASIN, dedup.ExactRuleMetadataHash} {
		a := makeBook("a", 5*1024*1024, 3600, "itunes-pid-a")
		b := makeBook("b", 5*1024*1024, 3600, "itunes-pid-b")
		c := database.DedupCandidate{Layer: "exact", ScoreBreakdown: dedup.ExactRuleBreakdown("a", "b", rule, "x", 1)}
		if cls, reason := ClassifyCandidate(c, a, b, nil); cls != TriageClassGenuine {
			t.Errorf("rule %s: got %s (%s), want genuine", rule, cls, reason)
		}
	}
	// A title rule is not hard evidence. (Different runtimes: equal ones are
	// evidence of their own since 2026-12-06.)
	a := makeBook("a", 5*1024*1024, 3600, "itunes-pid-a")
	b := makeBook("b", 5*1024*1024, 1300, "itunes-pid-b")
	c := database.DedupCandidate{Layer: "exact", ScoreBreakdown: dedup.ExactRuleBreakdown("a", "b", dedup.ExactRuleTitleAuthor, "x", 0)}
	if cls, _ := ClassifyCandidate(c, a, b, nil); cls == TriageClassGenuine {
		t.Errorf("title_author rule classified genuine")
	}
}

func makeBook(id string, fileSize int64, duration int, itunesPID string) *database.Book {
	b := &database.Book{ID: id, Title: "Book " + id}
	if fileSize >= 0 {
		b.FileSize = &fileSize
	}
	if duration >= 0 {
		b.Duration = &duration
	}
	if itunesPID != "" {
		b.ITunesPersistentID = &itunesPID
	}
	return b
}

func sig(kind unified.SignalKind) unified.Signal {
	return unified.Signal{Kind: kind, Confidence: 0.99}
}

func withBreakdown(c database.DedupCandidate, signals ...unified.Signal) database.DedupCandidate {
	c.ScoreBreakdown = &unified.UnifiedDedupScore{Signals: signals}
	return c
}

func TestClassifyCandidate_Genuine_FileHash(t *testing.T) {
	a := makeBook("a", 10*1024*1024, 3600, "")
	b := makeBook("b", 10*1024*1024, 3600, "")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigExactFile))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassGenuine {
		t.Errorf("got %s (%s), want genuine", cls, reason)
	}
}

func TestClassifyCandidate_Genuine_ISBN(t *testing.T) {
	a := makeBook("a", 10*1024*1024, 3600, "")
	b := makeBook("b", 10*1024*1024, 3600, "")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigISBNASIN))

	cls, _ := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassGenuine {
		t.Errorf("got %s, want genuine", cls)
	}
}

func TestClassifyCandidate_Stub_TinyFile(t *testing.T) {
	a := makeBook("a", 100, 1, "") // 100 bytes, 1s — byte-empty stub
	b := makeBook("b", 10*1024*1024, 3600, "")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, _ := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassStub {
		t.Errorf("got %s, want stub", cls)
	}
}

func TestClassifyCandidate_Stub_ZeroDuration(t *testing.T) {
	a := makeBook("a", 1024, 0, "") // below threshold, no duration
	b := makeBook("b", 10*1024*1024, 3600, "")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, _ := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassStub {
		t.Errorf("got %s, want stub", cls)
	}
}

func TestClassifyCandidate_Stub_LargeFileRealDuration_NotStub(t *testing.T) {
	// File within threshold but has real duration — not a stub
	a := makeBook("a", 100*1024, 120, "") // 100 KiB but 2 min audio
	b := makeBook("b", 10*1024*1024, 3600, "")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, _ := ClassifyCandidate(c, a, b, nil)
	if cls == TriageClassStub {
		t.Errorf("book with real duration should not be classified as stub")
	}
}

func TestClassifyCandidate_Fragment_DurationRatio(t *testing.T) {
	// Short: 2 min chapter vs 90 min full book = 2.2% ratio < 5%
	a := makeBook("a", 5*1024*1024, 120, "itunes-pid-a")
	b := makeBook("b", 100*1024*1024, 5400, "itunes-pid-b")
	c := database.DedupCandidate{Layer: "exact"} // no ScoreBreakdown (pre-T015)

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassFragment {
		t.Errorf("got %s (%s), want fragment", cls, reason)
	}
}

func TestClassifyCandidate_Fragment_Cons17Suspect_NotFragment(t *testing.T) {
	// CONS-17: one book has an astronomically large duration (stored as ms instead
	// of seconds) with no DurationVerifiedAt. The ratio looks tiny (<5%) but the
	// duration data is unreliable — must fall through to unknown, not fragment.
	a := makeBook("a", 50*1024*1024, 31431, "")    // correct: ~8.7h
	b := makeBook("b", 50*1024*1024, 31430435, "") // CONS-17: 31430435s = 364 days
	c := database.DedupCandidate{Layer: "exact"}

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls == TriageClassFragment {
		t.Errorf("CONS-17 suspect book must not be classified as fragment, got fragment (%s)", reason)
	}
	if cls != TriageClassUnknown {
		t.Errorf("CONS-17 suspect book should fall to unknown, got %s (%s)", cls, reason)
	}
}

func TestClassifyCandidate_Fragment_EqualDuration_NotFragment(t *testing.T) {
	// Same duration — clearly not a fragment
	a := makeBook("a", 5*1024*1024, 3600, "")
	b := makeBook("b", 5*1024*1024, 3600, "")
	c := database.DedupCandidate{Layer: "exact"}

	cls, _ := ClassifyCandidate(c, a, b, nil)
	if cls == TriageClassFragment {
		t.Errorf("same-duration books should not be classified as fragment")
	}
}

func TestClassifyCandidate_TitleLeak(t *testing.T) {
	// Both iTunes, exact layer, no hard signal in breakdown
	a := makeBook("a", 5*1024*1024, 3600, "itunes-pid-a")
	b := makeBook("b", 5*1024*1024, 1300, "itunes-pid-b")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassTitleLeak {
		t.Errorf("got %s (%s), want title_leak", cls, reason)
	}
}

// TestClassifyCandidate_TitleLeak_NonITunes_SameTitle proves the relaxed
// precondition: a pair with NO iTunes provenance (e.g. books moved under the
// organized library path) classifies as title_leak when the title-identity
// evidence fires — identical normalized title, exact layer, no hard signal.
func TestClassifyCandidate_TitleLeak_NonITunes_SameTitle(t *testing.T) {
	a := makeBook("a", 5*1024*1024, 3600, "")
	b := makeBook("b", 5*1024*1024, 3500, "")
	a.Title = "The Leaked Title"
	b.Title = "The Leaked Title"
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassTitleLeak {
		t.Errorf("got %s (%s), want title_leak for non-iTunes identical-title pair", cls, reason)
	}
}

// TestClassifyCandidate_TitleLeak_NonITunes_SameTitle_NilBreakdown covers the
// pre-T015 shape of the same leak: no ScoreBreakdown at all, identical titles,
// exact layer, no iTunes IDs — previously fell through to unknown.
func TestClassifyCandidate_TitleLeak_NonITunes_SameTitle_NilBreakdown(t *testing.T) {
	a := makeBook("a", 5*1024*1024, 3600, "")
	b := makeBook("b", 5*1024*1024, 3500, "")
	a.Title = "Chapter Leak Book"
	b.Title = "chapter  leak BOOK"               // normalization: case + whitespace runs
	c := database.DedupCandidate{Layer: "exact"} // pre-T015, nil breakdown

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassTitleLeak {
		t.Errorf("got %s (%s), want title_leak for pre-T015 identical-title pair", cls, reason)
	}
}

// TestClassifyCandidate_NonITunes_DifferentTitles_NotLeak guards the
// conservative side of the relaxation: without iTunes provenance AND without
// title identity, an exact-layer soft-signal pair must NOT be purgeable.
func TestClassifyCandidate_NonITunes_DifferentTitles_NotLeak(t *testing.T) {
	a := makeBook("a", 5*1024*1024, 3600, "") // titles "Book a" vs "Book b"
	b := makeBook("b", 5*1024*1024, 3500, "")
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls == TriageClassTitleLeak {
		t.Errorf("different-title non-iTunes pair must not be title_leak (%s)", reason)
	}
	if cls != TriageClassUnknown {
		t.Errorf("got %s (%s), want unknown", cls, reason)
	}
}

// TestClassifyCandidate_SameTitle_HardSignal_StaysGenuine proves purge safety
// of the relaxation ordering: an identical-title pair whose breakdown carries a
// hard signal (ISBN) is classified genuine at step 2 and never reaches the
// title-leak branch.
func TestClassifyCandidate_SameTitle_HardSignal_StaysGenuine(t *testing.T) {
	a := makeBook("a", 10*1024*1024, 3600, "")
	b := makeBook("b", 10*1024*1024, 3600, "")
	a.Title = "Same Real Book"
	b.Title = "Same Real Book"
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigISBNASIN))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassGenuine {
		t.Errorf("got %s (%s), want genuine — hard signal must outrank title-leak", cls, reason)
	}
}

// TestClassifyCandidate_EmptyTitles_NotLeak guards against two empty/blank
// titles counting as "identical".
func TestClassifyCandidate_EmptyTitles_NotLeak(t *testing.T) {
	a := makeBook("a", 5*1024*1024, 3600, "")
	b := makeBook("b", 5*1024*1024, 3500, "")
	a.Title = "   "
	b.Title = ""
	c := database.DedupCandidate{Layer: "exact"}

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls == TriageClassTitleLeak {
		t.Errorf("blank titles must not classify as title_leak (%s)", reason)
	}
}

func TestClassifyCandidate_Unknown_NilBreakdown(t *testing.T) {
	// Pre-T015: no ScoreBreakdown, not a stub or fragment
	a := makeBook("a", 5*1024*1024, 3600, "")
	b := makeBook("b", 5*1024*1024, 3600, "")
	c := database.DedupCandidate{Layer: "exact", ScoreBreakdown: nil}

	cls, _ := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassUnknown {
		t.Errorf("got %s, want unknown for pre-T015 candidate", cls)
	}
}

func TestClassifyCandidate_MissingBook(t *testing.T) {
	a := makeBook("a", 5*1024*1024, 3600, "")
	c := database.DedupCandidate{Layer: "exact"}

	cls, _ := ClassifyCandidate(c, a, nil, nil)
	if cls != TriageClassUnknown {
		t.Errorf("nil book should yield unknown, got %s", cls)
	}
}

func TestIsPurgeable(t *testing.T) {
	purge := []TriageClass{TriageClassStub, TriageClassStale}
	keep := []TriageClass{TriageClassGenuine, TriageClassFragment, TriageClassTitleLeak, TriageClassUnknown}

	for _, cls := range purge {
		if !IsPurgeable(cls) {
			t.Errorf("IsPurgeable(%s) = false, want true", cls)
		}
	}
	for _, cls := range keep {
		if IsPurgeable(cls) {
			t.Errorf("IsPurgeable(%s) = true, want false", cls)
		}
	}
}

// Production 2026-12-06: "Shadowmage" was classified title_leak (purgeable)
// although both books carry the same ISBN-13 and ASIN. The exact-title emitter
// records only its title provenance, so the shared identifier has to be read
// from the books.
func TestClassifyCandidate_SameTitle_SharedISBN_IsGenuine(t *testing.T) {
	isbn, asin := "9781772309416", "1772309419"
	a := makeBook("a", 10*1024*1024, 87405, "pid-a")
	b := makeBook("b", 10*1024*1024, 80000, "")
	a.Title, b.Title = "Shadowmage", "Shadowmage"
	a.ISBN13, b.ISBN13 = &isbn, &isbn
	a.ASIN, b.ASIN = &asin, &asin
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassGenuine {
		t.Errorf("got %s (%s), want genuine for a pair sharing ISBN-13/ASIN", cls, reason)
	}
}

// Production 2026-12-06: "Destiny's Choice" (29507 s on both sides, one copy an
// incomplete-torrent import) was classified title_leak. Equal runtimes mean the
// same audio, which a title leak by definition is not.
func TestClassifyCandidate_SameTitle_RuntimesAgree_IsGenuine(t *testing.T) {
	a := makeBook("a", 300*1024*1024, 29507, "pid-a")
	b := makeBook("b", 300*1024*1024, 29507, "")
	a.Title, b.Title = "Destiny's Choice", "Destiny's Choice"
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if cls != TriageClassGenuine {
		t.Errorf("got %s (%s), want genuine for identical runtimes", cls, reason)
	}
}

// Production 2026-12-06: "Cycle of the Werewolf" (one side stored duration 0
// across all seven files, every file 164,632 bytes off its twin) was classified
// title_leak. With one runtime unknown a leak cannot be told from a duplicate,
// so the pair goes to review, never to the purge.
func TestClassifyCandidate_SameTitle_UnknownRuntime_IsReview(t *testing.T) {
	a := makeBook("a", 60*1024*1024, 4827, "")
	b := makeBook("b", 60*1024*1024, 0, "")
	a.Title, b.Title = "Cycle of the Werewolf", "cycle of the werewolf"
	c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

	cls, reason := ClassifyCandidate(c, a, b, nil)
	if IsPurgeable(cls) {
		t.Errorf("got purgeable %s (%s) for a pair with an unknown runtime", cls, reason)
	}
}

// Production 2026-12-07: 7 of 24 sampled title_leak pairs were real duplicates
// where one book held the same file twice ("01 X 2.mp3" + "01 X 3.mp3"), so its
// runtime was exactly 2x its twin's (Girls Who Bite 53030 vs 26516). A whole
// multiple of the runtime goes to review, never to the purge.
func TestClassifyCandidate_SameTitle_RuntimeMultiple_IsReview(t *testing.T) {
	for _, tc := range []struct{ durA, durB int }{
		{53030, 26516}, // 2x, Girls Who Bite
		{10804, 21608}, // 2x, either order (Carmilla)
		{30000, 10050}, // 3x within 2%
	} {
		a := makeBook("a", 300*1024*1024, tc.durA, "")
		b := makeBook("b", 300*1024*1024, tc.durB, "")
		a.Title, b.Title = "Girls Who Bite", "Girls Who Bite"
		c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigMetaFuzzy))

		cls, reason := ClassifyCandidate(c, a, b, nil)
		if cls != TriageClassUnknown {
			t.Errorf("%d vs %d: got %s (%s), want unknown (review)", tc.durA, tc.durB, cls, reason)
		}
	}
}

func TestDurationMultiple(t *testing.T) {
	cases := map[[2]int]int{
		{100, 200}: 2, {200, 100}: 2, {100, 300}: 3, {100, 199}: 2,
		{100, 150}: 0, {100, 400}: 0, {0, 200}: 0, {100, 100}: 0,
	}
	for in, want := range cases {
		if got := durationMultiple(in[0], in[1]); got != want {
			t.Errorf("durationMultiple(%d, %d) = %d, want %d", in[0], in[1], got, want)
		}
	}
}

// A pair with a retired side (trashed or merged away) is stale whatever else
// it looks like: checked before stub and before any hard signal.
func TestClassifyCandidate_Stale_RetiredSide(t *testing.T) {
	yes := true
	into := "winner"
	empty := ""
	cases := map[string]func(b *database.Book){
		"trashed":    func(b *database.Book) { b.MarkedForDeletion = &yes },
		"merged":     func(b *database.Book) { b.MergedIntoBookID = &into },
		"stub+trash": func(b *database.Book) { b.MarkedForDeletion = &yes; s := int64(100); b.FileSize = &s },
	}
	for name, retire := range cases {
		a := makeBook("a", 5*1024*1024, 3600, "pid-a")
		b := makeBook("b", 5*1024*1024, 1300, "pid-b")
		retire(b)
		c := withBreakdown(database.DedupCandidate{Layer: "exact"}, sig(unified.SigExactFile))
		if cls, reason := ClassifyCandidate(c, a, b, nil); cls != TriageClassStale {
			t.Errorf("%s: got %s (%s), want stale", name, cls, reason)
		}
	}
	// An un-merge clears the field to "": not retired.
	a := makeBook("a", 5*1024*1024, 3600, "pid-a")
	b := makeBook("b", 5*1024*1024, 1300, "pid-b")
	b.MergedIntoBookID = &empty
	if cls, _ := ClassifyCandidate(database.DedupCandidate{Layer: "exact"}, a, b, nil); cls == TriageClassStale {
		t.Error("empty MergedIntoBookID classified stale")
	}
}

func bf(hash string, dur int) database.BookFile {
	f := database.BookFile{FileHash: hash}
	if dur >= 0 {
		f.Duration = &dur
	}
	return f
}

// Two live books whose own files overlap are the same audio: genuine, even on a
// title_leak-shaped row whose rule (title_author) is not a hard signal. Prod
// 2026-12-09: 18 of 18 sampled pairs with this overlap were real duplicates.
func TestClassifyCandidate_FileOverlap_IsGenuine(t *testing.T) {
	leakPair := func() (database.DedupCandidate, *database.Book, *database.Book) {
		a := makeBook("a", 5*1024*1024, 3600, "pid-a")
		b := makeBook("b", 5*1024*1024, 7900, "pid-b")
		c := database.DedupCandidate{Layer: "exact", ScoreBreakdown: dedup.ExactRuleBreakdown("a", "b", dedup.ExactRuleTitleAuthor, "x", 0)}
		return c, a, b
	}
	c, a, b := leakPair()
	if cls, _ := ClassifyCandidate(c, a, b, nil); cls != TriageClassTitleLeak {
		t.Fatalf("control without files: got %s, want title_leak", cls)
	}

	shared := &TriageFiles{
		A: []database.BookFile{bf("h1", 1800), bf("h2", 1800)},
		B: []database.BookFile{bf("hx", 4000), bf("h2", 1800), bf("hy", 2100)},
	}
	if cls, reason := ClassifyCandidate(c, a, b, shared); cls != TriageClassGenuine {
		t.Errorf("shared hash: got %s (%s), want genuine", cls, reason)
	}

	// Same lengths (within 1 s) covering at least half of the shorter book.
	lengths := &TriageFiles{
		A: []database.BookFile{bf("", 1200), bf("", 1201), bf("", 1199)},
		B: []database.BookFile{bf("", 1200), bf("", 1200), bf("", 3000), bf("", 2500)},
	}
	if cls, reason := ClassifyCandidate(c, a, b, lengths); cls != TriageClassGenuine {
		t.Errorf("matching lengths: got %s (%s), want genuine", cls, reason)
	}

	// Under half covered, or only short intro files matching: not overlap.
	partial := &TriageFiles{
		A: []database.BookFile{bf("", 1200), bf("", 2000), bf("", 2400)},
		B: []database.BookFile{bf("", 1200), bf("", 5000)},
	}
	intros := &TriageFiles{
		A: []database.BookFile{bf("", 30), bf("", 30), bf("", 3000)},
		B: []database.BookFile{bf("", 30), bf("", 30), bf("", 7000)},
	}
	for name, tf := range map[string]*TriageFiles{"partial": partial, "intros": intros} {
		if cls, reason := ClassifyCandidate(c, a, b, tf); cls != TriageClassTitleLeak {
			t.Errorf("%s: got %s (%s), want title_leak", name, cls, reason)
		}
	}
}
