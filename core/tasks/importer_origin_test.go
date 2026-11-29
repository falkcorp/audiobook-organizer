// file: core/tasks/importer_origin_test.go
// version: 1.0.0
// guid: 3b7e1c92-6a45-4d08-9f2e-8c0d5a1b7e63
// last-edited: 2026-11-28

package tasks_test

import (
	"testing"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// TestNativeImporter_RefusesAnOrigin: the importer takes a run that names no
// origin and refuses one that does, for every spelling the executor records
// (schedule, outbox, child, service), and stores nothing for the refused run.
func TestNativeImporter_RefusesAnOrigin(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	imp := tasks.NativeImporter(h.ks)
	for i, origin := range []string{"schedule", "outbox", "child:01GOTHAMPARENT", "service:ai:01GOTHAMPOLL", "anything"} {
		id := tasks.RunID("01IMPORTREFUSED" + string(rune('A'+i)))
		r := runOf(id, tasks.StateQueued)
		r.Origin = origin
		b := h.ks.NewIndexedBatch()
		err := imp.Run(ctx, b, r)
		_ = b.Close()
		if err == nil {
			t.Errorf("import of a run with origin %q succeeded", origin)
		}
		if _, gerr := h.native.Runs.Get(ctx, id); gerr == nil {
			t.Errorf("a refused run with origin %q is stored", origin)
		}
	}
	ok := runOf("01IMPORTACCEPTED", tasks.StateQueued)
	b := h.ks.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	if err := imp.Run(ctx, b, ok); err != nil {
		t.Fatalf("import of a run with no origin: %v", err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	if got, err := h.native.Runs.Get(ctx, ok.ID); err != nil || got.Origin != "" {
		t.Fatalf("imported run read back as %+v, %v", got, err)
	}
}

// TestNativeImporter_RefusesAWindowCheckedList: RunRecord.WindowChecked is the
// executor's record of the members a person was checked for at a window's
// start, and a window member's exemption reads it. A HEAD row has none, so an
// imported record that carries one is refused and stores nothing, as an origin is;
// a record without one is imported unchanged.
func TestNativeImporter_RefusesAWindowCheckedList(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	imp := tasks.NativeImporter(h.ks)
	r := runOf("01IMPORTWINDOWCHECKED", tasks.StateQueued)
	r.WindowChecked = []tasks.Kind{"gotham.member"}
	b := h.ks.NewIndexedBatch()
	err := imp.Run(ctx, b, r)
	_ = b.Close()
	if err == nil {
		t.Fatal("import of a run carrying WindowChecked succeeded")
	}
	if _, gerr := h.native.Runs.Get(ctx, r.ID); gerr == nil {
		t.Error("a refused run carrying WindowChecked is stored")
	}
}

// TestNativeImporter_RefusesAChildrenCheckedList: RunRecord.ChildrenChecked is the
// executor's record of the child kinds a person was checked for at a run's
// start, and permitStart skips the module system actor's requirement for exactly
// those kinds. A HEAD row has none, so an imported record that carries one is
// refused and stores nothing, as WindowChecked is; a record without one is
// imported unchanged.
func TestNativeImporter_RefusesAChildrenCheckedList(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	imp := tasks.NativeImporter(h.ks)
	r := runOf("01IMPORTCHILDRENCHECKED", tasks.StateQueued)
	r.ChildrenChecked = []tasks.Kind{"gotham.child"}
	b := h.ks.NewIndexedBatch()
	err := imp.Run(ctx, b, r)
	_ = b.Close()
	if err == nil {
		t.Fatal("import of a run carrying ChildrenChecked succeeded")
	}
	if _, gerr := h.native.Runs.Get(ctx, r.ID); gerr == nil {
		t.Error("a refused run carrying ChildrenChecked is stored")
	}
	ok := runOf("01IMPORTNOCHILDRENCHECKED", tasks.StateQueued)
	b = h.ks.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	if err := imp.Run(ctx, b, ok); err != nil {
		t.Fatalf("import of a run with no ChildrenChecked: %v", err)
	}
}

// TestNativeImporter_RefusesAGrantsDigest: RunRecord.Grants is the executor's
// digest of the permission set a run was started under, compared by the fold rule
// and the idempotency replay. An imported record that carries one could be made to
// match a live principal's, so it is refused and stores nothing, as ChildrenChecked
// is.
func TestNativeImporter_RefusesAGrantsDigest(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	imp := tasks.NativeImporter(h.ks)
	r := runOf("01IMPORTGRANTS", tasks.StateQueued)
	r.Grants = "g1:0123456789abcdef"
	b := h.ks.NewIndexedBatch()
	err := imp.Run(ctx, b, r)
	_ = b.Close()
	if err == nil {
		t.Fatal("import of a run carrying Grants succeeded")
	}
	if _, gerr := h.native.Runs.Get(ctx, r.ID); gerr == nil {
		t.Error("a refused run carrying Grants is stored")
	}
}
