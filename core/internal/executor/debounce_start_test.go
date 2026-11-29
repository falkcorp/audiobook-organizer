// file: core/internal/executor/debounce_start_test.go
// version: 0.1.0
// guid: 8c9eda89-beba-4268-bb93-0b6b7e93e767
// last-edited: 2026-11-28

package executor

import (
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/tasks"
)

// What a start of a Debounce kind may be and what it answers (F5-18 Requires/Batchable,
// commit 4): only a Live start is held, and the RunRef it returns names no run, so
// its consumers (rc.Await, the idempotency record) refuse or skip it.

func mustJSON(t testing.TB, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestDebounceStart_OnlyALiveStartIsHeld (design cell 13): a Preview start of a
// Debounce kind, stated or defaulted (rule 2 makes a writer's omitted mode Preview),
// is refused with tasks.ErrDebounceLiveOnly and holds nothing; a Live start is held,
// and so is an omitted mode on a read-only kind (rule 2 makes it Live).
// Mutant: the Preview start is staged like a Live one.
func TestDebounceStart_OnlyALiveStartIsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readOnly := debounceKind("gotham.audit", time.Minute, 0, func(c *tasks.Common) { c.Effects = tasks.ReadOnly() })
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Minute, 0), readOnly}, nil)
		start := func(kind string, mode tasks.ModeRequest) error {
			raw := mustJSON(t, tasks.DebounceParams{Subjects: []entity.Ref{clue("glove")}})
			_, err := h.x.Start(asAll(), tasks.Kind(kind), tasks.StartRequest{Mode: mode, Params: raw})
			return err
		}
		if err := start("gotham.clues", tasks.ModeRequestPreview); !errors.Is(err, tasks.ErrDebounceLiveOnly) {
			t.Fatalf("a Preview start: %v, want ErrDebounceLiveOnly", err)
		}
		if err := start("gotham.clues", 0); !errors.Is(err, tasks.ErrDebounceLiveOnly) {
			t.Fatalf("a start with no mode on a writer (defaults to Preview): %v, want ErrDebounceLiveOnly", err)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows after refused starts", len(rows))
		}
		if err := start("gotham.clues", tasks.ModeRequestLive); err != nil {
			t.Fatalf("a Live start: %v", err)
		}
		if err := start("gotham.audit", 0); err != nil {
			t.Fatalf("a start with no mode on a read-only kind (defaults to Live): %v", err)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 {
			t.Fatalf("%d rows after the Live start, want 1", len(rows))
		}
		if rows := h.heldRowsOf("gotham.audit"); len(rows) != 1 {
			t.Fatalf("%d rows for the read-only kind, want 1", len(rows))
		}
	})
}

// TestDebounceStart_AwaitingAHeldStartIsRefusedByName (cell 24): rc.Enqueue of a
// Debounce kind answers a ref with no run (Debounced), and rc.Await of it is
// refused with tasks.ErrAwaitDebounced, where it would otherwise look for run "".
// Mutant: Await forwards the empty ID.
func TestDebounceStart_AwaitingAHeldStartIsRefusedByName(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type saw struct {
			ref tasks.RunRef
			err error
		}
		got := make(chan saw, 1)
		parent := taskDef("gotham.watchtower", func(rc *tasks.RC, _ noParams) (string, error) {
			ref, err := rc.Enqueue("gotham.clues", tasks.DebounceParams{Subjects: []entity.Ref{clue("glove")}})
			if err != nil {
				return "", err
			}
			_, err = rc.Await(ref)
			got <- saw{ref, err}
			return "", nil
		}, withResume(tasks.ResumeDrop), func(c *tasks.Common) { c.Enqueues = []tasks.Kind{"gotham.clues"} })
		h := newHarness(t, []tasks.Definition{parent, debounceKind("gotham.clues", time.Hour, 0)}, func(o *Options) {
			o.Catalog = catalogWith(t, "gotham:run")
		})
		if _, err := h.x.Start(asAll(), "gotham.watchtower", tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case s := <-got:
			if !s.ref.Debounced || s.ref.ID != "" {
				t.Fatalf("Enqueue of a Debounce kind answered %+v, want a held start with no ID", s.ref)
			}
			if !errors.Is(s.err, tasks.ErrAwaitDebounced) {
				t.Fatalf("Await of a held start: %v, want ErrAwaitDebounced", s.err)
			}
		default:
			t.Fatal("the parent never reached Await")
		}
	})
}

// TestDebounceStart_AnIdempotencyKeyRecordsNothing (cell 24): a start of a Debounce
// kind with an Idempotency-Key records no idem row (it would name an empty run, and a
// replay would hand that out); the arrival is idempotent anyway, as a repeat merges
// into the same hold. Mutant: the key is recorded with the empty run.
func TestDebounceStart_AnIdempotencyKeyRecordsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{debounceKind("gotham.clues", time.Hour, 0)}, nil)
		for range 2 {
			raw := mustJSON(t, tasks.DebounceParams{Subjects: []entity.Ref{clue("glove")}})
			ref, err := h.x.Start(asAll(), "gotham.clues", tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: raw, IdempotencyKey: "robin-clue-0001"})
			if err != nil || !ref.Debounced || ref.Existing {
				t.Fatalf("a keyed start: ref %+v err %v, want a held start that is not a replay", ref, err)
			}
		}
		for kv, err := range h.e.idem.Scan(t.Context(), taskstore.IdemPrefix("gotham.clues"), nil, 10) {
			t.Fatalf("an idem row %q was recorded for a Debounce start (err %v)", kv.Key, err)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 {
			t.Fatalf("%d rows after the same subject twice, want 1", len(rows))
		}
	})
}
