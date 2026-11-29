// file: core/integrations/write.go
// version: 1.4.1
// guid: 29ac02ee-bf78-408e-a1cf-db1779640943
// last-edited: 2026-11-19

package integrations

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// The bodies of Put, Delete and Test (M1.3, M1.4, M1.5). Put and Delete run
// under the writer mutex; Test takes it only to read an adapter, never across
// its build or probe.

// shaped is a request's settings after the shared Put/Test rules.
type shaped struct {
	// settings is the stored layer: every non-secret field as it would be
	// stored (a locked field keeps its stored value), and no secret field.
	settings map[string]any
	// view is the effective layer the request would serve: settings with
	// the operator overlay applied.
	view map[string]any
	// clear holds the secret fields the request clears (an explicit null).
	clear map[string]bool
}

// shape applies the settings rules Put and Test share: every field is one of
// the adapter's; a secret field holds nil (clear), "" or its own secrets.Ref
// (keep), and its value travels in secretsIn only; a field an operator value
// locks may be omitted or repeat its effective value, and anything else is
// ErrFieldLocked; URL-typed fields are absolute URLs without userinfo; the
// effective settings validate against the adapter's schema. The effective
// values of the locked fields are read from ops through a's fields, not
// from cur's view, which holds no operator value while cur's adapter is
// unknown (an operator-only instance being created).
func shape(ref Ref, a *adapter, inst InstanceConfig, secretsIn map[string]secrets.Value, storedSettings map[string]any, cur *slot, ops map[string]config.OperatorValue, val SettingsValidator) (shaped, error) {
	fs := a.fs
	out := shaped{settings: map[string]any{}, clear: map[string]bool{}}
	for _, f := range sortedFields(inst.Settings) {
		v := inst.Settings[f]
		p, known := fs.props[f]
		if !known {
			return shaped{}, invalidf("settings field %q is not a field of adapter %s", f, a.desc.meta.ID)
		}
		if p.secret {
			if err := checkSecretSetting(ref, f, v); err != nil {
				return shaped{}, err
			}
			if v == nil {
				out.clear[f] = true
			}
			continue
		}
		switch v.(type) {
		case secrets.Value, *secrets.Value, secrets.Ref, *secrets.Ref:
			return shaped{}, invalidf("settings field %q of %s is not a secret field and cannot hold a secret", f, ref)
		}
		out.settings[f] = v
	}
	for _, f := range sortedFields(secretsIn) {
		if !fs.isSecret(f) {
			return shaped{}, invalidf("secretsIn names %q, which is not a secret field of adapter %s", f, a.desc.meta.ID)
		}
	}
	var locked map[string]string
	if cur != nil {
		locked = cur.cfg.Locked
	}
	eff := overlayValues(fs, storedSettings, ops)
	for _, f := range sortedFields(locked) {
		if fs.isSecret(f) {
			if v, ok := secretsIn[f]; (ok && resupplied(v, secretName(ref, f))) || out.clear[f] {
				return shaped{}, fmt.Errorf("%w: %s field %s is set by %s", ErrFieldLocked, ref, f, locked[f])
			}
			continue
		}
		if v, ok := out.settings[f]; ok && !equalValue(v, eff[f]) {
			return shaped{}, fmt.Errorf("%w: %s field %s is set by %s", ErrFieldLocked, ref, f, locked[f])
		}
		if sv, ok := storedSettings[f]; ok {
			out.settings[f] = sv
		} else {
			delete(out.settings, f)
		}
	}
	for _, f := range fs.urls {
		if s, ok := out.settings[f].(string); ok && s != "" {
			if err := checkURL(f, s); err != nil {
				return shaped{}, err
			}
		}
	}
	out.view = maps.Clone(out.settings)
	for f := range locked {
		if v, ok := eff[f]; ok && !fs.isSecret(f) {
			out.view[f] = v
		}
	}
	if err := validateSettings(a.desc.meta.Settings, fs, out.view); err != nil {
		return shaped{}, err
	}
	// The kind's own rule, over the same effective layer the schema judged.
	// The layer it is handed as "stored" is what the instance serves now, the
	// stored layer with the operator overlay applied: a value an operator
	// already locks is part of the row being replaced, though the stored layer
	// does not hold it (a locked field keeps its stored value), so the rule can
	// grandfather it like a stored one instead of refusing every Put of an
	// instance over a value only the operator can change. A create has no row
	// to replace and is handed nil.
	var prior map[string]any
	if storedSettings != nil {
		prior = eff
	}
	if err := runValidator(val, a.desc.meta.ID, out.view, prior); err != nil {
		return shaped{}, err
	}
	return out, nil
}

// checkSecretSetting checks the Settings value of secret field f: nil, ""
// or the field's own secrets.Ref (or its decoded JSON form).
func checkSecretSetting(ref Ref, f string, v any) error {
	want := secretName(ref, f)
	switch sv := v.(type) {
	case nil:
		return nil
	case string:
		if sv == "" {
			return nil
		}
	case secrets.Ref:
		if sv.Name() == want {
			return nil
		}
	default:
		if name, ok := refName(v); ok && name == want {
			return nil
		}
	}
	return invalidf("secret field %q of %s holds its secrets.Ref (%s) or nothing; its value travels in secretsIn", f, ref, want)
}

// localFor applies the Local rule Put and Test share (SEC2-7): a writer with
// secret rights (writer.secrets: core:admin, an interactive principal and the
// role named admin) may set Local for the destinations it stores; anyone else,
// a custom-role core:admin included, may only keep a stored Local over
// unchanged destinations. It returns Local and the origin it is bound to.
func localFor(w writer, want bool, stored *StoredInstance, destChanged bool, newO map[string]string) (bool, string, error) {
	if !want {
		return false, "", nil
	}
	switch {
	case w.secrets:
		return true, signature(newO), nil
	case stored != nil && stored.Malformed == "" && stored.Config.Local && !destChanged:
		return true, stored.LocalOrigin, nil
	}
	return false, "", fmt.Errorf("%w: setting Local, or keeping it across a destination change, needs core:admin, the admin role and an interactive principal", ErrForbidden)
}

// secretWritten reports the first secret field of fs that the write stores
// or clears: a re-supplied value in secretsIn (an empty, echoed or
// mask-shaped one is not a value, see resupplied), or an explicit null in
// inst.Settings. Keeping a stored secret, by its own ref or an empty value,
// is not a write. HEAD's config write counts the same two shapes
// (appconfig/write.go: secretSets and secretClears).
func secretWritten(ref Ref, fs fieldSet, inst InstanceConfig, secretsIn map[string]secrets.Value) (string, bool) {
	for _, f := range fs.secrets {
		if v, ok := secretsIn[f]; ok && resupplied(v, secretName(ref, f)) {
			return f, true
		}
		if v, ok := inst.Settings[f]; ok && v == nil {
			return f, true
		}
	}
	return "", false
}

// secretsFor applies the secret rule Put shares with HEAD's config write
// (appconfig/write.go: every top-level secret key needs an interactive admin):
// a write that stores or clears a secret field needs w.secrets, which is the
// ProtectAdmin check (core:admin on an interactive principal) and the role
// named admin, whatever core:integrations.manage grants. An API key, even one
// holding core:admin, never passes it, and neither does a manager without
// core:admin or one whose core:admin comes from a custom role. A write that
// touches no secret is not held to it, and Test sends body secrets without
// storing them, so it is not held to it either. Moving the destination of an
// instance that holds a secret is held to the same rule (secretHeld).
//
// This is stricter than HEAD for two kinds of secret. HEAD's engine admits a
// webhook secret (under plugins) and a custom metadata source's credentials
// (under metadata_sources) from every caller holding the route's
// settings.manage, so an admin API key, a settings-atom key and a non-admin
// interactive manager lose a write they had; the rule is acceptable only
// while PUT /api/v1/config stays mounted, which keeps that path (see the
// todo.d fragment for retiring it).
func secretsFor(w writer, ref Ref, fs fieldSet, inst InstanceConfig, secretsIn map[string]secrets.Value) error {
	if w.secrets {
		return nil
	}
	if f, ok := secretWritten(ref, fs, inst, secretsIn); ok {
		return fmt.Errorf("%w: writing secret field %q of %s needs core:admin, the admin role and an interactive principal", ErrForbidden, f, ref)
	}
	return nil
}

// secretHeld reports the first secret field of the stored instance whose
// secret a write that moves the destination, repairs a malformed row or
// creates the instance over leftover records would drop: HEAD's egress rule
// (appconfig/egress.go) refuses a host change while a credential is stored
// unless the same write replaces or clears it, and a write that may not store
// or clear secrets (w.secrets) can do neither, so for it the move is refused.
// Without the refusal it could destroy a secret it was refused the clearing
// of (move the URL away and back: the first move drops the record, and the
// move back has nothing to restore). Refusing the destination change itself is
// what stops that.
//
// A readable row holds a secret when its settings carry the field's own ref:
// the row's ref alone is the test, with no record lookup, one predicate for
// the row. Beyond refusing over a stored record it has one more effect: a
// manager's move over a dangling ref (a ref whose record is gone) is refused
// too, where nothing could be lost. A malformed row cannot say, nor which
// destination its secret was written for, and a create has no row at all, so
// for those any record under the instance counts (recordsUnderInstance: under
// every adapter of the kind's secret fields, not just the one the write
// names): the repair, or the create over it, would delete or orphan it (a
// record outlives its row when the row went malformed, or was removed behind
// the registry's back). There only a stored record counts, never an operator
// value, which is withheld rather than dropped.
func (r *Registry) secretHeld(ctx context.Context, ref Ref, fs fieldSet, stored *StoredInstance) (string, bool, error) {
	if stored == nil || stored.Malformed != "" {
		held, err := r.recordsUnderInstance(ctx, ref, stored)
		if err != nil || len(held) == 0 {
			return "", false, err
		}
		return fieldOf(ref, held[0]), true, nil
	}
	for _, f := range fs.secrets {
		if sr, ok := stored.Config.Settings[f].(secrets.Ref); ok && sr.Name() == secretName(ref, f) {
			return f, true, nil
		}
	}
	return "", false, nil
}

// fieldOf is the field a record name of ref's instance is under.
func fieldOf(ref Ref, n secrets.Name) string {
	return strings.TrimPrefix(string(n), string(secretName(ref, "")))
}

// recordsUnderInstance lists the stored secret records ref's instance owns,
// found by every name they could sit under, because the secret store has no
// listing by prefix: the refs the stored settings hold under the instance's
// prefix (integrations.<kind>.<id>.), and the secret field of every adapter of
// the kind, not just the adapter the row or the write names. A malformed row
// names no adapter, and a repair may name a different one than the row had, so
// the named adapter's fields alone would miss records the row's own adapter
// wrote. stored may be nil (a create). The one enumeration behind every rule
// that destroys or refuses to destroy an instance's records: secretHeld
// (repair and create) and deletedRecords (delete).
func (r *Registry) recordsUnderInstance(ctx context.Context, ref Ref, stored *StoredInstance) ([]secrets.Name, error) {
	prefix := string(secretName(ref, ""))
	var names []secrets.Name
	if stored != nil {
		for _, f := range sortedFields(stored.Config.Settings) {
			if sr, ok := stored.Config.Settings[f].(secrets.Ref); ok && strings.HasPrefix(string(sr.Name()), prefix) {
				names = append(names, sr.Name())
			}
		}
	}
	for _, a := range r.adapters {
		if a.desc.meta.Kind != ref.Kind {
			continue
		}
		for _, f := range a.fs.secrets {
			names = append(names, secretName(ref, f))
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	var held []secrets.Name
	for _, n := range names {
		stale, err := r.staleRecord(ctx, n)
		if err != nil {
			return nil, err
		}
		if stale {
			held = append(held, n)
		}
	}
	return held, nil
}

// keepRule is the stored-secret rule Put and Test share (M1.3 Put, M1.4
// step 2). A write that moves a destination keeps no stored secret. One that
// moves none keeps every stored secret it does not clear, with the
// SecretsOrigin it was written for, even when that is not today's
// effective destination (an operator value moved it since): the secrets
// stay withheld and are served again once the operator value is removed,
// as M1.4 step 2's "removing the operator value reverts to the stored row"
// requires. The exception is a write that supplies a secret while the
// stored ones are withheld: the row then records today's destination for
// the new secret, so the withheld ones cannot stay beside it and are
// dropped. destChanged compares effective origins; it is also the stored
// layer's test, because a locked field keeps its stored value and an
// unlocked field's stored value is its effective one.
//
// A Put by a writer that may not write secrets (writer.secrets) never reaches the drop
// with a stored secret: secretHeld refuses its destination change first.
type keepRule struct {
	keep   bool   // the stored secrets the write does not clear are kept
	serve  bool   // and served: their SecretsOrigin is today's destinations
	origin string // the SecretsOrigin the written row records
}

// secretsKept applies keepRule to a write over stored (nil: none) whose
// effective destinations go from oldO to newO; writes reports a write that
// supplies a secret value.
func secretsKept(stored *StoredInstance, destChanged bool, oldO, newO map[string]string, writes bool) keepRule {
	readable := stored != nil && stored.Malformed == ""
	match := readable && stored.SecretsOrigin == signature(oldO)
	k := keepRule{keep: readable && !destChanged && (match || !writes), origin: signature(newO)}
	k.serve = k.keep && match
	if k.keep {
		// Over unchanged destinations a matching SecretsOrigin already is
		// signature(newO); a withheld one is carried as it is.
		k.origin = stored.SecretsOrigin
	}
	return k
}

// suppliesSecret reports whether secretsIn re-supplies any secret field of
// fs (an empty, echoed or mask-shaped value does not count).
func suppliesSecret(ref Ref, fs fieldSet, secretsIn map[string]secrets.Value) bool {
	for _, f := range fs.secrets {
		if v, ok := secretsIn[f]; ok && resupplied(v, secretName(ref, f)) {
			return true
		}
	}
	return false
}

// adapterFor resolves the adapter a write names: inst.Adapter, else the
// stored row's, else the operator instance's. A stored instance's adapter
// cannot change (F7-01: delete and re-create), except while its row is
// malformed (the repair).
func (r *Registry) adapterFor(inst InstanceConfig, stored *StoredInstance) (*adapter, error) {
	id := inst.Adapter
	readable := stored != nil && stored.Malformed == ""
	if id == "" {
		switch {
		case readable:
			id = stored.Config.Adapter
		case stored == nil:
			id = r.o.OperatorInstances[inst.Ref]
		}
	}
	if readable && id != stored.Config.Adapter {
		return nil, invalidf("%s is an instance of %s; an instance's adapter does not change (delete it and create a new one)", inst.Ref, stored.Config.Adapter)
	}
	if err := id.Validate(); err != nil {
		return nil, err
	}
	a := r.adapters[id]
	if a == nil {
		return nil, fmt.Errorf("%w: %s is not registered in this binary", ErrUnknownAdapter, id)
	}
	if a.desc.meta.Kind != inst.Ref.Kind {
		return nil, invalidf("adapter %s is of kind %s, not %s", id, a.desc.meta.Kind, inst.Ref.Kind)
	}
	return a, nil
}

// readableSettings is a stored row's settings, or nil for no row or a
// malformed one.
func readableSettings(stored *StoredInstance) map[string]any {
	if stored == nil || stored.Malformed != "" {
		return nil
	}
	return stored.Config.Settings
}

// storedOSO is a readable stored row's OperatorSecretOrigin, or nil.
func storedOSO(stored *StoredInstance) map[string]string {
	if stored == nil || stored.Malformed != "" {
		return nil
	}
	return stored.OperatorSecretOrigin
}

// putPlan is one validated Put, ready to stage.
type putPlan struct {
	row    StoredInstance
	writes []secrets.Write
	events []audit.Event
	// newCredentials is set when the Put writes a secret value: the human
	// action a ClassAuth hold waits for (M2.4). Clearing or dropping a
	// secret is not.
	newCredentials bool
}

// planPut validates inst against the snapshot and computes the row, the
// secret writes and the audit records of the Put. The caller holds r.mu.
func (r *Registry) planPut(ctx context.Context, w writer, inst InstanceConfig, secretsIn map[string]secrets.Value) (putPlan, error) {
	snap := r.snap.Load()
	if snap.storeErr != nil {
		return putPlan{}, fmt.Errorf("no write while the instance store cannot be read: %w", snap.storeErr)
	}
	ref := inst.Ref
	var stored *StoredInstance
	if row, ok := snap.rows[ref]; ok {
		stored = &row
	}
	a, err := r.adapterFor(inst, stored)
	if err != nil {
		return putPlan{}, err
	}
	if err := secretsFor(w, ref, a.fs, inst, secretsIn); err != nil {
		return putPlan{}, err
	}
	var expect uint64
	if stored != nil {
		expect = stored.Config.Version
	}
	if inst.Version != expect {
		return putPlan{}, fmt.Errorf("%w: %s is at version %d, the write names %d", ErrVersionConflict, ref, expect, inst.Version)
	}
	if stored == nil {
		if err := r.checkCapacity(snap, ref, a); err != nil {
			return putPlan{}, err
		}
	}
	storedSettings := readableSettings(stored)
	ops := snap.ops[ref]
	sh, err := shape(ref, a, inst, secretsIn, storedSettings, snap.slots[ref], ops, r.validatorFor(ref.Kind))
	if err != nil {
		return putPlan{}, err
	}
	fs := a.fs
	keys := fs.destinationKeys()
	// The destinations before and after, from the effective views (the
	// stored layer with the operator overlay applied): a port change beside
	// an operator-set host is a destination change.
	oldO, newO := fs.origins(overlayValues(fs, storedSettings, ops)), fs.origins(sh.view)
	readable := stored != nil && stored.Malformed == ""
	destChanged := readable && !sameOrigins(keys, oldO, newO)
	if !w.secrets && (destChanged || !readable) {
		// !readable is a create (stored == nil) as well as a repair: the loop
		// below deletes every record sitting under a secret field's name when
		// there is no readable row to say what belongs to it. Nothing is
		// staged yet and nothing has dialed: the refusal leaves the row, the
		// secrets and the audit log as they were.
		f, held, err := r.secretHeld(ctx, ref, fs, stored)
		if err != nil {
			return putPlan{}, err
		}
		if held {
			return putPlan{}, fmt.Errorf("%w: %s holds a secret reference or record (field %q); changing its destination, repairing its row or creating it over a record would drop it, which needs core:admin, the admin role and an interactive principal", ErrForbidden, ref, f)
		}
	}
	kept := secretsKept(stored, destChanged, oldO, newO, suppliesSecret(ref, fs, secretsIn))

	var p putPlan
	target := instanceEntity(ref)
	by := w.subject()
	dropped := false
	for _, f := range fs.secrets {
		name := secretName(ref, f)
		if v, ok := secretsIn[f]; ok && resupplied(v, name) {
			p.writes = append(p.writes, secrets.Write{Name: name, Value: v, By: by})
			p.events = append(p.events, audit.Event{
				Action: "core.integration.write_secret", Outcome: audit.Success, Target: target,
				Details: map[string]any{"instance": ref.String(), "field": f},
			})
			sh.settings[f] = secrets.RefTo(name)
			p.newCredentials = true
			continue
		}
		sr, isRef := storedSettings[f].(secrets.Ref)
		had := isRef && sr.Name() == name
		if kept.keep && had && !sh.clear[f] {
			sh.settings[f] = secrets.RefTo(name)
			continue
		}
		// stale: a stored record sits under the name. A row's ref without
		// one is dangling, and dropping it loses no secret.
		stale := false
		if had || !readable {
			// A record may sit under the name: the field's old secret, or
			// one a deleted instance of this ID left. It is deleted, never
			// revived.
			var err error
			stale, err = r.staleRecord(ctx, name)
			if err != nil {
				return putPlan{}, err
			}
			if stale {
				p.writes = append(p.writes, secrets.Write{Name: name, Delete: true, By: by})
			}
		}
		// A stored record is removed either as a drop or as a clear, and the
		// audit says which. A secret is dropped (the update record's Reason)
		// when the request did not ask for it: any record when no row
		// accounts for it (!readable), the row's own when the write moves a
		// destination or does not clear it itself. A request that clears the
		// secret of a readable row over unchanged destinations is the
		// request's own act: it is audited as core.integration.clear_secret,
		// one record per field, naming the field and never a value. A ref
		// with no record under it has nothing to lose and records neither.
		if stale {
			if !readable || destChanged || !sh.clear[f] {
				dropped = true
			} else {
				p.events = append(p.events, audit.Event{
					Action: "core.integration.clear_secret", Outcome: audit.Success, Target: target,
					Details: map[string]any{"adapter": string(a.desc.meta.ID), "instance": ref.String(), "field": f},
				})
			}
		}
	}
	if !readable {
		// No readable row says what belongs to the instance, so a writer with
		// secret rights (the gate above refused anyone else while a record
		// exists) removes every record under it, not only the ones under the
		// written adapter's fields: a record left under another adapter's
		// field would stay unreferenced and make every later delete of the
		// instance need secret rights.
		held, err := r.recordsUnderInstance(ctx, ref, stored)
		if err != nil {
			return putPlan{}, err
		}
		planned := make(map[secrets.Name]bool, len(p.writes))
		for _, sw := range p.writes {
			planned[sw.Name] = true
		}
		for _, n := range held {
			if !planned[n] {
				p.writes = append(p.writes, secrets.Write{Name: n, Delete: true, By: by})
				dropped = true
			}
		}
	}
	local, localOrigin, err := localFor(w, inst.Local, stored, destChanged, newO)
	if err != nil {
		return putPlan{}, err
	}
	var oso map[string]string
	switch {
	case w.secrets:
		// An admin (writer.secrets) approves the destinations it chooses: each one's
		// effective origin, which may join the admin's port to the
		// operator's host (R8-5). A destination the operator supplies whole
		// is not the admin's choice: the operator's own origin is served by
		// that rule already, and the stored value under it is locked and
		// unseen, so the admin's write neither approves it nor forgets the
		// approval an earlier admin write recorded for it.
		opDest := fs.operatorDestinations(operatorFields(fs, ops), sh.view)
		oso = map[string]string{}
		for _, k := range keys {
			switch {
			case opDest[k]:
				if o, ok := storedOSO(stored)[k]; ok {
					oso[k] = o
				}
			case newO[k] != "":
				oso[k] = newO[k]
			}
		}
		if len(oso) == 0 {
			oso = nil
		}
	case readable:
		oso = maps.Clone(stored.OperatorSecretOrigin)
		for _, k := range keys {
			if oldO[k] != newO[k] {
				delete(oso, k)
			}
		}
	}
	p.row = StoredInstance{
		Config: InstanceConfig{
			Ref: ref, Adapter: a.desc.meta.ID, Name: inst.Name, Enabled: inst.Enabled, Priority: inst.Priority,
			Origin: w.origin(), Local: local, Settings: sh.settings, Limits: inst.Limits,
			Version: expect, Updated: r.now().UTC(),
		},
		LocalOrigin: localOrigin, SecretsOrigin: kept.origin, OperatorSecretOrigin: oso,
	}
	details := map[string]any{"instance": ref.String(), "adapter": string(a.desc.meta.ID), "origin": string(w.origin()), "local": local}
	ev := audit.Event{Action: "core.integration.update", Outcome: audit.Success, Target: target, Details: details}
	switch {
	case stored == nil:
		ev.Action = "core.integration.create"
	case destChanged:
		ev.Action = "core.integration.change_url"
		details["destinations"] = signature(newO)
		details["previous_destinations"] = signature(oldO)
	}
	if dropped {
		// The fact is the record's Reason: a detail key naming secrets would
		// be masked by the audit redactor.
		ev.Reason = "secrets_dropped"
	}
	p.events = append([]audit.Event{ev}, p.events...)
	return p, nil
}

// checkCapacity refuses a create past core.integrations.max_instances_per_kind
// or the adapter's Meta.MaxInstances.
func (r *Registry) checkCapacity(snap *snapshot, ref Ref, a *adapter) error {
	kind, same := 0, 0
	for rf, row := range snap.rows {
		if rf.Kind != ref.Kind {
			continue
		}
		kind++
		if row.Config.Adapter == a.desc.meta.ID {
			same++
		}
	}
	if limit := r.settings().MaxInstancesPerKind; kind >= limit {
		return invalidf("kind %s already has %d instances (core.integrations.max_instances_per_kind)", ref.Kind, limit)
	}
	if m := a.desc.meta.MaxInstances; m > 0 && same >= m {
		return invalidf("adapter %s allows %d instances", a.desc.meta.ID, m)
	}
	return nil
}

// staleRecord reports whether a stored secret record (set, or unreadable)
// sits under name. A name an operator value supplies to core secrets is not
// a stored record and cannot be written here.
func (r *Registry) staleRecord(ctx context.Context, name secrets.Name) (bool, error) {
	m, err := r.o.Secrets.Meta(ctx, name)
	if err != nil {
		return false, fmt.Errorf("%w: read secret %s: %w", ErrUnavailable, name, err)
	}
	return m.Source == secrets.SourceStored && (m.Set || m.Err != nil), nil
}

// commitPut stages p in one batch, commits it and swaps the instance. The
// caller holds r.mu.
func (r *Registry) commitPut(ctx context.Context, p putPlan) (err error) {
	ref := p.row.Config.Ref
	b := r.o.NewBatch()
	defer func() { err = errors.Join(err, b.Close()) }()
	v, err := r.o.Store.Put(ctx, b, p.row)
	if err != nil {
		return storeErr(ref, err)
	}
	if err := r.stage(ctx, b, p.writes, p.events); err != nil {
		return err
	}
	row := p.row
	row.Config.Version = v
	row.Config.Stored = true
	if err := r.commitAndPublish(ctx, b, ref, &row); err != nil {
		return err
	}
	if p.newCredentials && r.o.ReleaseAuthHold != nil {
		if err := r.o.ReleaseAuthHold(ctx, ref); err != nil {
			r.log.Warn("integrations: new credentials were stored but the auth hold was not released", "instance", ref.String(), "error", err)
		}
	}
	return nil
}

// stage stages secret writes and audit records into b.
func (r *Registry) stage(ctx context.Context, b *storage.Batch, writes []secrets.Write, events []audit.Event) error {
	for _, wr := range writes {
		if err := r.o.Secrets.Stage(ctx, b, wr); err != nil {
			return fmt.Errorf("%w: stage secret %s: %w", ErrUnavailable, wr.Name, err)
		}
	}
	for _, e := range events {
		if err := r.o.Audit.RecordIn(ctx, b, e); err != nil {
			return fmt.Errorf("%w: audit %s: %w", ErrUnavailable, e.Action, err)
		}
	}
	return nil
}

// storeErr maps an instance-store error: a version conflict, a refused
// record or an absent row stays as it is; anything else is the store being
// unavailable.
func storeErr(ref Ref, err error) error {
	if errors.Is(err, ErrVersionConflict) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotConfigured) {
		return err
	}
	return fmt.Errorf("%w: write %s: %w", ErrUnavailable, ref, err)
}

// commit commits b; a failed precondition is another writer having
// committed first.
func commit(ctx context.Context, b *storage.Batch, ref Ref) error {
	err := b.Commit(ctx, storage.Sync)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, storage.ErrConflict):
		return fmt.Errorf("%w: another writer changed %s first: %w", ErrVersionConflict, ref, err)
	}
	return fmt.Errorf("%w: commit %s: %w", ErrUnavailable, ref, err)
}

// commitAndPublish commits b and publishes ref's new row (nil: none) as one
// step for the stored-secret readers: secretsMu is write-held across both,
// and secretFor read-holds it across its row check and its secret read, so
// a reader sees the old row with the old secret or the new row with the new
// secret, never the old row with a secret the commit wrote for another
// destination. The caller holds r.mu.
func (r *Registry) commitAndPublish(ctx context.Context, b *storage.Batch, ref Ref, row *StoredInstance) error {
	r.secretsMu.Lock()
	defer r.secretsMu.Unlock()
	if err := commit(ctx, b, ref); err != nil {
		return err
	}
	r.applyRow(ref, row)
	return nil
}

// applyRow publishes a snapshot holding row as ref's stored row (nil: no
// row) and recomputes ref's slot. The caller holds r.mu.
func (r *Registry) applyRow(ref Ref, row *StoredInstance) {
	cur := r.snap.Load()
	next := &snapshot{storeErr: cur.storeErr, rows: maps.Clone(cur.rows), ops: cur.ops, slots: maps.Clone(cur.slots)}
	if row == nil {
		delete(next.rows, ref)
	} else {
		next.rows[ref] = *row
	}
	switch {
	case row == nil && next.ops[ref] == nil:
		delete(next.slots, ref)
	default:
		s := r.effective(ref, row, next.ops[ref])
		if old := cur.slots[ref]; old != nil && old.fp == s.fp {
			s = old
		}
		next.slots[ref] = s
	}
	r.publish(next, cur)
}

// deleteNeedsSecretRights is the delete rule, in one place: removing an
// instance that has a stored secret record needs w.secrets, because the
// delete removes the record, which is the dropping of a secret the write is
// otherwise refused (secretsFor, secretHeld). held are the stored records the
// delete would remove. Ruling 1 (the owner's answer pending, todo item 32)
// is the uniform rule: any record. Turning the uniform rule on or off is a
// change to this one function. Narrowing it to fields an adapter marks
// admin-clearable is larger: the predicate needs a new signature (the record
// names plus the adapters' field sets, or the flags), its call site in
// deletedRecords must pass them, the adapter schema needs the tags, and the
// P2 and n2 gates (secretHeld) need a separate decision on whether they
// follow the same flags.
func deleteNeedsSecretRights(held []secrets.Name) bool { return len(held) > 0 }

// deletedRecords is the stored secret records delete of ref would remove, as
// the writes that delete them, or ErrForbidden when w may not remove them
// (deleteNeedsSecretRights). It stages nothing: the refusal leaves the row,
// the records and the audit log as they were. The records are the ones
// recordsUnderInstance finds: the refs in the stored settings, plus the secret
// fields of every registered adapter of the kind. There is no listing by
// prefix, so a record that neither reaches is not found: one written for an
// adapter this binary no longer registers or a field it renamed, on a row
// whose settings do not reference it (a malformed row). It is never served,
// and not destroyed while it cannot be reached: once its adapter is registered
// again it is found again and an admin's delete or repair removes it. An
// integrations operator value does not hide a record: it is an overlay the
// secret store never holds, so a stored record under the same field is still
// found, and a writer without secret rights is refused whether it moves or
// deletes.
func (r *Registry) deletedRecords(ctx context.Context, w writer, ref Ref, stored *StoredInstance) ([]secrets.Write, error) {
	held, err := r.recordsUnderInstance(ctx, ref, stored)
	if err != nil {
		return nil, err
	}
	if !w.secrets && deleteNeedsSecretRights(held) {
		return nil, fmt.Errorf("%w: %s holds a stored secret (%s); deleting it would remove it, which needs core:admin, the admin role and an interactive principal", ErrForbidden, ref, fieldOf(ref, held[0]))
	}
	var writes []secrets.Write
	for _, n := range held {
		writes = append(writes, secrets.Write{Name: n, Delete: true, By: w.subject()})
	}
	return writes, nil
}

// delete removes ref's row and its secrets in one batch. The caller holds
// r.mu.
func (r *Registry) delete(ctx context.Context, w writer, ref Ref) (err error) {
	snap := r.snap.Load()
	if snap.storeErr != nil {
		return fmt.Errorf("no write while the instance store cannot be read: %w", snap.storeErr)
	}
	stored, ok := snap.rows[ref]
	if !ok {
		if snap.slots[ref] != nil {
			return fmt.Errorf("%w: %s exists only through operator values; remove them from the operator layer", ErrFieldLocked, ref)
		}
		return fmt.Errorf("%w: %s", ErrNotConfigured, ref)
	}
	writes, err := r.deletedRecords(ctx, w, ref, &stored)
	if err != nil {
		return err
	}
	b := r.o.NewBatch()
	defer func() { err = errors.Join(err, b.Close()) }()
	if err := r.o.Store.Delete(ctx, b, ref); err != nil {
		return storeErr(ref, err)
	}
	ev := audit.Event{
		Action: "core.integration.delete", Outcome: audit.Success, Target: instanceEntity(ref),
		Details: map[string]any{"instance": ref.String(), "adapter": string(stored.Config.Adapter)},
	}
	if err := r.stage(ctx, b, writes, []audit.Event{ev}); err != nil {
		return err
	}
	if err := r.commitAndPublish(ctx, b, ref, nil); err != nil {
		return err
	}
	if r.o.Forget != nil {
		if err := r.o.Forget(ctx, ref); err != nil {
			r.log.Warn("integrations: the instance was deleted but its outbound state was not dropped", "instance", ref.String(), "error", err)
		}
	}
	return nil
}

// test is Test's body: it builds a throwaway slot as the Put would leave
// the instance, probes it and discards it. Nothing is persisted.
func (r *Registry) test(ctx context.Context, w writer, inst InstanceConfig, secretsIn map[string]secrets.Value) (TestResult, error) {
	ref := inst.Ref
	if !ref.Kind.Valid() {
		return TestResult{}, ref.Validate()
	}
	snap := r.snap.Load()
	var stored *StoredInstance
	var cur *slot
	var ops map[string]config.OperatorValue
	if ref.Instance != "" {
		if err := ref.Instance.Validate(); err != nil {
			return TestResult{}, err
		}
		if row, ok := snap.rows[ref]; ok && snap.storeErr == nil {
			stored = &row
		}
		cur, ops = snap.slots[ref], snap.ops[ref]
	}
	r.mu.Lock()
	a, err := r.adapterFor(inst, stored)
	r.mu.Unlock()
	if err != nil {
		return TestResult{}, err
	}
	storedSettings := readableSettings(stored)
	sh, err := shape(ref, a, inst, secretsIn, storedSettings, cur, ops, r.validatorFor(ref.Kind))
	if err != nil {
		return TestResult{}, err
	}
	fs := a.fs
	oldO, newO := fs.origins(overlayValues(fs, storedSettings, ops)), fs.origins(sh.view)
	readable := stored != nil && stored.Malformed == ""
	destChanged := readable && !sameOrigins(fs.destinationKeys(), oldO, newO)
	local, localOrigin, err := localFor(w, inst.Local, stored, destChanged, newO)
	if err != nil {
		return TestResult{}, err
	}
	kept := secretsKept(stored, destChanged, oldO, newO, suppliesSecret(ref, fs, secretsIn))
	given := map[string]secrets.Value{}
	for _, f := range fs.secrets {
		name := secretName(ref, f)
		if v, ok := secretsIn[f]; ok && resupplied(v, name) {
			given[f] = v
			sh.settings[f] = secrets.RefTo(name)
			continue
		}
		if sr, ok := storedSettings[f].(secrets.Ref); ok && sr.Name() == name && kept.keep && !sh.clear[f] {
			sh.settings[f] = secrets.RefTo(name)
		}
	}
	row := StoredInstance{
		Config: InstanceConfig{
			Ref: ref, Adapter: a.desc.meta.ID, Name: inst.Name, Enabled: true, Priority: inst.Priority,
			Origin: w.origin(), Local: local, Settings: sh.settings, Limits: inst.Limits, Updated: r.now().UTC(),
		},
		LocalOrigin: localOrigin, SecretsOrigin: kept.origin,
	}
	if readable {
		row.OperatorSecretOrigin = stored.OperatorSecretOrigin
	}
	r.mu.Lock()
	s := r.effective(ref, &row, ops)
	r.mu.Unlock()
	s.storedSecrets = kept.serve
	if kept.serve {
		s.secretsOrigin = stored.SecretsOrigin
	}
	s.given = given
	if s.problem != "" {
		return TestResult{OK: false, Class: ClassInvalid}, nil
	}
	return r.runTest(ctx, s), nil
}

// runTest builds s, runs Health and the kind's extra test, and closes it.
// The result carries only OK, the Class and a status (SEC-15).
func (r *Registry) runTest(ctx context.Context, s *slot) TestResult {
	if msg := r.secretFinding(ctx, s); msg != "" {
		// The static findings Health reports come first: a required secret
		// the test has nothing to send for is the config's fault.
		c, _ := healthClass(HealthMisconfigured)
		return TestResult{Class: c}
	}
	inst, err := r.build(ctx, s)
	if err != nil {
		return TestResult{Class: buildClass(err)}
	}
	defer func() {
		if err := inst.Close(); err != nil {
			r.log.Warn("integrations: closing a tested instance failed", "instance", s.cfg.Ref.String(), "error", err)
		}
	}()
	pctx, cancel := context.WithTimeout(ctx, r.settings().ProbeTimeout)
	defer cancel()
	h := inst.Health(pctx)
	if c, failed := healthClass(h.Status); failed {
		return TestResult{Class: c}
	}
	if t, ok := inst.(Tester); ok {
		if err := t.Test(pctx); err != nil {
			res := TestResult{Class: ClassOf(ctx, err)}
			if e, ok := errors.AsType[*Error](err); ok {
				res.Status = e.Status
			}
			return res
		}
	}
	return TestResult{OK: true}
}

// healthClass maps a failed health status to the Class a TestResult
// reports; OK and Degraded (reachable) are not failures.
func healthClass(s HealthStatus) (Class, bool) {
	switch s {
	case HealthOK, HealthDegraded:
		return ClassUnknown, false
	case HealthDown:
		return ClassTransient, true
	case HealthAuthFailed:
		return ClassAuth, true
	case HealthMisconfigured:
		return ClassInvalid, true
	case HealthDisabled:
		return ClassRefusedLocal, true
	}
	return ClassUnknown, true
}

// buildClass classifies a build failure: the adapter's own *Error gives
// its Class; anything else is the settings' fault (a build does no I/O,
// M1.4), never the Registry's wrapping of it.
func buildClass(err error) Class {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Class
	}
	return ClassInvalid
}

// sinceOrZero is the time elapsed since start, at least 1ns once started.
func sinceOrZero(now func() time.Time, start time.Time) time.Duration {
	d := now().Sub(start)
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}
