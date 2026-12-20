// file: core/kernel/cutover_importers.go
// guid: 6f2b8d41-a903-4c7e-b5d8-1e9a07c3f562

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/internal/configstore"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// lateImporters are the importers Manifest.Cutover receives (06 §6.4.2).
// The migration list is built at P2, before the stores the importers write
// through exist (config's native store after P0/P4a, the secrets store at
// the start of P4b), so each importer a Cutover func holds is a forwarding
// value: it refuses with module.ErrImporterNotBound until the kernel binds it,
// and a step that runs before then fails instead of writing anywhere. The
// offline opens share storageOptions and so build the same values; they never
// bind them, which is the point: an offline open can plan the list but no
// step it could run writes through an importer.
type lateImporters struct {
	mu  sync.RWMutex
	cfg config.Importer
	sec secrets.Importer
	// legacy and allowRegen back Importers.Legacy and Importers.AllowKeyRegen
	// (F3-07 d): bound after Prepare, at the start of P4b, with the rest.
	legacy     func(storage.Owner) storage.Reader
	allowRegen bool
	// lookup backs Importers.OperatorSet: the config store's Lookup, bound
	// with the importers (bindLookup); nil = unbound.
	lookup func(config.Path) (config.KeyState, bool)
	// usr, roles and aud back Importers.Auth, Roles and Audit (F4-08 B3): the
	// identity boot's own store instances, bound by bindIdentity at the start of
	// P4b; nil = unbound (an app that did not declare the identity boot never
	// binds them, and a step that reaches one fails).
	usr   auth.Importer
	roles rbac.Importer
	aud   audit.Logger
	// taskImp, taskRuns and logImp back Importers.Tasks and Log (F5-18): the
	// native task store's importer and run reader over c/tasks/, and the journal's
	// importer over c/log/, bound by bindNative at the start of P4b; nil = unbound.
	taskImp  tasks.Importer
	taskRuns runGetter
	logImp   log.Importer
	// integ, aiJobs and notif back Importers.Integrations, AIJobs and Notify
	// (F7): bound by bindIntegrations, which nothing in the boot calls until
	// F7-09's flip builds them over c/integrations/, c/ai/ and c/notify/ at the
	// start of P4b; nil = unbound.
	integ  integrations.Importer
	aiJobs ai.Importer
	notif  notify.Importer
	// passthrough and sec back Importers.PassthroughValues, SecretNames and
	// SecretValue (F7-09): the config store's operator layer and the secrets
	// store, bound by bindReads with the other P4b reads; nil = unbound.
	passthrough func() iter.Seq2[config.Path, config.OperatorValue]
	secReads    secretReads
	// stored backs the stored half of Importers.Lookup: the config store's
	// DB layer (c/config/) as the earlier cutover steps left it, read row by
	// row, because the layered store attaches that layer only at P4d and its
	// Lookup at P4b sees the operator layers and the defaults alone. Bound by
	// bindStored with the other P4b reads; nil = unbound (Lookup then answers
	// the layered store's view).
	stored func(ctx context.Context, p config.Path) (json.RawMessage, bool, error)
}

// secretReads is the part of *secrets.Store that Importers.SecretNames and
// SecretValue read.
type secretReads interface {
	All(ctx context.Context) iter.Seq2[secrets.Meta, error]
	Get(ctx context.Context, n secrets.Name) (secrets.Value, secrets.Meta, error)
}

// valuesFor are the importers module id's Cutover func is handed: the
// forwarding values, with Importers.Tasks scoped to id (lateTasks.StampView).
// An empty id is the importers with no module behind them: every StampView
// refuses. Nothing in the boot passes one (a test does, to pin the refusal).
// Every call site that builds a migration list goes through manifestMigrations,
// which takes the lateImporters and not a built value, so none can hand a
// Cutover func an importer scoped to a different module, or to none.
func (l *lateImporters) valuesFor(id module.ID) module.Importers {
	return module.Importers{
		Config: lateConfig{l}, Secrets: lateSecrets{l},
		Auth: lateAuth{l}, Roles: lateRoles{l}, Audit: lateAudit{l},
		Tasks: lateTasks{l: l, owner: id}, Log: lateLog{l},
		Legacy: l.legacyReader, AllowKeyRegen: l.allowKeyRegen,
		OperatorSet: l.operatorSet,
		AIJobs:      lateAIJobs{l}, Integrations: lateIntegrations{l}, Notify: lateNotify{l},
		SecretNames: l.secretNames, SecretValue: l.secretValue,
		PassthroughValues: l.passthroughValues,
		Lookup: func(p config.Path) (config.KeyState, bool, error) {
			return l.moduleLookup(id, p)
		},
	}
}

// bindLookup points Importers.OperatorSet at the config store's Lookup.
func (l *lateImporters) bindLookup(f func(config.Path) (config.KeyState, bool)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lookup = f
}

// operatorSet is Importers.OperatorSet: whether an operator layer locks p,
// and which one. False while unbound or for an unregistered path.
func (l *lateImporters) operatorSet(p config.Path) (string, bool) {
	l.mu.RLock()
	f := l.lookup
	l.mu.RUnlock()
	if f == nil {
		return "", false
	}
	ks, ok := f(p)
	if !ok || ks.LockedBy == "" {
		return "", false
	}
	return ks.LockedBy, true
}

// bindLegacy points Importers.Legacy at db's legacy ranges and fixes
// Importers.AllowKeyRegen at allowRegen. The reader is nil for an owner with no
// claims (storage.DB.Legacy's ok=false), never a typed zero value a step could
// mistake for an open range.
func (l *lateImporters) bindLegacy(db *storage.DB, allowRegen bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.legacy = func(o storage.Owner) storage.Reader {
		lr, ok := db.Legacy(o)
		if !ok {
			return nil
		}
		return lr
	}
	l.allowRegen = allowRegen
}

func (l *lateImporters) legacyReader(o storage.Owner) storage.Reader {
	l.mu.RLock()
	f := l.legacy
	l.mu.RUnlock()
	if f == nil {
		return nil
	}
	return f(o)
}

func (l *lateImporters) allowKeyRegen() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.allowRegen
}

// bind points the importers at their stores; a nil argument leaves that
// importer unbound. Binding twice replaces the first binding.
func (l *lateImporters) bind(c config.Importer, s secrets.Importer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg, l.sec = c, s
}

func (l *lateImporters) config() (config.Importer, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.cfg == nil {
		return nil, module.ErrImporterNotBound
	}
	return l.cfg, nil
}

func (l *lateImporters) secrets() (secrets.Importer, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.sec == nil {
		return nil, module.ErrImporterNotBound
	}
	return l.sec, nil
}

type lateConfig struct{ l *lateImporters }

func (c lateConfig) Stage(b *storage.Batch, p config.Path, v json.RawMessage, by string) error {
	imp, err := c.l.config()
	if err != nil {
		return err
	}
	return imp.Stage(b, p, v, by)
}

func (c lateConfig) Default(p config.Path) (json.RawMessage, error) {
	imp, err := c.l.config()
	if err != nil {
		return nil, err
	}
	return imp.Default(p)
}

type lateSecrets struct{ l *lateImporters }

func (s lateSecrets) ImportSecret(ctx context.Context, b *storage.Batch, w secrets.Write) error {
	imp, err := s.l.secrets()
	if err != nil {
		return err
	}
	return imp.ImportSecret(ctx, b, w)
}

func (s lateSecrets) ImportUnreadable(ctx context.Context, b *storage.Batch, n secrets.Name, reason, by string) error {
	imp, err := s.l.secrets()
	if err != nil {
		return err
	}
	return imp.ImportUnreadable(ctx, b, n, reason, by)
}

// bindIdentity points Importers.Auth, Roles and Audit at the identity boot's
// stores (identity_boot.go buildIdentityStores): the same instances the auth
// and rbac services are built over, so a role imported at P4b is in the role
// cache Freeze loads. A nil argument leaves that importer unbound.
func (l *lateImporters) bindIdentity(a auth.Importer, r rbac.Importer, au audit.Logger) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usr, l.roles, l.aud = a, r, au
}

func (l *lateImporters) identity() (auth.Importer, rbac.Importer, audit.Logger) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.usr, l.roles, l.aud
}

// lateAuth, lateRoles and lateAudit forward to the identity boot's stores and
// refuse with module.ErrImporterNotBound until bindIdentity ran.
type lateAuth struct{ l *lateImporters }

func (a lateAuth) get() (auth.Importer, error) {
	if u, _, _ := a.l.identity(); u != nil {
		return u, nil
	}
	return nil, module.ErrImporterNotBound
}

func (a lateAuth) ImportUser(b *storage.Batch, u *auth.User, passwordHash string) error {
	imp, err := a.get()
	if err != nil {
		return err
	}
	return imp.ImportUser(b, u, passwordHash)
}

func (a lateAuth) ImportAPIKey(b *storage.Batch, k *auth.APIKey, tokenSHA256 [32]byte) error {
	imp, err := a.get()
	if err != nil {
		return err
	}
	return imp.ImportAPIKey(b, k, tokenSHA256)
}

func (a lateAuth) ImportIdentity(b *storage.Batch, id *auth.ExternalIdentity) error {
	imp, err := a.get()
	if err != nil {
		return err
	}
	return imp.ImportIdentity(b, id)
}

func (a lateAuth) ImportInviteAllow(b *storage.Batch, email string) error {
	imp, err := a.get()
	if err != nil {
		return err
	}
	return imp.ImportInviteAllow(b, email)
}

// GetUser reads a user the identity store holds, committed by an earlier chunk
// of the identity step (books' M3 reads a key's owner back through it:
// m3.NativeReader). It is the one read on Importers.Auth: the bound store is
// the auth service's own *authstore.Store, which has it, and the importer
// interface does not, so a caller asks for it with a type assertion on
// Importers.Auth. It refuses with module.ErrImporterNotBound until
// bindIdentity ran, and with errNoNativeRead when the bound importer cannot read.
func (a lateAuth) GetUser(ctx context.Context, id auth.UserID) (*auth.User, error) {
	imp, err := a.get()
	if err != nil {
		return nil, err
	}
	r, ok := imp.(interface {
		GetUser(context.Context, auth.UserID) (*auth.User, error)
	})
	if !ok {
		return nil, errNoNativeRead
	}
	return r.GetUser(ctx, id)
}

// errNoNativeRead is the answer of GetUser and GetRole when the importer bound
// to them cannot read back: no caller could tell an absent record from a store
// that cannot be asked, so it is its own error and never auth.ErrNotFound.
var errNoNativeRead = errors.New("kernel: the identity importer bound at this boot cannot read back what it stored")

type lateRoles struct{ l *lateImporters }

// GetRole reads a role the role store holds, committed by an earlier chunk
// (m3.NativeReader, as lateAuth.GetUser). It refuses like GetUser.
func (r lateRoles) GetRole(ctx context.Context, name rbac.RoleName) (*rbac.Role, error) {
	_, imp, _ := r.l.identity()
	if imp == nil {
		return nil, module.ErrImporterNotBound
	}
	rd, ok := imp.(interface {
		GetRole(context.Context, rbac.RoleName) (*rbac.Role, error)
	})
	if !ok {
		return nil, errNoNativeRead
	}
	return rd.GetRole(ctx, name)
}

func (r lateRoles) ImportRole(b *storage.Batch, role *rbac.Role) error {
	_, imp, _ := r.l.identity()
	if imp == nil {
		return module.ErrImporterNotBound
	}
	return imp.ImportRole(b, role)
}

type lateAudit struct{ l *lateImporters }

func (a lateAudit) get() (audit.Logger, error) {
	if _, _, au := a.l.identity(); au != nil {
		return au, nil
	}
	return nil, module.ErrImporterNotBound
}

func (a lateAudit) Record(ctx context.Context, e audit.Event) error {
	lg, err := a.get()
	if err != nil {
		return err
	}
	return lg.Record(ctx, e)
}

func (a lateAudit) RecordIn(ctx context.Context, b *storage.Batch, e audit.Event) error {
	lg, err := a.get()
	if err != nil {
		return err
	}
	return lg.RecordIn(ctx, b, e)
}

// Emit drops the event while unbound: it is the asynchronous, best-effort
// path (audit.Logger.Emit never fails), and nothing before P4b has a store to
// queue it for.
func (a lateAudit) Emit(ctx context.Context, e audit.Event) {
	if lg, err := a.get(); err == nil {
		lg.Emit(ctx, e)
	}
}

// runGetter is the read of one stored run: tasks.RunStore.Get.
type runGetter interface {
	Get(ctx context.Context, id tasks.RunID) (tasks.RunRecord, error)
}

// bindNative points Importers.Tasks at the native task store's importer, with
// the run reader the importer's Get answers from, and Importers.Log at the
// journal's importer (F5-18; 05-tasks 5T.8.3, 05-logging §5). A nil argument
// leaves that importer unbound. Binding twice replaces the first binding.
func (l *lateImporters) bindNative(ti tasks.Importer, runs runGetter, li log.Importer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taskImp, l.taskRuns, l.logImp = ti, runs, li
}

func (l *lateImporters) native() (tasks.Importer, runGetter, log.Importer) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.taskImp, l.taskRuns, l.logImp
}

// lateTasks forwards to the native task importer and refuses with
// module.ErrImporterNotBound until bindNative ran.
//
// owner is the module whose Cutover func holds this value (valuesFor): the
// kind-bearing calls it scopes are StampView and RenameKind, below.
type lateTasks struct {
	l     *lateImporters
	owner module.ID
}

// ErrStampNotOwned is lateTasks.StampView's refusal of a kind the stamping
// module does not own.
var ErrStampNotOwned = errors.New("kernel: a module may stamp only its own kinds' View rules")

// ErrRenameNotOwned is lateTasks.RenameKind's refusal of a rename where the
// renaming module owns neither or only one of the two kinds.
var ErrRenameNotOwned = errors.New("kernel: a module may rename only its own kinds, both from and to")

func (t lateTasks) get() (tasks.Importer, error) {
	if imp, _, _ := t.l.native(); imp != nil {
		return imp, nil
	}
	return nil, module.ErrImporterNotBound
}

func (t lateTasks) Run(ctx context.Context, b *storage.Batch, r tasks.RunRecord) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.Run(ctx, b, r)
}

func (t lateTasks) RunData(ctx context.Context, b *storage.Batch, id tasks.RunID, d tasks.RunData) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.RunData(ctx, b, id, d)
}

// ImportedRun forwards tasks.ImportedRunReader. The native importer is one;
// an importer that is not has imported nothing a step could read back.
func (t lateTasks) ImportedRun(ctx context.Context, b *storage.Batch, id tasks.RunID) (tasks.RunRecord, bool, error) {
	imp, err := t.get()
	if err != nil {
		return tasks.RunRecord{}, false, err
	}
	rd, ok := imp.(tasks.ImportedRunReader)
	if !ok {
		return tasks.RunRecord{}, false, nil
	}
	return rd.ImportedRun(ctx, b, id)
}

// checkpointRows is the bound importer's tasks.CheckpointRowImporter. The
// native importer is one; another importer has no checkpoints to convert.
func (t lateTasks) checkpointRows() (tasks.CheckpointRowImporter, error) {
	imp, err := t.get()
	if err != nil {
		return nil, err
	}
	c, ok := imp.(tasks.CheckpointRowImporter)
	if !ok {
		return nil, fmt.Errorf("kernel: the bound task importer cannot convert checkpoints to rows")
	}
	return c, nil
}

// CheckpointRuns forwards tasks.CheckpointRowImporter.
func (t lateTasks) CheckpointRuns(ctx context.Context, prefix string) ([]tasks.RunID, error) {
	c, err := t.checkpointRows()
	if err != nil {
		return nil, err
	}
	return c.CheckpointRuns(ctx, prefix)
}

// ImportedCheckpoints forwards tasks.CheckpointRowImporter.
func (t lateTasks) ImportedCheckpoints(ctx context.Context, id tasks.RunID, prefix string) iter.Seq2[tasks.NamedCheckpoint, error] {
	c, err := t.checkpointRows()
	if err != nil {
		return func(yield func(tasks.NamedCheckpoint, error) bool) { yield(tasks.NamedCheckpoint{}, err) }
	}
	return c.ImportedCheckpoints(ctx, id, prefix)
}

// ImportedCheckpoint forwards tasks.CheckpointRowImporter.
func (t lateTasks) ImportedCheckpoint(ctx context.Context, b *storage.Batch, id tasks.RunID, name string) ([]byte, bool, error) {
	c, err := t.checkpointRows()
	if err != nil {
		return nil, false, err
	}
	return c.ImportedCheckpoint(ctx, b, id, name)
}

// DeleteCheckpoint forwards tasks.CheckpointRowImporter.
func (t lateTasks) DeleteCheckpoint(ctx context.Context, b *storage.Batch, id tasks.RunID, name string) error {
	c, err := t.checkpointRows()
	if err != nil {
		return err
	}
	return c.DeleteCheckpoint(ctx, b, id, name)
}

// ImportedRow forwards tasks.CheckpointRowImporter.
func (t lateTasks) ImportedRow(ctx context.Context, b *storage.Batch, id tasks.RunID, rowID string) (bool, error) {
	c, err := t.checkpointRows()
	if err != nil {
		return false, err
	}
	return c.ImportedRow(ctx, b, id, rowID)
}

// RebuildSubjectIndex forwards tasks.CheckpointRowImporter.
func (t lateTasks) RebuildSubjectIndex(ctx context.Context) error {
	c, err := t.checkpointRows()
	if err != nil {
		return err
	}
	return c.RebuildSubjectIndex(ctx)
}

func (t lateTasks) Clock(ctx context.Context, b *storage.Batch, k tasks.Kind, c tasks.Clock) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.Clock(ctx, b, k, c)
}

func (t lateTasks) Pause(ctx context.Context, b *storage.Batch, p tasks.Pause) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.Pause(ctx, b, p)
}

func (t lateTasks) StandDown(ctx context.Context, b *storage.Batch, s tasks.StandDown) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.StandDown(ctx, b, s)
}

func (t lateTasks) Debounce(ctx context.Context, b *storage.Batch, d tasks.DebounceBucket) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.Debounce(ctx, b, d)
}

func (t lateTasks) Stamp(ctx context.Context, b *storage.Batch, subject entity.Ref, k tasks.Kind, at time.Time) error {
	imp, err := t.get()
	if err != nil {
		return err
	}
	return imp.Stamp(ctx, b, subject, k, at)
}

// RenameKind forwards the move of a kind's runs and snapshot from one kind name
// to another, and only when BOTH names are the owner's own kinds. The rename
// carries from's definition snapshot, and with it the View rule that decides who
// may read every run, onto to (renameSingle), so a module that could name a
// foreign kind on either side could move its own runs under another module's
// kind (read there by that kind's rule) or take another module's runs and rule
// as its own. core.* is refused for the reason StampView refuses it: no
// manifest's ID is "core". The same owner as StampView's, and refused before
// anything is staged and before the unbound check.
func (t lateTasks) RenameKind(ctx context.Context, b *storage.Batch, from, to tasks.Kind, cursor string, limit int) (string, error) {
	if t.owner == "" || from.Module() != string(t.owner) || to.Module() != string(t.owner) {
		return "", fmt.Errorf("%w: module %q renamed %s to %s", ErrRenameNotOwned, t.owner, from, to)
	}
	imp, err := t.get()
	if err != nil {
		return "", err
	}
	return imp.RenameKind(ctx, b, from, to, cursor, limit)
}

// StampView forwards tasks.ViewStamper (m4 finds it by type assertion, as it
// finds Get): the native importer records the View rule of an imported kind in
// its definition snapshot. It refuses with module.ErrImporterNotBound until
// bindNative ran, and when the bound importer cannot stamp.
func (t lateTasks) StampView(ctx context.Context, b *storage.Batch, k tasks.Kind, v tasks.KindView) error {
	// A snapshot decides who may read every run of its kind, so a module's
	// cutover may stamp only the kinds in its own namespace (Kind.Module() is the
	// text before the first '.'; the registration rule is the same,
	// ProblemTaskKindNamespace). The owner is the compiled manifest entry's ID,
	// enabled or not: a disabled module's cutover still runs (core_level.go), and
	// books' stamps books.retired.* and books.repairs.* as books. "core" is no
	// manifest's ID, so a core.* kind is refused here too, and so is every stamp
	// through an importer scoped to no module. Refused before anything is staged.
	if t.owner == "" || k.Module() != string(t.owner) {
		return fmt.Errorf("%w: module %q stamped %s", ErrStampNotOwned, t.owner, k)
	}
	imp, err := t.get()
	if err != nil {
		return err
	}
	st, ok := imp.(tasks.ViewStamper)
	if !ok {
		return fmt.Errorf("kernel: the bound tasks importer %T cannot record a kind's View rule", imp)
	}
	return st.StampView(ctx, b, k, v)
}

// Get reads a run the native store holds, committed by an earlier chunk of the
// tasks step (books' activity rewrite asks for a repairs row's run through a type
// assertion on Importers.Tasks: m4.RunReader). It refuses with
// module.ErrImporterNotBound until bindNative ran.
func (t lateTasks) Get(ctx context.Context, id tasks.RunID) (tasks.RunRecord, error) {
	_, runs, _ := t.l.native()
	if runs == nil {
		return tasks.RunRecord{}, module.ErrImporterNotBound
	}
	return runs.Get(ctx, id)
}

// lateLog forwards to the journal importer and refuses with
// module.ErrImporterNotBound until bindNative ran.
type lateLog struct{ l *lateImporters }

func (g lateLog) Import(ctx context.Context, recs []log.ImportedRecord) error {
	_, _, imp := g.l.native()
	if imp == nil {
		return module.ErrImporterNotBound
	}
	return imp.Import(ctx, recs)
}

// bindIntegrations points Importers.Integrations, AIJobs and Notify at core's
// importers (F7). A nil argument leaves that importer unbound. Nothing in the
// boot calls it until F7-09's flip, so on every boot before it the three
// forwarders refuse with module.ErrImporterNotBound and no cutover step can
// stage through them.
func (l *lateImporters) bindIntegrations(in integrations.Importer, aj ai.Importer, n notify.Importer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.integ, l.aiJobs, l.notif = in, aj, n
}

func (l *lateImporters) integrationsImporters() (integrations.Importer, ai.Importer, notify.Importer) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.integ, l.aiJobs, l.notif
}

// lateIntegrations, lateAIJobs and lateNotify forward to core's F7 importers
// and refuse with module.ErrImporterNotBound until bindIntegrations ran.
type lateIntegrations struct{ l *lateImporters }

func (i lateIntegrations) ImportInstance(ctx context.Context, b *storage.Batch, inst integrations.StoredInstance) error {
	imp, _, _ := i.l.integrationsImporters()
	if imp == nil {
		return module.ErrImporterNotBound
	}
	return imp.ImportInstance(ctx, b, inst)
}

type lateAIJobs struct{ l *lateImporters }

func (a lateAIJobs) ImportJob(ctx context.Context, b *storage.Batch, j ai.StoredJob) error {
	_, imp, _ := a.l.integrationsImporters()
	if imp == nil {
		return module.ErrImporterNotBound
	}
	return imp.ImportJob(ctx, b, j)
}

type lateNotify struct{ l *lateImporters }

func (n lateNotify) ImportRule(ctx context.Context, b *storage.Batch, r notify.Rule) error {
	_, _, imp := n.l.integrationsImporters()
	if imp == nil {
		return module.ErrImporterNotBound
	}
	return imp.ImportRule(ctx, b, r)
}

// bindReads points Importers.PassthroughValues at the config store's operator
// layer and Importers.SecretNames and SecretValue at the secrets store, the
// same instances the config and secrets importers are bound to. A nil argument
// leaves that read unbound.
func (l *lateImporters) bindReads(passthrough func() iter.Seq2[config.Path, config.OperatorValue], sec secretReads) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.passthrough = passthrough
	if isNil(sec) {
		sec = nil
	}
	l.secReads = sec
}

// passthroughValues is Importers.PassthroughValues.
func (l *lateImporters) passthroughValues() (iter.Seq2[config.Path, config.OperatorValue], error) {
	l.mu.RLock()
	f := l.passthrough
	l.mu.RUnlock()
	if f == nil {
		return nil, module.ErrImporterNotBound
	}
	return f(), nil
}

// integrationSecretPrefix is the one part of the secrets store the cutover
// reads: an integration instance's secrets (05-metadata M1.10).
const integrationSecretPrefix = "integrations."

func (l *lateImporters) secretStore() (secretReads, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.secReads == nil {
		return nil, module.ErrImporterNotBound
	}
	return l.secReads, nil
}

// secretNames is Importers.SecretNames: every set name under
// integrationSecretPrefix, unreadable ones included, in the store's (name)
// order. A cleared marker is not a held secret and is left out.
func (l *lateImporters) secretNames(ctx context.Context) ([]secrets.Name, error) {
	st, err := l.secretStore()
	if err != nil {
		return nil, err
	}
	var out []secrets.Name
	for m, err := range st.All(ctx) {
		if err != nil {
			return nil, err
		}
		if m.Set && strings.HasPrefix(string(m.Name), integrationSecretPrefix) {
			out = append(out, m.Name)
		}
	}
	return out, nil
}

// secretValue is Importers.SecretValue: found false when n is unset or cannot
// be decrypted (an unreadable marker included), the store's error for anything
// else, and secrets.ErrOutOfScope for a name outside integrationSecretPrefix,
// refused before the store is asked.
func (l *lateImporters) secretValue(ctx context.Context, n secrets.Name) (string, bool, error) {
	if !strings.HasPrefix(string(n), integrationSecretPrefix) {
		return "", false, fmt.Errorf("%w: the cutover reads only %s* secrets, not %q", secrets.ErrOutOfScope, integrationSecretPrefix, n)
	}
	st, err := l.secretStore()
	if err != nil {
		return "", false, err
	}
	v, _, err := st.Get(ctx, n)
	switch {
	case errors.Is(err, secrets.ErrNotSet), errors.Is(err, secrets.ErrKeyUnavailable), errors.Is(err, secrets.ErrCorrupt):
		return "", false, nil
	case err != nil:
		return "", false, err
	}
	return v.Reveal(), true, nil
}

// bindStored points the stored half of Importers.Lookup at the config
// store's DB layer.
func (l *lateImporters) bindStored(f func(ctx context.Context, p config.Path) (json.RawMessage, bool, error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stored = f
}

// storedConfigRow reads one override row of native, the config store's DB layer:
// its value, false when the path has no row or the row does not decode (Attach
// quarantines such a row's section at P4d, so it is no stored value).
func storedConfigRow(native *configstore.Store) func(ctx context.Context, p config.Path) (json.RawMessage, bool, error) {
	return func(ctx context.Context, p config.Path) (json.RawMessage, bool, error) {
		for ov, err := range native.Load(ctx) {
			if err != nil {
				return nil, false, err
			}
			if ov.Path == p {
				return ov.Value, ov.Value != nil, nil
			}
		}
		return nil, false, nil
	}
}

// moduleLookup is Importers.Lookup for module id: the config store's Lookup,
// for "modules.<id>" and below only, with the stored layer applied as P4d's
// Attach will apply it. At P4b the layered store has not attached c/config/,
// so its own answer is the operator layers over the defaults; a value an
// earlier cutover step staged (books' M2 moved enable_ai_parsing there) is in
// c/config/ already. The stored row wins where Attach lets it win: on a key no
// operator layer locks, or on a FailClosed key (05-config §1.3.5). A secret
// key's state carries no value, so it is left as it is.
func (l *lateImporters) moduleLookup(id module.ID, p config.Path) (config.KeyState, bool, error) {
	root := "modules." + string(id)
	if id == "" || (string(p) != root && !strings.HasPrefix(string(p), root+".")) {
		return config.KeyState{}, false, fmt.Errorf("%w: module %q asked for %q", module.ErrLookupOutOfNamespace, id, p)
	}
	l.mu.RLock()
	f := l.lookup
	l.mu.RUnlock()
	if f == nil {
		return config.KeyState{}, false, module.ErrImporterNotBound
	}
	ks, ok := f(p)
	if !ok || ks.Secret != nil || (ks.LockedBy != "" && !ks.FailClosed) {
		return ks, ok, nil
	}
	l.mu.RLock()
	stored := l.stored
	l.mu.RUnlock()
	if stored == nil {
		return ks, ok, nil
	}
	v, found, err := stored(context.Background(), p)
	if err != nil {
		return config.KeyState{}, false, fmt.Errorf("kernel: Importers.Lookup %s: the stored layer: %w", p, err)
	}
	if found {
		ks.Effective, ks.Source = v, config.SourceOverride
	}
	return ks, ok, nil
}
