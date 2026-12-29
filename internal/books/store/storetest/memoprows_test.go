// file: internal/books/store/storetest/memoprows_test.go
// guid: aed47c42-ea13-41db-a55f-21821dbb3d0c

package storetest

import (
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TestMemOpRows: a replace is exact (the namespace holds the new rows and
// nothing of the old), scoped to its operation, read back in id order, and a
// missing row id answers nil.
func TestMemOpRows(t *testing.T) {
	s := NewMemOpRows()
	rows := func(n int, tag string) func(int) (database.OpRow, error) {
		return func(i int) (database.OpRow, error) {
			id := fmt.Sprintf("r%03d", n-1-i) // handed over out of order on purpose
			return database.OpRow{ID: id, Index: []byte("ix" + tag + id), Data: []byte("d" + tag + id)}, nil
		}
	}
	dump := func(op string) string {
		var out string
		if err := s.ScanOpRowIndex(op, func(id string, ix []byte) error {
			out += id + "=" + string(ix) + ";"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetOpRows(op, []string{"r000", "nope", "r002"})
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s|%q", out, got)
	}
	for _, r := range []struct {
		op, tag string
		n       int
	}{{"op-a", "1", 4}, {"op-b", "b", 2}, {"op-a", "2", 3}} {
		if err := s.ReplaceOpRowsPrefix(r.op, "r", r.n, rows(r.n, r.tag)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := dump("op-a"), `r000=ix2r000;r001=ix2r001;r002=ix2r002;|["d2r000" "" "d2r002"]`; got != want {
		t.Errorf("op-a: got %s, want %s", got, want)
	}
	if got, want := dump("op-b"), `r000=ixbr000;r001=ixbr001;|["dbr000" "" ""]`; got != want {
		t.Errorf("op-b: got %s, want %s", got, want)
	}
	if err := s.ReplaceOpRowsPrefix("op-b", "r", 0, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := dump("op-b"), `|["" "" ""]`; got != want {
		t.Errorf("op-b after clearing: got %s, want %s", got, want)
	}
	if err := s.ReplaceOpRowsPrefix("", "r", 0, nil); err == nil {
		t.Error("empty operation id accepted")
	}
	if err := s.ReplaceOpRowsPrefix("op-a", "", 0, nil); err == nil {
		t.Error("an empty row prefix (every namespace) accepted")
	}
}

// ReplaceOpRowsPrefix replaces only the rows whose id begins with the prefix:
// the operation's other rows (another kind of row under the same operation id,
// such as a plan's rows beside a result's class lists) and other operations'
// rows survive, and a row outside the prefix is refused.
func TestMemOpRows_ReplaceOpRowsPrefixLeavesOtherRowsAlone(t *testing.T) {
	s := NewMemOpRows()
	set := func(ids ...string) func(int) (database.OpRow, error) {
		return func(i int) (database.OpRow, error) {
			return database.OpRow{ID: ids[i], Index: []byte("ix-" + ids[i]), Data: []byte("d-" + ids[i])}, nil
		}
	}
	list := func(op string) []string {
		var out []string
		if err := s.ScanOpRowIndex(op, func(id string, _ []byte) error { out = append(out, id); return nil }); err != nil {
			t.Fatal(err)
		}
		return out
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.ReplaceOpRowsPrefix("op-a", "plan/", 2, set("plan/1", "plan/2")))
	must(s.ReplaceOpRowsPrefix("op-b", "lists/", 1, set("lists/x/000000")))
	must(s.ReplaceOpRowsPrefix("op-a", "lists/", 2, set("lists/x/000000", "lists/x/000001")))
	must(s.ReplaceOpRowsPrefix("op-a", "lists/", 1, set("lists/y/000000")))
	if got, want := fmt.Sprint(list("op-a")), "[lists/y/000000 plan/1 plan/2]"; got != want {
		t.Fatalf("op-a rows %s, want %s (the plan rows must survive, the first lists must go)", got, want)
	}
	if got, want := fmt.Sprint(list("op-b")), "[lists/x/000000]"; got != want {
		t.Fatalf("op-b rows %s, want %s", got, want)
	}
	if err := s.ReplaceOpRowsPrefix("op-a", "lists/", 1, set("plan/3")); err == nil {
		t.Fatalf("a row outside the replaced prefix was accepted")
	}
	must(s.ReplaceOpRowsPrefix("op-a", "lists/", 0, nil))
	if got, want := fmt.Sprint(list("op-a")), "[plan/1 plan/2]"; got != want {
		t.Fatalf("op-a rows after clearing the prefix %s, want %s", got, want)
	}
}
