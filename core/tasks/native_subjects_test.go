// file: core/tasks/native_subjects_test.go
// guid: 0c7e2a9d-4b61-4f3a-8e15-93d6b2f8a417

package tasks_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/tasks"
)

// subjectKeys counts the keys of the rows-by-subject index and its reverse.
func subjectKeys(t *testing.T, ks storage.Keyspace) (fwd, rev int) {
	t.Helper()
	count := func(p []byte) int {
		n := 0
		for _, err := range ks.Scan(t.Context(), storage.ScanOptions{Start: p, End: keys.PrefixEnd(p), KeysOnly: true}) {
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
		return n
	}
	return count(taskstore.SubjFamilyPrefix()), count(taskstore.SubjRowFamilyPrefix())
}

// TestNativeStores_SubjectIndexKeysFollowRows: every row write files its
// subjects, and replacing, deleting or pruning leaves no index key behind.
func TestNativeStores_SubjectIndexKeysFollowRows(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	runs := h.native.Runs
	put := runs.(tasks.RowPutter)
	idx := runs.(tasks.SubjectIndex)
	commit := func(stage func(b *storage.Batch) error) {
		t.Helper()
		if err := storage.RetryOnConflict(ctx, 4, func(ctx context.Context) (err error) {
			b := runs.(interface{ NewBatch() *storage.Batch }).NewBatch()
			defer func() { _ = b.Close() }()
			if err := stage(b); err != nil {
				return err
			}
			return b.Commit(ctx, storage.Sync)
		}); err != nil {
			t.Fatal(err)
		}
	}
	live := runOf("01LIVE", tasks.StateRunning)
	commit(func(b *storage.Batch) error { return runs.Insert(ctx, b, live) })
	commit(func(b *storage.Batch) error {
		return put.PutRow(ctx, b, live.ID, tasks.Row{ID: "a", Subjects: []entity.Ref{gotham("joker"), gotham("bane")}})
	})
	if fwd, rev := subjectKeys(t, h.ks); fwd != 2 || rev != 2 {
		t.Fatalf("after one row with two subjects: %d entries, %d reverses; want 2, 2", fwd, rev)
	}
	commit(func(b *storage.Batch) error {
		return put.PutRow(ctx, b, live.ID, tasks.Row{ID: "a", Subjects: []entity.Ref{gotham("joker")}})
	})
	if fwd, rev := subjectKeys(t, h.ks); fwd != 1 || rev != 1 {
		t.Fatalf("after the row dropped bane: %d, %d; want 1, 1", fwd, rev)
	}
	if err := runs.ReplaceRows(ctx, live.ID, "p:", 3, func(i int) (tasks.Row, error) {
		return tasks.Row{ID: fmt.Sprintf("p:%d", i), Subjects: []entity.Ref{gotham("riddler")}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runs.ReplaceRows(ctx, live.ID, "p:", 1, func(int) (tasks.Row, error) {
		return tasks.Row{ID: "p:9", Subjects: []entity.Ref{gotham("riddler")}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if fwd, rev := subjectKeys(t, h.ks); fwd != 2 || rev != 2 {
		t.Fatalf("after replacing p: with one row: %d, %d; want 2, 2", fwd, rev)
	}

	// An imported run's rows are filed too.
	imp := runs.(interface{ Importer() tasks.Importer }).Importer()
	imported := runOf("01IMPORTED", tasks.StateSucceeded)
	commit(func(b *storage.Batch) error {
		if err := imp.Run(ctx, b, imported); err != nil {
			return err
		}
		return imp.RunData(ctx, b, imported.ID, tasks.RunData{Rows: []tasks.Row{{ID: "x", Subjects: []entity.Ref{gotham("joker")}}}})
	})
	if fwd, rev := subjectKeys(t, h.ks); fwd != 3 || rev != 3 {
		t.Fatalf("after an import: %d, %d; want 3, 3", fwd, rev)
	}

	// A rebuild files the same entries again, and the reader sees them.
	if err := idx.RebuildSubjectIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if fwd, rev := subjectKeys(t, h.ks); fwd != 3 || rev != 3 {
		t.Fatalf("after a rebuild: %d, %d; want 3, 3", fwd, rev)
	}
	var got []string
	for rr, err := range idx.RowsBySubject(ctx, tasks.SubjectRowQuery{Subject: gotham("joker")}, nil) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(rr.Run)+"/"+rr.Row.ID)
	}
	if len(got) != 2 {
		t.Errorf("joker rows = %v, want one of each run", got)
	}

	// Prune takes the imported run's entries, Delete the live run's.
	if n, err := runs.Prune(ctx, imported.Finished.Add(time.Minute), 10); err != nil || n != 1 {
		t.Fatalf("Prune = %d, %v", n, err)
	}
	done := live
	done.State, done.Finished = tasks.StateSucceeded, live.Created.Add(time.Minute)
	commit(func(b *storage.Batch) error {
		return runs.Transition(ctx, b, live.ID, tasks.Expect{State: live.State, Attempt: live.Attempt, FenceEpoch: live.FenceEpoch}, done)
	})
	commit(func(b *storage.Batch) error { return runs.Delete(ctx, b, live.ID) })
	if fwd, rev := subjectKeys(t, h.ks); fwd != 0 || rev != 0 {
		t.Fatalf("after Prune and Delete: %d entries, %d reverses left", fwd, rev)
	}
}

// BenchmarkRowsBySubjectLatest: the newest row per book for 10,000 books
// filed by 20 imported runs (run i holds every (i+1)-th book), read through
// the index (Latest) and the way the books scan reads it (every row of every
// run, decoded).
func BenchmarkRowsBySubjectLatest(b *testing.B) {
	const books, runCount = 10000, 20
	h := benchHarness(b)
	ctx := b.Context()
	runs := h.native.Runs
	imp := runs.(interface{ Importer() tasks.Importer }).Importer()
	data := []byte(`{"status":"matched","result_json":"` + strings.Repeat("x", 2000) + `"}`)
	var ids []tasks.RunID
	for i := range runCount {
		r := runOf(tasks.RunID(fmt.Sprintf("01RUN%04d", i)), tasks.StateSucceeded)
		r.Created = r.Created.Add(time.Duration(i) * time.Minute)
		r.Finished = r.Created.Add(time.Hour)
		ids = append(ids, r.ID)
		var rows []tasks.Row
		for n := 0; n < books; n += i + 1 {
			id := fmt.Sprintf("book-%05d", n)
			rows = append(rows, tasks.Row{ID: id, Subjects: []entity.Ref{{Module: "books", Kind: "books", ID: id}}, Data: data})
		}
		bt := runs.(interface{ NewBatch() *storage.Batch }).NewBatch()
		if err := imp.Run(ctx, bt, r); err != nil {
			b.Fatal(err)
		}
		if err := imp.RunData(ctx, bt, r.ID, tasks.RunData{Rows: rows}); err != nil {
			b.Fatal(err)
		}
		if err := bt.Commit(ctx, storage.Sync); err != nil {
			b.Fatal(err)
		}
		_ = bt.Close()
	}
	idx := runs.(tasks.SubjectIndex)
	if err := idx.RebuildSubjectIndex(ctx); err != nil {
		b.Fatal(err)
	}
	b.Run("index", func(b *testing.B) {
		q := tasks.SubjectRowQuery{Subject: entity.Ref{Module: "books", Kind: "books"}, Latest: true}
		for b.Loop() {
			n := 0
			for _, err := range idx.RowsBySubject(ctx, q, nil) {
				if err != nil {
					b.Fatal(err)
				}
				n++
			}
			if n != books {
				b.Fatalf("%d books", n)
			}
		}
	})
	b.Run("scan", func(b *testing.B) {
		for b.Loop() {
			latest := map[string]struct{}{}
			for _, id := range ids {
				for row, err := range runs.Rows(ctx, id) {
					if err != nil {
						b.Fatal(err)
					}
					var v map[string]any
					if err := json.Unmarshal(row.Data, &v); err != nil {
						b.Fatal(err)
					}
					latest[row.ID] = struct{}{}
				}
			}
			if len(latest) != books {
				b.Fatalf("%d books", len(latest))
			}
		}
	})
}

// benchHarness is newHarness for a benchmark, on an in-memory file system.
func benchHarness(b *testing.B) *harness {
	b.Helper()
	return bootHarness(b, vfs.NewCrashableMem(), filepath.Join(b.TempDir(), "main.pebble"))
}
