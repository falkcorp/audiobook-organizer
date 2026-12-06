// file: internal/plugins/acoustid/kinds.go
// version: 1.2.0
// guid: cc290cd0-ca86-4aec-8775-d6b3559a975a
// last-edited: 2026-11-19

package acoustid

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// Native books Task kinds for the acoustid plugin (F5-05, 05-tasks 5T.8.2 group
// T5): the plugin's eight v2 definitions, each as a tasks.Task kind named
// "books." + the HEAD def ID. They are DARK: nothing registers them before the
// tasks flip (F5-18), which also removes HEAD's v2 shells. No kinds*.go file
// imports pkg/plugin/sdk (the T5 gate); the sdk-facing half of the shells
// (HEAD's Reporter, the progress sink) is in env.go and the definition files.
//
// Every definition has one shared core and two shells over it: HEAD's Run (the
// v2 shell, in the definition's own file) and the native tasks.Task in a
// kinds_<name>.go file. A core reaches its stores only through the env it is
// handed (rule R10): reads through env.Store, writes through env.Writer, the
// dedup engine through env.Engine, and the run (logging, progress, pools)
// through the hooks on kindEnv. Modelled on internal/plugins/dedup (F5-04).

const (
	// kindPrefix is rule R3: tasks.Kind("books." + <HEAD def ID>).
	kindPrefix = "books."

	// signalMemDB is the readiness component every kind waits for (HEAD's
	// NoWarmupWait false); a NoWarmupWait definition declares none.
	signalMemDB tasks.ReadySignal = "books.memdb"
)

// fingerprintKey is the concurrency key six of the eight definitions share
// (HEAD "acoustid.fingerprint": never two fingerprint writers at once), built
// from the prefix, so a full kind name is spelled out exactly once per kind.
var fingerprintKey = tasks.Key(kindPrefix + "acoustid.fingerprint")

// onlineKey is acoustid.lookup-online's own key (HEAD "acoustid.online").
var onlineKey = tasks.Key(kindPrefix + "acoustid.online")

// settingsManageScopes is the route requirement of HEAD's settings.manage atom
// (internal/books/atoms.go). internal/books imports this package through its
// import graph, so the table cannot be read from here; it is the same copy
// internal/plugins/maintenance and internal/plugins/dedup keep, and drifts the
// same way (their copies are the reference: the atom-table golden test in
// internal/books pins the original).
var settingsManageScopes = []rbac.Permission{
	"core:settings.manage", "books:settings.manage", "core:tasks.manage", "core:system.view",
	"core:system.manage", "core:library.manage", "core:library.browse", "core:integrations.manage",
}

// scanTriggerScopes is the route requirement of HEAD's scan.trigger atom
// (internal/books/atoms.go), copied for the same import-graph reason as
// settingsManageScopes.
var scanTriggerScopes = []rbac.Permission{"books:scan"}

// scanButtonStart is the start requirement of the kinds behind HEAD's
// scan.trigger buttons. Their routes let an editor start them, so the native
// kind keeps that access under the tasks flip instead of R6's settings.manage
// (owner decision 2026-12-06: keep today's access).
func scanButtonStart() rbac.Requirement { return rbac.AllOf(scanTriggerScopes...) }

// kindStartRequirement is rule R6 for every acoustid definition: none declares
// Permissions at HEAD, and the registry defaults an empty list to
// settings.manage. The copied requirement includes core:system.manage, which
// the systemChecker strips; that is tracked in todo.d for F5-18 and matches the
// siblings.
func kindStartRequirement() rbac.Requirement {
	return rbac.AllOf(settingsManageScopes...)
}

// kindCommon is the Common block every definition shares; the caller fills the
// per-definition fields (Title, Help, Effects, Resume, Priority, Timeout...).
// noWarmup is HEAD's NoWarmupWait: true leaves Ready nil (rule R5).
func kindCommon(kind tasks.Kind, sched func(tasks.Kind) *tasks.Schedule, noWarmup bool) tasks.Common {
	c := tasks.Common{Perms: tasks.Permissions{Start: kindStartRequirement(), Manage: taskmanage.Requirement()}}
	if !noWarmup {
		c.Ready = []tasks.ReadySignal{signalMemDB}
	}
	taskkit.SetSchedule(&c, kind, sched)
	return c
}

// res names books resources for an Effects value, from the pkg/ops constants
// only (a literal name is a drift the resource-vocabulary test cannot see).
func res(rs ...ops.Resource) []entity.Ref {
	out := make([]entity.Ref, len(rs))
	for i, r := range rs {
		out[i] = tasks.Res("books", string(r))
	}
	return out
}

// kindModeKeys are the param keys that would carry the run's mode: dry_run,
// dryRun and apply, and live, which acoustid.fingerprint-duration-repair and
// acoustid.window-backfill took at HEAD (default false: a dry run). The mode
// comes from the start request (05-tasks 5T.3.7), never from params, so a
// native shell refuses them rather than dropping them silently: tasks decodes
// native params with plain json.Unmarshal, and a dropped {"live":false} would
// turn a dry-run start into a live write, a dropped {"live":true} a Preview
// into a silent no-op.
var kindModeKeys = []string{"dry_run", "dryRun", "apply", "live"}

// decodeKindParams is the native shells' params step: a mode key is refused
// (case-insensitively, as encoding/json matches field names), then the rest is
// decoded into v. Empty and null params decode to the zero value; params that
// are not a JSON object are refused. A checkpoint is NOT decoded here: HEAD's
// checkpoint structs carry "live":true, so Restore decodes them straight.
func decodeKindParams(kind tasks.Kind, raw json.RawMessage, v any) error {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(t, &keys); err != nil {
		return fmt.Errorf("%s: decode params: %w", kind, err)
	}
	for key := range keys {
		for _, banned := range kindModeKeys {
			if strings.EqualFold(key, banned) {
				return fmt.Errorf("%s: params carry %q; the run's mode comes from the start request, not params", kind, key)
			}
		}
	}
	if err := json.Unmarshal(t, v); err != nil {
		return fmt.Errorf("%s: decode params: %w", kind, err)
	}
	return nil
}

// decodeNativeParams is decodeKindParams into a fresh P.
func decodeNativeParams[P any](kind tasks.Kind, raw json.RawMessage) (P, error) {
	var v P
	err := decodeKindParams(kind, raw, &v)
	return v, err
}

// refuseKindModeKeys is decodeKindParams for a shell whose body takes no params
// of its own; any other key is ignored, as HEAD ignored the params of these defs.
func refuseKindModeKeys(kind tasks.Kind, raw json.RawMessage) error {
	return decodeKindParams(kind, raw, &struct{}{})
}

// kindLiveOnly is the refusal a live-only writer gives a Preview run: HEAD has
// no preview for it, and a native Preview must not write.
func kindLiveOnly(rc *tasks.RC, kind tasks.Kind) error {
	if rc.Mode() != tasks.ModeLive {
		return fmt.Errorf("%s: preview not supported; start with mode live", kind)
	}
	return nil
}

// KindDeps is what the native kinds need from their owner. Nothing passes it in
// production before F5-18, which wires the stores, the gated writer behind
// NewWriter and the engine behind NewEngine; tests pass fakes. Every field is
// a narrow interface or a function (no aggregate store interface, the F5-06
// precedent).
type KindDeps struct {
	// Store is the read side every kind takes.
	Store kindStore
	// NewWriter builds the run's writer over its kernel-gated tasks.Writer.
	NewWriter func(tasks.Writer) kindWriter
	// NewEngine builds the dedup engine over the run's gated writer
	// (acoustid.scan; the engine writes candidates through its own stores,
	// seams.d/F5-05.md).
	NewEngine func(tasks.Writer) scanEngine
	// Candidates is the candidate list the scan's summary and the reset pass
	// read; nil means no embedding store, and both skip that step as HEAD did.
	Candidates candidateReads

	// Lookup is acoustid.lookup-online's AcoustID.org access.
	Lookup LookupDeps
	// Fingerprint is the host access of the fpcalc-running kinds
	// (acoustid.backfill, acoustid.fingerprint-rescan,
	// acoustid.fingerprint-duration-repair).
	Fingerprint FingerprintDeps
	// Window is acoustid.window-backfill's lease manager, scan probe and process
	// facts (WindowKindDeps).
	Window WindowKindDeps
}

// Kinds returns every native kind this plugin declares, in HEAD's
// OperationDefs order, with Schedule: sched(kind) on each (rule R9; a nil sched
// means no schedule). Nothing calls it in production before F5-18.
func (p *Plugin) Kinds(deps KindDeps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return kindList(p, deps, sched)
}

// kindList is Kinds as a package-level function: tasklint's unregistered-kind
// rule counts package-level list functions only, and not a method.
func kindList(p *Plugin, deps KindDeps, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return []tasks.Definition{
		p.scanNative(deps, sched),
		p.backfillNative(deps, sched),
		p.fingerprintRescanNative(deps, sched),
		p.resetAllNative(deps, sched),
		p.lshBackfillNative(deps, sched),
		p.onlineLookupNative(deps, sched),
		p.durationRepairNative(deps, sched),
		p.windowBackfillNative(deps, sched),
	}
}

// kindListRoot names kindList from non-test code so tasklint's
// unregistered-kind rule counts it a registration root (a list function nothing
// references registers nothing, and the analyzer does not load test files).
// F5-18 deletes it with the HEAD shells.
var _ = kindList

// The brief's list-function line, kept so the method stays referenced.
var _ = (*Plugin).Kinds

// writerFor builds the run's writer over its kernel-gated tasks.Writer,
// refusing a run whose owner declared no factory (or one that returned nothing).
func writerFor(kind tasks.Kind, d KindDeps, rc *tasks.RC) (kindWriter, error) {
	if err := errNeed(kind, "NewWriter", d.NewWriter != nil); err != nil {
		return nil, err
	}
	w := d.NewWriter(rc.Writer())
	if w == nil {
		return nil, errNeedWriter(kind)
	}
	return w, nil
}
