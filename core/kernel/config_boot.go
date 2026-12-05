// file: core/kernel/config_boot.go
// version: 1.4.1
// guid: 0e3db6c6-c5ae-4f54-adaf-6fd7b728c89e
// last-edited: 2026-11-19

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// The config phases of 06 section 6.5.1 as labels on
// <namespace>_kernel_boot_phase_seconds (06 section 6.9's one label set lists
// them).
const (
	phaseP0  = "P0"
	phaseP3  = "P3"
	phaseP4d = "P4d"
)

// disabledByConfig is ModuleState.Disabled for a module that a layer other
// than the manifest default turned off: core.modules.<id>.enabled from the
// environment, a flag, the file or the boot record.
const disabledByConfig = "config"

// bootCoreConfig is P0 (06 section 6.5.1), run for every boot but Describe,
// which performs no I/O: bootConfig's step 0 resolves
// the state directory and core.storage.path from the pre-boot layers, the
// store reads the boot record from that directory, and what it found replaces
// the app's own resolution (none: app.New hands the kernel no store path):
//
//   - Config.StateDir is the directory step 0 chose; an app that resolved a
//     different one fails the boot, because two resolvers disagreeing about
//     where state lives is the one thing step 0 exists to prevent;
//   - Config.StoragePath is core.storage.path as the layers give it. It is
//     the compiled default only when no layer names one, and an app whose
//     compiled path and a layer's path name two stores fails the boot;
//   - core.modules.<id>.enabled from the boot view decides which modules are
//     enabled, so P3 registers the sections of the modules that run.
//
// An app with no store (Config.WantsStore) that compiles in no path keeps
// Config.StoragePath and StateDir as they are: with no store there is nothing
// to swap and no keyring to keep, and the config store is the operator layers
// and the boot record.
func (k *Kernel) bootCoreConfig(ctx context.Context) error {
	return k.bootCoreConfigOver(ctx, k.configInput(ctx))
}

// bootCoreConfigOver is bootCoreConfig over an input the caller adjusted
// (offline_users.go sets SkipBootRecord).
func (k *Kernel) bootCoreConfigOver(ctx context.Context, in configInput) error {
	cb, err := bootConfig(ctx, in)
	if err != nil {
		return err
	}
	k.cfgBoot = cb
	// A store is opened when the app wants one (Config.WantsStore) or compiled in
	// a path (Config.StoragePath); either way it keeps its state, the keyring
	// first, in the directory step 0 chose.
	if k.cfg.WantsStore() || k.cfg.StoragePath != "" {
		path, stateDir, err := k.storagePaths(cb.dbPath, cb.stateDir)
		if err != nil {
			return err
		}
		k.cfg.StoragePath, k.cfg.StateDir = path, stateDir
	}
	k.applyBootEnabled(cb)
	return nil
}

// configInput is what bootConfig and ResolveStorage read from Config.
func (k *Kernel) configInput(ctx context.Context) configInput {
	o := k.cfg.ConfigOptions
	return configInput{
		AppID: k.cfg.AppID, EnvPrefix: o.EnvPrefix, Environ: o.Environ, FilePath: o.FilePath, Flags: o.Flags,
		StateDirDefault: k.cfg.StateDirDefault, Defaults: k.cfg.CoreDefaults, Modules: k.cfg.Modules, Passthrough: o.Passthrough,
		EnvBindings: o.EnvBindings, Retired: o.Retired, OwnerSet: ownerSetOf(k.cfg.Authenticators),
		OwnerVerifier:                      hasOwnerVerifier(k.cfg.Authenticators),
		OwnerKeysOperatorOnlyUntilOwnerSet: o.OwnerKeysOperatorOnlyUntilOwnerSet,
		Logger:                             k.coreLog("config"), Now: bootClock(ctx), SectionCache: k.sectionCache,
		StoreSeen: k.configStoreSeen,
	}
}

// storagePaths is the store path and the state directory P0 hands on, from
// core.storage.path as the operator layers give it (layer) and step 0's
// state directory: gatedStoragePath, and a refusal when the app resolved
// another state directory itself.
func (k *Kernel) storagePaths(layer, stateDir string) (dbPath, dir string, err error) {
	path, err := k.gatedStoragePath(layer, stateDir)
	if err != nil {
		return "", "", err
	}
	if sd := k.cfg.StateDir; sd != "" && filepath.Clean(sd) != stateDir {
		return "", "", fmt.Errorf("kernel: config: the app resolved the state directory %q, step 0 of the config boot %q: one resolver must own it", sd, stateDir)
	}
	return path, stateDir, nil
}

// ResolveStorage is P0's resolution of the store path and the state directory
// for a caller that has no kernel to boot: an offline command (the app's
// storage, restore, reset and secrets commands, prune-checkpoints and the
// keyring export). It runs step 0 alone over the operator layers a serve boot
// reads, so serve and every offline command open one store and one state
// directory. An app with no storage resolves nothing and gets c.StoragePath
// and c.StateDir back ("" and "" from the app).
//
// It reads no boot record (so it never sets one aside as .bad) and creates
// nothing before owner, when set, has been checked: owner names the command
// (the string storage.RefuseNotStateDirOwner reports) for every command that
// writes the store or the state directory, "" for one that checks no owner
// (a dry run); a read-only command resolves through ResolveStorageReadOnly,
// which creates nothing. Each
// state directory candidate step 0 would create is refused, before it is
// created, when it exists and this process is not its owner, and that
// refusal is returned whatever step 0 then resolves, so a refused default
// never falls back beside the store. A candidate that does not exist yet is
// compared with the owner of its nearest existing ancestor, however many
// levels are missing, and refused the same way before any level is created
// (05-config section 1.7, seams.d/F3-07.md "Absent state directory").
// Its warnings (the fallback beside the store) go to Config.Logger, else to
// a text logger on Config.LogOutput, else on standard error.
func ResolveStorage(ctx context.Context, c Config, owner string) (dbPath, stateDir string, err error) {
	return resolveStorage(ctx, c, owner, resolveCreate)
}

// ResolveStorageReadOnly is ResolveStorage for a command that only reads the
// store (an app.Command whose ReadOnly is true): it creates nothing. Each
// state directory candidate step 0 would create is only looked at, so the
// state directory must already exist: the one a service run left. A missing
// one refuses, naming the candidates and the way out, instead of creating it.
// The fallback beside the store (the store's parent, a dataset root on a
// host) is taken only where it already holds the swap lock, the proof that a
// service kept its state there: otherwise the open's swap lock would create a
// file beside the store. The open that follows still creates the swap lock's
// file, mode 0600, in a state directory that exists without one, since a
// read-only open takes the lock too, to keep out a concurrent offline swap.
func ResolveStorageReadOnly(ctx context.Context, c Config) (dbPath, stateDir string, err error) {
	return resolveStorage(ctx, c, "", resolveReadOnly)
}

// LookupStorage is the store path and the state directory step 0 resolves
// over c's layers, creating nothing and adding no refusal of its own: each
// candidate is only looked at, and one that does not exist is read as one
// that cannot be created (an absent default falls back beside the store, an
// absent explicit directory is an error). It is for a caller that only names
// the store, such as an app building its module's Manifest, after the
// command's own ResolveStorage or ResolveStorageReadOnly has run, which
// created or required the directory, so both see the same directory.
func LookupStorage(ctx context.Context, c Config) (dbPath, stateDir string, err error) {
	return resolveStorage(ctx, c, "", resolveLookup)
}

// resolveMode is how resolveStorage treats a state directory candidate.
type resolveMode int

const (
	resolveCreate   resolveMode = iota // create it (ResolveStorage)
	resolveReadOnly                    // look only, refuse an absent one (ResolveStorageReadOnly)
	resolveLookup                      // look only, no refusal of its own (LookupStorage)
)

// noStateDirError is a read-only resolve's refusal for want of a state
// directory: its own text, and storage.ErrNoStateDir for errors.Is, so the
// offline commands that report a class tell it from a damaged store.
// cause, when set, is the lookup error the refusal rests on (the swap lock's
// Stat), which errors.Is still reaches.
type noStateDirError struct {
	msg   string
	cause error
}

func (e *noStateDirError) Error() string        { return e.msg }
func (e *noStateDirError) Unwrap() error        { return e.cause }
func (e *noStateDirError) Is(target error) bool { return target == storage.ErrNoStateDir }

// errStateDirAbsent is a read-only resolve's "mkdir": the candidate does not
// exist and is not created.
var errStateDirAbsent = errors.New("does not exist")

func resolveStorage(ctx context.Context, c Config, owner string, mode resolveMode) (dbPath, stateDir string, err error) {
	readOnly := mode == resolveReadOnly
	if c.Logger == nil {
		w := c.LogOutput
		if w == nil {
			w = os.Stderr
		}
		c.Logger = slog.New(slog.NewTextHandler(w, nil))
	}
	k := &Kernel{cfg: c, lifecycle: newLifecycle()}
	if err := k.catalog(false); err != nil {
		return "", "", err
	}
	if !k.cfg.WantsStore() {
		return c.StoragePath, c.StateDir, nil
	}
	in := k.configInput(ctx)
	in.NoCreate = mode != resolveCreate
	var refused error
	create := in.mkdir(ctx)
	var absent, unreadable []string
	if mode != resolveCreate {
		create = func(d string) error {
			fi, err := bootseam.FS(ctx).Stat(d)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				absent = append(absent, d)
				return errStateDirAbsent
			case err != nil:
				// Not absent: a file above it (ENOTDIR) or a directory it
				// cannot search (EACCES). The refusal below names it.
				unreadable = append(unreadable, fmt.Sprintf("%s: %v", d, err))
				return err
			case !fi.IsDir():
				return fmt.Errorf("%s is not a directory", d)
			}
			return nil
		}
	}
	in.Mkdir = func(d string) error {
		if refused != nil {
			// The refused candidate's fallback is not created either: the
			// command stops at the refusal with nothing made.
			return refused
		}
		if owner != "" {
			if err := refuseNonOwner(ctx, d, owner); err != nil {
				refused = err
				return err
			}
		}
		return create(d)
	}
	st, _, err := newStep0Store(in, nil)
	if err != nil {
		return "", "", err
	}
	defer func() {
		if cerr := st.Close(context.WithoutCancel(ctx)); cerr != nil {
			err = errors.Join(err, fmt.Errorf("kernel: config: close the step 0 store: %w", cerr))
		}
	}()
	s0, err := step0(ctx, st, in, in.Mkdir)
	if refused != nil {
		return "", "", refused
	}
	stateVar := in.prefix() + "_CORE_PATHS_STATE_DIR"
	if readOnly && err != nil && len(absent) != 0 {
		// A candidate that exists but cannot be read (the default under a file,
		// or in a directory this user cannot search) is not "absent", and the
		// fallback's absence must not hide it: it is why the default was not
		// used, and starting the service does not fix it.
		var cannotRead string
		if len(unreadable) != 0 {
			cannotRead = fmt.Sprintf("; the candidate that is not merely absent could not be looked at (%s)", strings.Join(unreadable, "; "))
		}
		return "", "", &noStateDirError{msg: fmt.Sprintf("kernel: config: no state directory exists (%s %s)%s; this command only reads the store and creates nothing, so it needs the state directory a service run left: start the service once, or set %s to the state directory the service uses",
			strings.Join(absent, ", "), errStateDirAbsent, cannotRead, stateVar)}
	}
	if err != nil {
		return "", "", err
	}
	if readOnly && s0.fellBack {
		if _, serr := bootseam.FS(ctx).Stat(storage.SwapLockPath(s0.stateDir)); serr != nil {
			return "", "", &noStateDirError{msg: fmt.Sprintf("kernel: config: the default state directory %q does not exist, and %s beside the store holds no swap lock (%v), so no service has kept its state there; this command only reads the store and creates nothing beside it: start the service once, or set %s to the state directory the service uses",
				in.StateDirDefault, s0.stateDir, serr, stateVar), cause: serr}
		}
	}
	return k.storagePaths(s0.dbPath, s0.stateDir)
}

// refuseNonOwner is storage.RefuseNotStateDirOwner for a state directory
// candidate. One that exists is compared with its own owner. One that does
// not exist yet has no owner, so it is compared with the owner of its nearest
// existing ancestor: the directory step 0 would create it in, and the owner
// the new directory would have to share with the service that runs as it. The
// walk passes any number of missing levels, and a level that cannot exist
// because a file sits above it (ENOTDIR), so the check stays one decision made
// before anything is created. Run as root under a root-owned ancestor it
// passes, as it does for an existing root-owned directory.
func refuseNonOwner(ctx context.Context, dir, what string) error {
	bfs := bootseam.FS(ctx)
	probe := dir
	for {
		_, err := bfs.Stat(probe)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("kernel: %s: the state directory %s: %w", what, probe, err)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return nil // nothing on the path exists: there is no owner to compare
		}
		probe = parent
	}
	err := storage.RefuseNotStateDirOwner(ctx, probe, what)
	if err != nil && probe != dir {
		return fmt.Errorf("kernel: %s: the state directory %s does not exist yet and would be created under %s: %w", what, dir, probe, err)
	}
	return err
}

// gatedStoragePath is the store's path under the config boot: core.storage.path
// from the pre-boot layers, else the compiled default (Config.StoragePath),
// else <state dir>/storage/main.pebble.
func (k *Kernel) gatedStoragePath(layer, stateDir string) (string, error) {
	compiled := k.cfg.StoragePath
	for what, p := range map[string]string{"core.storage.path": layer, "the app's compiled database path": compiled} {
		if p != "" && !filepath.IsAbs(p) {
			return "", fmt.Errorf("kernel: config: %s %q is not an absolute path", what, p)
		}
	}
	switch {
	case layer != "" && compiled != "" && filepath.Clean(layer) != filepath.Clean(compiled):
		return "", fmt.Errorf("kernel: config: core.storage.path %q and the app's database path %q name different stores; set one, or set both to the same path", layer, compiled)
	case layer != "":
		return filepath.Clean(layer), nil
	case compiled != "":
		return filepath.Clean(compiled), nil
	}
	return filepath.Join(stateDir, "storage", "main.pebble"), nil
}

// applyBootEnabled sets each module's enablement from core.modules.<id>.enabled
// as the boot view resolves it (operator layers, then the boot record, then
// the manifest's DefaultEnabled).
func (k *Kernel) applyBootEnabled(cb *configBoot) {
	for _, e := range k.entries {
		v, src, ok := cb.view.Bool(config.Path(string(modulesSection) + "." + string(e.man.ID) + ".enabled"))
		if !ok {
			continue
		}
		e.enabled = v
		if !v && src != config.SourceDefault {
			e.disabledBy = disabledByConfig
		}
	}
}

// loadCoreConfig is P3 (06 section 6.5.1): every enabled module's declared
// sections register with the store, in ID order, then Load seals the registry
// and builds every section. The live handles are what a module's
// module.Setting reads in Register (P6).
func (k *Kernel) loadCoreConfig(ctx context.Context) error {
	cb := k.cfgBoot
	var secs []module.SettingsSection
	for _, e := range k.entries {
		if e.enabled {
			secs = append(secs, e.man.Settings...)
		}
	}
	live, err := cb.loadSettings(ctx, secs)
	if err != nil {
		return err
	}
	k.settingHandles = live
	return nil
}

// closeConfig closes the layered store, once the core config that shares it
// has been released (closeCore).
func (cb *configBoot) close(ctx context.Context) error {
	if cb == nil {
		return nil
	}
	return cb.store.Close(ctx)
}

// bindCoreStores is the start of P4b (06 section
// 6.5.1), before the migration list can run a Cutover step:
//
//  1. secrets.Open (05-config 2.4 step 1): the keyring is read or created beside
//     the state directory and its header carries the store's install marker;
//     ResetBoot is set on the reset boot of a KindReset journal only (it reads
//     set_aside, not applied; store and factory resets alike, which is the
//     swapper's one BootReset), so the header is rewritten exactly once;
//  2. the native config store over c/config/ becomes the config importer's
//     target, and the secret store its secret stager, so M2's writes reach both;
//  3. on that reset boot only, the reset's fresh rows are committed
//     (writeResetFreshRows, SEC8-5): every FailClosed key stored at its
//     default, so a stale operator value cannot loosen it on the fresh store;
//  4. that reset boot's journal is marked applied only then, not after P4a: a
//     crash between the fresh install and the keyring or the fresh rows
//     leaves set_aside, and the next boot repeats them (DATA7-17; swapAfter
//     skips P4a under the gate). Marking it applied before the rows are
//     durable would let a crash resume as BootResetApplied, which never
//     writes them;
//  5. the two Importers P4b hands every Cutover func are bound.
func (k *Kernel) bindCoreStores(ctx context.Context) error {
	cb, db := k.cfgBoot, k.store.db
	keyFile, allowRegen, err := cb.secretsSettings()
	if err != nil {
		return err
	}
	ks, err := openSecrets(ctx, secretsInput{
		DB: db, StateDir: k.cfg.StateDir, AppID: k.cfg.AppID,
		ResetBoot: k.swap != nil && k.swap.out.Boot == restoreswap.BootReset,
		KeyFile:   keyFile, AllowKeyRegen: allowRegen,
		Logger: k.coreLog("secrets"), Now: bootClock(ctx),
	})
	if err != nil {
		return err
	}
	k.sec = ks
	if _, err := cb.buildConfigStore(db); err != nil {
		return err
	}
	cb.store.SetImportSecrets(ks.store)
	if k.swap != nil && k.swap.out.Boot == restoreswap.BootReset {
		if err := writeResetFreshRows(ctx, db, cb.store, k.swap.out.ID); err != nil {
			return err
		}
		if err := k.swap.s.ResetApplied(ctx, k.swap.out.ID); err != nil {
			return fmt.Errorf("kernel: swap journal %s after secrets.Open and the fresh rows: %w", k.swap.out.ID, err)
		}
	}
	k.importerCfg, k.importerSec = cb.store.Importer(), ks.store.Importer()
	k.importerAllowRegen = allowRegen
	return nil
}

// secretsSettings is core.secrets.key_file and core.secrets.allow_key_regen as
// the layers resolve them (both reload "restart": read once, here).
func (cb *configBoot) secretsSettings() (keyFile string, allowRegen bool, err error) {
	for p, dst := range map[config.Path]any{"core.secrets.key_file": &keyFile, "core.secrets.allow_key_regen": &allowRegen} {
		ks, ok := cb.store.Lookup(p)
		if !ok {
			return "", false, fmt.Errorf("kernel: config: %s is not declared", p)
		}
		if err := json.Unmarshal(ks.Effective, dst); err != nil {
			return "", false, fmt.Errorf("kernel: config: %s: %w", p, err)
		}
	}
	return keyFile, allowRegen, nil
}

// attachCoreConfig is P4d (06 section 6.5.1) for config: the secret resolver
// binds, then Attach reads the DB layer once. It runs only for a boot that
// opened a store; the audit store the committer records to was built at P4a.
func (k *Kernel) attachCoreConfig(ctx context.Context) error {
	if k.store == nil || k.store.db == nil {
		return nil
	}
	if k.sec == nil {
		return errors.New("kernel: config: a store is open and the secret store is not: P4b did not run bindCoreStores")
	}
	if _, err := k.cfgBoot.attachConfig(ctx, k.audit, k.sec.store, k.sec.store); err != nil {
		return err
	}
	// 05-config 2.4 step 2: before any module registers and reads a secret.
	if err := handOperatorSecrets(k.cfgBoot.store, k.sec.store); err != nil {
		return err
	}
	k.reportConfigHealth()
	return nil
}

// registerCoreStoreHealth is P4c's part of the gate: core.secrets reports the
// store's real state (it starts Up in buildHealth), and core.config registers
// push-only; its tokens are pushed once P4d attached the DB layer.
func (k *Kernel) registerCoreStoreHealth(ctx context.Context) error {
	if k.sec != nil {
		reportSecretsHealth(ctx, k.reporters.Secrets, k.sec.store)
	}
	if k.cfgBoot == nil {
		return nil
	}
	rep, err := k.healthReg.Register(health.Check{ID: componentConfig, Title: "Configuration"})
	if err != nil {
		return fmt.Errorf("kernel: health: %w", err)
	}
	k.reporters.Config = rep
	rep.Report(health.Result{Status: health.StatusUp})
	return nil
}

// reportConfigHealth pushes core.config's tokens (configBoot.HealthTokens: the
// store's and the kernel's): Up with none, else Degraded with the first as the
// Reason and all of them in the Detail (a Result carries one Reason, as
// core.secrets' does).
func (k *Kernel) reportConfigHealth() {
	if k.reporters.Config == nil {
		return
	}
	tokens := k.cfgBoot.HealthTokens()
	if len(tokens) == 0 {
		k.reporters.Config.Report(health.Result{Status: health.StatusUp})
		return
	}
	k.reporters.Config.Report(health.Result{Status: health.StatusDegraded, Reason: tokens[0], Detail: strings.Join(tokens, ", ")})
}

// coreStoreMetrics registers the config and secrets instruments on core's
// scopes once P5 built the Provider (05-config 1.8, 2.8).
func (k *Kernel) coreStoreMetrics() error {
	if k.cfgBoot != nil {
		if _, err := k.cfgBoot.configMetrics(k.provider); err != nil {
			return err
		}
	}
	if k.sec != nil {
		if _, err := secretsMetrics(k.provider, k.sec.store); err != nil {
			return err
		}
	}
	return nil
}

// secretsScope is a module's Deps.Secrets: names under modules.<id>.; the zero
// scope, which refuses every name, where no secret store is open.
func (k *Kernel) secretsScope(id module.ID) secrets.Scope {
	if k.sec == nil {
		return secrets.Scope{}
	}
	return k.sec.store.Scope("modules." + string(id) + ".")
}

// configAccess is a module's Deps.Config: the layered store, with the secrets
// its Manifest.AppConfig names, for a module that declares one; nil for every
// other module, and where no core config boot ran (the interface is left nil,
// not a typed nil pointer, so a module's nil check holds).
func (k *Kernel) configAccess(man module.Manifest) module.ConfigAccess {
	if k.cfgBoot == nil || man.AppConfig == nil {
		return nil
	}
	a := &appConfigAccess{store: k.cfgBoot.store, admit: man.AppConfig.Secrets}
	if k.sec != nil {
		a.secrets = k.sec.store
	}
	return a
}

// appConfigAccess is module.ConfigAccess over the layered store and the
// secret store. The store's own methods pass through; the secret methods
// admit a name only when the module's declaration names it and it is not a
// registered config key (those go through Apply, which audits and protects).
type appConfigAccess struct {
	store   *config.Store
	secrets *secrets.Store
	admit   func(secrets.Name) bool
}

var _ module.ConfigAccess = (*appConfigAccess)(nil)

func (a *appConfigAccess) Lookup(p config.Path) (config.KeyState, bool)  { return a.store.Lookup(p) }
func (a *appConfigAccess) Keys() iter.Seq2[config.Path, config.KeyState] { return a.store.Keys() }
func (a *appConfigAccess) Generation() uint64                            { return a.store.Generation() }
func (a *appConfigAccess) OnCommit(fn func(gen uint64))                  { a.store.OnCommit(fn) }
func (a *appConfigAccess) Apply(ctx context.Context, p config.Patch, act config.Actor) (config.Result, error) {
	return a.store.Apply(ctx, p, act)
}

func (a *appConfigAccess) PassthroughValues() iter.Seq2[config.Path, config.OperatorValue] {
	return a.store.PassthroughValues()
}

// allowed is the read gate: the declaration admits the name.
func (a *appConfigAccess) allowed(name secrets.Name) error {
	if a.secrets == nil || a.admit == nil || !a.admit(name) {
		return secrets.ErrOutOfScope
	}
	return nil
}

// allowedWrite is the write gate: admitted, and not a registered config key
// (Apply writes those).
func (a *appConfigAccess) allowedWrite(name secrets.Name) error {
	if err := a.allowed(name); err != nil {
		return err
	}
	if _, registered := a.store.Lookup(config.Path(name)); registered {
		return fmt.Errorf("%w: %q is a registered config key; use Apply", secrets.ErrOutOfScope, name)
	}
	return nil
}

func (a *appConfigAccess) Secret(ctx context.Context, name secrets.Name) (secrets.Value, secrets.Meta, error) {
	if err := a.allowed(name); err != nil {
		return secrets.Value{}, secrets.Meta{}, err
	}
	return a.secrets.Get(ctx, name)
}

func (a *appConfigAccess) PutSecret(ctx context.Context, name secrets.Name, v secrets.Value, by string) (secrets.Meta, error) {
	if err := a.allowedWrite(name); err != nil {
		return secrets.Meta{}, err
	}
	return a.secrets.Put(ctx, name, v, by)
}

func (a *appConfigAccess) ListSecrets(ctx context.Context, prefix string) ([]secrets.Meta, error) {
	if a.secrets == nil || a.admit == nil {
		return nil, secrets.ErrOutOfScope
	}
	var out []secrets.Meta
	for m, err := range a.secrets.All(ctx) {
		if err != nil {
			return nil, err
		}
		if m.Set && strings.HasPrefix(string(m.Name), prefix) && a.admit(m.Name) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (a *appConfigAccess) DeleteSecret(ctx context.Context, name secrets.Name, by string) error {
	if err := a.allowedWrite(name); err != nil {
		return err
	}
	return a.secrets.Delete(ctx, name, by)
}

// closeSecrets closes the secret store before the store it writes through.
func (k *Kernel) closeSecrets() error {
	if k.sec == nil {
		return nil
	}
	s := k.sec
	k.sec = nil
	if err := s.close(); err != nil {
		return fmt.Errorf("kernel: secrets close: %w", err)
	}
	return nil
}

// hasOwnerVerifier is whether any of the app's identity extensions may assert
// owner assurance (Spec.OwnerVerifier). bootConfig refuses an app that has one
// and no config.Options.OwnerSet, so ProtectOwner keys can never silently be
// checked as admin keys.
func hasOwnerVerifier(exts []auth.Extension) bool {
	return slices.ContainsFunc(exts, func(e auth.Extension) bool { return e.Spec.OwnerVerifier })
}

// ownerSetOf is config.Options.OwnerSet derived from the app's identity
// extensions: true while any owner-verifier extension reports an owner set. It
// is the owner half of core.auth.owner.required's rule (auth merge.go,
// Service.ownerRequired), so config's ProtectOwner check and the owner gate
// read one fact. It is nil when no extension is an owner verifier carrying an
// OwnerSet, which bootConfig then refuses where one was needed. The extensions'
// functions are read at write time, so an owner set after boot is seen.
func ownerSetOf(exts []auth.Extension) func() bool {
	var fns []func() bool
	for _, e := range exts {
		if e.Spec.OwnerVerifier && e.OwnerSet != nil {
			fns = append(fns, e.OwnerSet)
		}
	}
	if len(fns) == 0 {
		return nil
	}
	return func() bool {
		return slices.ContainsFunc(fns, func(f func() bool) bool { return f() })
	}
}
