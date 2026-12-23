// file: core/kernel/updater.go
// guid: cb31ce6d-094c-4aa1-b5ce-2b28612ebca6

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/internal/updaterhttp"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/updater/manifest"
)

// The kernel's updater (F8-04b: slice 8b-3's constructors, wired). An app that
// declared the identity boot (Config.IdentityBoot), turned the tasks switch on
// (Config.TasksBoot) and ships an updater (Config.Updater, app.Options.Updater)
// gets, and no other app gets:
//
//   - the owner: storageOwners appends updaterOwnerSpec() (swap.go), a
//     one-time claim-ledger write at P4b. It is claimed whenever the identity
//     boot is declared and an updater is shipped (updaterOwned), on serve and
//     on every offline open alike, so the two read the same owner list;
//   - the updater: registerCoreKinds builds it at P6 (buildUpdater) over the
//     store, the bus, the live core.updater section, the supervisor's restart
//     and the integrations switch's notify service, and registers the three
//     core.updater.* kinds;
//   - the component: core.updater on the health registry, from
//     registerKernelComponents (updaterHealthSource);
//   - the routes: /api/core/v1/updater* on the core group at P7, once the
//     executor exists, next to the task and backup routes (mountUpdaterRoutes).
//
// core.update.found.v1 is in coreTopics on every boot that declares core's
// topics: a catalog entry, with no publisher unless the updater is wired.
//
// Unattended apply stays check-only: core.updater.mode has only off and check
// (05-updater §5U.3, §5U.8, "Unattended apply | never"; A-6), the scheduled
// check never applies, and apply and rollback start only from their owner
// routes (tasks.Permissions.OwnerRouteOnly). F8-04b does not lift R0-06's rule.
//
// The app, not this file, names ABO: AppID, BinaryName, the release Source and
// the asset namer all arrive as parameters (ABO's come from
// internal/books.CoreOptions through app.Options.Updater), so core holds no
// second literal of them.

// updaterOwnerID is core/updater's owner in the storage claim ledger: the
// owner of the c/updater/ keyspace, whose one key is "seen" (5U.4).
const updaterOwnerID storage.Owner = "core/updater"

// updaterInputs are what the app hands over: app.Options.Updater's fields plus
// the core.updater section's default mode. updater.New refuses a blank AppID or
// BinaryName and a nil Source, so they are not re-checked here. A nil
// AssetName leaves core's RawBinary default; ABO sets it (CoreOptions, owner
// ruling O-5).
type updaterInputs struct {
	AppID       string
	BinaryName  string
	Source      updater.Source
	AssetName   func(r updater.Release, goos, goarch string) string
	DefaultMode updater.Mode
}

// updaterOptions is the updater.Options for in.
func updaterOptions(in updaterInputs) updater.Options {
	return updater.Options{
		AppID: in.AppID, BinaryName: in.BinaryName, Source: in.Source,
		AssetName: in.AssetName, DefaultMode: in.DefaultMode,
	}
}

// updaterHTTPClient is the updater's own outbound policy (05-updater §5U.13
// item 7, owner ruling 2026-12-13): core's guarded egress (the private-address
// guard on every dial, the scheme and redirect checks), 30 s for response
// headers, and no whole-request timeout, because a release binary takes
// longer than any fixed deadline over a slow link; the updater bounds a
// download itself (DownloadIdleTimeout, DownloadMaxDuration, the size cap,
// #5307). It is not an integrations Registry client: no integrations.Ref
// names the updater, and the Registry's integrations switch, holds and
// default 32 MiB / 30 s limits must not stand between the server and its own
// update.
func updaterHTTPClient() *http.Client { return providerhttp.NewClient(0) }

// updaterServices are the kernel services the updater takes (updater.Deps).
// HTTP and Notify may be nil:
//
//   - HTTP: the updater's own download client (updaterHTTPClient), which the
//     kernel always sets. nil (a test) leaves the release source on its own
//     https-only client.
//   - Notify nil: no core.update.found.v1 notification is staged
//     (core/updater/tasks.go). The kernel sets it to the integrations switch's
//     notify service when that switch built one (F7-09).
//
// Restarter, Events, Store and ReaderCheck are required: an apply without a
// restarter or a reader check would have nothing to refuse with, and the check
// task reads and writes the c/updater/ store. Health is unused by the updater
// (the kernel registers it as a probe, updaterHealthSource); Log may be nil.
type updaterServices struct {
	HTTP        *http.Client
	Notify      *notify.Service
	Restarter   updater.Restarter
	Health      *health.Registry
	Events      *events.Bus
	Store       storage.Keyspace
	ReaderCheck updater.ReaderCheck
	Log         *slog.Logger
}

// updaterDeps is updater.Deps for s, or an error naming the first required
// service that is missing.
func updaterDeps(s updaterServices) (updater.Deps, error) {
	switch {
	case s.Restarter == nil:
		return updater.Deps{}, errors.New("kernel: updater needs a Restarter")
	case s.Events == nil:
		return updater.Deps{}, errors.New("kernel: updater needs the event bus")
	case s.Store.Owner() != updaterOwnerID:
		// Keyspace is a struct, so "missing" is the zero value, and a handle
		// of another owner would put the "seen" key in that owner's rows.
		return updater.Deps{}, fmt.Errorf("kernel: updater needs the %s keyspace (c/updater/), got owner %q", updaterOwnerID, s.Store.Owner())
	case s.ReaderCheck == nil:
		return updater.Deps{}, errors.New("kernel: updater needs a ReaderCheck")
	}
	return updater.Deps{
		HTTP: s.HTTP, Notify: s.Notify, Restarter: s.Restarter, Health: s.Health,
		Events: s.Events, Store: s.Store, ReaderCheck: s.ReaderCheck, Log: s.Log,
	}, nil
}

// newKernelUpdater builds the updater for in and s, with the updater.Options
// (WithVersion, WithStateDir, WithSettings and the rest) the caller passes.
func newKernelUpdater(in updaterInputs, s updaterServices, with ...updater.Option) (*updater.Updater, error) {
	d, err := updaterDeps(s)
	if err != nil {
		return nil, err
	}
	return updater.New(updaterOptions(in), d, with...)
}

// updaterTopicSpecs are the topics the updater adds to core's catalog
// (core.update.found.v1), which coreTopics carries.
func updaterTopicSpecs() []events.TopicSpec {
	return []events.TopicSpec{updater.FoundTopicSpec()}
}

// updaterOwnerSpec is the storage claim of core/updater: the c/updater/
// keyspace and nothing else (no claims, no migrations; the one row, "seen", is
// written by the check task). Registering it takes a one-time write in the
// claim ledger at P4b (storageOwners, updaterOwned).
func updaterOwnerSpec() storage.OwnerSpec {
	return storage.OwnerSpec{Owner: updaterOwnerID, Spec: storage.Spec{Keyspace: true}, Enabled: true}
}

// updaterHealthSource is coreComponentSources.Updater: the core.updater
// component's probe over u (05-updater §5U.9). A nil u yields a nil source, so
// registerCoreComponents leaves the component out: core.updater is registered
// only when the boot built the updater (updaterDeclared).
func updaterHealthSource(u *updater.Updater) func(ctx context.Context) health.Result {
	if u == nil {
		return nil
	}
	return u.Probe
}

// updaterStarter is updaterhttp.Starter over the executor: the three routes
// that enqueue a task start it as the request's principal, and nothing runs on
// the request goroutine.
type updaterStarter struct{ tasks exportStarter }

var _ updaterhttp.Starter = updaterStarter{}

// newUpdaterStarter is the Starter the routes enqueue through. tasks is the
// executor's tasks.Client; nil makes every start fail rather than panic.
func newUpdaterStarter(tasks exportStarter) updaterhttp.Starter { return updaterStarter{tasks: tasks} }

// errUpdaterActor is a start whose requester is not the request's principal.
// The executor stamps the run from the principal in ctx, so the mismatch is
// refused before a run that names someone else is queued.
var errUpdaterActor = errors.New("kernel: updater start names a different person than the request")

func (s updaterStarter) start(ctx context.Context, kind tasks.Kind, params any, requestedBy string) (string, error) {
	if s.tasks == nil {
		return "", errors.New("kernel: updater starter has no executor")
	}
	pr, ok := auth.PrincipalFrom(ctx)
	if requestedBy == "" || !ok || pr == nil || pr.User == nil || string(pr.User.ID) != requestedBy {
		return "", errUpdaterActor
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "", fmt.Errorf("kernel: updater params: %w", err)
	}
	ref, err := s.tasks.Start(ctx, kind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: raw, Trigger: tasks.TriggerManual})
	if err != nil {
		return "", err
	}
	return string(ref.ID), nil
}

func (s updaterStarter) StartCheck(ctx context.Context, requestedBy string) (string, error) {
	return s.start(ctx, updater.KindCheck, updater.Empty{}, requestedBy)
}

func (s updaterStarter) StartApply(ctx context.Context, p updater.ApplyParams, requestedBy string) (string, error) {
	return s.start(ctx, updater.KindApply, p, requestedBy)
}

func (s updaterStarter) StartRollback(ctx context.Context, requestedBy string) (string, error) {
	return s.start(ctx, updater.KindRollback, updater.Empty{}, requestedBy)
}

// mountUpdater registers the four updater routes (/updater, /updater/check,
// /updater/apply, /updater/rollback) on g, which must be the router's
// CoreGroup(). It refuses a nil group and a nil updater: an app with no
// updater mounts no routes (05-updater §5U.3), not routes that answer 503.
// Every route repeats its permission and guards in its handler
// (updaterhttp), so a mounting mistake never opens one.
func mountUpdater(g *httpapi.Group, u *updater.Updater, st updaterhttp.Starter, log *slog.Logger) error {
	if g == nil || u == nil {
		return errors.New("kernel: updater mount needs the core group and the updater")
	}
	updaterhttp.Register(g, updaterhttp.Deps{Updater: u, Starter: st, Log: log})
	return nil
}

// updaterOwned reports whether the store claims c/updater/: the app declared
// the identity boot and ships an updater. Serve and every offline open of the
// same app agree on it (both carry Config.Updater and the identity
// declaration), so an offline open reads a flipped store's c/updater/ rows
// instead of refusing them as foreign.
func (k *Kernel) updaterOwned() bool {
	return k.identityBootDeclared() && k.cfg.Updater != nil
}

// updaterDeclared reports whether this boot wires the updater: the owner, and
// the tasks switch on (the three kinds run on core's executor, and the routes
// start them through it). It is the one predicate behind the updater, its
// kinds, its health component and its routes, so none of them exists without
// the others.
func (k *Kernel) updaterDeclared() bool {
	return k.updaterOwned() && k.tasksFlipOn()
}

// updaterRestarter is updater.Restarter over the supervisor: the graceful
// restart (exit 75) that takes the swapped binary. It refuses until the app is
// ready, like backupRestart: Lifecycle.RequestRestart would log and drop the
// request, and an apply that reported success for a restart that never
// happened would leave the new binary unstarted.
type updaterRestarter struct{ l *Lifecycle }

func (r updaterRestarter) Restart(_ context.Context, reason string) error {
	if r.l == nil || !r.l.ready.Load() {
		return errUpdaterNotReady
	}
	r.l.RequestRestart(reason)
	return nil
}

var errUpdaterNotReady = errors.New("kernel: the app is not ready to restart; restart it to run the swapped binary")

// updaterSettingsOver is updater.WithSettings over the live core.updater
// section: mode, channel and max_download, re-read on every operation. A
// legacy channel name (prerelease, develop) reads as bleeding-edge
// (updater.ParseChannel; buildUpdater logs the mapping once). A mode or
// channel the section holds that the updater does not know reads as off and
// stable: the section's schema refuses them at write time, so this is a guard,
// not a path.
func updaterSettingsOver(get func() *updaterSettings, def updater.Mode) func() updater.Settings {
	return func() updater.Settings {
		out := updater.DefaultSettings(def)
		s := get()
		if s == nil {
			return out
		}
		out.Mode, _ = updater.ParseMode(s.Mode)
		if c, _, ok := updater.ParseChannel(s.Channel); ok {
			out.Channel = c
		}
		out.MaxDownload = s.MaxDownload
		return out
	}
}

// logLegacyChannel writes the one boot line for a core.updater.channel that
// holds a legacy name: the updater reads it as bleeding-edge. Nothing is
// written for a current name or a nil section.
func logLegacyChannel(log *slog.Logger, s *updaterSettings) {
	if s == nil || log == nil {
		return
	}
	if c, legacy, ok := updater.ParseChannel(s.Channel); ok && legacy {
		log.Info("core.updater.channel holds a legacy name; the updater reads it as the new channel",
			"configured", s.Channel, "reads_as", string(c))
	}
}

// updaterSource is the release source of this boot: the channel manifests
// under core.updater.channel_manifest_url when it holds a URL, the app's own
// source (app.Options.Updater.Source) when it is empty. The key reloads on
// restart, so it is read once, here. fromManifests reports which.
func updaterSource(app updater.Source, s *updaterSettings) (src updater.Source, fromManifests bool) {
	if s == nil || strings.TrimSpace(s.ChannelManifestURL) == "" {
		return app, false
	}
	return manifest.New(s.ChannelManifestURL), true
}

// buildUpdater is the updater of this boot: Config.Updater's source over the
// kernel's services, with the integrations switch's notify service when it
// built one, and its own download client (updaterHTTPClient). It needs what P4 and P5
// built: the store with the c/updater/ keyspace, the bus, the config boot and
// the health registry.
func (k *Kernel) buildUpdater() (*updater.Updater, error) {
	o := k.cfg.Updater
	if o == nil {
		return nil, errors.New("kernel: updater: no updater options")
	}
	if k.store == nil || k.store.db == nil || k.events == nil || k.events.bus == nil || k.cfgBoot == nil || k.healthReg == nil {
		return nil, errors.New("kernel: updater: the wiring needs the store, the event bus, the config store and the health registry P4 and P5 built")
	}
	ks, ok := k.store.db.Keyspace(updaterOwnerID)
	if !ok {
		return nil, fmt.Errorf("kernel: updater: the store has no %s keyspace", updaterOwnerID)
	}
	h, ok := handleOf[updaterSettings](k.cfgBoot.handles)
	if !ok {
		return nil, errors.New("kernel: updater: the core.updater section is not registered")
	}
	set := h.Get()
	log := k.coreLog("updater")
	logLegacyChannel(log, set)
	src, fromManifests := updaterSource(o.Source, set)
	if fromManifests {
		log.Info("the updater reads the release channel manifests", "base_url", set.ChannelManifestURL)
	}
	var ms *updater.Metrics
	if k.provider != nil {
		sc, err := k.provider.Core("updater", updater.ScopeAttributes()...)
		if err != nil {
			return nil, fmt.Errorf("kernel: updater: metrics scope: %w", err)
		}
		if ms, err = updater.NewMetrics(sc); err != nil {
			return nil, fmt.Errorf("kernel: updater: metrics: %w", err)
		}
	}
	svc := updaterServices{
		HTTP:      updaterHTTPClient(),
		Restarter: updaterRestarter{l: k.lifecycle}, Health: k.healthReg, Events: k.events.bus, Store: ks,
		ReaderCheck: updater.NewReaderCheck(updater.ReaderCheckOptions{StateDir: k.cfg.StateDir}),
		Log:         log,
	}
	if k.integ != nil {
		svc.Notify = k.integ.notify
	}
	in := updaterInputs{AppID: o.AppID, BinaryName: o.BinaryName, Source: src, AssetName: o.AssetName, DefaultMode: o.DefaultMode}
	return newKernelUpdater(in, svc,
		updater.WithVersion(k.cfg.Version),
		updater.WithSettings(updaterSettingsOver(h.Get, o.DefaultMode)),
		updater.WithStateDir(k.cfg.StateDir),
		updater.WithDBPath(k.cfg.StoragePath),
		updater.WithMetrics(ms),
	)
}

// updaterTaskDefinitions builds the updater (k.updater) and returns its three
// core.updater.* kinds, for registerCoreKinds under the tasks switch; none
// unless updaterDeclared.
func (k *Kernel) updaterTaskDefinitions() ([]tasks.Definition, error) {
	if !k.updaterDeclared() {
		return nil, nil
	}
	u, err := k.buildUpdater()
	if err != nil {
		return nil, err
	}
	k.updater = u
	return []tasks.Definition{updater.CheckTask(u), updater.ApplyTask(u), updater.RollbackTask(u)}, nil
}

// mountUpdaterRoutes mounts /api/core/v1/updater* on g over the updater
// buildUpdater built, starting through x (the executor); nothing when the
// boot built none.
func (k *Kernel) mountUpdaterRoutes(g *httpapi.Group, x exportStarter) error {
	if k.updater == nil {
		return nil
	}
	return mountUpdater(g, k.updater, newUpdaterStarter(x), k.coreLog("updaterhttp"))
}

// describeUpdaterRoutes is Describe's counterpart: the same four routes over
// no collaborator (each would answer 503), so the OpenAPI document carries them
// exactly when a boot serves them.
func describeUpdaterRoutes(g *httpapi.Group) {
	updaterhttp.Register(g, updaterhttp.Deps{})
}
