// file: internal/dedup/ann_build.go
// guid: 86980a6a-00d8-445d-bd6c-0297c7814fd0

package dedup

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// annLoad is the vector ANN store's load state as books' derived hnsw and
// chromem indexes see it (F7-09; internal/books/searchindex.Vector).
//
// PostInit keeps HEAD's own load: the snapshot NewServer imported is kept
// when it is populated, and a stale one is reconciled in the background.
// What moves is the hydrate from Pebble that PostInit started when nothing
// was loaded: with byBuild set it starts nothing, and the derived build runs
// it (BuildANN) at the kernel's step (3a) dispatch, once, after HEAD's load.
type annLoad struct {
	// byBuild: the derived build hydrates (DeferHydrateToBuild). Set before
	// PostInit, read by it and by BuildANN.
	byBuild bool
	// deferLoad: the snapshot import runs after PostInit, and its caller
	// calls SettleANNLoad (DeferANNLoad). Set before PostInit.
	deferLoad bool
	// ready: the store is a complete projection of the Pebble rows (the
	// snapshot was trusted, or a reconcile or hydrate ran to the end).
	ready atomic.Bool

	mu sync.Mutex
	// loading is closed when PostInit's background reconcile ends; nil when
	// PostInit started none.
	loading chan struct{}
	// build serialises BuildANN: two builds (hnsw and chromem name the same
	// store, and a person may start one by hand) never hydrate at once.
	build sync.Mutex
}

// begin records that PostInit started its background load and returns the
// channel the goroutine closes when it ends.
func (a *annLoad) begin() chan struct{} {
	ch := make(chan struct{})
	a.mu.Lock()
	a.loading = ch
	a.mu.Unlock()
	return ch
}

func (a *annLoad) inFlight() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loading
}

// DeferHydrateToBuild hands the hydrate from Pebble to the derived-index
// build (BuildANN): PostInit then starts no hydrate of an empty store. Call it
// between the container's Build and PostInit. Safe on a nil engine.
func (de *Engine) DeferHydrateToBuild() {
	if de == nil {
		return
	}
	de.ann.byBuild = true
}

// ANNStore is the vector ANN store PostInit wired, nil when none is active.
func (de *Engine) ANNStore() database.VectorANNStore {
	if de == nil {
		return nil
	}
	return de.chromemStore
}

// ANNReady reports that the vector ANN store is a complete projection of the
// Pebble embedding rows now. It does not block.
func (de *Engine) ANNReady() bool { return de != nil && de.ann.ready.Load() }

// BuildANN is the body of books' derived hnsw or chromem build: it waits for
// PostInit's background load (a stale snapshot's reconcile) to end, then
// hydrates the store from Pebble unless that load left it ready. It never
// hydrates beside PostInit's own work or another BuildANN: a second insert of
// every key into a populated coder/hnsw graph is HNSW-CRASH-2026-06-18.
//
// With no vector store, or in lazy mode (where HEAD never hydrated), there is
// nothing to build.
func (de *Engine) BuildANN(ctx context.Context) error {
	if de == nil || de.chromemStore == nil || dedupChromemLazy() {
		return nil
	}
	if ch := de.ann.inFlight(); ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	de.ann.build.Lock()
	defer de.ann.build.Unlock()
	if de.ann.ready.Load() {
		return nil
	}
	completeness, _ := de.chromemStore.(database.SnapshotCompleteness)
	if n, err := de.chromemStore.CountByType(ctx, "book"); err == nil && n > 0 {
		// A graph that holds vectors but is not ready was left by a hydrate
		// or reconcile that was cut short: rebuild it from empty, never
		// insert over it.
		r, ok := de.chromemStore.(database.SnapshotReconciler)
		if !ok {
			return fmt.Errorf("dedup: the vector ANN store holds %d book vectors that are not a complete projection and cannot be discarded for a rebuild", n)
		}
		r.DiscardForRebuild()
	}
	if completeness != nil {
		completeness.SetComplete(false)
	}
	return de.hydrate(ctx, completeness)
}
