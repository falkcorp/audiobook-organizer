// file: internal/plugins/maintenance/author_strip_merge_test.go
// guid: 8f5723a5-46b7-409b-901e-e791fdd71228

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type stripMergeCalls struct {
	deleted    []int
	renamed    []int
	tombstones [][2]int
	setAuthors map[string][]database.BookAuthor
	updated    map[string]*database.Book
}

// stripFixture: one real author, one numbered row carrying that real author,
// one pure-junk row that OWNS A BOOK, one publisher row (out of scope), one
// numbered row whose residue matches nothing and which co-credits a book with
// the real author, a second unmatched row that co-credits ANOTHER book with the
// first (so both of that book's credits are doomed), and an ambiguous row whose
// residue names two existing authors.
func stripFixture() []database.Author {
	return []database.Author{
		{ID: 1, Name: "Bruce T Wayne"},
		{ID: 2, Name: "001-147 Bruce T Wayne"},
		{ID: 3, Name: "Track 01"},
		{ID: 4, Name: "Gotham Books"},
		{ID: 5, Name: "001_The Long Halloween"},
		{ID: 6, Name: "002_The Long Halloween"},
		{ID: 7, Name: "Jane Roe"},
		{ID: 8, Name: "Jane Roe"},
		{ID: 9, Name: "003_Jane Roe"},
		// Co-credits two books with the real author 1: deleting it leaves both
		// books an author, so (unlike rows 3, 5 and 6) it may go.
		{ID: 10, Name: "004_Lonely Title"},
	}
}

func newStripPlugin(authors []database.Author, calls *stripMergeCalls) *Plugin {
	calls.setAuthors = map[string][]database.BookAuthor{}
	calls.updated = map[string]*database.Book{}
	junkBookAuthorID := 3
	// currentPrimary mirrors the real store: once the op has rewritten a
	// book's primary, the BookCore projection a later author lookup returns
	// carries the NEW primary, not the fixture's seed.
	currentPrimary := func(bookID string, seed int) *int {
		if b, ok := calls.updated[bookID]; ok {
			return b.AuthorID
		}
		return &seed
	}
	store := &database.MockStore{
		GetAllAuthorsFunc: func() ([]database.Author, error) { return authors, nil },
		GetAuthorByIDFunc: func(id int) (*database.Author, error) {
			for _, a := range authors {
				if a.ID == id {
					c := a
					return &c, nil
				}
			}
			return nil, nil
		},
		GetBooksByAuthorIDWithRoleFunc: func(authorID int) ([]database.BookCore, error) {
			if authorID == 3 {
				return []database.BookCore{{ID: "bk-junk", Title: "A Book", AuthorID: &junkBookAuthorID}}, nil
			}
			if authorID == 2 {
				id := 2
				return []database.BookCore{{ID: "bk-merge", Title: "Another", AuthorID: &id}}, nil
			}
			if authorID == 5 {
				id := 5
				return []database.BookCore{
					{ID: "bk-title", Title: "The Long Halloween", AuthorID: &id},
					{ID: "bk-twice", Title: "The Long Halloween 2", AuthorID: currentPrimary("bk-twice", 5)},
				}, nil
			}
			if authorID == 6 {
				return []database.BookCore{{ID: "bk-twice", Title: "The Long Halloween 2", AuthorID: currentPrimary("bk-twice", 5)}}, nil
			}
			if authorID == 10 {
				id := 10
				return []database.BookCore{
					{ID: "bk-co1", Title: "Co One", AuthorID: &id},
					{ID: "bk-co2", Title: "Co Two", AuthorID: &id},
				}, nil
			}
			return nil, nil
		},
		GetBookAuthorsFunc: func(bookID string) ([]database.BookAuthor, error) {
			// Stateful: once the op has written a book's credits, later reads
			// see that write, as the real store does. Without this a second
			// doomed co-credit looks identical in apply and dry-run mode and
			// the parity test would pass for the wrong reason.
			if written, ok := calls.setAuthors[bookID]; ok {
				return written, nil
			}
			switch bookID {
			case "bk-junk":
				return []database.BookAuthor{{BookID: bookID, AuthorID: 3, Role: "author"}}, nil
			case "bk-merge":
				return []database.BookAuthor{{BookID: bookID, AuthorID: 2, Role: "author"}}, nil
			case "bk-title":
				return []database.BookAuthor{
					{BookID: bookID, AuthorID: 5, Role: "author"},
					{BookID: bookID, AuthorID: 1, Role: "author", Position: 1},
				}, nil
			case "bk-twice":
				return []database.BookAuthor{
					{BookID: bookID, AuthorID: 5, Role: "author"},
					{BookID: bookID, AuthorID: 6, Role: "author", Position: 1},
				}, nil
			case "bk-co1", "bk-co2":
				return []database.BookAuthor{
					{BookID: bookID, AuthorID: 10, Role: "author"},
					{BookID: bookID, AuthorID: 1, Role: "author", Position: 1},
				}, nil
			}
			return nil, nil
		},
		SetBookAuthorsFunc: func(bookID string, as []database.BookAuthor) error {
			calls.setAuthors[bookID] = as
			return nil
		},
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			switch id {
			case "bk-junk":
				a := 3
				return &database.Book{ID: id, AuthorID: &a}, nil
			case "bk-merge":
				a := 2
				return &database.Book{ID: id, AuthorID: &a}, nil
			case "bk-title":
				a := 5
				return &database.Book{ID: id, AuthorID: &a}, nil
			case "bk-co1", "bk-co2":
				if b, ok := calls.updated[id]; ok {
					c := *b
					return &c, nil
				}
				a := 10
				return &database.Book{ID: id, AuthorID: &a}, nil
			case "bk-twice":
				if b, ok := calls.updated[id]; ok {
					c := *b
					return &c, nil
				}
				a := 5
				return &database.Book{ID: id, AuthorID: &a}, nil
			}
			return nil, nil
		},
		UpdateBookFunc: func(id string, b *database.Book) (*database.Book, error) {
			calls.updated[id] = b
			return b, nil
		},
		DeleteAuthorFunc: func(id int) error {
			calls.deleted = append(calls.deleted, id)
			return nil
		},
		UpdateAuthorNameFunc: func(id int, _ string) error {
			calls.renamed = append(calls.renamed, id)
			return nil
		},
		CreateAuthorTombstoneFunc: func(oldID, canonicalID int) error {
			calls.tombstones = append(calls.tombstones, [2]int{oldID, canonicalID})
			return nil
		},
	}
	store.GetBooksByAuthorIDForRelinkFunc = relinkAwareBooks(store.GetBooksByAuthorIDWithRoleFunc, calls.setAuthors, func(id string) (*int, bool) {
		if b, ok := calls.updated[id]; ok {
			return b.AuthorID, true
		}
		return nil, false
	})
	return &Plugin{deps: &fakeDeps{store: withCredits(store)}}
}

// summaryReporter is a fakeReporter whose logger is captured, so a test can
// read the "author-strip-merge done" summary line the op reports.
type summaryReporter struct {
	fakeReporter
	buf bytes.Buffer
}

// OpID: an apply journals each merge's undo rows under the op's id and refuses
// a merge without one (mergeAuthorInto).
func (r *summaryReporter) OpID() string { return "op-strip-merge" }

func (r *summaryReporter) Logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&r.buf, nil))
}

func (r *summaryReporter) summary(t *testing.T) string {
	t.Helper()
	for line := range strings.SplitSeq(r.buf.String(), "\n") {
		if strings.Contains(line, "author-strip-merge done") {
			return line
		}
	}
	t.Fatalf("no summary line logged; log was:\n%s", r.buf.String())
	return ""
}

func runStripMerge(t *testing.T, params string) *stripMergeCalls {
	t.Helper()
	calls, _ := runStripMergeWithSummary(t, params)
	return calls
}

func runStripMergeWithSummary(t *testing.T, params string) (*stripMergeCalls, string) {
	t.Helper()
	calls := &stripMergeCalls{}
	p := newStripPlugin(stripFixture(), calls)
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	rep := &summaryReporter{}
	if err := p.runAuthorStripMerge(context.Background(), raw, rep); err != nil {
		t.Fatalf("runAuthorStripMerge: %v", err)
	}
	return calls, rep.summary(t)
}

// 🔴 REPORT-ONLY MUST NOT WRITE. Asserts on SILENCE, which is the only thing
// that distinguishes "reported correctly" from "deleted anyway".
func TestAuthorStripMerge_DryRunWritesNothing(t *testing.T) {
	calls := runStripMerge(t, "")
	if len(calls.deleted) != 0 {
		t.Errorf("dry run deleted authors %v", calls.deleted)
	}
	if len(calls.setAuthors) != 0 || len(calls.updated) != 0 {
		t.Errorf("dry run wrote book links: setAuthors=%v updated=%v", calls.setAuthors, calls.updated)
	}
}

func TestAuthorStripMerge_MergesNumberedRowIntoRealAuthor(t *testing.T) {
	calls := runStripMerge(t, `{"apply":true}`)
	if !containsInt(calls.deleted, 2) {
		t.Errorf("numbered row 2 was not merged away; deleted=%v", calls.deleted)
	}
	got := calls.setAuthors["bk-merge"]
	if len(got) != 1 || got[0].AuthorID != 1 {
		t.Errorf("book was not relinked to author 1: %+v", got)
	}
	if len(calls.tombstones) != 1 || calls.tombstones[0] != [2]int{2, 1} {
		t.Errorf("expected tombstone 2->1, got %v", calls.tombstones)
	}
}

// 🔴 NEVER LEAVE A BOOK AUTHORLESS (owner decision 2026-10-21). Junk row 3
// is bk-junk's ONLY author credit: the credit is kept, the row is kept, and the
// summary reports the held book. Nothing is written for it.
func TestAuthorStripMerge_SoleJunkCreditIsHeldNotDeleted(t *testing.T) {
	calls, summary := runStripMergeWithSummary(t, `{"apply":true}`)
	if containsInt(calls.deleted, 3) {
		t.Fatal("junk author 3 was deleted although it is bk-junk's only author credit")
	}
	if got, ok := calls.setAuthors["bk-junk"]; ok {
		t.Errorf("bk-junk's credits were rewritten: %+v", got)
	}
	if b, ok := calls.updated["bk-junk"]; ok {
		t.Errorf("bk-junk's primary was rewritten: %+v", b)
	}
	if !strings.Contains(summary, "books-held-sole-credit=1 ") || !strings.Contains(summary, "rows-held-sole-credit=1 ") {
		t.Errorf("summary should report the held book and row: %s", summary)
	}
}

// 🔴 THE DANGLING-AuthorID GUARD. store.DeleteAuthor sweeps the junction but
// leaves book.AuthorID pointing at the deleted row -- the exact mechanism that
// stranded ~212 authors' books on 2026-08-24. Deleting a junk author MUST move
// the denormalized primary too: here to the surviving co-author. Row 10 is junk
// only because it is not a person, and every book it credits has a real
// co-author, so it is deleted.
func TestAuthorStripMerge_JunkDeleteMovesPrimaryToCoAuthor(t *testing.T) {
	calls := runStripMerge(t, `{"apply":true,"delete_unmatched":true}`)
	if !containsInt(calls.deleted, 10) {
		t.Fatalf("row 10 was not deleted; deleted=%v", calls.deleted)
	}
	for _, id := range []string{"bk-co1", "bk-co2"} {
		got := calls.setAuthors[id]
		if len(got) != 1 || got[0].AuthorID != 1 || got[0].Position != 0 {
			t.Errorf("%s credits after unlink = %+v, want only author 1 at position 0", id, got)
		}
		updated, ok := calls.updated[id]
		if !ok || updated.AuthorID == nil || *updated.AuthorID != 1 {
			t.Fatalf("%s primary was not promoted to author 1: %+v (present=%v)", id, updated, ok)
		}
	}
}

// Publisher shrapnel is a DIFFERENT defect and some of those rows name real
// people. This op must count them and leave them alone.
func TestAuthorStripMerge_LeavesOutOfScopeRowsAlone(t *testing.T) {
	calls := runStripMerge(t, `{"apply":true}`)
	if containsInt(calls.deleted, 4) {
		t.Error("deleted the publisher row 'Gotham Books', which is out of this op's scope")
	}
}

// A stripped name matching no existing author is left alone BY DEFAULT, and
// never renamed: "001_The Long Halloween" is a book title, and renaming it
// would launder an obviously-corrupt row into a plausible one.
func TestAuthorStripMerge_DoesNotRenameWhenNoTargetExists(t *testing.T) {
	calls := runStripMerge(t, `{"apply":true}`)
	if containsInt(calls.deleted, 5) {
		t.Error("row 5 was deleted; without delete_unmatched it should have been left alone")
	}
	if len(calls.renamed) != 0 {
		t.Errorf("rows %v were renamed; this op must never rename", calls.renamed)
	}
}

// 🔴 delete_unmatched IS A DELETE, NOT A RENAME. The row goes away through the
// dangling-AuthorID-safe path: its credit is removed, the surviving co-author
// is promoted to the book's primary, and nothing is ever renamed.
func TestAuthorStripMerge_DeleteUnmatchedDeletesNoTargetRow(t *testing.T) {
	calls, summary := runStripMergeWithSummary(t, `{"apply":true,"delete_unmatched":true}`)
	if !containsInt(calls.deleted, 10) {
		t.Fatalf("row 10 was not deleted under delete_unmatched; deleted=%v", calls.deleted)
	}
	// Rows 5 and 6 credit bk-twice, whose ONLY credits they are: the book is
	// held, so neither row is deleted (never leave a book authorless).
	if containsInt(calls.deleted, 5) || containsInt(calls.deleted, 6) {
		t.Errorf("rows 5/6 were deleted although bk-twice would be left authorless; deleted=%v", calls.deleted)
	}
	if len(calls.renamed) != 0 {
		t.Errorf("rows %v were renamed; delete_unmatched must delete, never rename", calls.renamed)
	}
	if got := calls.setAuthors["bk-title"]; len(got) != 1 || got[0].AuthorID != 1 || got[0].Position != 0 {
		t.Errorf("bk-title credits after unlink = %+v, want only author 1 at position 0", got)
	}
	updated, ok := calls.updated["bk-title"]
	if !ok || updated.AuthorID == nil || *updated.AuthorID != 1 {
		t.Errorf("bk-title primary was not promoted to the surviving author 1: %+v (present=%v)", updated, ok)
	}
	// Still in scope: the publisher row stays, the merge still happens, and
	// the ambiguous row (two "Jane Roe" targets) is neither deleted nor merged.
	if containsInt(calls.deleted, 4) {
		t.Error("delete_unmatched deleted the out-of-scope publisher row")
	}
	if !containsInt(calls.deleted, 2) {
		t.Error("delete_unmatched suppressed the merge")
	}
	if containsInt(calls.deleted, 9) {
		t.Error("delete_unmatched deleted the AMBIGUOUS row 9; its residue names real authors")
	}
	if !strings.Contains(summary, "ambiguous=1") {
		t.Errorf("summary should still count the ambiguous row: %s", summary)
	}
	// bk-junk (row 3) and bk-twice (rows 5 and 6) have no other author: held,
	// untouched. Two books, counted once each; three rows kept.
	if !strings.Contains(summary, "books-held-sole-credit=2 ") || !strings.Contains(summary, "rows-held-sole-credit=3 ") {
		t.Errorf("summary should report two held books and three held rows: %s", summary)
	}
	for _, id := range []string{"bk-junk", "bk-twice"} {
		if got, ok := calls.setAuthors[id]; ok {
			t.Errorf("%s credits were rewritten: %+v", id, got)
		}
		if b, ok := calls.updated[id]; ok {
			t.Errorf("%s primary was rewritten: %+v", id, b)
		}
	}
}

// 🔴 A REPORT-ONLY RUN WITH delete_unmatched MUST NOT WRITE — and must still
// report the same authorless count the apply would, because it is the number
// the operator reads before deciding.
func TestAuthorStripMerge_DeleteUnmatchedDryRunReportsWithoutWriting(t *testing.T) {
	calls, summary := runStripMergeWithSummary(t, `{"delete_unmatched":true}`)
	if len(calls.deleted) != 0 || len(calls.renamed) != 0 {
		t.Errorf("dry run wrote authors: deleted=%v renamed=%v", calls.deleted, calls.renamed)
	}
	if len(calls.setAuthors) != 0 || len(calls.updated) != 0 {
		t.Errorf("dry run wrote book links: setAuthors=%v updated=%v", calls.setAuthors, calls.updated)
	}
	if !strings.Contains(summary, "stripped-no-target=3") {
		t.Errorf("summary should still count the bucket: %s", summary)
	}
	// 🔴 PARITY WITH THE APPLY. bk-twice is credited by two doomed rows. The
	// apply sees row 5's removal before it judges row 6; the dry run never
	// does. Both must still report the book as held, like the apply.
	if !strings.Contains(summary, "books-held-sole-credit=2 ") || !strings.Contains(summary, "rows-held-sole-credit=3 ") {
		t.Errorf("dry run should predict the same held counts as the apply (2 books, 3 rows): %s", summary)
	}
	if !strings.Contains(summary, "deleted=0") || !strings.Contains(summary, "books-touched=0") {
		t.Errorf("dry run must report nothing applied: %s", summary)
	}
}

// 🔴 A FAILED PRIMARY REWRITE MUST ABORT THE DELETE. The junction is already
// rewritten; deleting the author row anyway leaves book.AuthorID pointing at
// nothing while the summary says failed=0 — the 2026-08-24 incident with a
// green report on top.
func TestAuthorStripMerge_PrimaryRewriteFailureKeepsAuthorRow(t *testing.T) {
	calls := &stripMergeCalls{}
	p := newStripPlugin(stripFixture(), calls)
	store := mockStoreOf(p.deps.OpsStore())
	store.UpdateBookFunc = func(id string, b *database.Book) (*database.Book, error) {
		if id == "bk-co1" {
			return nil, context.DeadlineExceeded
		}
		calls.updated[id] = b
		return b, nil
	}
	rep := &summaryReporter{}
	if err := p.runAuthorStripMerge(context.Background(), json.RawMessage(`{"apply":true,"delete_unmatched":true}`), rep); err != nil {
		t.Fatalf("runAuthorStripMerge: %v", err)
	}
	if containsInt(calls.deleted, 10) {
		t.Fatal("row 10 was deleted although its book's primary rewrite failed")
	}
	summary := rep.summary(t)
	if !strings.Contains(summary, "failed=1") {
		t.Errorf("the failed rewrite must be counted: %s", summary)
	}
	// The other rows are unaffected: the merge still lands.
	if !containsInt(calls.deleted, 2) {
		t.Error("an unrelated failure suppressed the merge")
	}
}

// 🔴 PARTIAL WORK IS STILL WORK. Row 10 rewrites bk-co1, then fails on
// bk-co2. That first rewrite happened and must be in books-touched; the
// report must not shrink because the row later errored.
func TestAuthorStripMerge_PartialWorkOnErroringRowIsReported(t *testing.T) {
	calls := &stripMergeCalls{}
	p := newStripPlugin(stripFixture(), calls)
	store := mockStoreOf(p.deps.OpsStore())
	store.UpdateBookFunc = func(id string, b *database.Book) (*database.Book, error) {
		if id == "bk-co2" && !containsInt(calls.deleted, 10) {
			return nil, context.DeadlineExceeded
		}
		calls.updated[id] = b
		return b, nil
	}
	rep := &summaryReporter{}
	if err := p.runAuthorStripMerge(context.Background(), json.RawMessage(`{"apply":true,"delete_unmatched":true}`), rep); err != nil {
		t.Fatalf("runAuthorStripMerge: %v", err)
	}
	if containsInt(calls.deleted, 10) {
		t.Fatal("row 10 was deleted although its second book's rewrite failed")
	}
	summary := rep.summary(t)
	// bk-merge (merge) + bk-title (row 5, a co-authored book) + bk-co1 (row 10,
	// before the failure) = 3 books rewritten; row 10 counts as failed.
	if !strings.Contains(summary, "books-touched=3") || !strings.Contains(summary, "failed=1") {
		t.Errorf("want books-touched=3 failed=1, got: %s", summary)
	}
}

// delete_unmatched composes with delete_junk=false: only the unmatched rows go.
func TestAuthorStripMerge_DeleteUnmatchedWithoutJunk(t *testing.T) {
	calls := runStripMerge(t, `{"apply":true,"delete_junk":false,"delete_unmatched":true}`)
	if containsInt(calls.deleted, 3) {
		t.Error("delete_junk=false still deleted the junk row")
	}
	if !containsInt(calls.deleted, 10) {
		t.Error("delete_unmatched did not delete the unmatched row when delete_junk=false")
	}
}

func TestAuthorStripMerge_DeleteJunkFalseKeepsJunk(t *testing.T) {
	calls := runStripMerge(t, `{"apply":true,"delete_junk":false}`)
	if containsInt(calls.deleted, 3) {
		t.Error("delete_junk=false still deleted the junk row")
	}
	if !containsInt(calls.deleted, 2) {
		t.Error("delete_junk=false suppressed the merge as well; it should only stop deletions")
	}
}

func containsInt(xs []int, v int) bool {
	return slices.Contains(xs, v)
}

// placeholderFixture: author 3 ("Unknown") owns bk-junk through the shared
// newStripPlugin book mocks, so the merge into the canonical row is observable
// on a book. 50 is the canonical Unknown Author, 51 a duplicate of it.
func placeholderFixture() []database.Author {
	return []database.Author{
		{ID: 1, Name: "Bruce T Wayne"},
		{ID: 3, Name: "Unknown"},
		{ID: 50, Name: database.UnknownAuthorName},
		{ID: 51, Name: "Unknown Author"},
		{ID: 52, Name: "Various"},
		{ID: 53, Name: "n/a"},
		{ID: 54, Name: "Audiobook"},
		{ID: 55, Name: "None"},
		{ID: 56, Name: "Various Artists"},
		{ID: 60, Name: "Track01"},
		{ID: 61, Name: "Court of Owls_418m_07s_"},
		{ID: 62, Name: "14-25"},
		{ID: 63, Name: "Track_07"},
	}
}

func runPlaceholderStripMerge(t *testing.T, params string, canonical *database.Author) (*stripMergeCalls, string) {
	t.Helper()
	calls := &stripMergeCalls{}
	p := newStripPlugin(placeholderFixture(), calls)
	store := mockStoreOf(p.deps.(*fakeDeps).store)
	store.GetAuthorByNameFunc = func(name string) (*database.Author, error) {
		if name == database.UnknownAuthorName && canonical != nil {
			c := *canonical
			return &c, nil
		}
		return nil, nil
	}
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	rep := &summaryReporter{}
	if err := p.runAuthorStripMerge(context.Background(), raw, rep); err != nil {
		t.Fatalf("runAuthorStripMerge: %v", err)
	}
	return calls, rep.summary(t)
}

// 🔴 THE CANONICAL UNKNOWN AUTHOR IS NEVER DELETED. The 2026-09-25 dry run
// planned to delete it, and every placeholder with it, leaving 244 books
// authorless. Placeholders are merged INTO the canonical row instead.
func TestAuthorStripMerge_KeepsCanonicalUnknownAndMergesPlaceholders(t *testing.T) {
	canonical := &database.Author{ID: 50, Name: database.UnknownAuthorName}
	calls, summary := runPlaceholderStripMerge(t, `{"apply":true}`, canonical)
	if containsInt(calls.deleted, 50) {
		t.Fatalf("the canonical Unknown Author row 50 was deleted; deleted=%v", calls.deleted)
	}
	for _, id := range []int{3, 51, 52, 53, 54, 55, 56} {
		if !containsInt(calls.deleted, id) {
			t.Errorf("placeholder row %d was not merged away; deleted=%v", id, calls.deleted)
		}
		found := false
		for _, ts := range calls.tombstones {
			if ts == [2]int{id, 50} {
				found = true
			}
		}
		if !found {
			t.Errorf("placeholder row %d was not MERGED into 50 (no tombstone %d->50); tombstones=%v", id, id, calls.tombstones)
		}
	}
	got := calls.setAuthors["bk-junk"]
	if len(got) != 1 || got[0].AuthorID != 50 {
		t.Errorf("book credited to placeholder 3 should be relinked to the canonical row 50: %+v", got)
	}
	if b := calls.updated["bk-junk"]; b == nil || b.AuthorID == nil || *b.AuthorID != 50 {
		t.Errorf("bk-junk primary should move to the canonical row 50: %+v", b)
	}
	if !strings.Contains(summary, "placeholders=7") || !strings.Contains(summary, "canonical-unknown-id=50") {
		t.Errorf("summary should count 7 placeholders and name the canonical row: %s", summary)
	}
	if !strings.Contains(summary, "books-held-sole-credit=0 ") {
		t.Errorf("merging placeholders must leave no book authorless: %s", summary)
	}
}

// With no canonical row, placeholders are left alone: this op does not create
// author rows, and deleting them is the defect being fixed.
func TestAuthorStripMerge_NoCanonicalLeavesPlaceholdersAlone(t *testing.T) {
	calls, summary := runPlaceholderStripMerge(t, `{"apply":true}`, nil)
	for _, id := range []int{3, 50, 51, 52, 53, 54, 55, 56} {
		if containsInt(calls.deleted, id) {
			t.Errorf("placeholder row %d was deleted with no canonical row to merge into", id)
		}
	}
	if !strings.Contains(summary, "placeholders-no-canonical=8") {
		t.Errorf("summary should count 8 untouched placeholders: %s", summary)
	}
}

// Track and timecode numbering that CleanAuthorNameForCreation accepts
// ("Track01", "..._418m_07s_") is in scope as junk, as is bare "NN-NN".
func TestAuthorStripMerge_TrackAndTimecodeRowsAreJunk(t *testing.T) {
	canonical := &database.Author{ID: 50, Name: database.UnknownAuthorName}
	calls, summary := runPlaceholderStripMerge(t, `{"apply":true}`, canonical)
	for _, id := range []int{60, 61, 62, 63} {
		if !containsInt(calls.deleted, id) {
			t.Errorf("track/timecode row %d was not deleted as junk; deleted=%v", id, calls.deleted)
		}
	}
	if containsInt(calls.deleted, 1) {
		t.Error("the real author row was deleted")
	}
	if !strings.Contains(summary, "junk=4") {
		t.Errorf("summary should count 4 junk rows: %s", summary)
	}
	for _, name := range []string{"Bruce T Wayne", "Track Gordon", "47 Robin", "Alfred"} {
		if isTrackOrTimecodeArtifact(name) {
			t.Errorf("isTrackOrTimecodeArtifact(%q) = true; a person's name must not match", name)
		}
	}
}

// The placeholder dry run writes nothing.
func TestAuthorStripMerge_PlaceholderDryRunWritesNothing(t *testing.T) {
	canonical := &database.Author{ID: 50, Name: database.UnknownAuthorName}
	calls, summary := runPlaceholderStripMerge(t, ``, canonical)
	if len(calls.deleted) != 0 || len(calls.setAuthors) != 0 || len(calls.updated) != 0 || len(calls.tombstones) != 0 {
		t.Errorf("dry run wrote: deleted=%v setAuthors=%v updated=%v tombstones=%v",
			calls.deleted, calls.setAuthors, calls.updated, calls.tombstones)
	}
	if !strings.Contains(summary, "placeholders=7") {
		t.Errorf("dry run should still count the placeholders: %s", summary)
	}
}

// --- title-as-author (TODO JUNK-TITLE-AUTHORS) ---

// TestNormalizeForTitleAuthorCompare covers the TODO's exact normalization
// rule: case, punctuation, '_'->space, whitespace.
func TestNormalizeForTitleAuthorCompare(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"already normal", "dark victory 2", "dark victory 2"},
		{"case folds", "Dark Victory 2", "dark victory 2"},
		{"underscore becomes space", "Dark_Victory_2", "dark victory 2"},
		{"punctuation dropped", "Dark Victory 2: A Gotham Adventure", "dark victory 2 a gotham adventure"},
		{"apostrophe becomes a space, then collapses", "O'Brien", "o brien"},
		{"whitespace collapses", "Dark   Victory\t2", "dark victory 2"},
		{"empty stays empty", "", ""},
		{"mixed separators", "Dark-Victory_2!!", "dark victory 2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := normalizeForTitleAuthorCompare(c.in); got != c.want {
				t.Errorf("normalizeForTitleAuthorCompare(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// TestBookTitleNamesAuthor covers the three candidate shapes: the whole
// title, the leading segment before ':' or ' - ', and "<series> <position>".
func TestBookTitleNamesAuthor(t *testing.T) {
	seriesByID := map[int]database.Series{
		1: {ID: 1, Name: "Broken City"},
	}
	cases := []struct {
		name   string
		author string
		book   database.BookCore
		want   bool
	}{
		{
			name:   "whole title matches",
			author: "Dark Victory 2",
			book:   database.BookCore{Title: "Dark Victory 2"},
			want:   true,
		},
		{
			name:   "leading colon segment matches",
			author: "Dark Victory 2",
			book:   database.BookCore{Title: "Dark Victory 2: A Gotham Adventure"},
			want:   true,
		},
		{
			name:   "leading ' - ' segment matches",
			author: "Dark Victory 2",
			book:   database.BookCore{Title: "Dark Victory 2 - A Gotham Adventure"},
			want:   true,
		},
		{
			name:   "series + position matches",
			author: "Broken City 3",
			book: database.BookCore{
				Title:          "Prologue",
				SeriesID:       new(1),
				SeriesSequence: new(3),
			},
			want: true,
		},
		{
			name:   "series + raw position string matches",
			author: "Broken City 3",
			book: database.BookCore{
				Title:             "Prologue",
				SeriesID:          new(1),
				SeriesPositionRaw: new("3"),
			},
			want: true,
		},
		{
			name:   "no match, different title",
			author: "Dark Victory 2",
			book:   database.BookCore{Title: "Year One"},
			want:   false,
		},
		{
			name:   "no match, colon segment differs",
			author: "Dark Victory 2",
			book:   database.BookCore{Title: "Something Else: Dark Victory 2"},
			want:   false,
		},
		{
			name:   "empty author name never matches",
			author: "",
			book:   database.BookCore{Title: ""},
			want:   false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := bookTitleNamesAuthor(c.author, c.book, seriesByID); got != c.want {
				t.Errorf("bookTitleNamesAuthor(%q, %+v) = %v, want %v", c.author, c.book, got, c.want)
			}
		})
	}
}

// TestClassifyTitleAsAuthor covers the "no OTHER books whose titles differ"
// guard: an author is flagged only when every book it credits (trashed ones
// included) matches, and never flagged when it has zero live books.
func TestClassifyTitleAsAuthor(t *testing.T) {
	trashed := true
	cases := []struct {
		name  string
		books []database.BookCore
		want  bool
	}{
		{
			name:  "single self-titled book is junk",
			books: []database.BookCore{{ID: "b1", Title: "Dark Victory 2: A Gotham Adventure"}},
			want:  true,
		},
		{
			name: "two self-titled books, both match, is junk",
			books: []database.BookCore{
				{ID: "b1", Title: "Dark Victory 2: A Gotham Adventure"},
				{ID: "b2", Title: "Dark Victory 2"},
			},
			want: true,
		},
		{
			name: "a differently-titled book protects the author",
			books: []database.BookCore{
				{ID: "b1", Title: "Dark Victory 2: A Gotham Adventure"},
				{ID: "b2", Title: "Dark Victory 3: The Sequel"},
			},
			want: false,
		},
		{
			name:  "no books at all is not flagged",
			books: nil,
			want:  false,
		},
		{
			name: "only a soft-deleted matching book is not flagged",
			books: []database.BookCore{
				{ID: "b1", Title: "Dark Victory 2", MarkedForDeletion: &trashed},
			},
			want: false,
		},
		{
			name: "a soft-deleted differently-titled book still protects the author",
			books: []database.BookCore{
				{ID: "b1", Title: "Dark Victory 2"},
				{ID: "b2", Title: "Completely Different", MarkedForDeletion: &trashed},
			},
			want: false,
		},
	}
	seriesByID := map[int]database.Series{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			author := database.Author{ID: 100, Name: "Dark Victory 2"}
			if got := classifyTitleAsAuthor(author, c.books, seriesByID); got != c.want {
				t.Errorf("classifyTitleAsAuthor(...) = %v, want %v", got, c.want)
			}
		})
	}
}

// titleAsAuthorFixture: author 100 "Dark Victory 2" credits one book titled
// after it (the TODO's motivating example, fixed by hand on 2026-09-25 as
// author id 64477). Author 101 "Jim Gordon" credits a self-titled book
// AND "Year One" — a real person who must never be flagged just because one
// of their books shares their name. Author 102 "Solo Title" has exactly one
// book, also self-titled. Author 103 "Broken City 3" is matched only
// through its series name + position, on a book titled "Prologue". Author 104
// "Co Writer" is PRIMARY only on a self-titled book but is credited through
// the junction on "Other Book" too: the primary-only prefilter matches it, and
// the full-credit confirmation must reject it.
func titleAsAuthorFixture() []database.Author {
	return []database.Author{
		{ID: 100, Name: "Dark Victory 2"},
		{ID: 101, Name: "Jim Gordon"},
		{ID: 102, Name: "Solo Title"},
		{ID: 103, Name: "Broken City 3"},
		{ID: 104, Name: "Co Writer"},
	}
}

func newTitleAsAuthorPlugin(calls *stripMergeCalls) *Plugin {
	books := []database.BookCore{
		{ID: "bk-victory", Title: "Dark Victory 2: A Gotham Adventure", AuthorID: new(100)},
		{ID: "bk-gordon-self", Title: "Jim Gordon", AuthorID: new(101)},
		{ID: "bk-gordon-stand", Title: "Year One", AuthorID: new(101)},
		{ID: "bk-solo", Title: "Solo Title", AuthorID: new(102)},
		{ID: "bk-broken-city", Title: "Prologue", AuthorID: new(103), SeriesID: new(1), SeriesSequence: new(3)},
		{ID: "bk-cowriter-self", Title: "Co Writer", AuthorID: new(104)},
		{ID: "bk-cowriter-other", Title: "Other Book", AuthorID: new(101)},
	}
	// Junction-only credit: 104 co-wrote "Other Book" (primary is 101).
	return newTitleAsAuthorPluginWith(calls, titleAsAuthorFixture(), books,
		map[int][]string{104: {"bk-cowriter-other"}})
}

// newTitleAsAuthorPluginWith builds the title-as-author store from the given
// authors and books; junctionOnly adds credits (author ID -> book IDs) that
// are not the book's primary.
func newTitleAsAuthorPluginWith(calls *stripMergeCalls, authors []database.Author, books []database.BookCore, junctionOnly map[int][]string) *Plugin {
	p := newStripPlugin(authors, calls)
	store := mockStoreOf(p.deps.(*fakeDeps).store)

	store.GetAllBooksCoreFunc = func(limit, offset int) ([]database.BookCore, error) { return books, nil }
	store.GetAllSeriesFunc = func() ([]database.Series, error) {
		return []database.Series{{ID: 1, Name: "Broken City"}}, nil
	}

	byID := map[string]database.BookCore{}
	for _, b := range books {
		byID[b.ID] = b
	}
	byAuthor := map[int][]database.BookCore{}
	for _, b := range books {
		byAuthor[*b.AuthorID] = append(byAuthor[*b.AuthorID], b)
	}
	for authorID, ids := range junctionOnly {
		for _, id := range ids {
			byAuthor[authorID] = append(byAuthor[authorID], byID[id])
		}
	}
	// relinkAwareBooks makes the post-delete VerifyAuthorUnlinked re-read see
	// the SetBookAuthors/UpdateBook writes this run makes, exactly as
	// newStripPlugin's own fixture does — a static byAuthor snapshot would
	// always see the pre-unlink credit and VerifyAuthorUnlinked would refuse
	// every delete.
	store.GetBooksByAuthorIDForRelinkFunc = relinkAwareBooks(
		func(authorID int) ([]database.BookCore, error) { return byAuthor[authorID], nil },
		calls.setAuthors,
		func(id string) (*int, bool) {
			if b, ok := calls.updated[id]; ok {
				return b.AuthorID, true
			}
			return nil, false
		},
	)
	store.GetBookAuthorsFunc = func(bookID string) ([]database.BookAuthor, error) {
		if written, ok := calls.setAuthors[bookID]; ok {
			return written, nil
		}
		b, ok := byID[bookID]
		if !ok || b.AuthorID == nil {
			return nil, nil
		}
		return []database.BookAuthor{{BookID: bookID, AuthorID: *b.AuthorID, Role: "author"}}, nil
	}
	store.GetBookByIDFunc = func(id string) (*database.Book, error) {
		if b, ok := calls.updated[id]; ok {
			c := *b
			return &c, nil
		}
		b, ok := byID[id]
		if !ok {
			return nil, nil
		}
		// The whole listed row, as the real store returns it: the relink
		// decides on the book as read again with it held (booklock).
		full := b.ToBook()
		return &full, nil
	}
	return p
}

func runTitleAsAuthorStripMerge(t *testing.T, params string) (*stripMergeCalls, string) {
	t.Helper()
	calls := &stripMergeCalls{}
	p := newTitleAsAuthorPlugin(calls)
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	rep := &summaryReporter{}
	if err := p.runAuthorStripMerge(context.Background(), raw, rep); err != nil {
		t.Fatalf("runAuthorStripMerge: %v", err)
	}
	return calls, rep.summary(t)
}

// 🔴 THE DARK VICTORY CASE. Author 100 "Dark Victory 2" credits only a book
// titled "Dark Victory 2: A Gotham Adventure" — the exact pattern fixed by
// hand on 2026-09-25 (author id 64477). It, and the series-matched author
// 103, are still FLAGGED as title-as-author, but each is its book's only author
// credit, so since 2026-10-21 (never leave a book authorless) neither is
// deleted: the books keep their credit until relink_title_as_author finds the
// real author. The legitimate Jim Gordon row survives either way.
func TestAuthorStripMerge_TitleAsAuthorSoleCreditIsHeld(t *testing.T) {
	calls, summary := runTitleAsAuthorStripMerge(t, `{"apply":true,"delete_title_as_author":true}`)
	for _, id := range []int{100, 102, 103} {
		if containsInt(calls.deleted, id) {
			t.Errorf("title-as-author row %d was deleted although it is its book's only author credit; deleted=%v", id, calls.deleted)
		}
	}
	for _, id := range []string{"bk-victory", "bk-solo", "bk-broken-city"} {
		if as, ok := calls.setAuthors[id]; ok {
			t.Errorf("%s credits were rewritten: %+v", id, as)
		}
	}
	if containsInt(calls.deleted, 101) {
		t.Errorf("Jim Gordon (row 101) was deleted, but it credits a differently-titled book too")
	}
	for _, want := range []string{"title-as-author=3 ", "books-held-sole-credit=3 ", "rows-held-sole-credit=3 "} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q: %s", want, summary)
		}
	}
}

// A legitimate author who happens to share a title with one of their books
// (Jim Gordon crediting both "Jim Gordon" and "Year One") must never be
// flagged: the differing title is exactly the protection the TODO calls for.
func TestAuthorStripMerge_LegitimateSameTitleAuthorIsNotFlagged(t *testing.T) {
	calls, summary := runTitleAsAuthorStripMerge(t, `{"apply":true,"delete_title_as_author":true}`)
	if containsInt(calls.deleted, 101) {
		t.Fatalf("Jim Gordon (row 101) was deleted; deleted=%v", calls.deleted)
	}
	if len(calls.setAuthors["bk-gordon-self"]) != 0 || len(calls.setAuthors["bk-gordon-stand"]) != 0 {
		t.Errorf("Jim Gordon's books should not have been touched: %v / %v",
			calls.setAuthors["bk-gordon-self"], calls.setAuthors["bk-gordon-stand"])
	}
	_ = summary
}

// Report-only mode must count but not write, same as every other bucket in
// this op.
func TestAuthorStripMerge_TitleAsAuthorDryRunWritesNothing(t *testing.T) {
	calls, summary := runTitleAsAuthorStripMerge(t, ``)
	if len(calls.deleted) != 0 || len(calls.setAuthors) != 0 || len(calls.updated) != 0 {
		t.Errorf("dry run wrote: deleted=%v setAuthors=%v updated=%v", calls.deleted, calls.setAuthors, calls.updated)
	}
	if !strings.Contains(summary, "title-as-author=3") {
		t.Errorf("dry run should still count the title-as-author rows: %s", summary)
	}
}

// Title-as-author deletes are opt-in: apply=true alone (delete_junk defaults
// to true) must count the rows but delete none of them.
func TestAuthorStripMerge_TitleAsAuthorRequiresOptIn(t *testing.T) {
	calls, summary := runTitleAsAuthorStripMerge(t, `{"apply":true}`)
	for _, id := range []int{100, 102, 103} {
		if containsInt(calls.deleted, id) {
			t.Errorf("row %d was deleted without delete_title_as_author; deleted=%v", id, calls.deleted)
		}
	}
	if !strings.Contains(summary, "title-as-author=3") {
		t.Errorf("summary should still count the 3 rows even when not deleting: %s", summary)
	}
}

// 🔴 Push security review 2026-09-25: the gate judged only primary-AuthorID
// books while the delete unlinks every credit. Author 104 is primary only on a
// self-titled book but co-wrote "Other Book"; it must survive and "Other Book"
// must keep its credit.
func TestAuthorStripMerge_TitleAsAuthorChecksEveryCredit(t *testing.T) {
	calls, summary := runTitleAsAuthorStripMerge(t, `{"apply":true,"delete_title_as_author":true}`)
	if containsInt(calls.deleted, 104) {
		t.Fatalf("co-author row 104 was deleted; deleted=%v", calls.deleted)
	}
	if _, touched := calls.setAuthors["bk-cowriter-other"]; touched {
		t.Errorf("Other Book's credits were rewritten: %v", calls.setAuthors["bk-cowriter-other"])
	}
	if !strings.Contains(summary, "title-as-author=3 ") {
		t.Errorf("row 104 must not be counted as title-as-author: %s", summary)
	}
}

// 🔴 Review finding 2026-09-25: a title-as-author row can also be a merge
// target in the same run. T "Dark Victory 2" credits only its self-titled book
// and is deleted as title-as-author; S "01 Dark Victory 2" is the same import
// bug with a track prefix, strips to "Dark Victory 2" and would be merged into
// T. With T first, the merge wrote T's deleted ID into S's book (dangling
// AuthorID); with S first, T's delete unlinked S's book, which the gate never
// judged. Both orderings: the merge is never planned, S and its book are
// untouched, T is deleted, and the dry run reports the same plan.
//
// Since STRIP-MERGE-TITLE-TARGET-FLAG-OFF (2026-09-26) the planner refuses a
// title-as-author target up front, so this is reported as target-is-junk,
// not merge-target-removed (dropMergesIntoRemovedRows is now the backstop).
func TestAuthorStripMerge_TitleAsAuthorRowIsNeverAMergeTarget(t *testing.T) {
	for _, ids := range []struct {
		name string
		t, s int
	}{
		{"title-as-author row first", 100, 200},
		{"numbered twin first", 300, 200},
	} {
		t.Run(ids.name, func(t *testing.T) {
			run := func(params string) (*stripMergeCalls, string) {
				calls := &stripMergeCalls{}
				authors := []database.Author{
					{ID: ids.t, Name: "Dark Victory 2"},
					{ID: ids.s, Name: "01 Dark Victory 2"},
				}
				books := []database.BookCore{
					{ID: "bk-t", Title: "Dark Victory 2: A Gotham Adventure", AuthorID: new(ids.t)},
					{ID: "bk-s", Title: "Fish Tales", AuthorID: new(ids.s)},
				}
				p := newTitleAsAuthorPluginWith(calls, authors, books, nil)
				rep := &summaryReporter{}
				if err := p.runAuthorStripMerge(context.Background(), json.RawMessage(params), rep); err != nil {
					t.Fatalf("runAuthorStripMerge: %v", err)
				}
				return calls, rep.summary(t)
			}

			calls, summary := run(`{"apply":true,"delete_title_as_author":true}`)
			if containsInt(calls.deleted, ids.t) {
				t.Errorf("title-as-author row %d was deleted although it is its book's only author credit; deleted=%v", ids.t, calls.deleted)
			}
			if containsInt(calls.deleted, ids.s) {
				t.Errorf("numbered row %d was removed although its merge target is gone; deleted=%v", ids.s, calls.deleted)
			}
			for _, ts := range calls.tombstones {
				if ts[1] == ids.t {
					t.Errorf("tombstone %v redirects to the deleted row %d", ts, ids.t)
				}
			}
			if as, ok := calls.setAuthors["bk-s"]; ok {
				t.Errorf("S's book credits were rewritten (%v); the gate never judged it", as)
			}
			for id, b := range calls.updated {
				if b.AuthorID != nil && *b.AuthorID == ids.t {
					t.Errorf("book %s now names the deleted author %d", id, ids.t)
				}
			}
			for id, as := range calls.setAuthors {
				for _, a := range as {
					if a.AuthorID == ids.t {
						t.Errorf("book %s junction names the deleted author %d", id, ids.t)
					}
				}
			}
			for _, want := range []string{"target-is-junk=1 ", "merge-target-removed=0 ", "mergeable=0 ", "title-as-author=1 "} {
				if !strings.Contains(summary, want) {
					t.Errorf("apply summary missing %q: %s", want, summary)
				}
			}

			dryCalls, drySummary := run(`{"delete_title_as_author":true}`)
			if len(dryCalls.deleted) != 0 || len(dryCalls.setAuthors) != 0 || len(dryCalls.updated) != 0 {
				t.Errorf("dry run wrote: deleted=%v setAuthors=%v updated=%v", dryCalls.deleted, dryCalls.setAuthors, dryCalls.updated)
			}
			if got, want := planOnlySummary(drySummary), planOnlySummary(summary); got != want {
				t.Errorf("dry run plan differs from apply plan:\n dry:   %s\n apply: %s", got, want)
			}
		})
	}
}

// planOnlySummary drops the summary fields only an apply fills (and the log
// line's time prefix), leaving the plan counts a dry run must match.
func planOnlySummary(line string) string {
	var keep []string
	for f := range strings.FieldsSeq(line) {
		switch {
		case strings.HasPrefix(f, "time="), strings.HasPrefix(f, "merged="),
			strings.HasPrefix(f, "deleted="), strings.HasPrefix(f, "books-touched="):
			continue
		}
		keep = append(keep, f)
	}
	return strings.Join(keep, " ")
}

// titleTwinRun runs the op over the Dark Victory twin shape: T "Dark Victory 2"
// credits only its self-titled book, S "01 Dark Victory 2" strips to T's name.
// creditErr, when set, makes T's full credit read fail.
func titleTwinRun(t *testing.T, params string, extra []database.Author, extraBooks []database.BookCore, creditErr error) (*stripMergeCalls, string) {
	t.Helper()
	calls := &stripMergeCalls{}
	authors := append([]database.Author{
		{ID: 100, Name: "Dark Victory 2"},
		{ID: 200, Name: "01 Dark Victory 2"},
	}, extra...)
	books := append([]database.BookCore{
		{ID: "bk-t", Title: "Dark Victory 2: A Gotham Adventure", AuthorID: new(100)},
		{ID: "bk-s", Title: "Fish Tales", AuthorID: new(200)},
	}, extraBooks...)
	p := newTitleAsAuthorPluginWith(calls, authors, books, nil)
	if creditErr != nil {
		store := mockStoreOf(p.deps.(*fakeDeps).store)
		inner := store.GetBooksByAuthorIDForRelinkFunc
		store.GetBooksByAuthorIDForRelinkFunc = func(authorID int) ([]database.BookCore, error) {
			if authorID == 100 {
				return nil, creditErr
			}
			return inner(authorID)
		}
	}
	rep := &summaryReporter{}
	if err := p.runAuthorStripMerge(context.Background(), json.RawMessage(params), rep); err != nil {
		t.Fatalf("runAuthorStripMerge: %v", err)
	}
	return calls, rep.summary(t)
}

// 🔴 STRIP-MERGE-TITLE-TARGET-FLAG-OFF (owner decision 2026-09-26). With
// delete_title_as_author=false, T survives the run, so the old planner merged
// S into it: junk consolidated into junk and reported as a success. A
// title-as-author target is target-is-junk whatever the flag says: nothing is
// merged, deleted or rewritten, and T is still counted as title-as-author.
func TestAuthorStripMerge_FlagOffNeverMergesIntoTitleAsAuthorTarget(t *testing.T) {
	for _, params := range []string{`{"apply":true}`, `{"apply":true,"delete_title_as_author":false}`, `{}`} {
		t.Run(params, func(t *testing.T) {
			calls, summary := titleTwinRun(t, params, nil, nil, nil)
			if len(calls.deleted) != 0 {
				t.Errorf("rows deleted with the flag off: %v", calls.deleted)
			}
			if len(calls.tombstones) != 0 {
				t.Errorf("a merge ran (tombstones %v)", calls.tombstones)
			}
			if len(calls.setAuthors) != 0 || len(calls.updated) != 0 {
				t.Errorf("books rewritten: setAuthors=%v updated=%v", calls.setAuthors, calls.updated)
			}
			for _, want := range []string{"target-is-junk=1 ", "mergeable=0 ", "merged=0 ", "title-as-author=1 ", "merge-target-removed=0 "} {
				if !strings.Contains(summary, want) {
					t.Errorf("summary missing %q: %s", want, summary)
				}
			}
		})
	}
}

// The target gate does not stop ordinary merges: "01 Jim Gordon" still
// merges into Jim Gordon, whose self-titled book passes the primary-author
// prefilter but whose full credit set includes "Year One".
func TestAuthorStripMerge_FlagOffStillMergesIntoRealAuthor(t *testing.T) {
	calls, summary := titleTwinRun(t, `{"apply":true}`,
		[]database.Author{{ID: 101, Name: "Jim Gordon"}, {ID: 201, Name: "01 Jim Gordon"}},
		[]database.BookCore{
			{ID: "bk-gordon-self", Title: "Jim Gordon", AuthorID: new(101)},
			{ID: "bk-gordon-stand", Title: "Year One", AuthorID: new(101)},
			{ID: "bk-gordon-numbered", Title: "Zero Year", AuthorID: new(201)},
		}, nil)
	if !containsInt(calls.deleted, 201) {
		t.Errorf("numbered row 201 was not merged away; deleted=%v", calls.deleted)
	}
	if containsInt(calls.deleted, 200) || containsInt(calls.deleted, 100) {
		t.Errorf("the Dark Victory rows were touched; deleted=%v", calls.deleted)
	}
	merged := false
	for _, ts := range calls.tombstones {
		merged = merged || (ts[0] == 201 && ts[1] == 101)
	}
	if !merged {
		t.Errorf("no 201 -> 101 merge tombstone; tombstones=%v", calls.tombstones)
	}
	for _, want := range []string{"mergeable=1 ", "merged=1 ", "target-is-junk=1 "} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q: %s", want, summary)
		}
	}
}

// Fail closed: when the target's full credit set cannot be read, its
// title-as-author status is unknown, so the twin is not merged into it.
func TestAuthorStripMerge_UnreadableTargetCreditsBlockMerge(t *testing.T) {
	calls, summary := titleTwinRun(t, `{"apply":true}`, nil, nil, errors.New("credit read failed"))
	if len(calls.deleted) != 0 || len(calls.tombstones) != 0 || len(calls.setAuthors) != 0 {
		t.Errorf("wrote with unverified target: deleted=%v tombstones=%v setAuthors=%v", calls.deleted, calls.tombstones, calls.setAuthors)
	}
	for _, want := range []string{"target-unverified=1 ", "title-as-author-unverified=1 ", "mergeable=0 ", "target-is-junk=0 "} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q: %s", want, summary)
		}
	}
}
