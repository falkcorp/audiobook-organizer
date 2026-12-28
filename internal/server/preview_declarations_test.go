// file: internal/server/preview_declarations_test.go
// guid: f0aca62d-8230-49ce-ab21-61cbd082ce99

package server

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// previewOnlyElsewhere are writing ops whose omitted mode writes nothing
// (write_op_modes.golden records them `preview`) but which have no params key
// that asks for a preview, so they declare no Preview:
var previewOnlyElsewhere = map[string]string{
	// No dry_run: its preview is a different op,
	// metadata.bulk-apply-preview (bulk_apply_preview.go), reached through
	// POST /metadata/bulk-apply-preview.
	"metadata.batch-apply-cached": "preview is the separate metadata.bulk-apply-preview op",
	// Persists candidate rows on every run; no mode key.
	"metadata.candidate-fetch": "no mode key; fetches and stores candidates on every run",
}

// multiModeKeyFamilies are the ops whose declared params type decodes more
// than one mode-key family (dry_run/dryRun, apply, live). Two switches for one decision is a shape to justify, not to
// copy: each entry says how the op combines them, and anyWrites must match
// the op's PreviewSpec.AnyFamilyWrites (EnqueueOp's mode-aware dedupe reads a
// caller's body by it). A new op with two families fails until it is listed
// here, and an entry whose op no longer has two fails too.
var multiModeKeyFamilies = map[string]struct {
	anyWrites bool
	how       string
}{
	// maintenance.version-group-primary-repair left with the maintenance
	// plugin's HEAD defs (F5-18 step 4c).
	// repointVersionPrimaryParams via ExecutionPolicy.Params: Run writes only
	// when apply && !dry_run, two fail-closed switches
	// (repoint_version_primary.go).
	"maintenance.repoint-version-primary": {anyWrites: false, how: "apply && !dry_run"},
}

// TestPreviewDeclarationsMatchTheOpsParams checks every registered op's
// Preview declaration against the op's code, not the ledger:
//
//   - the declaration checks (PreviewSpec.Check, by reflection: its mode keys
//     and LiveOneOf switches are bool fields of the params type it names),
//     and that type decodes every mode key under DisallowUnknownFields;
//   - an op with more than one mode-key family is in multiModeKeyFamilies;
//   - every writing op is classified: one the ledger records `preview` either
//     declares a preview or is listed in previewOnlyElsewhere with the
//     reason, and one recorded `no-mode` declares none.
//
// It does not prove the declared type is the one Run decodes: that is what
// the TestPreviewBehaviour_* tests do, by running ops with previewtest.Resolve's output.
func TestPreviewDeclarationsMatchTheOpsParams(t *testing.T) {
	srv, _, _ := bootRegisteredOpIDs(t)
	ledger := readWriteOpModes(t)
	declared := map[string]int{}
	usedElsewhere := map[string]bool{}
	usedMulti := map[string]bool{}
	for _, od := range srv.opRegistry.ActiveDefs() {
		p := od.Preview
		if !p.IsZero() {
			require.NoError(t, p.Check(), "%s: Preview does not match its params type", od.ID)
			require.True(t, canWrite(od), "%s declares a preview but cannot write", od.ID)
			strictDecodes(t, od.ID, p)
			for _, f := range p.ModeFamilies() {
				declared[f]++
			}
			if len(p.ModeFamilies()) > 1 {
				entry, listed := multiModeKeyFamilies[od.ID]
				require.True(t, listed, "%s decodes mode keys %v from more than one family; list it in multiModeKeyFamilies with how its Run combines them", od.ID, p.ModeKeys())
				require.Equal(t, entry.anyWrites, p.AnyFamilyWrites, "%s: multiModeKeyFamilies says %q; PreviewSpec.AnyFamilyWrites must agree", od.ID, entry.how)
				usedMulti[od.ID] = true
			}
		}
		if !canWrite(od) || isMaintenanceJobOp(od.ID) {
			continue
		}
		switch ledger[od.ID] {
		case "no-mode":
			require.True(t, p.IsZero(), "%s: the ledger says it always writes, yet it declares a preview (mode keys %v); fix whichever is wrong", od.ID, p.ModeKeys())
		case "preview":
			if p.IsZero() {
				_, listed := previewOnlyElsewhere[od.ID]
				require.True(t, listed, "%s: the ledger says omitted mode writes nothing, but it declares no Preview. Declare the params type its Run decodes (OperationDef.Preview), or list it in previewOnlyElsewhere with the reason", od.ID)
				usedElsewhere[od.ID] = true
			}
		}
	}
	for id := range previewOnlyElsewhere {
		require.True(t, usedElsewhere[id], "previewOnlyElsewhere lists %s, which is not a registered ledger-preview op without a declaration; delete the entry", id)
	}
	for id := range multiModeKeyFamilies {
		require.True(t, usedMulti[id], "multiModeKeyFamilies lists %s, which no longer declares two mode-key families; delete the entry", id)
	}
	// "live" left with the acoustid and deluge plugins' HEAD defs (F5-18 step
	// 4b); no registered op decodes it now.
	for _, k := range []string{"dry_run", "apply"} {
		require.Positive(t, declared[k], "no registered op declares %s; the check did not run", k)
	}
}

// TestDryRunFamilyDecodesBothSpellings is the registry-wide half of the
// dry-run spelling rule (the source scan is TestGuard_DryRunParamsAcceptBothSpellings
// in internal/operations/opmode). For every registered op that declares a
// Preview and decodes a dry-run mode key:
//
//   - it decodes BOTH dry_run and dryRun. encoding/json drops a key the params
//     type has no field for, so an op with one spelling previews (or applies,
//     if its default is the unsafe one) on the other with no warning;
//   - each is a *bool, not a plain bool: a plain bool cannot tell an omitted
//     key from false, so omitted would read as APPLY (opmode.ResolveDryRun maps
//     omitted to preview).
//
// The maintenance-job family (isMaintenanceJobOp) is exempt from the *bool
// half only: its params types are the jobs' own DefaultParams shapes, the mode
// is resolved by the dispatcher through opmode.ResolveDryRunDefault from both
// spellings, and the plain bool is the echo of that resolved value
// (allowPlainBool in the opmode guard says so per struct).
func TestDryRunFamilyDecodesBothSpellings(t *testing.T) {
	srv, _, _ := bootRegisteredOpIDs(t)
	checked := 0
	for _, od := range srv.opRegistry.ActiveDefs() {
		p := od.Preview
		if p.IsZero() || (!slices.Contains(p.ModeKeys(), opsregistry.ModeKeyDryRun) && !slices.Contains(p.ModeKeys(), opsregistry.ModeKeyDryRunCamel)) {
			continue
		}
		checked++
		require.True(t, slices.Contains(p.ModeKeys(), opsregistry.ModeKeyDryRun), "%s: Preview params decode dryRun but not dry_run; a caller sending dry_run is silently dropped", od.ID)
		require.True(t, slices.Contains(p.ModeKeys(), opsregistry.ModeKeyDryRunCamel), "%s: Preview params decode dry_run but not dryRun; a caller sending dryRun is silently dropped", od.ID)
		if isMaintenanceJobOp(od.ID) {
			continue
		}
		typ := reflect.TypeOf(p.Params)
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		// VisibleFields includes fields promoted from an embedded struct.
		for _, key := range []string{opsregistry.ModeKeyDryRun, opsregistry.ModeKeyDryRunCamel} {
			for _, f := range reflect.VisibleFields(typ) {
				if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != key {
					continue
				}
				require.Equal(t, reflect.Pointer, f.Type.Kind(), "%s: %s.%s (json %q) must be a *bool so an omitted key reads as preview, not as Go's zero value (APPLY)", od.ID, typ.Name(), f.Name, key)
				require.Equal(t, reflect.Bool, f.Type.Elem().Kind(), "%s: %s.%s must be a *bool", od.ID, typ.Name(), f.Name)
			}
		}
	}
	require.Greater(t, checked, 30, "the check did not run over the registry")
}

// strictDecodes: the declared params type accepts every
// mode key (each mode key and LiveOneOf switch, all true and all false) under
// DisallowUnknownFields.
func strictDecodes(t *testing.T, id string, p opsregistry.PreviewSpec) {
	t.Helper()
	typ := reflect.TypeOf(p.Params)
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	keys := append(p.ModeKeys(), p.LiveOneOf...)
	for _, v := range []bool{true, false} {
		obj := map[string]bool{}
		for _, k := range keys {
			obj[k] = v
		}
		raw, err := json.Marshal(obj)
		require.NoError(t, err)
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		require.NoError(t, dec.Decode(reflect.New(typ).Interface()), "%s: a strict decode of the injected %s fails", id, raw)
	}
}
