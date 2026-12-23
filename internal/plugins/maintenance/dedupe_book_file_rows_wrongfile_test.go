// file: internal/plugins/maintenance/dedupe_book_file_rows_wrongfile_test.go
// guid: 78f116ce-d059-4f9b-a78e-a14d721ee541

package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
)

// wfFixture is a book with its right file and an extra row under the iTunes tree
// whose file is other audio.
type wfFixture struct {
	s                *database.PebbleStore
	root, report     string
	book, good, bad  string
	goodPath, badRow string
}

func newWFFixture(t *testing.T, goodRecorded, goodOnDisk, badRecorded, badOnDisk int64) wfFixture {
	t.Helper()
	fx := wfFixture{s: newDupeReportStore(t), root: t.TempDir()}
	fx.report = filepath.Join(fx.root, ".reports", "r.tsv")
	dir := t.TempDir()
	fx.goodPath = filepath.Join(dir, "library", "Book.m4b")
	fx.badRow = filepath.Join(dir, "books", "itunes", "Album", "Book.m4b")
	cfWrite(t, fx.goodPath, int(goodOnDisk))
	cfWrite(t, fx.badRow, int(badOnDisk))
	fx.book = cfSeedBook(t, fx.s, "Book", filepath.Dir(fx.goodPath))
	fx.good = cfSeedRow(t, fx.s, fx.book, fx.goodPath, goodRecorded, 0, "")
	fx.bad = cfSeedRow(t, fx.s, fx.book, fx.badRow, badRecorded, 777, "")
	return fx
}

func (fx wfFixture) run(t *testing.T, opID string, p DedupeBookFileRowsParams) (string, error) {
	t.Helper()
	p.ReportPath = fx.report
	raw, _ := json.Marshal(p)
	rep := &dedupeOpIDReporter{concurrentReporter: &concurrentReporter{}, opID: opID}
	err := (&Plugin{deps: fakeDeps{store: fx.s, root: fx.root}}).runDedupeBookFileRows(context.Background(), raw, rep)
	return rep.loggedText(), err
}

func TestRemoveRowIDs_WrongFileAndRestore(t *testing.T) {
	// The kept file is 500 bytes larger than the bad row records: a tag edit.
	fx := newWFFixture(t, 50_500, 50_500, 50_000, 900)
	before, err := fx.s.GetBookFileByID(fx.book, fx.bad)
	if err != nil || before == nil {
		t.Fatal(err)
	}
	named := []string{fx.bad}

	// Without wrong_file the iTunes rule still holds, even when confirmed.
	log, err := fx.run(t, "op-0", DedupeBookFileRowsParams{Apply: true, RemoveRowIDs: named, ConfirmedDuplicate: true})
	if err != nil || !cfRowIDs(t, fx.s, fx.book)[fx.bad] || !strings.Contains(log, "never mutated") {
		t.Fatalf("iTunes row not refused without wrong_file (err %v):\n%s", err, log)
	}

	log, err = fx.run(t, "op-1", DedupeBookFileRowsParams{RemoveRowIDs: named, WrongFile: true})
	if err != nil || !cfRowIDs(t, fx.s, fx.book)[fx.bad] || !strings.Contains(log, "would_delete") {
		t.Fatalf("preview (err %v):\n%s", err, log)
	}

	if log, err = fx.run(t, "op-2", DedupeBookFileRowsParams{Apply: true, RemoveRowIDs: named, WrongFile: true}); err != nil {
		t.Fatal(err)
	}
	if ids := cfRowIDs(t, fx.s, fx.book); ids[fx.bad] || !ids[fx.good] {
		t.Fatalf("rows after the removal = %v\n%s", ids, log)
	}
	if _, err := os.Stat(fx.badRow); err != nil {
		t.Fatalf("the file on disk was touched: %v", err)
	}
	// The bad row's length was measured from other audio; the kept row must not get it.
	if kept, _ := fx.s.GetBookFileByID(fx.book, fx.good); kept == nil {
		t.Fatal("kept row missing")
	} else if _, known := kept.DurationSec(); known {
		t.Fatal("the kept row took the removed row's length")
	}

	restore := DedupeBookFileRowsParams{RestoreFromOp: "op-2", RestoreRowIDs: named}
	log, err = fx.run(t, "op-3", restore)
	if err != nil || cfRowIDs(t, fx.s, fx.book)[fx.bad] || !strings.Contains(log, "would_restore") {
		t.Fatalf("restore preview (err %v):\n%s", err, log)
	}
	restore.Apply = true
	if log, err = fx.run(t, "op-4", restore); err != nil {
		t.Fatal(err)
	}
	after, err := fx.s.GetBookFileByID(fx.book, fx.bad)
	if err != nil || after == nil {
		t.Fatalf("row not restored: %v\n%s", err, log)
	}
	before.UpdatedAt = after.UpdatedAt
	b, _ := json.Marshal(before)
	a, _ := json.Marshal(after)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("restored row differs:\nbefore %s\nafter  %s", b, a)
	}

	// The deletion is undone, so a second restore has nothing to do.
	if log, err = fx.run(t, "op-5", restore); err != nil || !strings.Contains(log, "no standing deletion") {
		t.Fatalf("second restore (err %v):\n%s", err, log)
	}
}

func TestRemoveRowIDs_WrongFileRefusals(t *testing.T) {
	cases := []struct {
		name                                             string
		goodRecorded, goodOnDisk, badRecorded, badOnDisk int64
		drop                                             bool // remove the bad row's file
		want                                             string
	}{
		{"file has the recorded size", 5000, 5000, 5000, 5000, false, "not proven wrong"},
		{"file is missing", 5000, 5000, 5000, 900, true, "cannot be read"},
		{"no recorded size", 5000, 5000, 0, 900, false, "no recorded size"},
		{"kept file is another size", 50_000, 50_000, 5000, 900, false, "exactly one is needed"},
		{"kept file is not its recorded size", 5000, 4000, 5000, 900, false, "exactly one is needed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newWFFixture(t, c.goodRecorded, c.goodOnDisk, c.badRecorded, c.badOnDisk)
			if c.drop {
				if err := os.Remove(fx.badRow); err != nil {
					t.Fatal(err)
				}
			}
			log, err := fx.run(t, "op", DedupeBookFileRowsParams{Apply: true, RemoveRowIDs: []string{fx.bad}, WrongFile: true})
			if err != nil {
				t.Fatal(err)
			}
			if !cfRowIDs(t, fx.s, fx.book)[fx.bad] {
				t.Fatal("row removed")
			}
			if !strings.Contains(log, c.want) {
				t.Fatalf("want reason %q in:\n%s", c.want, log)
			}
		})
	}
}

// The recorded sizes prove nothing here (the bad row has none), so the caller
// names both contents.
func TestRemoveRowIDs_WrongFileProof(t *testing.T) {
	cases := []struct {
		name   string
		change func(fx wfFixture, p *WrongFileProof)
		want   string // reason for keeping the row; "" when it is removed
	}{
		{"both contents match", func(wfFixture, *WrongFileProof) {}, ""},
		{"the row's file is other content", func(_ wfFixture, p *WrongFileProof) { p.FileHash = "other" }, "the row's file is not the content"},
		{"the keeper is other content", func(_ wfFixture, p *WrongFileProof) { p.KeeperHash = "other" }, "the keeper's file is not the content"},
		{"same content twice", func(_ wfFixture, p *WrongFileProof) { p.FileHash = p.KeeperHash }, "same content twice"},
		{"no keeper hash", func(_ wfFixture, p *WrongFileProof) { p.KeeperHash = "" }, "needs file_hash"},
		{"the keeper is the row itself", func(fx wfFixture, p *WrongFileProof) { p.KeeperRowID = fx.bad }, "not another live row"},
		{"the keeper is not in the book", func(_ wfFixture, p *WrongFileProof) { p.KeeperRowID = "elsewhere" }, "not another live row"},
		{"the keeper's file is gone", func(fx wfFixture, _ *WrongFileProof) { _ = os.Remove(fx.goodPath) }, "cannot be read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newWFFixture(t, 50_000, 50_000, 0, 900)
			proof := WrongFileProof{KeeperRowID: fx.good}
			var err error
			if proof.FileHash, err = filehash.BookFileHash(fx.badRow); err != nil {
				t.Fatal(err)
			}
			if proof.KeeperHash, err = filehash.BookFileHash(fx.goodPath); err != nil {
				t.Fatal(err)
			}
			c.change(fx, &proof)
			log, err := fx.run(t, "op", DedupeBookFileRowsParams{Apply: true, RemoveRowIDs: []string{fx.bad}, WrongFile: true,
				WrongFileProof: map[string]WrongFileProof{fx.bad: proof}})
			if err != nil {
				t.Fatal(err)
			}
			if kept := cfRowIDs(t, fx.s, fx.book)[fx.bad]; kept != (c.want != "") {
				t.Fatalf("row kept = %v\n%s", kept, log)
			}
			if !strings.Contains(log, c.want) {
				t.Fatalf("want reason %q in:\n%s", c.want, log)
			}
			if _, err := os.Stat(fx.badRow); err != nil {
				t.Fatalf("the file on disk was touched: %v", err)
			}
		})
	}
}

func TestDedupeNamedModes_RefuseUnclearCombinations(t *testing.T) {
	for _, p := range []DedupeBookFileRowsParams{
		{WrongFile: true},
		{RemoveRowIDs: []string{"a"}, WrongFileProof: map[string]WrongFileProof{"a": {}}},
		{RemoveRowIDs: []string{"a"}, WrongFile: true, WrongFileProof: map[string]WrongFileProof{"b": {}}},
		{WrongFile: true, ConfirmedDuplicate: true, RemoveRowIDs: []string{"a"}},
		{RestoreFromOp: "op"},
		{RestoreRowIDs: []string{"a"}},
		{RestoreFromOp: "op", RestoreRowIDs: []string{"a"}, RemoveRowIDs: []string{"b"}},
	} {
		if p.checkNamedModes() == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	if err := (DedupeBookFileRowsParams{}).checkNamedModes(); err != nil {
		t.Errorf("plain sweep refused: %v", err)
	}
}

// A confirmed duplicate whose iTunes file is gone may be removed; while the file
// exists the iTunes rule holds (TestRemoveRowIDs_WrongFileAndRestore).
func TestRemoveRowIDs_ConfirmedDuplicateWithNoITunesFile(t *testing.T) {
	fx := newWFFixture(t, 50_500, 50_500, 50_000, 50_000)
	if err := os.Remove(fx.badRow); err != nil {
		t.Fatal(err)
	}
	named := []string{fx.bad}
	log, err := fx.run(t, "op-1", DedupeBookFileRowsParams{Apply: true, RemoveRowIDs: named})
	if err != nil || !cfRowIDs(t, fx.s, fx.book)[fx.bad] {
		t.Fatalf("removed without confirmed_duplicate (err %v):\n%s", err, log)
	}
	log, err = fx.run(t, "op-2", DedupeBookFileRowsParams{Apply: true, RemoveRowIDs: named, ConfirmedDuplicate: true})
	if err != nil {
		t.Fatal(err)
	}
	if ids := cfRowIDs(t, fx.s, fx.book); ids[fx.bad] || !ids[fx.good] {
		t.Fatalf("rows after the removal = %v\n%s", ids, log)
	}
}
