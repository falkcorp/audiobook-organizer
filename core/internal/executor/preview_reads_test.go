// file: core/internal/executor/preview_reads_test.go
// guid: 3d7f5268-97ec-4917-9fc4-aa877e6ea867

package executor

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// previewReads opts the kind's Preview runs into reads-only claims.
func previewReads(c *tasks.Common) { c.Effects = c.Effects.PreviewReads() }

var (
	asPreview = tasks.StartRequest{Mode: tasks.ModeRequestPreview}
	asLive    = tasks.StartRequest{Mode: tasks.ModeRequestLive}
)

// TestPreviewReads_PreviewBesideLive: a Preview run of a PreviewReads kind
// claims no writes and holds its preview key, so it runs beside a Live run of
// its own kind (same ConcurrencyKey, same write set), whichever started first.
// Without the opt-in the same pair defers on the key, as before.
func TestPreviewReads_PreviewBesideLive(t *testing.T) {
	cells := []struct {
		name       string
		optIn      bool
		first      tasks.StartRequest
		second     tasks.StartRequest
		concurrent bool
		deferred   string
	}{
		{name: "live running, preview queued", optIn: true, first: asLive, second: asPreview, concurrent: true},
		{name: "preview running, live queued", optIn: true, first: asPreview, second: asLive, concurrent: true},
		{name: "no opt-in: preview waits for live", first: asLive, second: asPreview, deferred: deferKey},
		{name: "no opt-in: live waits for preview", first: asPreview, second: asLive, deferred: deferKey},
		{name: "live beside live is unchanged", optIn: true, first: asLive, second: asLive, deferred: deferKey},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan tasks.RunID, 1)
				var edits []func(*tasks.Common)
				if c.optIn {
					edits = append(edits, previewReads)
				}
				h := newHarness(t, []tasks.Definition{
					taskDef("gotham.audit", func(rc *tasks.RC, p noParams) (string, error) {
						if p.Case == "hold" {
							return blockUntilCtx(started)(rc, p)
						}
						return okBody(rc, p)
					}, edits...),
				}, synctestConfig)
				req := c.first
				req.Params = mustParams(t, "hold")
				holder := h.start("gotham.audit", req)
				<-started
				other := h.start("gotham.audit", c.second)
				if c.concurrent {
					h.waitState(other, tasks.StateSucceeded)
					if r := h.get(holder); r.State != tasks.StateRunning {
						t.Fatalf("holder is %s, want still running", r.State)
					}
					return
				}
				h.stays(other, tasks.StateQueued, 5*time.Second)
				if v := h.viewOf(other); v.Deferred != c.deferred {
					t.Errorf("deferred %q, want %q", v.Deferred, c.deferred)
				}
				if err := h.x.Cancel(context.Background(), holder); err != nil {
					t.Fatal(err)
				}
				h.waitState(other, tasks.StateSucceeded)
			})
		})
	}
}

// TestPreviewReads_NoWriteSetClaims: a reads-only preview neither conflicts
// with another kind's overlapping write set nor holds (or waits on) ID
// subjects. (Its Subjects are still checked at enqueue: a start whose
// Subjects fail is refused in every mode.)
func TestPreviewReads_NoWriteSetClaims(t *testing.T) {
	cells := []struct {
		name  string
		edits []func(*tasks.Common)
	}{
		{name: "kind-wide writes", edits: []func(*tasks.Common){previewReads}},
		{name: "ID subjects", edits: []func(*tasks.Common){previewReads, func(c *tasks.Common) { c.Subjects = caseSubjects("gotham") }}},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locked := make(chan tasks.RunID, 1)
				h := newHarness(t, []tasks.Definition{
					// The holder writes gotham/cases kind-wide and holds case "ace"
					// as an ID subject for its whole run.
					taskDef("gotham.evidence", lockThenBlock(locked), func(c *tasks.Common) { c.Subjects = caseSubjects("gotham") }),
					taskDef("gotham.review", okBody, c.edits...),
				}, synctestConfig)
				holder := h.start("gotham.evidence", tasks.StartRequest{Params: mustParams(t, "ace")})
				<-locked
				preview := h.start("gotham.review", tasks.StartRequest{Mode: tasks.ModeRequestPreview, Params: mustParams(t, "ace")})
				h.waitState(preview, tasks.StateSucceeded)
				if r := h.get(holder); r.State != tasks.StateRunning {
					t.Fatalf("holder is %s, want still running", r.State)
				}
				// The Live run of the same kind still claims its writes.
				live := h.start("gotham.review", tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: mustParams(t, "ace")})
				h.stays(live, tasks.StateQueued, 5*time.Second)
				if err := h.x.Cancel(context.Background(), holder); err != nil {
					t.Fatal(err)
				}
				h.waitState(live, tasks.StateSucceeded, tasks.StateFailed)
			})
		})
	}
}

// TestPreviewReads_PreviewKey: two reads-only previews of one kind exclude
// each other on the preview key; a PreviewKey shared by two kinds serializes
// their previews; a PreviewKey equal to the ConcurrencyKey keeps the
// exclusion with Live runs on that key.
func TestPreviewReads_PreviewKey(t *testing.T) {
	sharedKey := func(c *tasks.Common) { c.ConcurrencyKey = "gotham.vault" }
	cells := []struct {
		name          string
		holder, other string
		holderReq     tasks.StartRequest
		edits         []func(*tasks.Common)
	}{
		{name: "two previews of one kind", holder: "gotham.audit", other: "gotham.audit", holderReq: asPreview,
			edits: []func(*tasks.Common){previewReads}},
		{name: "two kinds, one PreviewKey", holder: "gotham.audit", other: "gotham.ledger", holderReq: asPreview,
			edits: []func(*tasks.Common){sharedKey, previewReads, func(c *tasks.Common) { c.PreviewKey = "gotham.vault.plan" }}},
		{name: "PreviewKey equal to ConcurrencyKey", holder: "gotham.audit", other: "gotham.ledger", holderReq: asLive,
			edits: []func(*tasks.Common){sharedKey, previewReads, func(c *tasks.Common) { c.PreviewKey = "gotham.vault" }}},
	}
	for _, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan tasks.RunID, 1)
				body := func(rc *tasks.RC, p noParams) (string, error) {
					if p.Case == "hold" {
						return blockUntilCtx(started)(rc, p)
					}
					return okBody(rc, p)
				}
				h := newHarness(t, []tasks.Definition{
					taskDef("gotham.audit", body, c.edits...),
					// Another resource, so only the key can hold the pair apart.
					taskDef("gotham.ledger", body, append([]func(*tasks.Common){func(c *tasks.Common) {
						c.Effects = tasks.Writes(tasks.Res("gotham", "ledger"))
					}}, c.edits...)...),
				}, synctestConfig)
				req := c.holderReq
				req.Params = mustParams(t, "hold")
				holder := h.start(c.holder, req)
				<-started
				other := h.start(c.other, asPreview)
				h.stays(other, tasks.StateQueued, 5*time.Second)
				if v := h.viewOf(other); v.Deferred != deferKey {
					t.Errorf("deferred %q, want %q", v.Deferred, deferKey)
				}
				if err := h.x.Cancel(context.Background(), holder); err != nil {
					t.Fatal(err)
				}
				h.waitState(other, tasks.StateSucceeded)
			})
		})
	}
}

// TestPreviewReads_StandDownOfTheLiveKey: a stand-down of a kind's
// ConcurrencyKey quiesces its Live runs and defers new ones, but neither
// quiesces nor defers its reads-only previews, which hold another key.
func TestPreviewReads_StandDownOfTheLiveKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan tasks.RunID, 2)
		holding := make(chan struct{})
		scan := taskDef("gotham.scan", blockUntilCtx(started), func(c *tasks.Common) { c.Yields = true }, previewReads)
		holder := taskDef("gotham.compact", func(rc *tasks.RC, _ noParams) (string, error) {
			if _, err := rc.StandDown("gotham.scan"); err != nil {
				return "", err
			}
			close(holding)
			<-rc.Context().Done()
			return "", context.Cause(rc.Context())
		}, withResume(tasks.ResumeDrop), func(c *tasks.Common) { c.Effects = tasks.Writes(tasks.Res("gotham", "store")) })
		h := newHarness(t, []tasks.Definition{scan, holder}, synctestConfig)
		running := h.start("gotham.scan", asPreview)
		<-started
		hid := h.start("gotham.compact", tasks.StartRequest{})
		<-holding
		h.stays(running, tasks.StateRunning, 5*time.Second)
		live := h.start("gotham.scan", tasks.StartRequest{Params: mustParams(t, "live")})
		h.stays(live, tasks.StateQueued, 5*time.Second)
		if v := h.viewOf(live); v.Deferred != deferStandDown {
			t.Errorf("live run deferred %q, want %q", v.Deferred, deferStandDown)
		}
		// A preview started while the hold lives is dispatched (once the first
		// preview, which holds the same preview key, has gone).
		if err := h.x.Cancel(context.Background(), running); err != nil {
			t.Fatal(err)
		}
		late := h.start("gotham.scan", tasks.StartRequest{Mode: tasks.ModeRequestPreview, Params: mustParams(t, "late")})
		h.waitState(late, tasks.StateRunning)
		if r := h.get(live); r.State != tasks.StateQueued {
			t.Errorf("live run is %s under the stand-down, want queued", r.State)
		}
		for _, id := range []tasks.RunID{hid, late, live} {
			_ = h.x.Cancel(context.Background(), id)
		}
	})
}

// TestPreviewReads_RunTimeRefusals: in a reads-only preview every Writer.Do
// is refused with ErrPreview and fn is not called (as in every Preview run),
// a stand-down is refused, a Live child is refused, and a Preview child is
// let through. A Live run of the same kind may stand down.
func TestPreviewReads_RunTimeRefusals(t *testing.T) {
	type saw struct {
		write, fnCalled, standDown, liveChild, previewChild error
		called                                              bool
	}
	got := make(chan saw, 2)
	body := func(rc *tasks.RC, _ noParams) (string, error) {
		var s saw
		s.write = rc.Writer().Do(rc.Context(), tasks.Write{Name: "gotham.file", Resource: tasks.Res("gotham", "cases")},
			func(context.Context) ([]tasks.Change, error) {
				s.called = true
				return nil, nil
			})
		if hold, err := rc.StandDown("gotham.scan"); err != nil {
			s.standDown = err
		} else {
			hold.Release()
		}
		if rc.Mode() == tasks.ModePreview {
			_, s.liveChild = rc.Enqueue("gotham.note", noParams{}, func(r *tasks.StartRequest) { r.Mode = tasks.ModeRequestLive })
			_, s.previewChild = rc.Enqueue("gotham.note", noParams{})
		}
		got <- s
		return "", nil
	}
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, []tasks.Definition{
			taskDef("gotham.audit", body, previewReads, func(c *tasks.Common) { c.Enqueues = []tasks.Kind{"gotham.note"} }),
			taskDef("gotham.note", okBody),
		}, synctestConfig)
		h.start("gotham.audit", asPreview)
		s := <-got
		if !errors.Is(s.write, tasks.ErrPreview) || s.called {
			t.Errorf("preview write: err %v, fn called %v; want ErrPreview and fn uncalled", s.write, s.called)
		}
		if !errors.Is(s.standDown, tasks.ErrPreviewWrites) {
			t.Errorf("preview stand-down: %v, want ErrPreviewWrites", s.standDown)
		}
		if !errors.Is(s.liveChild, tasks.ErrPreviewWrites) {
			t.Errorf("preview's Live child: %v, want ErrPreviewWrites", s.liveChild)
		}
		if s.previewChild != nil {
			t.Errorf("preview's Preview child: %v, want let through", s.previewChild)
		}
		h.start("gotham.audit", asLive)
		s = <-got
		if s.write != nil || !s.called || s.standDown != nil {
			t.Errorf("live run: write %v (fn called %v), stand-down %v; want both allowed", s.write, s.called, s.standDown)
		}
	})
}

// TestPreviewReads_AwaitPreviewChildOnTheParentsKey: a Live parent may await
// a reads-only preview child of a kind on its own ConcurrencyKey: the child
// holds its preview key, so it is not a self-block (awaitSelfBlock).
func TestPreviewReads_AwaitPreviewChildOnTheParentsKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vault := func(c *tasks.Common) { c.ConcurrencyKey = "gotham.vault" }
		child := taskDef("gotham.ledger", okBody, vault, previewReads, func(c *tasks.Common) { c.PreviewKey = "gotham.vault.plan" })
		parent := taskDef("gotham.audit", func(rc *tasks.RC, _ noParams) (string, error) {
			ref, err := rc.Enqueue("gotham.ledger", noParams{}, func(r *tasks.StartRequest) { r.Mode = tasks.ModeRequestPreview })
			if err != nil {
				return "", err
			}
			out, err := rc.Await(ref)
			if err != nil {
				return "", err
			}
			return string(out.State), nil
		}, vault, func(c *tasks.Common) { c.Enqueues = []tasks.Kind{"gotham.ledger"} })
		h := newHarness(t, []tasks.Definition{parent, child}, synctestConfig)
		id := h.start("gotham.audit", asLive)
		r := h.waitState(id, tasks.StateSucceeded, tasks.StateFailed)
		if r.State != tasks.StateSucceeded {
			t.Fatalf("parent %s (%q), want succeeded", r.State, r.Error)
		}
	})
}
