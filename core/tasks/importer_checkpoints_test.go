// file: core/tasks/importer_checkpoints_test.go
// guid: 8b4f1c2e-6d3a-4e9b-a7f0-5c2d1e8b9a63

package tasks_test

import (
	"context"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// TestCheckpointRowImporter: CheckpointRuns finds exactly the runs holding a
// checkpoint under the prefix (a run whose only checkpoints sort before or
// after the prefix is not one), ImportedCheckpoints reads them in name
// order, and a conversion batch (rows through RunData, DeleteCheckpoint)
// leaves rows the subject index files once rebuilt.
func TestCheckpointRowImporter(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	runs := h.native.Runs
	imp := runs.(interface{ Importer() tasks.Importer }).Importer()
	conv, ok := imp.(tasks.CheckpointRowImporter)
	if !ok {
		t.Fatal("the native importer is not a CheckpointRowImporter")
	}
	commit := func(stage func(b *storage.Batch) error) {
		t.Helper()
		b := runs.(interface{ NewBatch() *storage.Batch }).NewBatch()
		defer func() { _ = b.Close() }()
		if err := stage(b); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(ctx, storage.Sync); err != nil {
			t.Fatal(err)
		}
	}
	const prefix = "head-v1-result:"
	seed := map[tasks.RunID]map[string][]byte{
		"01A": {prefix + "joker": []byte(`"j"`), prefix + "bane": []byte(`"b"`), "core.rc": []byte(`1`)},
		"01B": {"core.rc": []byte(`1`), "v1": []byte(`2`)},                     // around the prefix, not under it
		"01C": {"head-v1-summary": []byte(`3`), "head-v1-resulT": []byte(`4`)}, // near misses
		"01D": {prefix + "riddler": []byte(`"r"`)},
	}
	for _, id := range []tasks.RunID{"01A", "01B", "01C", "01D"} {
		commit(func(b *storage.Batch) error {
			if err := imp.Run(ctx, b, runOf(id, tasks.StateSucceeded)); err != nil {
				return err
			}
			return imp.RunData(ctx, b, id, tasks.RunData{Checkpoints: seed[id]})
		})
	}
	got, err := conv.CheckpointRuns(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if want := []tasks.RunID{"01A", "01D"}; !slices.Equal(got, want) {
		t.Fatalf("CheckpointRuns = %v, want %v", got, want)
	}
	var names []string
	for cp, err := range conv.ImportedCheckpoints(ctx, "01A", prefix) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, cp.Name+"="+string(cp.Data))
	}
	if want := []string{prefix + `bane="b"`, prefix + `joker="j"`}; !slices.Equal(names, want) {
		t.Fatalf("ImportedCheckpoints = %v, want %v", names, want)
	}

	for _, id := range got {
		commit(func(b *storage.Batch) error {
			var rows []tasks.Row
			for cp, err := range conv.ImportedCheckpoints(ctx, id, prefix) {
				if err != nil {
					return err
				}
				book := cp.Name[len(prefix):]
				if seen, err := conv.ImportedRow(ctx, b, id, book); err != nil || seen {
					t.Fatalf("ImportedRow(%s, %s) before the import = %v, %v", id, book, seen, err)
				}
				rows = append(rows, tasks.Row{ID: book, Subjects: []entity.Ref{gotham(book)}, Data: cp.Data})
				if err := conv.DeleteCheckpoint(ctx, b, id, cp.Name); err != nil {
					return err
				}
			}
			return imp.RunData(ctx, b, id, tasks.RunData{Rows: rows})
		})
	}
	if left, err := conv.CheckpointRuns(ctx, prefix); err != nil || len(left) != 0 {
		t.Fatalf("CheckpointRuns after the conversion = %v, %v; want none", left, err)
	}
	commit(func(b *storage.Batch) error {
		if v, ok, err := conv.ImportedCheckpoint(ctx, b, "01A", "core.rc"); err != nil || !ok || string(v) != "1" {
			t.Fatalf("a checkpoint outside the prefix = %q, %v, %v; want kept", v, ok, err)
		}
		if seen, err := conv.ImportedRow(ctx, b, "01A", "joker"); err != nil || !seen {
			t.Fatalf("ImportedRow after the import = %v, %v", seen, err)
		}
		return nil
	})
	if err := conv.RebuildSubjectIndex(ctx); err != nil {
		t.Fatal(err)
	}
	idx := runs.(tasks.SubjectIndex)
	var rows []string
	for rr, err := range idx.RowsBySubject(ctx, tasks.SubjectRowQuery{Subject: entity.Ref{Module: "gotham", Kind: "villains"}}, nil) {
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, string(rr.Run)+"/"+rr.Row.ID+"="+string(rr.Row.Data))
	}
	slices.Sort(rows)
	if want := []string{`01A/bane="b"`, `01A/joker="j"`, `01D/riddler="r"`}; !slices.Equal(rows, want) {
		t.Fatalf("rows by subject = %v, want %v", rows, want)
	}
	_ = context.Background
}
