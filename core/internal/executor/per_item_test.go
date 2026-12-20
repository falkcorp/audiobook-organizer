// file: core/internal/executor/per_item_test.go
// guid: 7e2866f4-13ec-4712-b737-baed118632c8

package executor

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
)

// perItem declares the kind's gotham/cases write as per item.
func perItem(c *tasks.Common) {
	c.Effects = tasks.Writes(tasks.Res("gotham", "cases")).PerItem(tasks.Res("gotham", "cases"))
}

func caseRef(id string) entity.Ref { return tasks.ResID("gotham", "cases", id) }

// lockThenBlock locks the case named in params (none for ""), signals
// locked, then waits for its context.
func lockThenBlock(locked chan<- tasks.RunID) func(rc *tasks.RC, p noParams) (string, error) {
	return func(rc *tasks.RC, p noParams) (string, error) {
		if p.Case != "" {
			release, err := rc.LockRefs(caseRef(p.Case))
			if err != nil {
				return "", err
			}
			defer release()
		}
		locked <- rc.RunID()
		<-rc.Context().Done()
		return "", context.Cause(rc.Context())
	}
}

// TestPerItem_RunsBesideIDSubjects: a per-item kind-wide run and a run whose
// subjects are IDs of the same kind dispatch together; a per-item run is still
// exclusive with a plain kind-wide run; two per-item runs share the kind.
func TestPerItem_RunsBesideIDSubjects(t *testing.T) {
	subjects := func(c *tasks.Common) { c.Subjects = caseSubjects("gotham") }
	cells := []struct {
		name       string
		kind       string
		contender  string
		concurrent bool
	}{
		{name: "ID subject", kind: "gotham.forgery", contender: "ace", concurrent: true},
		{name: "kind-wide subject", kind: "gotham.forgery", contender: "*"},
		{name: "another per-item run", kind: "gotham.patrol", concurrent: true},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locked := make(chan tasks.RunID, 1)
				h := newHarness(t, []tasks.Definition{
					taskDef("gotham.sweep", lockThenBlock(locked), perItem),
					taskDef("gotham.patrol", okBody, perItem),
					taskDef("gotham.forgery", okBody, subjects),
				}, synctestConfig)
				sweep := h.start("gotham.sweep", tasks.StartRequest{})
				<-locked
				other := h.start(c.kind, tasks.StartRequest{Params: mustParams(t, c.contender)})
				if c.concurrent {
					h.waitState(other, tasks.StateSucceeded)
					if r := h.get(sweep); r.State != tasks.StateRunning {
						t.Fatalf("sweep is %s, want still running", r.State)
					}
					return
				}
				h.stays(other, tasks.StateQueued, 5*time.Second)
				if v := h.viewOf(other); v.Deferred != deferWriteSet {
					t.Errorf("deferred %q, want %q", v.Deferred, deferWriteSet)
				}
				if err := h.x.Cancel(context.Background(), sweep); err != nil {
					t.Fatal(err)
				}
				h.waitState(other, tasks.StateSucceeded)
			})
		})
	}
}

// TestPerItem_SubjectClaimDefersOnItemLock: a queued run whose ID subject an
// item of a per-item run holds is deferred reflock, never claimed into a wait;
// a run on another ID goes ahead; the first is claimed once the lock is gone.
func TestPerItem_SubjectClaimDefersOnItemLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		locked := make(chan tasks.RunID, 1)
		h := newHarness(t, []tasks.Definition{
			taskDef("gotham.sweep", lockThenBlock(locked), perItem),
			taskDef("gotham.forgery", okBody, func(c *tasks.Common) { c.Subjects = caseSubjects("gotham") }),
		}, synctestConfig)
		sweep := h.start("gotham.sweep", tasks.StartRequest{Params: mustParams(t, "ace")})
		<-locked
		held := h.start("gotham.forgery", tasks.StartRequest{Params: mustParams(t, "ace")})
		free := h.start("gotham.forgery", tasks.StartRequest{Params: mustParams(t, "bane")})
		h.waitState(free, tasks.StateSucceeded)
		h.stays(held, tasks.StateQueued, 5*time.Second)
		if v := h.viewOf(held); v.Deferred != deferRefLock {
			t.Errorf("deferred %q, want %q", v.Deferred, deferRefLock)
		}
		if err := h.x.Cancel(context.Background(), sweep); err != nil {
			t.Fatal(err)
		}
		h.waitState(held, tasks.StateSucceeded)
	})
}

// TestPerItem_ItemWaitsOnHeldSubject: a run holds its ID subject for its whole
// life; a per-item run's lock on that ID waits until the run ends.
func TestPerItem_ItemWaitsOnHeldSubject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan tasks.RunID, 1)
		locked := make(chan tasks.RunID, 1)
		h := newHarness(t, []tasks.Definition{
			taskDef("gotham.evidence", blockUntilCtx(started), func(c *tasks.Common) { c.Subjects = caseSubjects("gotham") }),
			taskDef("gotham.sweep", lockThenBlock(locked), perItem),
		}, synctestConfig)
		holder := h.start("gotham.evidence", tasks.StartRequest{Params: mustParams(t, "ace")})
		<-started
		sweep := h.start("gotham.sweep", tasks.StartRequest{Params: mustParams(t, "ace")})
		h.waitState(sweep, tasks.StateRunning)
		select {
		case <-locked:
			t.Fatal("the per-item lock on a held subject did not wait")
		case <-time.After(5 * time.Second):
		}
		if err := h.x.Cancel(context.Background(), holder); err != nil {
			t.Fatal(err)
		}
		<-locked
		if err := h.x.Cancel(context.Background(), sweep); err != nil {
			t.Fatal(err)
		}
	})
}

// TestPerItem_RunLocksItsOwnSubject: a run's own LockRefs on one of its held
// subjects does not wait on itself (a Fixer row or a write choke point locks
// what the run already holds).
func TestPerItem_RunLocksItsOwnSubject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{
			taskDef("gotham.evidence", func(rc *tasks.RC, p noParams) (string, error) {
				release, err := rc.LockRefs(caseRef(p.Case))
				if err != nil {
					return "", err
				}
				release()
				return "case closed", nil
			}, func(c *tasks.Common) { c.Subjects = caseSubjects("gotham") }),
		}, synctestConfig)
		id := h.start("gotham.evidence", tasks.StartRequest{Params: mustParams(t, "ace")})
		h.waitState(id, tasks.StateSucceeded)
	})
}

// TestWriteConflict_Matrix is the pair rule behind the gate.
func TestWriteConflict_Matrix(t *testing.T) {
	all := tasks.Res("gotham", "cases")
	lab := tasks.Res("gotham", "lab")
	p := []entity.Ref{all}
	cells := []struct {
		name   string
		aw, ap []entity.Ref
		bw, bp []entity.Ref
		want   bool
	}{
		{"plain kind-wide pair", []entity.Ref{all}, nil, []entity.Ref{all}, nil, true},
		{"plain kind-wide vs ID", []entity.Ref{all}, nil, []entity.Ref{caseRef("ace")}, nil, true},
		{"per-item vs ID", []entity.Ref{all}, p, []entity.Ref{caseRef("ace")}, nil, false},
		{"ID vs per-item", []entity.Ref{caseRef("ace")}, nil, []entity.Ref{all}, p, false},
		{"per-item pair", []entity.Ref{all}, p, []entity.Ref{all}, p, false},
		{"per-item vs plain kind-wide", []entity.Ref{all}, p, []entity.Ref{all}, nil, true},
		{"plain kind-wide vs per-item", []entity.Ref{all}, nil, []entity.Ref{all}, p, true},
		{"per-item cases, plain lab both", []entity.Ref{all, lab}, p, []entity.Ref{caseRef("ace"), lab}, nil, true},
		{"same ID", []entity.Ref{caseRef("ace")}, nil, []entity.Ref{caseRef("ace")}, nil, true},
	}
	for _, c := range cells {
		if got := writeConflict(c.aw, c.ap, c.bw, c.bp); got != c.want {
			t.Errorf("%s: conflict %v, want %v", c.name, got, c.want)
		}
	}
}
