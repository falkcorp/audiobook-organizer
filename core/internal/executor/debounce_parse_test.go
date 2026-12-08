// file: core/internal/executor/debounce_parse_test.go
// version: 0.1.0
// guid: 14697222-018e-4ae0-be70-10085ca1ddf3
// last-edited: 2026-11-28

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
)

// idsShape is a params shape of a kind's own: {"ids":["a","b"]}, the subjects clue(id).
func idsShape(params json.RawMessage) ([]entity.Ref, error) {
	var p struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	out := make([]entity.Ref, len(p.IDs))
	for i, id := range p.IDs {
		out[i] = clue(id)
	}
	return out, nil
}

// TestDebounceParse_AKindReadsItsOwnParamsShape: a Debounce kind with
// Debounce.ParseSubjects has the subjects of an arrival read through it, a
// parse error is a refused start (tasks.ErrDebounceParams) holding nothing, the
// flush's run carries the subjects as tasks.DebounceParams, and an imported waiting
// run of its own shape is moved into the hold. Mutant: the hook is ignored (the
// params are always read as DebounceParams).
func TestDebounceParse_AKindReadsItsOwnParamsShape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		req := newFakeReq()
		req.set("glove", tasks.SubjectReady)
		req.set("scarf", tasks.SubjectReady)
		defs := []tasks.Definition{debounceKind("gotham.clues", time.Second, 5*time.Second, requiring(req, 0), func(c *tasks.Common) {
			c.Debounce.ParseSubjects = idsShape
		})}
		h := newHarness(t, defs, withFlushStart)
		start := func(params string) error {
			_, err := h.x.Start(asAll(), "gotham.clues", tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: json.RawMessage(params)})
			return err
		}
		if err := start(`{"ids":"not a list"}`); !errors.Is(err, tasks.ErrDebounceParams) {
			t.Fatalf("a params shape the hook cannot read: %v, want ErrDebounceParams", err)
		}
		if err := start(`{"ids":[]}`); !errors.Is(err, tasks.ErrDebounceParams) {
			t.Fatalf("a params shape naming no subject: %v, want ErrDebounceParams", err)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 0 {
			t.Fatalf("%d rows after refused starts", len(rows))
		}
		if err := start(`{"ids":["glove"]}`); err != nil {
			t.Fatalf("a start in the kind's own shape: %v", err)
		}
		if rows := h.heldRowsOf("gotham.clues"); len(rows) != 1 || rows[0].Bucket != subjectBucket(clue("glove")) {
			t.Fatalf("rows after the arrival = %+v, want the glove", rows)
		}
		// An imported wait exists only before boot (the cutover writes it
		// offline): seeding it under a live executor lets that executor's
		// dispatcher release and run it before the reboot sees it.
		if err := h.x.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.seedWaiting("gotham.clues", "", `{"ids":["scarf"]}`)
		h = h.reboot(defs, withFlushStart)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		recs, subjects := h.flushedRuns("gotham.clues")
		got := map[string]bool{}
		for i, r := range recs {
			if r.Trigger == tasks.TriggerDebounce {
				for _, id := range subjectIDs(subjects[i]) {
					got[id] = true
				}
			}
		}
		if !got["glove"] || !got["scarf"] {
			t.Fatalf("flushed subjects %v, want the arrival (glove) and the imported wait (scarf)", got)
		}
	})
}

// TestDebounceParse_TheWriteSetHookIsNotTheSubjectReader: Common.Subjects narrows a
// run's write set; it is not how a Debounce kind names the subjects of a start. A
// kind that sets only Common.Subjects holds what its params say as
// tasks.DebounceParams. Mutant: the arrival is read through Common.Subjects.
func TestDebounceParse_TheWriteSetHookIsNotTheSubjectReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		def := debounceKind("gotham.clues", time.Minute, 0, func(c *tasks.Common) {
			c.Subjects = func(json.RawMessage) ([]entity.Ref, error) {
				w := casesRef("gotham.clues")
				return []entity.Ref{tasks.ResID(w.Module, w.Kind, "write-set")}, nil
			}
		})
		h := newHarness(t, []tasks.Definition{def}, withFlushStart)
		h.hold("gotham.clues", "glove")
		rows := h.heldRowsOf("gotham.clues")
		if len(rows) != 1 || rows[0].Bucket != subjectBucket(clue("glove")) {
			t.Fatalf("rows = %+v, want the glove the params name, not the write-set ref", rows)
		}
	})
}
