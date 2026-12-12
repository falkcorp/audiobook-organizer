// file: core/integrations/providerhttp/holds_native_test.go
// version: 1.0.1
// guid: 395d877e-920a-459f-a3ce-7f431beb191f
// last-edited: 2026-12-12

package providerhttp_test

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/archtest"
	"github.com/falkcorp/mediacore/coretest/logcapture"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// previewRun is a FakeRun whose mode is Preview.
type previewRun struct{ *taskstest.FakeRun }

func (previewRun) Mode() tasks.Mode { return tasks.ModePreview }

// TestReleaseHoldsTask_PreviewListsLiveReleases: the Registry is the native
// backend of the kind. A Preview run lists every hold and writes nothing; a
// Live run deletes them. Quota counters and breaker state are left alone.
func TestReleaseHoldsTask_PreviewListsLiveReleases(t *testing.T) {
	clk := newClock()
	gs := providerhttp.NativeGateStore(store(t))
	r := newRegistry(t, clk, func(o *providerhttp.Options) { o.Store = gs })
	lim := limits(1000, 1000)
	lim.Daily = daily(10, 10)
	for i, c := range []integrations.Class{integrations.ClassQuota, integrations.ClassAuth, integrations.ClassRateLimited} {
		g := r.GateFor(ref([]string{"alfred", "barbara", "selina"}[i]), providerhttp.Policy{Limits: lim})
		tk, err := g.Acquire(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		tk.Done(&integrations.Error{Class: c, Status: 429})
	}
	ctx := context.Background()
	def := providerhttp.ReleaseHoldsTask(r) // the Registry satisfies InterimHolds: this is the native registration
	if len(tasks.Problems(def)) != 0 {
		t.Fatalf("definition problems: %v", tasks.Problems(def))
	}

	prev, err := r.ReleaseHolds(tasks.NewRC(previewRun{taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind)}), providerhttp.ReleaseHoldsParams{})
	if err != nil || prev.Listed != 3 || prev.Released != 0 {
		t.Fatalf("preview = %+v, %v; want 3 listed, 0 released", prev, err)
	}
	if hs, _ := gs.Holds(ctx); len(hs) != 3 {
		t.Fatalf("a Preview run changed the store: %d holds", len(hs))
	}

	live, err := r.ReleaseHolds(taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind).RC(), providerhttp.ReleaseHoldsParams{})
	if err != nil || live.Listed != 3 || live.Released != 3 {
		t.Fatalf("live = %+v, %v; want 3 listed, 3 released", live, err)
	}
	if hs, _ := gs.Holds(ctx); len(hs) != 0 {
		t.Fatalf("a Live run left %d holds in the store", len(hs))
	}
	for h := range r.Holds() {
		t.Fatalf("hold %s survived in memory", h.Class)
	}
	if st := r.GateFor(ref("alfred"), providerhttp.Policy{Limits: lim}).State(); st.QuotaUsed["requests"] != 1 {
		t.Fatalf("a release changed the quota counter: %v", st.QuotaUsed)
	}
}

// TestReleaseHolds_StoreFailureKeepsHold: a hold the store cannot delete stays
// in force, the run reports the error, and the others are still released.
func TestReleaseHolds_StoreFailureKeepsHold(t *testing.T) {
	clk := newClock()
	fs := &putFailingStore{GateStore: providerhttp.NativeGateStore(store(t))}
	r := newRegistry(t, clk, func(o *providerhttp.Options) { o.Store = fs })
	for _, n := range []string{"alfred", "barbara"} {
		g := r.GateFor(ref(n), providerhttp.Policy{Limits: limits(100, 100)})
		tk, _ := g.Acquire(context.Background(), "")
		tk.Done(&integrations.Error{Class: integrations.ClassAuth, Status: 401})
	}
	fs.failScope = ref("alfred").String()
	res, err := r.ReleaseHolds(taskstest.NewFakeRun(context.Background(), providerhttp.ReleaseHoldsKind).RC(), providerhttp.ReleaseHoldsParams{})
	if err == nil || res.Listed != 2 || res.Released != 1 {
		t.Fatalf("result = %+v, %v; want 2 listed, 1 released, an error", res, err)
	}
	if _, held := r.HoldFor(ref("alfred")); !held {
		t.Fatal("a hold whose record could not be deleted was reported released")
	}
}

type putFailingStore struct {
	providerhttp.GateStore
	failScope string
}

func (p *putFailingStore) PutHold(ctx context.Context, h integrations.Hold) error {
	if h.Until.IsZero() && h.Scope == p.failScope {
		return errStore
	}
	return p.GateStore.PutHold(ctx, h)
}

// loggedRun is a FakeRun whose log is captured.
type loggedRun struct {
	*taskstest.FakeRun
	log *slog.Logger
}

func (l loggedRun) Log() *slog.Logger { return l.log }

// TestReleaseHolds_LogCarriesNoScopeOrDetailText: a caller-chosen Policy.Scope
// (here a URL with userinfo) and a hold Detail that echoes a credential never
// reach the run's log. The owning instance is named when it is known, an
// opaque digest otherwise, and the Detail passes the same scrub as an error.
func TestReleaseHolds_LogCarriesNoScopeOrDetailText(t *testing.T) {
	const secret = "joker-card-8675309"
	custom := "https://alfred:" + secret + "@gotham.example/search?apikey=" + secret
	orphan := "https://selina:" + secret + "@catwalk.example/x"
	clk := newClock()
	gs := providerhttp.NativeGateStore(store(t))
	ctx := context.Background()
	// A persisted hold whose scope no client has named, with a Detail that
	// echoes a credential and is far longer than a log line should carry.
	if err := gs.PutHold(ctx, integrations.Hold{Scope: orphan, Class: integrations.ClassQuota,
		Detail: "upstream said apikey=" + secret + " " + strings.Repeat("z", 400), Until: clk.Now().Add(time.Hour), SetAt: clk.Now()}); err != nil {
		t.Fatal(err)
	}
	r := newRegistry(t, clk, func(o *providerhttp.Options) { o.Store = gs })
	// A hold on an instance whose Policy.Scope is the custom URL.
	g := r.GateFor(ref("alfred"), providerhttp.Policy{Limits: limits(100, 100), Scope: custom})
	tk, _ := g.Acquire(ctx, "")
	tk.Done(&integrations.Error{Class: integrations.ClassAuth, Status: 401})

	lc := logcapture.New(t)
	run := loggedRun{FakeRun: taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind), log: lc.Logger()}
	res, err := r.ReleaseHolds(tasks.NewRC(run), providerhttp.ReleaseHoldsParams{})
	if err != nil || res.Listed != 2 || res.Released != 2 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	var seenInstance, seenDigest bool
	for _, rec := range lc.Records() {
		line := rec.Message
		rec.Attrs(func(a slog.Attr) bool {
			line += " " + a.Key + "=" + a.Value.String()
			seenInstance = seenInstance || (a.Key == "instance" && a.Value.String() == ref("alfred").String())
			seenDigest = seenDigest || (a.Key == "scope_digest" && len(a.Value.String()) == 12)
			return true
		})
		for _, leak := range []string{secret, "gotham.example", "catwalk.example", "alfred:", "selina", "apikey=" + secret, strings.Repeat("z", 200)} {
			if strings.Contains(line, leak) {
				t.Errorf("the log carries %q: %s", leak, line)
			}
		}
	}
	if !seenInstance || !seenDigest {
		t.Errorf("want the owning instance for the built scope and a digest for the unknown one: instance=%v digest=%v", seenInstance, seenDigest)
	}
	// A scope that is the default form of a Ref is logged as that Ref.
	g2 := r.GateFor(ref("barbara"), providerhttp.Policy{Limits: limits(100, 100)})
	tk, _ = g2.Acquire(ctx, "")
	tk.Done(&integrations.Error{Class: integrations.ClassAuth, Status: 401})
	lc2 := logcapture.New(t)
	run2 := loggedRun{FakeRun: taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind), log: lc2.Logger()}
	if _, err := r.ReleaseHolds(tasks.NewRC(run2), providerhttp.ReleaseHoldsParams{}); err != nil {
		t.Fatal(err)
	}
	var got bool
	for _, rec := range lc2.Records() {
		rec.Attrs(func(a slog.Attr) bool {
			got = got || (a.Key == "instance" && a.Value.String() == ref("barbara").String())
			return true
		})
	}
	if !got {
		t.Error("a default-scope hold is not logged as its Ref")
	}
}

// namedHolds is a Registry holding an auth hold on alfred and a quota hold on
// barbara, over a store the test can read back.
func namedHolds(t *testing.T) (*providerhttp.Registry, providerhttp.GateStore) {
	t.Helper()
	gs := providerhttp.NativeGateStore(store(t))
	r := newRegistry(t, newClock(), func(o *providerhttp.Options) { o.Store = gs })
	for n, c := range map[string]integrations.Class{"alfred": integrations.ClassAuth, "barbara": integrations.ClassQuota} {
		g := r.GateFor(ref(n), providerhttp.Policy{Limits: limits(100, 100)})
		tk, err := g.Acquire(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		tk.Done(&integrations.Error{Class: c, Status: 429})
	}
	return r, gs
}

// TestReleaseHolds_NativeRefusesANamedProvider: HEAD's release-holds takes an
// optional provider and releases only that one's holds. The native body has no
// such filter, so a run that names a provider is refused before any hold is
// read or touched, in a Live and a Preview run alike, and the error prints no
// scope. An empty or blank provider still releases every hold, as at HEAD.
func TestReleaseHolds_NativeRefusesANamedProvider(t *testing.T) {
	ctx := context.Background()
	r, gs := namedHolds(t)
	before, err := gs.Holds(ctx)
	if err != nil || len(before) != 2 {
		t.Fatalf("setup: %d holds, %v", len(before), err)
	}
	for _, mode := range []struct {
		name string
		rc   *tasks.RC
	}{
		{"live", taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind).RC()},
		{"preview", tasks.NewRC(previewRun{taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind)})},
	} {
		for _, name := range []string{"alfred", " barbara ", "nobody"} {
			res, err := r.ReleaseHolds(mode.rc, providerhttp.ReleaseHoldsParams{Provider: name})
			if err == nil || res.Listed != 0 || res.Released != 0 {
				t.Errorf("%s run naming %q: %+v, %v; want a refusal that listed and released nothing", mode.name, name, res, err)
				continue
			}
			for _, h := range before {
				if strings.Contains(err.Error(), h.Scope) {
					t.Errorf("%s run naming %q: the error prints a hold's scope: %v", mode.name, name, err)
				}
			}
		}
	}
	after, err := gs.Holds(ctx)
	if err != nil || len(after) != 2 {
		t.Fatalf("a refused run left %d holds in the store (%v), want both", len(after), err)
	}
	var inMemory int
	for range r.Holds() {
		inMemory++
	}
	if inMemory != 2 {
		t.Fatalf("a refused run left %d holds in memory, want both", inMemory)
	}

	// An empty provider is every hold, a blank one too (the interim trims it).
	for _, blank := range []string{"", "  "} {
		r2, gs2 := namedHolds(t)
		res, err := r2.ReleaseHolds(taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind).RC(), providerhttp.ReleaseHoldsParams{Provider: blank})
		if err != nil || res.Listed != 2 || res.Released != 2 {
			t.Errorf("provider %q: %+v, %v; want 2 released", blank, res, err)
		}
		if hs, _ := gs2.Holds(ctx); len(hs) != 0 {
			t.Errorf("provider %q left %d holds", blank, len(hs))
		}
	}
}

// TestNativeReleaseHolds_PromiseF7_09 is the ordering promise of the refusal
// above: the native body refuses a named provider until F7-09 (a) writes the
// filter (the provider instance Ref only, never Policy.Scope, and no scope in any
// error or log line). The day a non-test file outside this package wires the
// native body (a Registry handed to ReleaseHoldsTask, or a selected ReleaseHolds)
// while it still refuses a named provider, this fails: replace the refusal with
// the instance-Ref filter before the body goes live. With nothing wiring it, the
// cell skips and names the work.
func TestNativeReleaseHolds_PromiseF7_09(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := archtest.ModuleRoot(wd)
	if err != nil {
		t.Fatal(err)
	}
	wired, err := archtest.NativeReleaseHoldsReachable(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(wired) == 0 {
		t.Skip("F7-09 (a): the native provider filter; nothing outside providerhttp wires the native release-holds body yet")
	}
	// Wired: the body must do the work, not merely stop refusing. A run naming
	// alfred releases alfred's hold (the auth one) and leaves barbara's (the quota
	// one) in the store. A body that dropped the refusal and released every hold
	// would return no error too, so the count and the survivor are what this
	// asserts. The survivor is named by its class, so no scope is printed.
	ctx := context.Background()
	r, gs := namedHolds(t)
	res, err := r.ReleaseHolds(taskstest.NewFakeRun(ctx, providerhttp.ReleaseHoldsKind).RC(), providerhttp.ReleaseHoldsParams{Provider: "alfred"})
	if err != nil {
		t.Fatalf("the native release-holds body is wired (%s) while it still refuses a named provider: replace the refusal with the provider-instance-Ref filter (F7-09 (a)): never Policy.Scope, never print a scope", strings.Join(wired, "; "))
	}
	if res.Released != 1 {
		t.Errorf("a run naming alfred released %d holds (%+v), want exactly 1: the filter must leave the other providers' holds alone", res.Released, res)
	}
	left, err := gs.Holds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].Class != integrations.ClassQuota {
		t.Errorf("after a run naming alfred the store holds %d holds %v, want only barbara's quota hold", len(left), classesOf(left))
	}
}

// classesOf names holds by class, never by scope.
func classesOf(hs []integrations.Hold) []string {
	out := make([]string, len(hs))
	for i, h := range hs {
		out[i] = h.Class.String()
	}
	return out
}
