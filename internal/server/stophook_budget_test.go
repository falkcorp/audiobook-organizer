// file: internal/server/stophook_budget_test.go
// guid: 877b968e-c9c6-4cac-b2e9-06bc892394d0

package server

import (
	"context"
	"errors"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// wedgedStopper is a service whose Stop ignores its context and
// blocks until the test lets it go, the way the activity Writer's or the
// search index's Stop would on a stuck disk.
type wedgedStopper struct{ release chan struct{} }

func (w wedgedStopper) Stop(context.Context) error {
	<-w.release
	return nil
}

// TestStopHook_WedgedStepsStayWithinTheBudget (R1-15 review m2): a stop step
// whose API takes no deadline (the file I/O pool, the services' Stops,
// the background tasks) cannot hold StopHook past the kernel's shutdown
// budget. Each case wedges one step on a channel the test closes only in
// Cleanup. StopHook must return by the deadline (plus scheduling slack) and
// close Stopped, where it used to wait for the step however long it took.
func TestStopHook_WedgedStepsStayWithinTheBudget(t *testing.T) {
	const budget = 400 * time.Millisecond
	cases := []struct {
		name  string
		wedge func(t *testing.T, s *Server, release chan struct{})
	}{
		{"file I/O pool", func(t *testing.T, s *Server, release chan struct{}) {
			p := NewFileIOPool(1)
			started := make(chan struct{})
			p.SubmitTyped("arkham-transfer", "hold", metafetch.Unattended, func() {
				close(started)
				<-release
			})
			<-started
			s.fileIOPool = p
		}},
		{"services", func(t *testing.T, s *Server, release chan struct{}) {
			s.services = &serviceLifecycle{steps: []serviceStep{{name: "wedged", stop: wedgedStopper{release: release}.Stop}}}
		}},
		{"background tasks", func(t *testing.T, s *Server, release chan struct{}) {
			s.life.backgroundWG.Go(func() { <-release })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{stopped: make(chan struct{})}
			release := make(chan struct{})
			tc.wedge(t, s, release)
			t.Cleanup(func() { close(release) })

			ctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()
			start := time.Now()
			if err := s.StopHook(ctx); err != nil {
				t.Fatalf("StopHook: %v", err)
			}
			if took := time.Since(start); took > budget+time.Second {
				t.Errorf("StopHook took %s with the %s step wedged; the budget was %s", took, tc.name, budget)
			}
			select {
			case <-s.Stopped():
			default:
				t.Error("StopHook returned without closing Stopped")
			}
		})
	}
}

// TestStopWithin_ReportsWhetherTheStepFinished pins the helper's contract: a
// step that returns in time is reported finished, and one still running at
// its share of the budget is reported unfinished as soon as the share ends.
func TestStopWithin_ReportsWhetherTheStepFinished(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if !stopWithin(ctx, time.Second, 0, "quick", func() {}) {
		t.Error("a step that returned at once was reported unfinished")
	}

	release := make(chan struct{})
	defer close(release)
	short, cancelShort := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelShort()
	start := time.Now()
	if stopWithin(short, time.Minute, 200*time.Millisecond, "wedged", func() { <-release }) {
		t.Error("a wedged step was reported finished")
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Errorf("stopWithin waited %s; its share was the 300ms budget less a 200ms reserve", took)
	}
}

// failingStopper is a service whose Stop fails at once.
type failingStopper struct{}

func (failingStopper) Stop(context.Context) error { return errors.New("simulated stop failure") }

// stopHookCleanStopServer is a minimal Server whose vector ANN store is a
// complete HNSW store with one book, persisting to a temp directory. add, when
// non-nil, is the one service its stop stops.
func stopHookCleanStopServer(t *testing.T, add *serviceStep) (*Server, *database.HNSWEmbeddingStore) {
	t.Helper()
	store := database.NewHNSWEmbeddingStore(4)
	if err := store.Upsert(context.Background(), "book", "the-long-halloween", []float32{1, 0, 0, 0}, nil); err != nil {
		t.Fatal(err)
	}
	store.SetComplete(true)
	bindFreshTruth(t, store)
	s := &Server{stopped: make(chan struct{}), hnswPersistDir: t.TempDir(), vectorANN: store}
	if add != nil {
		s.services = &serviceLifecycle{steps: []serviceStep{*add}}
	}
	return s, store
}

// TestStopHook_WritesTheCleanStopMarkerLast (R1-15 follow-up review, MAJOR-2
// and MINOR-2): StopHook itself, with every step finished, leaves the marker
// (M7), and leaves it after the stop-time export: the graph changed after
// the periodic snapshot, so a marker taken before that export would be
// refused (M16).
func TestStopHook_WritesTheCleanStopMarkerLast(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "graph unchanged since the periodic snapshot", true: "graph changed since the periodic snapshot"}[changed], func(t *testing.T) {
			s, store := stopHookCleanStopServer(t, nil)
			s.exportHNSWSnapshot("periodic")
			if changed {
				if err := store.Upsert(context.Background(), "book", "dark-victory", []float32{0, 1, 0, 0}, nil); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := s.StopHook(ctx); err != nil {
				t.Fatalf("StopHook: %v", err)
			}
			if !cleanStopMarkerExists(t, s.hnswPersistDir) {
				t.Error("a stop whose every step finished, with a snapshot of the graph on disk, must leave the marker")
			}
		})
	}
}

// TestStopHook_NoCleanStopMarkerAfterAnAbandonedStep (MAJOR-2): a stop step
// left running at its share of the budget, or failed, may leave a writer
// running, so the marker is not written although the snapshot on disk is the
// graph. Each case abandons one step; the budget leaves every other step a
// positive share, so only that step can stop the marker.
func TestStopHook_NoCleanStopMarkerAfterAnAbandonedStep(t *testing.T) {
	const budget = 6 * time.Second
	cases := []struct {
		name string
		add  func(release chan struct{}) *serviceStep
		set  func(t *testing.T, s *Server, release chan struct{})
	}{
		{name: "background goroutines", set: func(t *testing.T, s *Server, release chan struct{}) {
			s.bgWG.Go("arkham-backfill", func() { <-release })
		}},
		{name: "file I/O pool", set: func(t *testing.T, s *Server, release chan struct{}) {
			p := NewFileIOPool(1)
			started := make(chan struct{})
			p.SubmitTyped("arkham-transfer", "hold", metafetch.Unattended, func() {
				close(started)
				<-release
			})
			<-started
			s.fileIOPool = p
		}},
		{name: "service left running", add: func(release chan struct{}) *serviceStep {
			return &serviceStep{name: "wedged", stop: wedgedStopper{release: release}.Stop}
		}},
		{name: "service stop failed", add: func(chan struct{}) *serviceStep {
			return &serviceStep{name: "failing", stop: failingStopper{}.Stop}
		}},
		{name: "background tasks", set: func(t *testing.T, s *Server, release chan struct{}) {
			s.life.backgroundWG.Go(func() { <-release })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			var add *serviceStep
			if tc.add != nil {
				add = tc.add(release)
			}
			s, _ := stopHookCleanStopServer(t, add)
			s.exportHNSWSnapshot("periodic")
			if tc.set != nil {
				tc.set(t, s, release)
			}
			t.Cleanup(func() { close(release) })

			ctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()
			if err := s.StopHook(ctx); err != nil {
				t.Fatalf("StopHook: %v", err)
			}
			if cleanStopMarkerExists(t, s.hnswPersistDir) {
				t.Errorf("the %s step did not finish, and the stop still left the clean-stop marker", tc.name)
			}
		})
	}
}
