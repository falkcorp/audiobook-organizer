// file: internal/dedup/write_gate_test.go
// version: 1.0.0
// guid: 2f8a6d13-7c49-4e05-9b2e-d1c3a5e70f68
// last-edited: 2026-12-06

package dedup

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// recordingGate records each write it is asked to admit and refuses them all
// when refuse is set (fn is then not called, as the books gate does).
type recordingGate struct {
	mu     sync.Mutex
	calls  []string
	refuse error
}

func (g *recordingGate) Write(_ context.Context, method string, _ WriteSubject, fn func() error) error {
	g.mu.Lock()
	g.calls = append(g.calls, method)
	g.mu.Unlock()
	if g.refuse != nil {
		return g.refuse
	}
	return fn()
}

func (g *recordingGate) methods() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// purgeFixture is a pending scanner-layer pair in one directory with another
// book's audio: PurgeStaleCandidates deletes it (the same-directory rule).
func purgeFixture(t *testing.T) (*Engine, int64) {
	t.Helper()
	eng, store := newRescoreTestEngine(t)
	a := mkBookAt(t, store, "Fracture", "/lib/X/Fracture/a.m4b", nil)
	b := mkBookAt(t, store, "Fracture", "/lib/X/Fracture/b.m4b", nil)
	sim := 0.95
	id, _, err := eng.embedStore.UpsertCandidateNew(database.DedupCandidate{EntityType: "book", EntityAID: a.ID, EntityBID: b.ID, Layer: "embedding", Similarity: &sim})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	return eng, id
}

// Under a gate every engine write goes through it: the purge's canonicalize
// pass and its delete are each one gated write, and the delete lands.
func TestWriteGate_PurgeStaleWritesThroughTheGate(t *testing.T) {
	eng, id := purgeFixture(t)
	g := &recordingGate{}
	deleted, err := eng.PurgeStaleCandidates(WithWriteGate(context.Background(), g))
	if err != nil {
		t.Fatalf("PurgeStaleCandidates: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	got := g.methods()
	for _, want := range []string{WriteCanonicalizeCandidates, WriteDeleteCandidate} {
		if !slices.Contains(got, want) {
			t.Fatalf("gate saw %v, want it to include %s", got, want)
		}
	}
	if candByID(t, eng.embedStore, id) != nil {
		t.Fatal("candidate survived a gated purge that admitted its delete")
	}
}

// A refusing gate (a fenced or Preview run) keeps every write from happening:
// the candidate is still there and nothing was counted as deleted.
func TestWriteGate_ARefusedWriteIsNotMade(t *testing.T) {
	eng, id := purgeFixture(t)
	g := &recordingGate{refuse: errors.New("fenced")}
	deleted, err := eng.PurgeStaleCandidates(WithWriteGate(context.Background(), g))
	if err != nil {
		t.Fatalf("PurgeStaleCandidates: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("deleted = %d under a refusing gate, want 0", deleted)
	}
	if !slices.Contains(g.methods(), WriteDeleteCandidate) {
		t.Fatalf("the delete never reached the gate: %v", g.methods())
	}
	if candByID(t, eng.embedStore, id) == nil {
		t.Fatal("a refused delete removed the candidate")
	}
}

// With no gate on the context (HEAD, the handlers, background work) the engine
// writes directly, as before.
func TestWriteGate_NoGateWritesDirectly(t *testing.T) {
	eng, id := purgeFixture(t)
	if writeGateFrom(context.Background()) != nil {
		t.Fatal("a bare context reports a gate")
	}
	deleted, err := eng.PurgeStaleCandidates(context.Background())
	if err != nil || deleted != 1 {
		t.Fatalf("PurgeStaleCandidates = %d, %v; want 1, nil", deleted, err)
	}
	if candByID(t, eng.embedStore, id) != nil {
		t.Fatal("candidate survived an ungated purge")
	}
}

// WithWriteGate(nil) is the bare context, and WriteMethods names each method
// once.
func TestWriteGate_NilGateAndMethodList(t *testing.T) {
	ctx := context.Background()
	if WithWriteGate(ctx, nil) != ctx {
		t.Fatal("WithWriteGate(nil) wrapped the context")
	}
	m := WriteMethods()
	sorted := slices.Clone(m)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(m) {
		t.Fatalf("WriteMethods repeats a method: %v", m)
	}
}
