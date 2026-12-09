// file: core/kernel/diagnostics_wire.go
// version: 0.1.0
// guid: 407018dc-3f7d-4571-a4d9-82c321a615fd
// last-edited: 2026-11-20

package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"time"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/health/sysinfo"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/internal/healthhttp"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The kernel's diagnostics adapters (seams.d/F8-03.md, "Follow-ups for
// F8-04" items 4 and 5): what diagnostics.Config and healthhttp.Deps take from
// the kernel's services, and the wiring F8-04a added below them, which builds
// the exporter and hands the health routes their collaborators. Each adapter
// takes its service through a one-method seam, so the boot passes the real
// services (auth.Service, rbac.Service, the executor, the RunStore, the
// router).

// diagnosticsUsers is the auth.Service method ViewerFor reads.
type diagnosticsUsers interface {
	User(ctx context.Context, id auth.UserID) (*auth.User, error)
}

// Each seam is asserted against the real service the F8-04 fold will pass, so
// a change to the service's method fails the build here, not at the fold. The
// test doubles satisfy the seams by shape alone and would not notice.
var (
	_ diagnosticsUsers = (*auth.Service)(nil)
	_ checkerCompiler  = (*rbac.Service)(nil)
	_ exportStarter    = tasks.Client(nil)
	_ runRecords       = tasks.RunStore(nil)
	_ routeLister      = (*httpapi.Router)(nil)
)

// checkerCompiler is rbac.Service.Compile: it resolves the named roles'
// patterns and compiles them through authz.Compile.
type checkerCompiler interface {
	Compile(in rbac.CheckerInput) rbac.Checker
}

// errNoDiagnosticsViewer is ViewerFor's refusal of a run whose actor is not
// an active person: a system actor, an unknown user, or one who is disabled,
// pending or the _system attribution user. The run fails and writes nothing.
var errNoDiagnosticsViewer = errors.New("kernel: diagnostics run has no active person to read as")

// diagnosticsViewerFor is diagnostics.Config.ViewerFor (F8-03 obligation 4).
// It resolves the run's stamped actor to the person's CURRENT roles and
// compiles them with Interactive set by auth.Method.Interactive(), which is
// true only for actor.AuthMethod "session". Every other method, "token",
// "session_delegated", "auth_disabled" or one nobody classified, gets the
// non-interactive checker, so an administrator's API key never reaches a
// Sensitive scope (core:backup.restore and the rest) that only the live
// interactive checker admits. A key's own scopes are not on the actor; the
// start route's request-time snapshot (ExportParams.Perms) narrows what this
// returns, and never widens it.
//
// A nil users or rbac yields a nil function, which diagnostics.New refuses,
// so boot fails closed.
func diagnosticsViewerFor(users diagnosticsUsers, rb checkerCompiler) func(context.Context, tasks.Actor) (diagnostics.Viewer, error) {
	if users == nil || rb == nil {
		return nil
	}
	return func(ctx context.Context, actor tasks.Actor) (diagnostics.Viewer, error) {
		if actor.UserID == "" {
			return diagnostics.Viewer{}, fmt.Errorf("%w: the actor names no user", errNoDiagnosticsViewer)
		}
		u, err := users.User(ctx, auth.UserID(actor.UserID))
		if err != nil {
			return diagnostics.Viewer{}, fmt.Errorf("%w: %w", errNoDiagnosticsViewer, err)
		}
		if u == nil || u.Status != auth.StatusActive {
			return diagnostics.Viewer{}, fmt.Errorf("%w: the user is not active", errNoDiagnosticsViewer)
		}
		c := rb.Compile(rbac.CheckerInput{Roles: u.Roles, Interactive: auth.Method(actor.AuthMethod).Interactive()})
		if c == nil {
			return diagnostics.Viewer{}, fmt.Errorf("%w: no checker", errNoDiagnosticsViewer)
		}
		return diagnostics.Viewer{ActorID: actor.UserID, Can: c.Has}, nil
	}
}

// exportStarter is tasks.Client.Start (the executor): it stamps the run's
// actor from the request principal in ctx (taskhttp.Principal, COR-21).
type exportStarter interface {
	Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error)
}

// diagnosticsEnqueuer is healthhttp.Enqueuer over the executor.
type diagnosticsEnqueuer struct{ tasks exportStarter }

var _ healthhttp.Enqueuer = diagnosticsEnqueuer{}

// errExportActor is a start whose params, requester and request principal do
// not name the same person. The executor stamps the run from the principal
// and the exporter refuses a run whose params name anyone else
// (diagnostics.ErrActorMismatch), so the mismatch is refused here, before a
// run that could only fail is queued.
var errExportActor = errors.New("kernel: diagnostics start names a different person than the request")

// EnqueueExport starts core.diagnostics.export in Live mode (a ReadOnly kind)
// for requestedBy, whose principal must be the one in ctx: the run's stamped
// actor is that principal, so it equals requestedBy.
func (e diagnosticsEnqueuer) EnqueueExport(ctx context.Context, p diagnostics.ExportParams, requestedBy string) (string, error) {
	if e.tasks == nil {
		return "", errors.New("kernel: diagnostics enqueuer has no executor")
	}
	pr, ok := auth.PrincipalFrom(ctx)
	if requestedBy == "" || p.ActorID != requestedBy || !ok || pr == nil || pr.User == nil || string(pr.User.ID) != requestedBy {
		return "", errExportActor
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("kernel: diagnostics params: %w", err)
	}
	ref, err := e.tasks.Start(ctx, diagnostics.ExportKind, tasks.StartRequest{
		Mode: tasks.ModeRequestLive, Params: raw, Trigger: tasks.TriggerManual,
	})
	if err != nil {
		return "", err
	}
	return string(ref.ID), nil
}

// runRecords is tasks.RunStore.Get. The download reads the stored record, not
// tasks.Client.Get: the client hides a run its caller may not view
// (core:tasks.view), and the route has already checked core:system.manage
// and limits the bundle to its own actor, so a downloader without
// core:tasks.view must still find their own run.
type runRecords interface {
	Get(ctx context.Context, id tasks.RunID) (tasks.RunRecord, error)
}

// diagnosticsRuns is healthhttp.Runs over the run store.
type diagnosticsRuns struct{ store runRecords }

var _ healthhttp.Runs = diagnosticsRuns{}

// Run reads one core.diagnostics.export run. An unknown ID and a run of any
// other kind are both healthhttp.ErrRunNotFound (404), so the route never
// tells a stranger what other runs exist. ActorID is the actor the executor
// stamped on the run, never the params. File is set only for a succeeded run,
// and only when its stored result names the run's own bundle file
// (diagnostics.BundleFile); a result naming any other file is an error.
func (r diagnosticsRuns) Run(ctx context.Context, id string) (healthhttp.Run, error) {
	if r.store == nil {
		return healthhttp.Run{}, errors.New("kernel: diagnostics runs has no run store")
	}
	rec, err := r.store.Get(ctx, tasks.RunID(id))
	switch {
	case errors.Is(err, tasks.ErrRunNotFound):
		return healthhttp.Run{}, healthhttp.ErrRunNotFound
	case err != nil:
		return healthhttp.Run{}, fmt.Errorf("kernel: diagnostics run %s: %w", id, err)
	case rec.Kind != diagnostics.ExportKind || rec.ID != tasks.RunID(id):
		return healthhttp.Run{}, healthhttp.ErrRunNotFound
	}
	out := healthhttp.Run{ActorID: rec.Actor.UserID}
	if rec.State != tasks.StateSucceeded {
		return out, nil
	}
	var res diagnostics.ExportResult
	if err := json.Unmarshal(rec.Result, &res); err != nil {
		return healthhttp.Run{}, fmt.Errorf("kernel: diagnostics run %s: result: %w", id, err)
	}
	if want := diagnostics.BundleFile(id); res.File != want {
		return healthhttp.Run{}, fmt.Errorf("kernel: diagnostics run %s: result names %q, not its bundle %q", id, res.File, want)
	}
	out.File = res.File
	return out, nil
}

// routeLister is httpapi.Router.Routes.
type routeLister interface {
	Routes() iter.Seq[httpapi.RouteInfo]
}

// diagnosticsRoutePatterns is diagnostics.Config.RoutePatterns: on each call
// it reads the router's routes and returns, for each, "METHOD PATTERN" (when
// the route has a method) and "PATTERN", once each, in route order. A route
// with no pattern is skipped. A nil router yields nil, which keeps no route
// value verbatim (every one is sanitized).
func diagnosticsRoutePatterns(r routeLister) func() []string {
	if r == nil {
		return nil
	}
	return func() []string {
		var out []string
		seen := map[string]bool{}
		add := func(s string) {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		for ri := range r.Routes() {
			if ri.Pattern == "" {
				continue
			}
			if ri.Method != "" {
				add(ri.Method + " " + ri.Pattern)
			}
			add(ri.Pattern)
		}
		return out
	}
}

// kernelDiagnostics is core.diagnostics as the boot wired it (F8-04a): the
// os.Root on core.diagnostics.dir, which the exporter writes, the download
// route reads and core.diagnostics.prune empties, the live section, and the
// exporter, built at P6 once the modules registered their sections.
type kernelDiagnostics struct {
	root     *os.Root
	settings *config.Handle[diagnosticsSettings]
	exp      *diagnostics.Exporter
}

// retention is core.diagnostics.retention, read on every call (the download
// and the prune read the live value).
func (d *kernelDiagnostics) retention() time.Duration { return d.settings.Get().Retention.Std() }

// diagnosticsDir resolves core.diagnostics.dir: an absolute value as is,
// otherwise against the database's parent directory, as core.backup.dir is
// (resolveBackupDir), with "diagnostics" for an empty value.
func diagnosticsDir(configured, dbPath string) string {
	if filepath.IsAbs(configured) {
		return configured
	}
	dir := cmp.Or(configured, "diagnostics")
	if dbPath == "" {
		return dir
	}
	return filepath.Join(filepath.Dir(dbPath), dir)
}

// openDiagnostics opens core.diagnostics.dir once (creating it 0700), for the
// identity boot's health routes at P5 and the export and prune kinds at P6.
// Only a boot with the layered config store has the section to read; every
// other boot gets an error, and the routes and kinds are not wired.
func (k *Kernel) openDiagnostics() (*kernelDiagnostics, error) {
	if k.diag != nil {
		return k.diag, nil
	}
	if k.cfgBoot == nil {
		return nil, errors.New("kernel: diagnostics: the config store is not built")
	}
	h, ok := handleOf[diagnosticsSettings](k.cfgBoot.handles)
	if !ok {
		return nil, errors.New("kernel: diagnostics: the core.diagnostics section is not registered")
	}
	dir := diagnosticsDir(h.Get().Dir, k.cfg.StoragePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("kernel: diagnostics: create %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("kernel: diagnostics: open %s: %w", dir, err)
	}
	k.diag = &kernelDiagnostics{root: root, settings: h}
	return k.diag, nil
}

// closeDiagnostics releases the directory handle; a no-op when none was
// opened.
func (k *Kernel) closeDiagnostics() error {
	if k.diag == nil || k.diag.root == nil {
		return nil
	}
	err := k.diag.root.Close()
	k.diag.root = nil
	return err
}

// diagnosticsRoots are the app's library roots (Config.DiagnosticsRoots),
// which the bundle and the health route's detail text write as
// "<root:NAME>"; nil, which writes every location "<path>", when the app
// names none.
func (k *Kernel) diagnosticsRoots() []diagnostics.PathRoot {
	if k.cfg.DiagnosticsRoots == nil {
		return nil
	}
	return k.cfg.DiagnosticsRoots()
}

// diagnosticsDefinitions are core.diagnostics.export over the native exporter
// and core.diagnostics.prune, registered by registerCoreKinds at P6 when the
// app declared the identity boot: the exporter resolves the run's actor
// through auth and rbac (diagnosticsViewerFor), which only that boot builds.
// The exporter's sections are core's and then the enabled modules'
// (Registrar.Diagnostics), so it is built here, after the modules registered.
// Any problem fails the boot: a boot that mounts the diagnostics routes and
// cannot build what they start is not one to serve.
func (k *Kernel) diagnosticsDefinitions(ctx context.Context) ([]tasks.Definition, error) {
	if !k.identityBootDeclared() {
		return nil, nil
	}
	if k.ident == nil || k.ident.svc.Auth == nil || k.ident.svc.RBAC == nil {
		return nil, errors.New("kernel: diagnostics: the identity services are not built (P5 has not run)")
	}
	d, err := k.openDiagnostics()
	if err != nil {
		return nil, err
	}
	var contrib []diagnostics.Contributor
	for _, e := range k.entries {
		if e.enabled && len(e.rec.Diagnostics) > 0 {
			contrib = append(contrib, moduleSections(e.rec.Diagnostics))
		}
	}
	cfg := diagnostics.Config{
		Root:          d.root,
		ViewerFor:     diagnosticsViewerFor(k.ident.svc.Auth, k.ident.svc.RBAC),
		Sources:       k.diagnosticsSources(),
		Contributors:  contrib,
		Redactor:      k.redactor,
		Roots:         k.diagnosticsRoots(),
		RoutePatterns: diagnosticsRoutePatterns(k.router),
		Now:           bootClock(ctx),
		App:           k.cfg.AppID,
		Version:       k.cfg.Version,
		MaxFileBytes:  int64(d.settings.Get().MaxFileBytes),
	}
	if k.healthMx != nil {
		cfg.Metrics = k.healthMx
	}
	exp, err := diagnostics.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("kernel: diagnostics: %w", err)
	}
	d.exp = exp
	return []tasks.Definition{
		diagnostics.ExportTask(exp),
		diagnostics.PruneTask(d.root, d.retention, bootClock(ctx)),
	}, nil
}

// moduleSections is one module's Registrar.Diagnostics sections as the
// exporter's Contributor.
type moduleSections []diagnostics.Section

func (m moduleSections) Sections() []diagnostics.Section { return m }

// diagnosticsSources are core's own sections the kernel can feed today: the
// host and process facts (core.system) and the health snapshot with its
// detail (core.health). The rest of 5H.3.5's core sections (config, tasks,
// storage, outbox, logs, metrics) have no producer yet and are left out (a
// nil source drops its section).
func (k *Kernel) diagnosticsSources() diagnostics.CoreSources {
	src := diagnostics.CoreSources{
		System: func(ctx context.Context, _ diagnostics.Viewer) (any, error) {
			info := sysinfo.Collect(ctx, nil)
			info.App = k.cfg.AppID
			return info, nil
		},
	}
	if reg := k.healthReg; reg != nil {
		src.Health = func(context.Context, diagnostics.Viewer) (any, error) { return reg.Snapshot(), nil }
	}
	return src
}

// healthDiagnosticsDeps are the diagnostics collaborators of the health
// routes (healthhttp.Deps), over the directory openDiagnostics opened: the
// start goes to the executor and the download reads the run store, both
// resolved when a request arrives (the routes mount at P5, the executor is
// built at P7), and the retention is the live core.diagnostics.retention. A
// boot whose directory cannot be opened leaves them unset, which answers 503.
func (k *Kernel) healthDiagnosticsDeps(d *healthhttp.Deps) error {
	kd, err := k.openDiagnostics()
	if err != nil {
		return err
	}
	d.Bundles = kd.root
	d.Retention = kd.retention
	d.Enqueuer = diagnosticsEnqueuer{tasks: lateExportStarter{k: k}}
	d.Runs = diagnosticsRuns{store: lateRunRecords{k: k}}
	return nil
}

// errDiagnosticsNoTasks is a diagnostics start or download on a boot whose
// tasks switch is off or whose executor was not built: there is nothing to run
// the export. It is a function so every refusal gets its own value.
func errDiagnosticsNoTasks() error {
	return httpapi.Unavailable("diagnostics is not available: the task executor is not running", 5*time.Second)
}

// lateExportStarter is the executor's Start, resolved per call.
type lateExportStarter struct{ k *Kernel }

func (s lateExportStarter) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	kt := s.k.tasks
	if kt == nil || kt.exec == nil || s.k.diag == nil || s.k.diag.exp == nil {
		return tasks.RunRef{}, errDiagnosticsNoTasks()
	}
	return kt.exec.Start(ctx, kind, req)
}

// lateRunRecords is the run store's Get, resolved per call.
type lateRunRecords struct{ k *Kernel }

func (s lateRunRecords) Get(ctx context.Context, id tasks.RunID) (tasks.RunRecord, error) {
	kt := s.k.tasks
	if kt == nil || kt.stores.Runs == nil {
		return tasks.RunRecord{}, errDiagnosticsNoTasks()
	}
	return kt.stores.Runs.Get(ctx, id)
}
