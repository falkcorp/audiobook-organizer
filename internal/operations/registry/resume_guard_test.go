// file: internal/operations/registry/resume_guard_test.go
// guid: 0b6d3f84-a1e7-4c52-9d08-7e25c3b941fa

package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// collidingParams is a stored row the way a security review's probes would have
// left one: two keys that differ only in case. A struct decode takes the later
// (tags only), the checkpoint merge's map round trip sorts them and the other
// one wins.
const collidingParams = `{"book_ids":["b1"],"rename":true,"RENAME":false}`

// An automatic resume has no caller whose permission could be asked and
// re-serializes the params through a map, so a run the installed guard refuses
// is failed: nothing is merged into its params, counted, queued, requeued or
// run, and the row says why.
func TestResume_GuardRefusesAStoredRunItWillNotReplay(t *testing.T) {
	for _, policy := range []struct {
		name   string
		policy registry.ResumePolicy
		// original is where a resumed run's own row ends up: a restart runs it
		// in place, a requeue retires it and runs a replacement.
		original string
	}{
		{"restart", registry.ResumeRestart, "completed"},
		{"requeue", registry.ResumeRequeue, "interrupted_dropped"},
	} {
		t.Run(policy.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const guarded, other = "test.guarded-apply", "test.unguarded"
				store := newFakeStore()
				r := registry.NewWithOptions(store, slog.Default(), 2, registry.Options{WatchdogInterval: 30 * time.Second})

				var ran atomic.Int32
				for _, id := range []string{guarded, other} {
					def := makeValidDef(id)
					def.ResumePolicy = policy.policy
					def.Run = func(_ context.Context, _ json.RawMessage, _ registry.Reporter) error {
						ran.Add(1)
						return nil
					}
					if err := r.RegisterOp(def); err != nil {
						t.Fatal(err)
					}
				}
				var asked atomic.Int32
				r.SetResumeParamsGuard(func(defID string, params []byte) error {
					asked.Add(1)
					if defID == guarded && strings.Contains(string(params), `"RENAME"`) {
						return errors.New("params with case-variant duplicate keys; restart it")
					}
					return nil
				})

				bad := insertOpV2(store, guarded, "test", 1, "running", collidingParams)
				// a checkpoint the resume would have merged into the params
				_ = store.UpsertOpStateV2(database.OpStateV2Row{
					OperationID: bad, StateBlob: []byte(`{"book_ids":["b2"]}`), SchemaVersion: 2, WrittenAt: time.Now(),
				})
				cleanGuarded := insertOpV2(store, guarded, "test", 1, "running", `{"book_ids":["b1"],"rename":false}`)
				clean := insertOpV2(store, other, "test", 1, "running", collidingParams)

				r.Start(t.Context())

				t.Cleanup(func() { shutdownInBubble(r) })

				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) && ran.Load() < 2 {
					time.Sleep(10 * time.Millisecond)
				}
				time.Sleep(100 * time.Millisecond) // a wrongly resumed third run would have started by now
				if got := ran.Load(); got != 2 {
					t.Fatalf("%d runs started, want 2 (the two the guard allows, never the refused one)", got)
				}
				for _, id := range []string{cleanGuarded, clean} {
					if got := store.statusOf(id); got != policy.original && got != "completed" {
						t.Fatalf("an allowed run's row is %s, want %s", got, policy.original)
					}
				}

				row, err := store.GetOperationV2(bad)
				if err != nil || row == nil {
					t.Fatalf("row: %v %v", row, err)
				}
				if row.Status != "failed" {
					t.Fatalf("refused run status = %q, want failed", row.Status)
				}
				if row.ErrorMessage == nil || !strings.Contains(*row.ErrorMessage, "case-variant duplicate keys; restart it") {
					t.Fatalf("refused run carries no reason: %v", row.ErrorMessage)
				}
				if row.Params != collidingParams {
					t.Fatalf("a refused run's params were rewritten: %s", row.Params)
				}
				if row.ResumeCount != 0 {
					t.Fatalf("a refused run was counted as resumed: %d", row.ResumeCount)
				}
				if st, _ := store.GetOpStateV2(bad); st == nil {
					t.Fatal("a refused run's checkpoint was consumed: nothing was merged, so nothing is spent")
				}
				if asked.Load() < 3 {
					t.Fatalf("the guard was asked %d times, want once per resumable run", asked.Load())
				}
			})
		})
	}
}

// With no guard installed an automatic resume is unchanged.
func TestResume_NoGuardResumesAsBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFakeStore()
		r := registry.NewWithOptions(store, slog.Default(), 2, registry.Options{WatchdogInterval: 30 * time.Second})
		def := makeValidDef("test.no-guard")
		def.ResumePolicy = registry.ResumeRestart
		def.Run = func(_ context.Context, _ json.RawMessage, _ registry.Reporter) error { return nil }
		_ = r.RegisterOp(def)
		id := insertOpV2(store, def.ID, "test", 1, "running", collidingParams)
		r.Start(t.Context())
		t.Cleanup(func() { shutdownInBubble(r) })
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && store.statusOf(id) != "completed" {
			time.Sleep(10 * time.Millisecond)
		}
		if got := store.statusOf(id); got != "completed" {
			t.Fatalf("status = %s, want completed", got)
		}
	})
}

// A refused run whose status write fails stays resumable, is still not
// resumed, and is asked again on the next boot.
func TestResume_GuardRefusalSurvivesAFailedStatusWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFakeStore()
		r := registry.NewWithOptions(store, slog.Default(), 2, registry.Options{WatchdogInterval: 30 * time.Second})
		var ran atomic.Int32
		def := makeValidDef("test.guard-write-fail")
		def.ResumePolicy = registry.ResumeRestart
		def.Run = func(_ context.Context, _ json.RawMessage, _ registry.Reporter) error { ran.Add(1); return nil }
		_ = r.RegisterOp(def)
		r.SetResumeParamsGuard(func(string, []byte) error { return errors.New("refused") })
		id := insertOpV2(store, def.ID, "test", 1, "running", collidingParams)
		store.failUpdateStatus(errors.New("store down"))

		r.Start(t.Context())
		t.Cleanup(func() { shutdownInBubble(r) })
		time.Sleep(300 * time.Millisecond)
		if ran.Load() != 0 {
			t.Fatal("a refused run ran because the status write failed")
		}
		if got := store.statusOf(id); got == "completed" || got == "failed" {
			t.Fatalf("status = %s; the write failed so the row should still be resumable", got)
		}
	})
}
