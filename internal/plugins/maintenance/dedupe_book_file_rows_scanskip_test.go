// file: internal/plugins/maintenance/dedupe_book_file_rows_scanskip_test.go
// guid: d5e1910f-0f86-458a-92de-7976558aed8c

package maintenance

import (
	"path/filepath"
	"strings"
	"testing"
)

func (fx wfFixture) skipped(t *testing.T, path string) bool {
	t.Helper()
	s, err := fx.s.GetScanSkip(path)
	if err != nil {
		t.Fatal(err)
	}
	return s != nil
}

// A removed row's file is off limits to scans until the row is restored.
func TestRemoveRowIDs_ScansSkipTheFile(t *testing.T) {
	fx := newWFFixture(t, 50_500, 50_500, 50_000, 900)
	p := DedupeBookFileRowsParams{RemoveRowIDs: []string{fx.bad}, WrongFile: true}
	if log, err := fx.run(t, "op-1", p); err != nil || fx.skipped(t, fx.badRow) {
		t.Fatalf("preview wrote the skip (err %v):\n%s", err, log)
	}
	p.Apply = true
	if log, err := fx.run(t, "op-2", p); err != nil || !fx.skipped(t, fx.badRow) || fx.skipped(t, fx.goodPath) {
		t.Fatalf("removed file not skipped, or the kept one is (err %v):\n%s", err, log)
	}
	if s, _ := fx.s.GetScanSkip(fx.badRow); s.Size != 900 {
		t.Fatalf("size = %d, want the file's own 900, not the row's", s.Size)
	}
	if log, err := fx.run(t, "op-3", DedupeBookFileRowsParams{Apply: true, RestoreFromOp: "op-2", RestoreRowIDs: []string{fx.bad}}); err != nil {
		t.Fatalf("restore: %v\n%s", err, log)
	}
	if raw, err := fx.s.GetRaw("scan_skip:" + fx.badRow); err != nil || raw != nil {
		t.Fatalf("the skip outlived the restore: %s (err %v)", raw, err)
	}
}

func TestSkipPaths(t *testing.T) {
	fx := newWFFixture(t, 5000, 5000, 5000, 5000)
	loose := filepath.Join(filepath.Dir(fx.goodPath), "loose.m4b")
	cfWrite(t, loose, 40)
	paths := []string{loose, loose, fx.goodPath, filepath.Dir(fx.goodPath), loose + ".gone", "loose.m4b"}

	log, err := fx.run(t, "op-1", DedupeBookFileRowsParams{SkipPaths: paths})
	if err != nil || fx.skipped(t, loose) || !strings.Contains(log, "1 would be skipped in scans") || !strings.Contains(log, "4 left alone") {
		t.Fatalf("preview (err %v):\n%s", err, log)
	}
	log, err = fx.run(t, "op-2", DedupeBookFileRowsParams{Apply: true, SkipPaths: paths})
	if err != nil || !fx.skipped(t, loose) || !strings.Contains(log, "1 skipped in scans") {
		t.Fatalf("apply (err %v):\n%s", err, log)
	}
	if ids := cfRowIDs(t, fx.s, fx.book); len(ids) != 2 {
		t.Fatalf("rows changed: %v", ids)
	}
	if log, err = fx.run(t, "op-3", DedupeBookFileRowsParams{UnskipPaths: []string{loose}}); err != nil || !fx.skipped(t, loose) {
		t.Fatalf("unskip preview (err %v):\n%s", err, log)
	}
	if log, err = fx.run(t, "op-4", DedupeBookFileRowsParams{Apply: true, UnskipPaths: []string{loose}}); err != nil || fx.skipped(t, loose) {
		t.Fatalf("unskip (err %v):\n%s", err, log)
	}

	for name, p := range map[string]DedupeBookFileRowsParams{
		"with a removal": {SkipPaths: []string{loose}, RemoveRowIDs: []string{fx.bad}},
		"on both lists":  {SkipPaths: []string{loose}, UnskipPaths: []string{loose}},
	} {
		if _, err := fx.run(t, "op-5", p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
