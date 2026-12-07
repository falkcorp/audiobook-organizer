// file: internal/operations/registry/resume_queued_test.go
// version: 1.0.0
// guid: 7d1e3c5a-2b84-4f69-9e0a-5c3b8d71f246
// last-edited: 2026-12-07

package registry_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// A row still queued at boot never started, so a restart interrupted nothing:
// whatever the def's ResumePolicy, the row stays queued, keeps its ID, runs,
// and the restart does not count toward the infinite-restart guard. Prod
// force-dropped a queued dedupe-book-file-rows run on 2026-12-06
// (resume_count=3, high_water_progress=0) only because the service restarted
// three times while it waited.
func TestResume_QueuedRowSurvivesRestartsWhateverItsPolicy(t *testing.T) {
	for name, pol := range map[string]registry.ResumePolicy{
		"restart": registry.ResumeRestart, "requeue": registry.ResumeRequeue,
		"drop": registry.ResumeDrop, "ask": registry.ResumeAsk,
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			id := "test.queued-" + name
			ran := make(chan struct{}, 1)
			def := makeValidDef(id)
			def.ResumePolicy = pol
			def.Writes = []registry.Resource{registry.ResBooks}
			def.Run = func(context.Context, json.RawMessage, registry.Reporter) error {
				select {
				case ran <- struct{}{}:
				default:
				}
				return nil
			}

			opID := insertQueuedOp(store, id, def.Plugin, 1)

			// Three boots in which the row never starts: a write-set hold on its
			// Writes keeps the dispatcher deferring it (it stays queued) until
			// the registry is shut down.
			for range 3 {
				r := newRoundtripRegistry(store, 1)
				if err := r.RegisterOp(def); err != nil {
					t.Fatalf("register: %v", err)
				}
				release, err := r.HoldWriteSet("test-hold", "keep it queued", def.Writes)
				if err != nil {
					t.Fatalf("hold: %v", err)
				}
				r.Start(t.Context())
				time.Sleep(50 * time.Millisecond)
				if err := r.Shutdown(context.Background()); err != nil {
					t.Fatalf("shutdown: %v", err)
				}
				release()
				if got := store.statusOf(opID); got != "queued" {
					t.Fatalf("status=%q after a restart that found it queued, want queued", got)
				}
			}

			r := newRoundtripRegistry(store, 1)
			if err := r.RegisterOp(def); err != nil {
				t.Fatalf("register: %v", err)
			}
			r.Start(t.Context())
			defer func() { _ = r.Shutdown(context.Background()) }()
			select {
			case <-ran:
			case <-time.After(5 * time.Second):
				t.Fatalf("queued %s op never ran after 4 restarts; status=%q", name, store.statusOf(opID))
			}
			row, err := store.GetOperationV2(opID)
			if err != nil || row == nil {
				t.Fatalf("row gone: %v", err)
			}
			if row.ResumeCount != 0 {
				t.Errorf("resume_count=%d, want 0: restarts of a never-started op must not count", row.ResumeCount)
			}
		})
	}
}
