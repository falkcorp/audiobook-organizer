// file: core/internal/taskhttp/executor_test.go
// guid: 0308922c-6326-415d-9f39-f9e663e1f391

package taskhttp

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// These cells run the routes over the REAL executor (the fake client proves
// the HTTP mapping; this proves the two halves meet): the store is opened
// with storage.Open/Prepare/Migrate over MemFS, never coretest.NewStore (core/tasks
// is in the kernel's import graph).

const execStorePath = "/batcave/tasks.pebble"

func bootStores(t *testing.T) (tasks.Stores, storage.Keyspace) {
	t.Helper()
	ctx := context.Background()
	o, err := storage.Open(ctx, storage.OpenOptions{
		Path:            execStorePath,
		Owners:          []storage.OwnerSpec{{Owner: taskstore.Owner, Spec: taskstore.StorageSpec(), Enabled: true}},
		Build:           "taskhttp+fixture",
		FreeSpaceMargin: 1,
		FS:              storage.FSOf(vfs.NewMem()),
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db, err := o.Prepare(ctx)
	if err == nil {
		err = db.Migrate(ctx)
	}
	if err != nil {
		_ = o.Close()
		t.Fatalf("boot: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	ks, ok := db.Keyspace(taskstore.Owner)
	if !ok {
		t.Fatalf("owner %s has no keyspace", taskstore.Owner)
	}
	return tasks.NativeStores(ks), ks
}

// nightlyDef declares core.window.nightly as scheduler.WindowDefinition does:
// started with core:tasks.manage, run at system priority.
func nightlyDef() tasks.Definition {
	return tasks.Task(kindNightly, tasks.TaskSpec[struct{}, struct{}]{
		Title: "Nightly Batcave window", Effects: tasks.ReadOnly(tasks.Res("core", "window")),
		Perms: tasks.Permissions{Start: rbac.Need(scopeManage), Manage: rbac.Need(scopeManage)}, Priority: tasks.PrioritySystem, Resume: tasks.ResumeContinue, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil }})
}

// realRig is a Server over a real executor.
func realRig(t *testing.T) *rig { return realRigSeeded(t, nil) }

// realRigSeeded is realRig over stores seed has filled before the executor
// opens them (runs imported, definition snapshots written).
func realRigSeeded(t *testing.T, seed func(t *testing.T, ks storage.Keyspace)) *rig {
	t.Helper()
	return realRigSeededWith(t, seed, append(defs(), nightlyDef()))
}

// realRigWith is realRig over the given definitions, with extra scopes the
// fixtures declare in the catalog.
func realRigWith(t *testing.T, all []tasks.Definition, extra ...rbac.Permission) *rig {
	t.Helper()
	return realRigSeededWith(t, nil, all, extra...)
}

// realRigSeededWith is realRigWith over stores seed (nil for none) has filled
// before the executor opens them.
func realRigSeededWith(t *testing.T, seed func(t *testing.T, ks storage.Keyspace), all []tasks.Definition, extra ...rbac.Permission) *rig {
	t.Helper()
	stores, ks := bootStores(t)
	if seed != nil {
		seed(t, ks)
	}
	specs := rbac.CoreScopes()
	for _, p := range append([]rbac.Permission{scopeRun, scopeSee, scopeApprove}, extra...) {
		specs = append(specs, rbac.PermissionSpec{Name: p, Title: string(p), Description: "Fixture scope " + string(p)})
	}
	cat, err := rbac.NewCatalog(specs...)
	if err != nil {
		t.Fatal(err)
	}
	x, err := executor.New(executor.Options{
		Stores: stores, Keyspace: &ks, Definitions: all, Catalog: cat, InstrumentsOff: true,
		Principal:     Principal,
		WindowMembers: func(w string) []tasks.Kind { return map[string][]tasks.Kind{"nightly": {kindSweep}}[w] },
		Config:        executor.Config{DispatchTick: 20 * time.Millisecond, WatchdogInterval: time.Hour},
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	t.Cleanup(func() { _ = x.Shutdown(context.Background()) })
	if err := x.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	g := newRig(t, func(d *Deps) {
		d.Client, d.Approver, d.Runs, d.Definitions, d.Counts = x, x, stores.Runs, all, executor.VisibleCounts(x)
	})
	return g
}

// TestExecutor_WindowStartThroughHTTP: a caller with core:tasks.manage alone
// cannot start the window (it would run its members as their own modules'
// system actors); one that also holds every member's start scope can.
func TestExecutor_WindowStartThroughHTTP(t *testing.T) {
	g := realRig(t)
	start := func(as ...rbac.Permission) *httptest.ResponseRecorder {
		return g.do(req{method: "POST", path: "/definitions/" + string(kindNightly) + "/runs", as: session("lucius", as...)})
	}
	// The window guard is the executor's: it answers the route's 403 for a
	// caller the route's own pre-check let through.
	wantProblem(t, start(scopeManage), 403, "tasks.actor_not_permitted")
	// Short of manage the route's own pre-check refuses first.
	wantProblem(t, start(scopeRun), 403, "permission_denied")
	if rec := start(scopeManage, scopeRun); rec.Code != http.StatusAccepted {
		t.Fatalf("manage and the member's scope = %d, want 202\n%s", rec.Code, rec.Body.String())
	}
}

// TestExecutor_IdempotencyThroughHTTP: a repeated key replays the one run, and
// concurrent starts with one key insert one.
func TestExecutor_IdempotencyThroughHTTP(t *testing.T) {
	g := realRig(t)
	do := func(key string) (int, string, string) {
		rec := g.do(startReq(`{"mode": "live"}`, key))
		var v runDTO
		decodeAsync(t, rec, &v)
		return rec.Code, v.ID, rec.Header().Get("Idempotent-Replayed")
	}
	c1, id1, h1 := do("scarecrow-1939")
	c2, id2, h2 := do("scarecrow-1939")
	if c1 != http.StatusAccepted || h1 != "" || c2 != http.StatusOK || h2 != "true" || id1 == "" || id1 != id2 {
		t.Fatalf("first %d %q %q, replay %d %q %q", c1, id1, h1, c2, id2, h2)
	}
	// A second executor: a start also folds into any live run of the same kind
	// (the dedupe), so the concurrent cell begins with none.
	g = realRig(t)
	const n = 16
	var wg sync.WaitGroup
	codes, ids := make([]int, n), make([]string, n)
	for i := range n {
		wg.Go(func() {
			codes[i], ids[i], _ = do("penguin-umbrella-7")
		})
	}
	wg.Wait()
	fresh := 0
	for i := range n {
		if codes[i] == http.StatusAccepted {
			fresh++
		} else if codes[i] != http.StatusOK {
			t.Fatalf("request %d = %d", i, codes[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("request %d named %s, request 0 named %s", i, ids[i], ids[0])
		}
	}
	if fresh != 1 {
		t.Fatalf("fresh starts = %d, want exactly 1", fresh)
	}
}

// TestExecutor_ViewGateThroughHTTP: the executor's per-definition View rule
// reaches the route: a caller who may not view the run's definition gets 404
// for the run, never 403, and a viewer sees it with Current redacted.
func TestExecutor_ViewGateThroughHTTP(t *testing.T) {
	g := realRig(t)
	rec := g.do(req{method: "POST", path: "/definitions/" + string(kindScan) + "/runs", as: session("lucius", scopeRun, scopeSee)})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d\n%s", rec.Code, rec.Body.String())
	}
	var v runDTO
	decode(t, rec, &v)
	get := func(as ...rbac.Permission) int {
		return g.do(req{method: "GET", path: "/runs/" + v.ID, as: session("robin", as...)}).Code
	}
	if got := get(scopeRun); got != http.StatusNotFound {
		t.Fatalf("a caller who may not view = %d, want 404", got)
	}
	if got := get(scopeSee); got != http.StatusOK {
		t.Fatalf("a viewer = %d, want 200", got)
	}
}

// TestExecutor_DiscardThroughHTTP: the executor's Manage-AND-Cancel rule reaches
// the route (owner ruling 2026-11-22). The run's own actor, the start scope
// alone, core:tasks.manage and the kind's manage scope alone are each answered
// 403 tasks.actor_not_permitted and leave the run; holding the kind's Start
// (its Cancel, omitted) and its Manage deletes it.
func TestExecutor_DiscardThroughHTTP(t *testing.T) {
	g := realRig(t)
	rec := g.do(req{method: "POST", path: "/definitions/" + string(kindSweep) + "/runs", as: session("lucius", scopeRun)})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d\n%s", rec.Code, rec.Body.String())
	}
	var v runDTO
	decode(t, rec, &v)
	run := "/runs/" + v.ID
	getAs := func(as ...rbac.Permission) *httptest.ResponseRecorder {
		return g.do(req{method: "GET", path: run, as: session("lucius", append(as, scopeView)...)})
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var cur runDTO
		decodeAsync(t, getAs(), &cur)
		if string(cur.State) == string(tasks.StateSucceeded) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s is %s, want succeeded", v.ID, cur.State)
		}
	}
	discard := func(as ...rbac.Permission) *httptest.ResponseRecorder {
		return g.do(req{method: "DELETE", path: run, as: session("lucius", as...)})
	}
	for name, as := range map[string][]rbac.Permission{
		"the start scope alone (the run's own actor)": {scopeRun},
		"core:tasks.manage alone":                     {scopeManage},
		"core:tasks.manage and the start scope":       {scopeRun, scopeManage},
		"the kind's manage scope alone":               {scopeBatcaveManage},
		"the manage scope and core:tasks.manage":      {scopeBatcaveManage, scopeManage},
		"another kind's manage scope and the start":   {scopeRun, scopeArkhamManage},
	} {
		wantProblem(t, discard(as...), 403, "tasks.actor_not_permitted")
		if got := getAs().Code; got != http.StatusOK {
			t.Fatalf("%s: a refused discard left the run %d", name, got)
		}
	}
	if rec := discard(scopeRun, scopeBatcaveManage); rec.Code != http.StatusNoContent {
		t.Fatalf("start and manage = %d, want 204\n%s", rec.Code, rec.Body.String())
	}
	if got := getAs().Code; got != http.StatusNotFound {
		t.Fatalf("the discarded run = %d, want 404", got)
	}
}

const (
	scopeVault   = rbac.Permission("batcave:vault")
	scopeViewAll = rbac.Permission("core:tasks.view")
)

// patrolTree starts batcave.patrol as bruce (a signed-in session) over the real
// executor and returns once it, the yard and the vault it enqueued are running. All
// three kinds' Perms.Manage is batcave:manage (F5-18 M1). The patrol and the yard are
// cancelable by anyone who holds batcave:run and batcave:manage; the vault's
// Perms.Cancel is batcave:vault, so it also needs batcave:manage beside it.
func patrolTree(t *testing.T) (g *rig, patrolID, vaultID string) {
	t.Helper()
	started := make(chan tasks.RunID, 4)
	leaf := func(kind tasks.Kind, edit func(*tasks.Permissions)) tasks.Definition {
		perms := tasks.Permissions{Start: rbac.Need(scopeRun), Manage: rbac.Need(scopeBatcaveManage)}
		if edit != nil {
			edit(&perms)
		}
		return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
			Title: "Hold the " + string(kind), Effects: tasks.Writes(tasks.Res("batcave", string(kind))),
			Perms: perms, Resume: tasks.ResumeContinue, Cancel: tasks.Cooperative(time.Second),
			Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
				started <- rc.RunID()
				<-rc.Context().Done()
				return struct{}{}, context.Cause(rc.Context())
			}})
	}
	patrol := tasks.Task("batcave.patrol", tasks.TaskSpec[struct{}, struct{}]{
		Title: "Patrol the Batcave", Effects: tasks.Writes(tasks.Res("batcave", "patrol")),
		Perms: tasks.Permissions{Start: rbac.Need(scopeRun), Manage: rbac.Need(scopeBatcaveManage)}, Resume: tasks.ResumeContinue, Cancel: tasks.Cooperative(time.Second),
		Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
			for _, k := range []tasks.Kind{"batcave.yard", "batcave.vault"} {
				if _, err := rc.Enqueue(k, struct{}{}); err != nil {
					return struct{}{}, err
				}
			}
			started <- rc.RunID()
			<-rc.Context().Done()
			return struct{}{}, context.Cause(rc.Context())
		}})
	all := []tasks.Definition{patrol, leaf("batcave.yard", nil),
		leaf("batcave.vault", func(p *tasks.Permissions) { p.Cancel = rbac.Need(scopeVault) })}
	g = realRigWith(t, all, scopeVault)
	rs := g.do(req{method: "POST", path: "/definitions/batcave.patrol/runs", body: `{"mode": "live"}`, as: session("bruce", scopeRun, scopeSee)})
	var pv runDTO
	decodeAsync(t, rs, &pv)
	for range 3 {
		<-started
	}
	var kids struct {
		Runs []runDTO `json:"runs"`
	}
	decode(t, g.do(req{method: "GET", path: "/runs?parent=" + pv.ID, as: session("bruce", scopeRun, scopeSee, scopeViewAll)}), &kids)
	for _, k := range kids.Runs {
		if k.Kind == "batcave.vault" {
			vaultID = k.ID
		}
	}
	if vaultID == "" {
		t.Fatalf("no vault among the patrol's children: %+v", kids.Runs)
	}
	return g, pv.ID, vaultID
}

// cancelOf is the cancel request for run id as by.
func cancelOf(id string, by *auth.Principal) req {
	return req{method: "POST", path: "/runs/" + id + "/cancel", as: by}
}

// TestExecutor_CancelSkipsAreAuditedThroughHTTP (F5-18 C6, the cancel authority
// ruling): lucius, holding batcave:manage, may cancel the patrol and the yard it
// enqueued but not the vault (its Perms.Cancel is batcave:vault). The
// route answers 200, the vault keeps running, and the core.task.cancel record
// names the skipped run. A holder of the vault's scope skips nothing, and its
// record has no skipped list.
func TestExecutor_CancelSkipsAreAuditedThroughHTTP(t *testing.T) {
	t.Run("a caller who may not cancel the vault", func(t *testing.T) {
		g, patrolID, vaultID := patrolTree(t)
		lucius := session("lucius", scopeRun, scopeSee, scopeViewAll, scopeBatcaveManage)
		if rec := g.do(cancelOf(patrolID, lucius)); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body.String())
		}
		if len(g.aud.recorded) != 1 {
			t.Fatalf("recorded = %+v", g.aud.recorded)
		}
		e := g.aud.recorded[0]
		skipped, _ := e.Details["skipped"].([]string)
		if e.Action != "core.task.cancel" || string(e.Target.ID) != patrolID || len(skipped) != 1 || skipped[0] != vaultID {
			t.Fatalf("record = %+v, want core.task.cancel of %s with skipped [%s]", e, patrolID, vaultID)
		}
		var v runDTO
		decode(t, g.do(req{method: "GET", path: "/runs/" + vaultID, as: lucius}), &v)
		if v.State != string(tasks.StateRunning) {
			t.Fatalf("the vault is %s, want running", v.State)
		}
	})
	t.Run("a caller who may", func(t *testing.T) {
		g, patrolID, _ := patrolTree(t)
		if rec := g.do(cancelOf(patrolID, session("lucius", scopeRun, scopeSee, scopeVault, scopeViewAll, scopeBatcaveManage))); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body.String())
		}
		if len(g.aud.recorded) != 1 {
			t.Fatalf("recorded = %+v", g.aud.recorded)
		}
		if _, has := g.aud.recorded[0].Details["skipped"]; has {
			t.Fatalf("a cancel that skipped nothing lists skipped runs: %+v", g.aud.recorded[0].Details)
		}
	})
}

// TestExecutor_CancelAuditFollowsTheExecutorsActorRule (S2): the route audits a cancel
// unless the caller is the run's own actor, judged on the whole stamped Actor the
// executor stores, user and credential class. Bruce signed in with a session when he
// started the patrol; the same user with an API key is another actor, and the same
// user in a session is the owner. Being the owner only spares the audit record: it
// gives no reach over the descendants (F5-18 M1, owner ruling 2026-11-22), so an
// owner without the vault's scope skips the vault, and that skip is audited.
func TestExecutor_CancelAuditFollowsTheExecutorsActorRule(t *testing.T) {
	t.Run("the same user over an API key, who skips the vault", func(t *testing.T) {
		g, patrolID, vaultID := patrolTree(t)
		key := who("bruce", auth.MethodAPIKey, scopeRun, scopeSee, scopeViewAll, scopeBatcaveManage)
		if rec := g.do(cancelOf(patrolID, key)); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body.String())
		}
		if len(g.aud.recorded) != 1 {
			t.Fatalf("the vault was skipped but the records are %+v, want one core.task.cancel", g.aud.recorded)
		}
		if skipped, _ := g.aud.recorded[0].Details["skipped"].([]string); len(skipped) != 1 || skipped[0] != vaultID {
			t.Fatalf("record = %+v, want skipped [%s]", g.aud.recorded[0], vaultID)
		}
	})
	t.Run("the same user over an API key, who skips nothing", func(t *testing.T) {
		g, patrolID, _ := patrolTree(t)
		key := who("bruce", auth.MethodAPIKey, scopeRun, scopeSee, scopeVault, scopeViewAll, scopeBatcaveManage)
		if rec := g.do(cancelOf(patrolID, key)); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body.String())
		}
		if len(g.aud.recorded) != 1 {
			t.Fatalf("records = %+v, want one core.task.cancel: a key is not the session that started the run", g.aud.recorded)
		}
	})
	t.Run("the same user in a session is the owner and is not audited", func(t *testing.T) {
		g, patrolID, _ := patrolTree(t)
		if rec := g.do(cancelOf(patrolID, session("bruce", scopeRun, scopeSee, scopeVault, scopeViewAll, scopeBatcaveManage))); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body.String())
		}
		if len(g.aud.recorded) != 0 {
			t.Fatalf("records = %+v, want none for the run's own actor", g.aud.recorded)
		}
	})
	t.Run("the owner in a session without the vault's scope skips it, audited", func(t *testing.T) {
		g, patrolID, vaultID := patrolTree(t)
		if rec := g.do(cancelOf(patrolID, session("bruce", scopeRun, scopeSee, scopeViewAll, scopeBatcaveManage))); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d\n%s", rec.Code, rec.Body.String())
		}
		if len(g.aud.recorded) != 1 {
			t.Fatalf("records = %+v, want one core.task.cancel: the owner has no reach over the vault", g.aud.recorded)
		}
		if skipped, _ := g.aud.recorded[0].Details["skipped"].([]string); len(skipped) != 1 || skipped[0] != vaultID {
			t.Fatalf("record = %+v, want skipped [%s]", g.aud.recorded[0], vaultID)
		}
	})
}

// TestExecutor_ARepeatCancelThatSkippedAgainIsAudited (S2): lucius cancels twice. The
// second finds the patrol already canceled and answers 404 (HEAD's repeat-cancel
// rule), but it ran the cascade again and left the vault running again: the action
// has an audit record of its own, with the skipped list.
func TestExecutor_ARepeatCancelThatSkippedAgainIsAudited(t *testing.T) {
	g, patrolID, vaultID := patrolTree(t)
	lucius := session("lucius", scopeRun, scopeSee, scopeViewAll, scopeBatcaveManage)
	if rec := g.do(cancelOf(patrolID, lucius)); rec.Code != http.StatusOK {
		t.Fatalf("first cancel = %d\n%s", rec.Code, rec.Body.String())
	}
	// The patrol is running and its cancel is cooperative, so the first cancel
	// only asks it to stop: the run is canceled once its body returns. The repeat
	// must meet a canceled run, or it is a second stop request of a run still
	// stopping and answers 200 (the -race ordering seen on core/4).
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pv runDTO
		decode(t, g.do(req{method: "GET", path: "/runs/" + patrolID, as: lucius}), &pv)
		if pv.State == string(tasks.StateCanceled) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the patrol is %q 10s after the first cancel, want canceled", pv.State)
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec := g.do(cancelOf(patrolID, lucius))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("repeat cancel = %d, want 404 (the run is already canceled)\n%s", rec.Code, rec.Body.String())
	}
	if len(g.aud.recorded) != 2 {
		t.Fatalf("records = %+v, want one per cancel that acted", g.aud.recorded)
	}
	if skipped, _ := g.aud.recorded[1].Details["skipped"].([]string); len(skipped) != 1 || skipped[0] != vaultID {
		t.Fatalf("the repeat's record = %+v, want skipped [%s]", g.aud.recorded[1], vaultID)
	}
}

func TestBackgroundRelayThroughHTTP(t *testing.T) {
	const kind = "core.outbox.relay"
	def := tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
		Title: "Relay", Background: true, Resume: tasks.ResumeFromZero,
		Effects: tasks.ReadOnly(tasks.Res("core", "outbox")),
		Perms:   tasks.Permissions{Start: rbac.Need(scopeManage), Manage: rbac.Need(scopeManage)},
		Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
			<-rc.Context().Done()
			return struct{}{}, rc.Context().Err()
		},
	})
	g := realRigWith(t, []tasks.Definition{def})
	admin := session("alfred", scopeManage, scopeView, "core:system.manage")
	var run runDTO
	decodeAsync(t, g.do(req{method: "POST", path: "/definitions/" + kind + "/runs", as: admin}), &run)
	for path, want := range map[string]int{"/runs": 0, "/runs?kind=" + kind: 1} {
		var page struct {
			Runs []runDTO `json:"runs"`
		}
		decode(t, g.do(req{method: "GET", path: path, as: admin}), &page)
		if len(page.Runs) != want || (want == 1 && page.Runs[0].ID != run.ID) {
			t.Fatalf("%s returned unexpected runs %v", path, page.Runs)
		}
	}
	if rec := g.do(cancelOf(run.ID, session("bruce", scopeManage, scopeView))); rec.Code != http.StatusForbidden {
		t.Fatalf("ordinary manager cancel = %d: %s", rec.Code, rec.Body)
	}
	if rec := g.do(cancelOf(run.ID, admin)); rec.Code != http.StatusOK {
		t.Fatalf("admin cancel = %d: %s", rec.Code, rec.Body)
	}
}
