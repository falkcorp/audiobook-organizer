// file: core/module/registrar.go
// guid: b007ae28-2b2a-42a1-aa5a-047aa14d3b77

package module

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Registrar is handed to Module.Register (06 §6.4.3). It is not
// goroutine-safe and is closed when Register returns; calls after that record
// ProblemRegistrarClosed and take no effect. Methods record problems rather
// than return errors (A4); Err reports them. Nothing recorded here takes
// effect before P7 (A8). These are the R1 members, Tasks and Resources (F2),
// Topics and Subscribe (the identity flip's events surface, recorded
// only until F4-08's boot wiring reads them), Lanes, ChangeSink and Health
// (the tasks flip, F5-18), StartupSteps (the kernel adds them to its
// startup table at P7, F8-04a), Backup (core backup archives the artifacts,
// F8-04a), Diagnostics (the diagnostics bundle writes the sections,
// F8-04a), and Adapter, AICapability and DerivedIndex (F7, recorded only until
// F7-09's flip hands them to the integrations Registry, the ai Router and P7's
// derived-index check); the rest arrive with their packages (06 §6.4.10).
type Registrar struct {
	id       ID
	ctx      context.Context
	deps     Deps
	http     *httpapi.Group
	settings map[config.Path]any
	compat   func(auth.MethodSpec) auth.Compat
	ai       func(module string, spec ai.CapabilitySpec) (ai.Capability, error)

	mu         sync.Mutex // guards closed, problems and deps.AuthCompat against a late call from another goroutine
	closed     bool
	problems   []Problem
	rec        Registrations
	afterClose func(Problem)
}

// RegistrarConfig is what the kernel hands NewRegistrar. Kernel-only.
type RegistrarConfig struct {
	Context context.Context // derived from app.New's ctx, cancelled when New returns
	Deps    Deps            // Deps.Module is the module's ID
	HTTP    *httpapi.Group  // the module's group, httpapi.Router.ModuleGroup(id)
	// Settings holds one entry per section the module's Manifest.Settings
	// declares, keyed by path: the live *config.Handle[T] the kernel
	// registered at P3, or nil when no live handle exists (app.Describe, a
	// boot without core config). module.Setting reads it: a path absent
	// here is an undeclared section.
	Settings map[config.Path]any
	// AfterClose, when set, receives each ProblemRegistrarClosed recorded
	// after Close, which no Err call reads any more: the kernel logs it.
	AfterClose func(Problem)
	// Compat returns the auth.Compat handle bound to a method this module
	// registered with Registrar.AuthMethod (the kernel hands the specs to auth
	// at P7, so the handle it returns here is late-bound: it refuses until
	// then). Registrar.Deps().AuthCompat is it for the module's first
	// registered method from that call on, and nil before it, so the field is
	// non-nil only for a module that registered one (SEC-1). nil: no module
	// gets a handle (app.Describe, an app that did not declare the identity
	// flip).
	Compat func(auth.MethodSpec) auth.Compat
	// AI registers a capability in the ai Router's catalog (ai.Router
	// .RegisterCapability) and returns its handle: Registrar.AICapability calls
	// it with the module's ID. nil: no router is built (app.Describe, and every
	// boot until F7-09's flip wires it), and AICapability validates and records
	// the spec and returns the zero handle.
	AI func(module string, spec ai.CapabilitySpec) (ai.Capability, error)
}

// Registrations is what one module recorded. Kernel-only: the kernel reads
// it from Close and consumes it in P7.
type Registrations struct {
	Mounts        []httpapi.LegacyMount
	AuthMethods   []auth.MethodSpec
	PathRules     []log.PathRule
	OtherUserData log.OtherUserPredicate // nil when none was registered
	Hooks         []Hook
	Workers       []Worker
	// Tasks are the definitions the module registered, in call order, and
	// Resources the resource kinds it declared (F2): recorded only, checked
	// at P7 (kernel/tasks.go).
	Tasks     []tasks.Definition
	Resources []string
	// Topics are the catalog entries the module declared and Subscriptions
	// its bus subscriptions, each in call order (Registrar.Topics,
	// Registrar.Subscribe). Recorded as declared: the kernel declares the
	// topics and then the subscriptions on the events bus at P7, which
	// refuses a bad entry (kernelEvents.declare, kernelEvents.subscribe).
	Topics        []events.TopicSpec
	Subscriptions []events.Subscription
	// Lanes are the remote work lanes the module declared and ChangeSink its
	// change journal, nil when it registered none (F5-18): recorded only,
	// handed to the executor when the kernel builds it at P7.
	Lanes      []tasks.Lane
	ChangeSink tasks.ChangeSink
	// Health are the components the module declared with Registrar.Health,
	// in call order: the kernel registers them with the health registry at P7
	// and binds Deps.Health's reporters to them.
	Health []health.Check
	// StartupSteps are the module's rows of the startup table, in call order
	// (Registrar.StartupSteps). The kernel adds them to its health.Startup
	// next to health.CoreStartupSteps() at P7 (05-health §5H.3.2).
	StartupSteps []health.StartupStep
	// Backup are the artifacts outside storage the module declared, in call
	// order (Registrar.Backup): every archive core backup writes captures the
	// enabled modules' artifacts (05-backup §5B.3.2).
	Backup []backup.Artifact
	// Diagnostics are the diagnostics bundle sections the module declared, in
	// call order (Registrar.Diagnostics): core.diagnostics.export writes the
	// enabled modules' sections after core's own (05-health §5H.3.5).
	Diagnostics []diagnostics.Section
	// OutboxHandlers are the module's outbox consumers, in call order
	// (Registrar.OutboxHandler). Recorded as declared: the kernel declares
	// every manifest's OutboxConsumers first and then registers these with the
	// outbox at P7, which refuses a name the manifest did not list, a topic that
	// is not Durable and a second handler of one name.
	OutboxHandlers []outbox.Handler
	// Adapters are the integration adapters the module ships, in call order
	// (Registrar.Adapter): the kernel registers them with the integrations
	// Registry under the module's origin after every Register, before the
	// Registry loads (05-metadata M1.4 step 1). Recorded only until F7-09.
	Adapters []integrations.Descriptor
	// AICapabilities are the specs the module registered with
	// Registrar.AICapability, in call order, each one the ai Router accepted
	// (or, with no router, that ai.ValidateCapability accepted). Recorded so a
	// router built without the module's Register (the cutover's validation
	// router, F7-09 R3) can be given the same catalog.
	AICapabilities []ai.CapabilitySpec
	// Derived are the module's derived-index registrations, in call order
	// (Registrar.DerivedIndex): P7 checks them against Manifest.Storage.Derived
	// and Run step (3a) loads or rebuilds each. Recorded only until F7-09.
	Derived []DerivedIndexRegistration
}

// DerivedIndexRegistration is one Registrar.DerivedIndex call: the index's
// module-relative name, its hooks and its rebuild task.
type DerivedIndexRegistration struct {
	Name  string
	Hooks storage.DerivedHooks
	Build tasks.Definition
	// RebuiltBy names the CORE task that rebuilds the index
	// (DerivedIndexRebuiltBy); Hooks and Build are then empty.
	RebuiltBy tasks.Kind
}

// NewRegistrar returns the registrar of one module's Register call.
// Kernel-only: apps never construct one (06 §6.4.6; the kernel builds the
// Registrar and Deps of each module, P6).
func NewRegistrar(c RegistrarConfig) *Registrar {
	ctx := c.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return &Registrar{id: c.Deps.Module, ctx: ctx, deps: c.Deps, http: c.HTTP,
		settings: c.Settings, afterClose: c.AfterClose, compat: c.Compat, ai: c.AI}
}

// Close ends registration and returns what was recorded. Kernel-only. It is
// idempotent and records nothing itself: every call returns the same
// registrations, so a module that calls Close inside Register loses nothing.
// Every other registrar call after Close records ProblemRegistrarClosed and
// takes no effect, and Err keeps reporting it.
func (r *Registrar) Close() Registrations {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	rec := r.rec
	rec.Mounts = slices.Clone(rec.Mounts)
	rec.AuthMethods = slices.Clone(rec.AuthMethods)
	rec.PathRules = slices.Clone(rec.PathRules)
	rec.Hooks = slices.Clone(rec.Hooks)
	rec.Workers = slices.Clone(rec.Workers)
	rec.Tasks = slices.Clone(rec.Tasks)
	rec.Resources = slices.Clone(rec.Resources)
	rec.Topics = slices.Clone(rec.Topics)
	rec.Subscriptions = slices.Clone(rec.Subscriptions)
	rec.Lanes = slices.Clone(rec.Lanes)
	rec.Health = slices.Clone(rec.Health)
	rec.StartupSteps = slices.Clone(rec.StartupSteps)
	rec.Backup = slices.Clone(rec.Backup)
	rec.Diagnostics = slices.Clone(rec.Diagnostics)
	rec.OutboxHandlers = slices.Clone(rec.OutboxHandlers)
	rec.Adapters = slices.Clone(rec.Adapters)
	rec.AICapabilities = slices.Clone(rec.AICapabilities)
	rec.Derived = slices.Clone(rec.Derived)
	return rec
}

// record runs fn while open; after Close it records ProblemRegistrarClosed
// naming call instead, and hands it to RegistrarConfig.AfterClose.
func (r *Registrar) record(call string, fn func()) {
	r.mu.Lock()
	if r.closed {
		p := Problem{Module: r.id, Kind: ProblemRegistrarClosed,
			Detail: call + " called after Register returned; register everything inside Register"}
		r.problems = append(r.problems, p)
		after := r.afterClose
		r.mu.Unlock()
		if after != nil {
			after(p)
		}
		return
	}
	defer r.mu.Unlock()
	fn()
}

func (r *Registrar) problem(kind ProblemKind, format string, args ...any) {
	r.problems = append(r.problems, Problem{Module: r.id, Kind: kind, Detail: fmt.Sprintf(format, args...)})
}

// Context is derived from app.New's ctx: cancelled when app.New is cancelled
// or returns. Register uses it for its own reads (COR-24).
func (r *Registrar) Context() context.Context { return r.ctx }

// Deps returns the module-scoped dependency handles (see Deps for which are
// nil: Config, AuthCompat and, on an app that did not declare the identity
// flip, Auth, AuthAdmin and Audit). AuthCompat is set by the first AuthMethod
// call, so a Deps read before it has none.
func (r *Registrar) Deps() Deps {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deps
}

// HTTP returns the module's route group rooted at /api/<ID>/v1 (05-http-api
// §3.1). Register routes with httpapi.Handle(r.HTTP(), httpapi.Route{...},
// fn). Every route needs Perm (R6). A route registered after Register
// returned is never served (the router is built at P7) and records
// ProblemRegistrarClosed.
func (r *Registrar) HTTP() *httpapi.Group {
	r.record("HTTP", func() {})
	return r.http
}

// MountLegacy mounts an http.Handler on prefixes declared in
// Manifest.LegacyPrefixes, behind core's perimeter stages (05-http-api §8.2).
// m.Owner is set by the registrar. m.ServesSPA lets the mount own the "/"
// SPA fallback; at most one mount per app may set it (ProblemSPAOwner, P7).
// m.Auth must be httpapi.LegacyAuthCore; any other value records
// ProblemLegacyAuth (SEC2-17). The manifest half (Routes, OwnAuth) is R1-14's.
func (r *Registrar) MountLegacy(m httpapi.LegacyMount) {
	r.record("MountLegacy", func() {
		m.Owner = string(r.id)
		if m.Auth != httpapi.LegacyAuthCore {
			r.problem(ProblemLegacyAuth, "MountLegacy with Auth %d: set httpapi.LegacyAuthCore", m.Auth)
			return
		}
		r.rec.Mounts = append(r.rec.Mounts, m)
	})
}

// AuthMethod registers an authentication method of this module, named
// "<ID>.<name>" (05-authn §3.3). It refuses (ProblemAuthMethod) any spec
// that is Interactive, sets MayChangeCredentials or OwnerVerifier: only
// app.Options.Authenticators may carry those (SEC2-16). In R1 it only
// records the declaration, so P7's OwnAuth admission works before the auth
// service exists (SEC3-14); the kernel accepts at most one AppHandoff per app.
func (r *Registrar) AuthMethod(spec auth.MethodSpec) {
	r.record("AuthMethod", func() {
		var bad []string
		if name, ok := strings.CutPrefix(string(spec.Method), string(r.id)+"."); !ok || name == "" {
			bad = append(bad, fmt.Sprintf("method %q is not \"%s.<name>\"", spec.Method, r.id))
		}
		if spec.Interactive {
			bad = append(bad, "Interactive")
		}
		if spec.MayChangeCredentials {
			bad = append(bad, "MayChangeCredentials")
		}
		if spec.OwnerVerifier {
			bad = append(bad, "OwnerVerifier")
		}
		if len(bad) > 0 {
			r.problem(ProblemAuthMethod, "AuthMethod %q refused (%s): a module method is non-interactive and cannot change credentials or assert owner assurance; those belong in app.Options.Authenticators",
				spec.Method, strings.Join(bad, ", "))
			return
		}
		r.rec.AuthMethods = append(r.rec.AuthMethods, spec)
		if r.deps.AuthCompat == nil && r.compat != nil {
			r.deps.AuthCompat = r.compat(spec)
		}
	})
}

// LogPathRules adds the module's token-bearing path shapes to the kernel's
// Redactor (05-logging §3). Recorded only in R1-13: see the R1-13 seams for
// when the kernel's Redactor takes them.
func (r *Registrar) LogPathRules(p ...log.PathRule) {
	r.record("LogPathRules", func() { r.rec.PathRules = append(r.rec.PathRules, p...) })
}

// LogOtherUserData registers the predicate that classifies a system-journal
// record as naming another user's data (05-logging §3, §5). At most one per
// module; recorded from R1, consumed when the journal query lands.
func (r *Registrar) LogOtherUserData(pred log.OtherUserPredicate) {
	r.record("LogOtherUserData", func() {
		switch {
		case pred == nil:
			r.problem(ProblemInvalidRegistration, "LogOtherUserData(nil)")
		case r.rec.OtherUserData != nil:
			r.problem(ProblemInvalidRegistration, "LogOtherUserData called twice: at most one predicate per module")
		default:
			r.rec.OtherUserData = pred
		}
	})
}

// Hook registers a Start/Stop pair. Hooks of one module run in registration
// order on start and reverse order on stop. Name must be "<ID>.<name>" and
// unique (ProblemInvalidRegistration).
func (r *Registrar) Hook(h Hook) {
	r.record("Hook", func() {
		name, ok := strings.CutPrefix(h.Name, string(r.id)+".")
		switch {
		case !ok || name == "":
			r.problem(ProblemInvalidRegistration, "hook name %q is not \"%s.<name>\"", h.Name, r.id)
		case slices.ContainsFunc(r.rec.Hooks, func(o Hook) bool { return o.Name == h.Name }):
			r.problem(ProblemInvalidRegistration, "hook %q registered twice", h.Name)
		default:
			r.rec.Hooks = append(r.rec.Hooks, h)
		}
	})
}

// Worker registers a supervised long-running goroutine, started after all
// hooks have started and stopped (ctx cancelled) before any hook stops. A
// zero Policy is refused (ProblemWorkerPolicy); a missing Name or Run, or a
// Name used twice, is ProblemInvalidRegistration.
func (r *Registrar) Worker(w Worker) {
	r.record("Worker", func() {
		switch {
		case w.Policy != DegradeOnExit && w.Policy != StopAppOnExit:
			r.problem(ProblemWorkerPolicy, "worker %q: Policy must be DegradeOnExit or StopAppOnExit", w.Name)
		case w.Name == "" || w.Run == nil:
			r.problem(ProblemInvalidRegistration, "worker %q needs a Name and a Run func", w.Name)
		case slices.ContainsFunc(r.rec.Workers, func(o Worker) bool { return o.Name == w.Name }):
			r.problem(ProblemInvalidRegistration, "worker %q registered twice", w.Name)
		default:
			r.rec.Workers = append(r.rec.Workers, w)
		}
	})
}

// Tasks registers task definitions; kinds must be "<ID>.<name>". Schedules are
// part of each definition (tasks.Common.Schedule, bound with
// tasks.ScheduleFromConfig to a declared key in the module's own namespace,
// modules.<ID>.<subsystem>.schedules.<name>, no hyphens; the one
// schedule-key rule <owner>.<subsystem>.schedules.<name>, R2-7, 05-tasks
// 5T.3.8); there is no second timer API. It only records (06 §6.5.1 P6):
// P7 checks every kind against the manifest's TaskLedger and the
// registration rules of 05-tasks 5T.3.1, and a nil definition is
// ProblemInvalidRegistration.
func (r *Registrar) Tasks(defs ...tasks.Definition) {
	r.record("Tasks", func() {
		for _, d := range defs {
			if d == nil {
				r.problem(ProblemInvalidRegistration, "Tasks: a nil definition")
				continue
			}
			r.rec.Tasks = append(r.rec.Tasks, d)
		}
	})
}

// Resources declares the resource kinds this module owns (G8, 05-tasks
// 5T.3.4): a definition's Effects may name only these, in this module. A
// kind that is empty or declared twice is ProblemInvalidRegistration.
func (r *Registrar) Resources(kinds ...string) {
	r.record("Resources", func() {
		for _, k := range kinds {
			switch {
			case k == "":
				r.problem(ProblemInvalidRegistration, "Resources: an empty resource kind")
			case slices.Contains(r.rec.Resources, k):
				r.problem(ProblemInvalidRegistration, "Resources: kind %q declared twice", k)
			default:
				r.rec.Resources = append(r.rec.Resources, k)
			}
		}
	})
}

// Lanes declares the remote work lanes the module's tasks may name (05-tasks
// 5T.3.9). It only records (06 §6.5.1 P6): the kernel hands them to the
// executor at P7, which refuses a malformed or duplicate lane. A lane with an
// empty ID is ProblemInvalidRegistration here, and an ID declared twice by this
// module is too.
func (r *Registrar) Lanes(l ...tasks.Lane) {
	r.record("Lanes", func() {
		for _, ln := range l {
			switch {
			case ln.ID == "":
				r.problem(ProblemInvalidRegistration, "Lanes: a lane with no ID")
			case slices.ContainsFunc(r.rec.Lanes, func(o tasks.Lane) bool { return o.ID == ln.ID }):
				r.problem(ProblemInvalidRegistration, "Lanes: lane %q declared twice", ln.ID)
			default:
				r.rec.Lanes = append(r.rec.Lanes, ln)
			}
		}
	})
}

// ChangeSink registers the module's change journal (books: the operation-change
// journal and undo): tasks.Writer records every gated write's changes into it
// (05-tasks 5T.3.5). At most one per module: a second registration, and a nil
// sink, record ProblemChangeSinkDuplicate and ProblemInvalidRegistration. It
// only records; the kernel wires it into the executor at P7.
func (r *Registrar) ChangeSink(s tasks.ChangeSink) {
	r.record("ChangeSink", func() {
		switch {
		case s == nil:
			r.problem(ProblemInvalidRegistration, "ChangeSink(nil)")
		case r.rec.ChangeSink != nil:
			r.problem(ProblemChangeSinkDuplicate, "ChangeSink registered twice: at most one change journal per module")
		default:
			r.rec.ChangeSink = s
		}
	})
}

// Health declares the module's health components (05-health §5H.3.1): each
// check's ID must be "<ID>.<name>" in this module's namespace and unique among
// the module's own, else ProblemInvalidRegistration. It only records; the
// kernel registers the checks with the App's registry at P7 (where the
// registry refuses an ID another module or core already holds), and
// Deps.Health then hands the module the push Reporter of each. A task
// definition's Common.Ready names such a component (books: books.memdb), so a
// run that needs it is not dispatched before it reports Up.
func (r *Registrar) Health(c ...health.Check) {
	r.record("Health", func() {
		for _, ck := range c {
			name, ok := strings.CutPrefix(string(ck.ID), string(r.id)+".")
			switch {
			case !ok || name == "":
				r.problem(ProblemInvalidRegistration, "Health: component %q is not \"%s.<name>\"", ck.ID, r.id)
			case slices.ContainsFunc(r.rec.Health, func(o health.Check) bool { return o.ID == ck.ID }):
				r.problem(ProblemInvalidRegistration, "Health: component %q declared twice", ck.ID)
			default:
				r.rec.Health = append(r.rec.Health, ck)
			}
		}
	})
}

// Topics declares the module's entries in the ONE topic catalog (05-events
// §5E.3.1, SIMP-5): every bus or durable topic it publishes, with its schema,
// its read Permission, optional Visible filter and Durable, Notify and
// Realtime metadata. Build entries with events.NewTopic[T](name).Spec(...) or
// the outbox topic's Spec. Names are "<ID>.<noun>.<verb-past>.v<N>". It only
// records (06 §6.5.1 P6): the bus checks every name, permission and schema when
// the kernel declares the catalog at P7, and notify and realtime read the same
// catalog.
func (r *Registrar) Topics(t ...events.TopicSpec) {
	r.record("Topics", func() { r.rec.Topics = append(r.rec.Topics, t...) })
}

// Subscribe declares bus subscriptions built with events.On (the module's own
// topics or core.* topics, typed) or events.OnRaw (another module's topic by
// name, R3). They are frozen when Register returns and delivery begins at
// Bus.Open (06 §6.5.2, COR-8). It only records: the bus checks each one at P7,
// after every topic is declared.
func (r *Registrar) Subscribe(s ...events.Subscription) {
	r.record("Subscribe", func() { r.rec.Subscriptions = append(r.rec.Subscriptions, s...) })
}

// StartupSteps adds the module's rows to the startup table (05-health
// §5H.3.2): each row names a step the module runs through the kernel's
// health.Startup and the class a failure of it has. It only records (06 §6.5.1
// P6); the kernel adds the rows next to health.CoreStartupSteps() and refuses a
// row whose name another module or core already holds.
//
// A row health.Startup would refuse (an empty name, no class, a Fatal row with
// a token, a Degraded row without a valid token) or one whose name this module
// already registered is ProblemInvalidRegistration, and none of that call's rows
// is recorded: the call is all or none, as Startup.Add is. health.NewStartup is
// the one validator, so this check cannot drift from the table's own.
func (r *Registrar) StartupSteps(s ...health.StartupStep) {
	r.record("StartupSteps", func() {
		all := append(slices.Clone(r.rec.StartupSteps), s...)
		if _, err := health.NewStartup(nil, nil, all...); err != nil {
			r.problem(ProblemInvalidRegistration, "StartupSteps: %v", err)
			return
		}
		r.rec.StartupSteps = all
	})
}

// Backup declares module-owned artifacts outside storage (05-backup §5B.3.2;
// 06 §6.4.3). They are registrar calls, not manifest data, because their
// Snapshot and Restore hooks close over services built in Register. It only
// records (06 §6.5.1 P6); every archive core backup writes from P7 on captures
// the enabled modules' artifacts.
//
// An artifact's Name is "<ID>.<name>", so no two modules' names meet in the
// archive, and its Owner is the module's own storage owner (an empty Owner is
// filled in). Anything backup.CheckArtifact refuses, a name outside the module,
// another owner or a name this module already declared is
// ProblemInvalidRegistration, and none of that call's artifacts is recorded:
// the call is all or none, as StartupSteps is.
func (r *Registrar) Backup(a ...backup.Artifact) {
	r.record("Backup", func() {
		owner := storage.Owner(r.id)
		prefix := string(r.id) + "."
		all := slices.Clone(r.rec.Backup)
		var bad []string
		for _, art := range a {
			if art.Owner == "" {
				art.Owner = owner
			}
			switch {
			case art.Owner != owner:
				bad = append(bad, fmt.Sprintf("artifact %q names owner %q; a module's artifacts are its own owner's (%q)", art.Name, art.Owner, owner))
			case !strings.HasPrefix(art.Name, prefix) || art.Name == prefix:
				bad = append(bad, fmt.Sprintf("artifact %q: the name must be %q followed by the artifact's own", art.Name, prefix))
			case slices.ContainsFunc(all, func(o backup.Artifact) bool { return o.Name == art.Name }):
				bad = append(bad, fmt.Sprintf("artifact %q declared twice", art.Name))
			default:
				if err := backup.CheckArtifact(art); err != nil {
					bad = append(bad, err.Error())
				}
			}
			all = append(all, art)
		}
		if len(bad) > 0 {
			r.problem(ProblemInvalidRegistration, "Backup: %s", strings.Join(bad, "; "))
			return
		}
		r.rec.Backup = all
	})
}

// Diagnostics declares the module's sections of the diagnostics bundle
// (05-health §5H.3.5, the Contributor of 06's addition). It only records (06
// §6.5.1 P6); the kernel hands the enabled modules' sections to the exporter it
// builds for core.diagnostics.export, after core's own, and the exporter checks
// each against the rest at boot (diagnostics.New).
//
// A section's Name is "<ID>.<name>" in the bundle's grammar, so no two modules'
// sections meet in the zip; it needs a Write and a Perm, the requirement the
// viewer must meet for the section to be written and that the download checks
// again. A name outside the module, a malformed one, a missing Write, a zero
// Perm or a name this module already declared is ProblemInvalidRegistration,
// and none of that call's sections is recorded: the call is all or none, as
// Backup is.
func (r *Registrar) Diagnostics(s ...diagnostics.Section) {
	r.record("Diagnostics", func() {
		prefix := string(r.id) + "."
		all := slices.Clone(r.rec.Diagnostics)
		var bad []string
		for _, sec := range s {
			switch {
			case !strings.HasPrefix(sec.Name, prefix) || !diagnostics.ValidSectionName(sec.Name):
				bad = append(bad, fmt.Sprintf("section %q: the name must be %q followed by the section's own, in [a-z0-9_-] segments", sec.Name, prefix))
			case slices.ContainsFunc(all, func(o diagnostics.Section) bool { return o.Name == sec.Name }):
				bad = append(bad, fmt.Sprintf("section %q declared twice", sec.Name))
			case sec.Write == nil:
				bad = append(bad, fmt.Sprintf("section %q has no Write", sec.Name))
			case sec.Perm.IsZero():
				bad = append(bad, fmt.Sprintf("section %q has no Perm", sec.Name))
			}
			all = append(all, sec)
		}
		if len(bad) > 0 {
			r.problem(ProblemInvalidRegistration, "Diagnostics: %s", strings.Join(bad, "; "))
			return
		}
		r.rec.Diagnostics = all
	})
}

// OutboxHandler registers outbox consumers built with outbox.Consume,
// ConsumeTx, ConsumeIntoTask or the raw forms (06 §6.4.3). A module's handlers
// are ConsumeIntoTask only (core/archtest.OutboxModuleConsumersAreTasks);
// each consumer name must be listed in Manifest.OutboxConsumers and each
// topic must be a Durable catalog entry. It only records (06 §6.5.1 P6): the
// kernel registers the handlers at P7, after every consumer name and topic is
// declared, and delivery begins when the relay starts (06 §6.5.2).
func (r *Registrar) OutboxHandler(h ...outbox.Handler) {
	r.record("OutboxHandler", func() { r.rec.OutboxHandlers = append(r.rec.OutboxHandlers, h...) })
}

// Adapter registers an integration adapter the module ships (05-metadata
// M1.3, 06 §6.4.3); core adapters are enabled in app.Options.Adapters instead.
// d comes from a kind package's typed constructor (download.Adapter,
// metadata.Adapter, ...). It only records (06 §6.5.1 P6): the kernel registers
// the module's adapters with the integrations Registry under the module's
// origin after every Register and before the Registry loads, and the Registry
// checks the settings schema and the build func then.
//
// What can be checked here is: the adapter ID is "<ID>.<name>" with this
// module's ID as its prefix, the kind is one of integrations.Kinds, and this
// module has not registered the ID already. A breach is ProblemAdapter and the
// descriptor is not recorded.
func (r *Registrar) Adapter(d integrations.Descriptor) {
	r.record("Adapter", func() {
		m := d.Meta()
		switch {
		case m.ID.Validate() != nil:
			r.problem(ProblemAdapter, "Adapter: %v", m.ID.Validate())
		case m.ID.Prefix() != string(r.id):
			r.problem(ProblemAdapter, "Adapter %s: a module's adapter ID is \"%s.<name>\"; core.* adapters come only from app.Options.Adapters", m.ID, r.id)
		case !m.Kind.Valid():
			r.problem(ProblemAdapter, "Adapter %s: kind %q is not one of %v", m.ID, m.Kind, integrations.Kinds())
		case slices.ContainsFunc(r.rec.Adapters, func(o integrations.Descriptor) bool { return o.Meta().ID == m.ID }):
			r.problem(ProblemAdapter, "Adapter %s registered twice", m.ID)
		default:
			r.rec.Adapters = append(r.rec.Adapters, d)
		}
	})
}

// AICapability declares one of the module's AI capabilities in the ai Router's
// catalog (05-ai; 06 §6.4.3) and returns its handle, the zero handle on error.
// The spec is checked by ai.ValidateCapability, the router's own rule (the ID
// is "<ID>.<name>", a known kind and features, the three texts), and refused
// when this module already registered its ID; a refusal is
// ProblemInvalidRegistration, records nothing and returns the zero handle.
//
// With a router (RegistrarConfig.AI) the call registers the spec there and
// returns the router's handle; the router's own refusal is the same problem.
// Without one (app.Describe, and every boot until F7-09's flip builds the router
// before P6) it records the spec and returns the zero handle: a module must
// treat a zero handle as "no AI" until the flip.
func (r *Registrar) AICapability(spec ai.CapabilitySpec) ai.Capability {
	var c ai.Capability
	r.record("AICapability", func() {
		if err := ai.ValidateCapability(string(r.id), spec); err != nil {
			r.problem(ProblemInvalidRegistration, "AICapability: %v", err)
			return
		}
		if slices.ContainsFunc(r.rec.AICapabilities, func(o ai.CapabilitySpec) bool { return o.ID == spec.ID }) {
			r.problem(ProblemInvalidRegistration, "AICapability %s registered twice", spec.ID)
			return
		}
		if r.ai != nil {
			h, err := r.ai(string(r.id), spec)
			if err != nil {
				r.problem(ProblemInvalidRegistration, "AICapability: %v", err)
				return
			}
			c = h
		}
		spec.RequiredFeatures = slices.Clone(spec.RequiredFeatures)
		spec.OptionalFeatures = slices.Clone(spec.OptionalFeatures)
		r.rec.AICapabilities = append(r.rec.AICapabilities, spec)
	})
	return c
}

// DerivedIndex supplies the hooks and the rebuild task of a derived index
// whose declarative part is in Manifest.Storage.Derived (COR2-15, 05-storage
// §5S.3.9). name is module-relative ("hnsw", not "books.hnsw"); build's kind
// must be "<ID>.derived.<name>.build". It only records (06 §6.5.1 P6): P7
// checks every registration against the manifest (an undeclared index, a
// declared one never registered, a twice-registered name, a missing or
// misnamed build task are ProblemDerivedIndex), so the rule has one home, and
// Run step (3a) runs the version/generation check, Load and the rebuild
// enqueue. Until F7-09's flip neither runs.
func (r *Registrar) DerivedIndex(name string, h storage.DerivedHooks, build tasks.Definition) {
	r.record("DerivedIndex", func() {
		r.rec.Derived = append(r.rec.Derived, DerivedIndexRegistration{Name: name, Hooks: h, Build: build})
	})
}

// DerivedIndexRebuiltBy registers a derived index declared in
// Manifest.Storage.Derived that a CORE task rebuilds (F7-09 ruling R17): a
// module's full-text index, which core's index engine checks at its own open
// and rebuilds with index.RebuildTaskKind. It carries no hooks and no build
// task, and step (3a) neither loads it nor writes its record; P7 refuses it
// when kind is not a core rebuild kind or the index is declared Blocking.
func (r *Registrar) DerivedIndexRebuiltBy(name string, kind tasks.Kind) {
	r.record("DerivedIndexRebuiltBy", func() {
		r.rec.Derived = append(r.rec.Derived, DerivedIndexRegistration{Name: name, RebuiltBy: kind})
	})
}

// Err returns the problems recorded so far, as a *ValidationError; nil if
// none.
func (r *Registrar) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.problems) == 0 {
		return nil
	}
	return &ValidationError{Problems: slices.Clone(r.problems)}
}

// Hook is a Start/Stop pair (06 §6.4.3).
type Hook struct {
	Name string // "<ID>.<name>", unique
	// Start may be nil. Its ctx has no deadline (Deadline reports ok=false):
	// the kernel's start window can move later through Deps.ExtendStart, and
	// a context's deadline cannot. When the window closes the kernel cancels
	// ctx with the cause context.DeadlineExceeded (ctx.Err() reports
	// context.DeadlineExceeded as well). A context derived from ctx should
	// ask context.Cause(ctx), not only ctx.Err(), why it ended.
	Start func(ctx context.Context) error
	Stop  func(ctx context.Context) error // may be nil; ctx carries the stop deadline
}

// WorkerPolicy says what a worker's early exit means.
type WorkerPolicy int

const (
	// DegradeOnExit: an early return or panic marks health "<ID>.<worker>"
	// unhealthy and is logged; the app keeps serving.
	DegradeOnExit WorkerPolicy = iota + 1
	// StopAppOnExit: an early return or panic begins a graceful shutdown and
	// App.Run returns the worker's error. Only for workers whose loss would
	// make continued operation unsafe for data.
	StopAppOnExit
)

// Worker is a supervised long-running goroutine (06 §6.4.3).
type Worker struct {
	Name   string
	Run    func(ctx context.Context) error // must return promptly after ctx is done
	Policy WorkerPolicy                    // zero value refused: the module must say which
}
