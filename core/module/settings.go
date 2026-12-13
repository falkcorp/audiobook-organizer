// file: core/module/settings.go
// guid: 5b0f4d8e-2c79-4a6e-9d13-8e7b6f1a0c42

package module

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// SettingsSection wraps a config.Section[T] so a Manifest can list sections
// of different T (06 §6.4.2). The kernel registers each of an enabled
// module's sections with config before the store loads (06 §6.5.1 P3).
type SettingsSection struct {
	path     config.Path
	register func(r config.Registry) (any, error)
}

// Settings wraps a declared section for Manifest.Settings.
func Settings[T any](s config.Section[T]) SettingsSection {
	return SettingsSection{
		path: s.Path(),
		register: func(r config.Registry) (any, error) {
			h, err := config.Register(r, s)
			if err != nil {
				return nil, err
			}
			return h, nil
		},
	}
}

// Path is the section's declared path.
func (s SettingsSection) Path() config.Path { return s.path }

// Register registers the section with r and returns its *config.Handle[T]
// as an any. Kernel-only: P3 calls it for every section of an enabled
// module, before Store.Load. The zero SettingsSection (not built by
// Settings) fails.
func (s SettingsSection) Register(r config.Registry) (any, error) {
	if s.register == nil {
		return nil, errors.New("module: Register of a SettingsSection not built by module.Settings")
	}
	return s.register(r)
}

// settingsInNamespace reports whether p is "modules.<id>" or below it.
func settingsInNamespace(id ID, p config.Path) bool {
	root := "modules." + string(id)
	return string(p) == root || strings.HasPrefix(string(p), root+".")
}

// SettingsProblems is P1's check of the sections m declares (06 §6.5.1 P1,
// §6.4.2): every path is "modules.<ID>" or below
// (ProblemSettingsNamespace), a section is built by Settings, and no path
// is declared twice by the module. It is the manifest's static half; the
// cross-module overlap is config.Register's refusal at P3 (ErrDuplicate).
// Kernel-only.
func SettingsProblems(m Manifest) []Problem {
	var probs []Problem
	seen := make(map[config.Path]bool, len(m.Settings))
	for i, s := range m.Settings {
		switch {
		case s.register == nil:
			probs = append(probs, Problem{Module: m.ID, Kind: ProblemSettingsNamespace,
				Detail: fmt.Sprintf("Manifest.Settings[%d] was not built by module.Settings", i)})
		case !settingsInNamespace(m.ID, s.path):
			probs = append(probs, Problem{Module: m.ID, Kind: ProblemSettingsNamespace,
				Detail: fmt.Sprintf("settings section %q is outside modules.%s (a section of module %s lives at modules.%s or below, 05-config §1.3.2)", s.path, m.ID, m.ID, m.ID)})
		case seen[s.path]:
			probs = append(probs, Problem{Module: m.ID, Kind: ProblemSettingsNamespace,
				Detail: fmt.Sprintf("settings section %q is declared twice", s.path)})
		}
		seen[s.path] = true
	}
	return probs
}

// Setting returns the live handle of a section this module declared in its
// Manifest, to be read in Register (06 §6.4.2). It is never nil:
//   - the section is declared and the kernel registered it: the live handle;
//   - the section is declared but no live handle exists (app.Describe, which
//     builds no config store, or a boot without core config): a handle
//     holding the section's defaults;
//   - the section is not in the module's Manifest.Settings: it records
//     ProblemSettingsUndeclared and returns a handle holding the defaults.
//
// A handle from a registered section of another T than s is the same
// problem.
func Setting[T any](r *Registrar, s config.Section[T]) *config.Handle[T] {
	var live any
	declared := false
	r.record("Setting", func() {
		live, declared = r.settings[s.Path()]
		if !declared {
			r.problem(ProblemSettingsUndeclared, "settings section %q is not in Manifest.Settings", s.Path())
		}
	})
	if h, ok := live.(*config.Handle[T]); ok && h != nil {
		return h
	}
	if live != nil {
		r.record("Setting", func() {
			r.problem(ProblemSettingsUndeclared, "settings section %q is registered with a different type than %T", s.Path(), s)
		})
	}
	return defaultsHandle(s)
}

// defaultsHandle is a handle holding s's defaults: the section registered
// and loaded in a store of its own, with no layer, and closed. It reads no
// environment and no file, so it cannot differ between hosts. A registration
// that fails (an invalid section) panics: the section is the module's own
// declaration, and the same Register fails the boot at P3 with the error.
func defaultsHandle[T any](s config.Section[T]) *config.Handle[T] {
	ctx := context.Background()
	st, err := config.NewStore(config.Options{AppID: "defaults", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		panic(fmt.Sprintf("module: defaults store: %v", err))
	}
	h, err := config.Register(st.Registry(), s)
	if err != nil {
		panic(fmt.Sprintf("module: settings section %q: %v", s.Path(), err))
	}
	if err := st.Load(ctx); err != nil {
		panic(fmt.Sprintf("module: settings section %q: load: %v", s.Path(), err))
	}
	if err := st.Close(ctx); err != nil {
		panic(fmt.Sprintf("module: settings section %q: close: %v", s.Path(), err))
	}
	return h
}

// Importers are core's importers (03 §3.3 "Store interfaces and importers"),
// each bound by the kernel to its subsystem's keyspace and staging into the
// CALLER's batch (06 §6.4.2). A field exists from the R2 flip that lands its
// importer; the config flip (F3) lands Config and Secrets, the identity flip
// (F4) Auth, Roles and Audit, the tasks flip (F5) Tasks and Log, and the
// integrations flip (F7) AIJobs, Integrations and Notify with the reads books'
// M6 plans from (SecretNames, SecretValue, PassthroughValues, Lookup).
//
// The values a Cutover func receives are bound late: the kernel builds the
// migration list at P2, the importers' stores open at P4b, so each is a
// forwarding value that refuses (ErrImporterNotBound) until the kernel binds
// it at the start of P4b, and a migration that runs before then fails
// instead of writing anywhere. Auth, Roles and Audit are the exception until
// F4-08's boot wiring (B3) binds them: the kernel leaves them nil, and no
// step reads them yet.
type Importers struct {
	Config  config.Importer  // F3
	Secrets secrets.Importer // F3; encrypts with the keyring in the state directory

	// Legacy hands owner's legacy-range reader, the rows its cutover steps plan
	// from. The runner steps a step once per source key and gives it no range,
	// so a step that plans from more than its own source (books' M2 reads the
	// whole settings family) reads it here. It returns nil until the kernel
	// binds it (after Prepare, at the start of P4b) and for an owner that
	// declared no claims; a step treats nil as "the store is not open yet" and
	// fails. Never nil as a func. Added by F3-07 slice d for M2; removed with
	// M2 by the cleanup that deletes the cutover steps (seams.d/F3-07.md).
	Legacy func(owner storage.Owner) storage.Reader
	// AllowKeyRegen reports core.secrets.allow_key_regen as the layers resolved
	// it for this boot: true lets M2 go on without HEAD's settings key and mark
	// the rows it cannot decrypt unreadable. False until bound, and false on a
	// boot whose config store is not wired. Never nil as a func. Added and
	// removed with Legacy.
	AllowKeyRegen func() bool
	// OperatorSet reports whether an operator layer (the environment, the
	// operator file or a flag) sets p for this boot, and which one
	// (config.KeyState.LockedBy): a step that would carry a legacy value into
	// a key the operator now supplies can tell the two apart (books' M2
	// refuses to drop an OAuth allow-list unless the operator supplies the
	// provider list). False until bound, and false on a boot whose config
	// store is not wired. Never nil as a func. Added and removed with Legacy.
	OperatorSet func(p config.Path) (by string, set bool)

	// Auth and Roles are core's identity and role importers (F4; 05-authn,
	// 05-rbac): books' identity step (M3) stages users, API keys, external
	// identities, invite allow-list entries and custom roles through them,
	// every ID kept. The kernel binds them to the same store instances it
	// builds the auth and rbac services over, so a role imported at P4b is
	// in the role cache Freeze loads.
	Auth  auth.Importer
	Roles rbac.Importer

	// Audit is the audit logger M3 stages core.role.create (imported) records
	// with, through RecordIn into each chunk's batch (F4-06's m3.Config.Audit),
	// the same instance the kernel's services write to. The spec's Importers
	// lists no audit field: this one is coined by F4-08, because audit has no
	// importer of its own.
	Audit audit.Logger

	// Tasks is core's task-store importer (F5; 05-tasks 5T.8.3): books' M4
	// stages runs with their data, schedule clocks, pause and stand-down
	// markers, debounce buckets and Requires stamps through it, into the
	// caller's batch, every run's ID kept. The kernel binds it over c/tasks/ at
	// the start of P4b. Like Auth, it also answers a read a caller asks for with
	// a type assertion: Get(ctx, tasks.RunID) (tasks.RunRecord, error) returns a
	// run an earlier chunk committed, which books' activity rewrite uses to find a
	// repairs row's fixer (m4.RunReader). It refuses with ErrImporterNotBound until
	// bound.
	Tasks tasks.Importer
	// Log is core's journal importer (F5; 05-logging §5): books' M5 hands it the
	// decoded system-log rows. Unlike the others it commits its own batches (log
	// is L0 and cannot name a storage type), so M5 relies on the key being a
	// function of each record. The kernel binds it over c/log/ at the start of
	// P4b; it refuses with ErrImporterNotBound until then.
	Log log.Importer

	// AIJobs, Integrations and Notify are core's AI job, integration instance
	// and notify rule importers (F7; 05-ai, 05-metadata M1.10, 05-notify):
	// books' M6 stages HEAD's AI jobs, metadata sources, AI endpoints, download
	// client and webhooks through them into the caller's batch. They refuse
	// with ErrImporterNotBound until the kernel binds them, and the kernel
	// binds none of them until F7-09's flip, which builds each over its
	// keyspace (c/ai/, c/integrations/, c/notify/) at the start of P4b, the
	// integrations importer with integrations.ImportValidator over a registry
	// that holds every module's adapters and AI capabilities.
	AIJobs       ai.Importer
	Integrations integrations.Importer
	Notify       notify.Importer

	// SecretNames and SecretValue read core's secrets store, the one M2 wrote
	// HEAD's credentials into, and only its integration secrets: SecretNames
	// lists every set name under "integrations." (an unreadable one included:
	// M2 marks one it could not decrypt and leaves the name), SecretValue
	// reads one's value, found false when it is unset or cannot be decrypted.
	// A name outside "integrations." is refused with secrets.ErrOutOfScope:
	// the cutover reads where an instance's secrets live (05-metadata M1.10),
	// not the module's own secrets or core's. They refuse with
	// ErrImporterNotBound until bound at the start of P4b. Never nil as funcs.
	// Coined by F7-09 for M6 (m6.Config.SecretNames, SecretValue); removed
	// with M6.
	SecretNames func(ctx context.Context) ([]secrets.Name, error)
	SecretValue func(ctx context.Context, n secrets.Name) (value string, found bool, err error)
	// PassthroughValues are the operator-layer values of passthrough paths
	// (integrations.<kind>.<instance>.<field>), raw and sorted by path, as
	// config's Store.PassthroughValues yields them for this boot: the overlay
	// the integrations Registry applies, which M6 signs an instance's trust
	// from (m6.EffectiveFromPassthrough). It refuses with ErrImporterNotBound
	// until bound at the start of P4b, so a caller can never mistake "not
	// bound yet" for "no operator values". Never nil as a func. Coined by
	// F7-09; removed with M6.
	PassthroughValues func() (iter.Seq2[config.Path, config.OperatorValue], error)
	// Lookup is a key's effective state (config.Store.Lookup), for keys of the
	// module's own namespace only, "modules.<ID>" and below: books' M6 reads
	// modules.books.ai.enable_ai_parsing, which M2 moved out of the blob. The
	// stored layer is applied as P4d's Attach will apply it (a stored row wins
	// on a key no operator layer locks, and on a FailClosed key), read from
	// c/config/ as the earlier steps left it, because the layered store has not
	// attached that layer at P4b. ok
	// is false for an unregistered path; a path outside the namespace is
	// refused with ErrLookupOutOfNamespace, and every path with
	// ErrImporterNotBound until bound at the start of P4b. Never nil as a func.
	// Coined by F7-09; removed with M6.
	Lookup func(p config.Path) (ks config.KeyState, ok bool, err error)
}

// ErrImporterNotBound is what a late-bound importer returns before the
// kernel bound it.
var ErrImporterNotBound = errors.New("module: the importer is not bound yet (it is bound at the start of P4b)")

// ErrLookupOutOfNamespace is Importers.Lookup's refusal of a path outside the
// module's own "modules.<ID>" namespace.
var ErrLookupOutOfNamespace = errors.New("module: Importers.Lookup reads only the module's own modules.<ID> keys")
