// file: internal/books/identity_owner_protect_resend_test.go
// guid: 5b0d7e32-9c14-4a86-b3f1-d2e8a6c04917

package books

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// A client that saves a whole form sends every field it read back, the ones the
// caller did not touch with the value they had. These cells drive that save
// through PUT /api/v1/config over the real composition, as callers who are
// not the owner, and pin what the owner-only keys in it do.
//
//   - An owner-only key resent with the value in force is dropped from the write
//     (appconfig dropUnchangedOwnerKeys): it is no change, and core would ask for
//     the owner before looking.
//   - A key an operator layer locks, one waiting on a restart, a quarantined one,
//     a secret, the provider list and the fail-closed enable_auth are not
//     dropped, and core decides them on its own rules. The consequence that is
//     pinned below as a known refusal: enable_auth (core.auth.mode) is
//     fail-closed, so a caller who is not the owner is refused even when the
//     value is the one in force.

// ownerFormHeads are the owner-only keys of the whole form that the drop covers:
// stored, free of any operator lock, not fail-closed. owner_email is not one:
// the operator sets it in this world, so it is locked. The drop of a stored
// owner_email is pinned by appconfig's TestDropUnchanged_* cells.
var ownerFormHeads = []string{"cf_access_team_domain", "cf_access_aud"}

// writeState is everything a refused or empty save must leave alone.
type writeState struct {
	generation uint64
	keys       map[string]keyState
	updates    int
	rateLimit  string
}

func (w *opWorld) writeState(t *testing.T) writeState {
	t.Helper()
	f := config.Current()
	require.NotNil(t, f)
	return writeState{generation: f.Generation(), keys: w.states(t), updates: w.settingsUpdates(t), rateLimit: viewValue(t, "enable_rate_limit")}
}

// wholeForm is the whole-form save: the owner-only keys the drop covers with
// the value they hold, and the ordinary key enable_rate_limit flipped.
func wholeForm(t *testing.T) map[string]any {
	t.Helper()
	form := map[string]any{}
	for _, head := range ownerFormHeads {
		form[head] = json.RawMessage(viewValue(t, head))
	}
	flipped := "true"
	if viewValue(t, "enable_rate_limit") == "true" {
		flipped = "false"
	}
	form["enable_rate_limit"] = json.RawMessage(flipped)
	return form
}

// TestOwnerProtectBoot_WholeFormSaveWithUnchangedOwnerKeys: with an owner set, a
// session admin who is not the owner saves the whole form. The owner-only keys go
// back unchanged and the one ordinary key changes: the save is accepted and only
// the ordinary key lands. Without the drop core refuses the owner-only keys and
// the ordinary change goes with them.
func TestOwnerProtectBoot_WholeFormSaveWithUnchangedOwnerKeys(t *testing.T) {
	w := bootOwnerWorld(t)
	form := wholeForm(t)
	require.Len(t, form, len(ownerFormHeads)+1, "the cell must send the owner-only keys, not an empty form")
	before := w.writeState(t)

	rec := w.legacyPut(t, w.session, form)
	require.Equal(t, http.StatusOK, rec.Code, "a session admin's whole-form save with unchanged owner-only keys: %s", rec.Body.String())

	after := w.writeState(t)
	require.NotEqual(t, before.rateLimit, after.rateLimit, "the ordinary key did not land")
	require.Equal(t, before.keys, after.keys, "an owner-only key changed")
	for _, head := range ownerFormHeads {
		require.JSONEq(t, string(form[head].(json.RawMessage)), viewValue(t, head), head)
	}
}

// TestOwnerProtectBoot_WholeFormSaveThatChangesAnOwnerKeyWritesNothing: the same
// whole-form save with one owner-only key changed is refused for the caller who is
// not the owner, and nothing at all is written: the ordinary key that rode along
// does not land, the generation does not move, no audit record is made.
func TestOwnerProtectBoot_WholeFormSaveThatChangesAnOwnerKeyWritesNothing(t *testing.T) {
	w := bootOwnerWorld(t)
	// A provider, so a sign-in field has something to change (the legacy fields
	// read and write that list's entry).
	rec := w.patch(t, w.owner, "core.auth.oidc.providers", `[{"id":"github","kind":"github","issuer":"","client_id":"robin-github","scopes":[],"allowed_emails":[],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`)
	require.Equal(t, http.StatusOK, rec.Code, "the owner sets one provider: %s", rec.Body.String())

	for _, c := range []struct {
		name  string
		head  string
		value string
	}{
		{"a stored owner-only key", "cf_access_aud", `"cf-aud-batcave"`},
		{"a field folded into the provider list", "oauth_default_role", `"editor"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			form := wholeForm(t)
			form[c.head] = json.RawMessage(c.value)
			before := w.writeState(t)
			beforeValue := viewValue(t, c.head)
			rec := w.legacyPut(t, w.session, form)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", c.name, rec.Body.String())
			require.Equal(t, before, w.writeState(t), "a refused whole-form save wrote something")
			require.Equal(t, beforeValue, viewValue(t, c.head), "the refused value landed")
		})
	}
}

// TestOwnerProtectBoot_WholeFormSaveBeforeAnOwnerExists: with no owner set every
// owner-only key is operator-only, and what a whole-form save does follows from
// that, not from who asks:
//
//   - the owner-only keys the form resends unchanged are dropped (their value is
//     the one in force), so the save passes and only the ordinary key lands;
//   - enable_auth is not dropped (fail-closed) and core refuses every caller
//     while no owner is set, so a form that includes it is refused whole, with
//     nothing written.
func TestOwnerProtectBoot_WholeFormSaveBeforeAnOwnerExists(t *testing.T) {
	w := bootUnownedWorld(t)
	form := wholeForm(t)
	before := w.writeState(t)

	rec := w.legacyPut(t, w.session, form)
	require.Equal(t, http.StatusOK, rec.Code, "the unchanged owner-only keys of a whole-form save with no owner set: %s", rec.Body.String())
	after := w.writeState(t)
	require.NotEqual(t, before.rateLimit, after.rateLimit, "the ordinary key did not land")
	require.Equal(t, before.keys, after.keys)

	// enable_auth in the form: the known refusal, nothing written.
	form = wholeForm(t)
	form["enable_auth"] = json.RawMessage(viewValue(t, "enable_auth"))
	before = w.writeState(t)
	rec = w.legacyPut(t, w.session, form)
	require.Equal(t, http.StatusForbidden, rec.Code, "enable_auth resent unchanged while no owner is set: %s", rec.Body.String())
	require.Equal(t, before, w.writeState(t), "the refused save wrote something")
}

// TestOwnerProtectBoot_UnchangedEnableAuthIsRefusedToACallerWhoIsNotTheOwner: the
// known refusal. enable_auth maps to core.auth.mode, which is fail-closed, so it
// is never dropped as unchanged: core asks for the owner, and a session admin
// who sends it back with the value in force is refused, with nothing written.
// This is deliberate (a fail-closed key's stored row is what the rule weighs, so
// even an equal write is one). A client that resends a whole form leaves the key out unless
// the caller may change it.
func TestOwnerProtectBoot_UnchangedEnableAuthIsRefusedToACallerWhoIsNotTheOwner(t *testing.T) {
	w := bootOwnerWorld(t)
	before := w.writeState(t)
	rec := w.legacyPut(t, w.session, map[string]any{"enable_auth": json.RawMessage(viewValue(t, "enable_auth"))})
	require.Equal(t, http.StatusForbidden, rec.Code, "an unchanged enable_auth from a session admin: %s", rec.Body.String())
	require.Equal(t, before, w.writeState(t), "the refused save wrote something")
}

// changedPaths lists, per successful core.settings.update audit record in order,
// the paths that commit changed. A write that commits no row leaves no record.
func (w *opWorld) changedPaths(t *testing.T) [][]string {
	t.Helper()
	rec := opReq(t, w.r, http.MethodGet, opAuditList, nil, w.session)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out [][]string
	sc := bufio.NewScanner(rec.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r struct {
			Details struct {
				Changed []string `json:"changed"`
			} `json:"details"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &r), line)
		out = append(out, r.Details.Changed)
	}
	require.NoError(t, sc.Err())
	return out
}

// TestOwnerProtectBoot_OwnersUnchangedEnableAuthStoresItsRow: the owner's resend
// of the fail-closed key is not dropped either. Core commits the key's row (a
// fail-closed key's stored row is what the rule weighs against an operator value,
// so it is kept even when it equals the default) and says so: the HEAD
// generation moves and one core.settings.update audit record names
// core.auth.mode as changed. core.auth.mode reloads on restart, so its effective
// value and source do not change until then; the audit record is the observable
// proof of the row. With the key dropped as unchanged there is no commit and no
// record.
func TestOwnerProtectBoot_OwnersUnchangedEnableAuthStoresItsRow(t *testing.T) {
	w := bootOwnerWorld(t)
	f := config.Current()
	gen, records := f.Generation(), w.changedPaths(t)
	value := viewValue(t, "enable_auth")

	rec := w.legacyPut(t, w.owner, map[string]any{"enable_auth": json.RawMessage(value)})
	require.Equal(t, http.StatusOK, rec.Code, "the owner's unchanged enable_auth: %s", rec.Body.String())
	require.Greater(t, f.Generation(), gen, "the owner's resend committed nothing")
	after := w.changedPaths(t)
	require.Len(t, after, len(records)+1, "the owner's resend left no core.settings.update record")
	require.Equal(t, []string{"core.auth.mode"}, after[len(after)-1], "the record names another key")
	require.JSONEq(t, value, viewValue(t, "enable_auth"), "the resend changed the value")
}

// TestOwnerProtectBoot_LockedOwnerKeyIsNotDroppedAsUnchanged: oauth_allowed_emails
// is supplied by the boot's environment, so an operator layer locks it. Resent
// with the value in force it is not dropped: core asks for the owner first, so a
// caller who is not the owner is refused (a client leaves a locked key out of its form),
// and the owner's resend meets the lock.
func TestOwnerProtectBoot_LockedOwnerKeyIsNotDroppedAsUnchanged(t *testing.T) {
	w := bootOwnerWorld(t)
	resend := map[string]any{"oauth_allowed_emails": json.RawMessage(viewValue(t, "oauth_allowed_emails"))}
	before := w.writeState(t)

	rec := w.legacyPut(t, w.session, resend)
	require.Equal(t, http.StatusForbidden, rec.Code, "a session admin's unchanged resend of a locked owner-only key: %s", rec.Body.String())
	require.Equal(t, before, w.writeState(t))

	rec = w.legacyPut(t, w.owner, resend)
	require.Equal(t, http.StatusConflict, rec.Code, "the owner's unchanged resend of a locked key: %s", rec.Body.String())
	require.Equal(t, before, w.writeState(t))
}

// TestOwnerProtectBoot_ClearingTheOwnerWithASecretOrResidualWriteIsRefused: the
// owner's save that clears owner_email beside a secret put or a secret clear
// (a write outside core's batch; the residual writes were the other kind until
// the F7-09 flip deleted them) is refused with 422 before anything is written. The
// clear would commit in core's batch and leave no owner set, so a later step of
// the same save that failed could not be undone (core refuses an owner-only key
// to every caller while no owner is set; appconfig's TestUpdate_ClearingTheOwnerAloneStillWorksForTheOwner). Generation, the
// owner-only keys, the audit trail, the secret and the owner are all as they were.
func TestOwnerProtectBoot_ClearingTheOwnerWithASecretOrResidualWriteIsRefused(t *testing.T) {
	w := bootOwnerWorld(t)
	owner := viewValue(t, "owner_email")
	require.NotEqual(t, `""`, owner, "the world has an owner")
	before, secret := w.writeState(t), viewValue(t, "oauth_github_client_secret")

	for name, others := range map[string]map[string]any{
		"secret put":   {"oauth_github_client_secret": "gotham-synthetic-secret"},
		"secret clear": {"oauth_github_client_secret": ""},
	} {
		for how, clear := range map[string]json.RawMessage{"empty": json.RawMessage(`""`), "null": json.RawMessage(`null`)} {
			form := map[string]any{"owner_email": clear}
			for k, v := range others {
				form[k] = v
			}
			rec := w.legacyPut(t, w.owner, form)
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "the owner clears owner_email (%s) beside a %s: %s", how, name, rec.Body.String())
			require.Contains(t, rec.Body.String(), "clear the owner setting in a save of its own", "%s, %s", how, name)
			require.Equal(t, before, w.writeState(t), "a refused save changed state (%s, %s)", how, name)
			require.JSONEq(t, owner, viewValue(t, "owner_email"), "the owner changed (%s, %s)", how, name)
			require.Equal(t, strings.TrimSpace(opOwnerEmail), strings.TrimSpace(config.Snapshot().OwnerEmail))
			require.Equal(t, secret, viewValue(t, "oauth_github_client_secret"), "the secret changed (%s, %s)", how, name)
		}
	}
}

// TestOwnerProtectBoot_AnOperatorSetOwnerIsClearedOnlyByTheOperator: the
// refusal above is for the combination. Past the R3 floor the operator names
// the owner (a stored owner_email is only carried by an install upgraded
// through the cutover), so the owner's save that clears owner_email alone
// meets the operator lock and nothing changes: who the owner is stays the
// operator's to change. The clear of a stored owner is pinned by appconfig's
// TestOwnerTrustRoot_* cells.
func TestOwnerProtectBoot_AnOperatorSetOwnerIsClearedOnlyByTheOperator(t *testing.T) {
	w := bootOwnerWorld(t)
	owner := viewValue(t, "owner_email")
	before := w.writeState(t)

	rec := w.legacyPut(t, w.owner, map[string]any{"owner_email": json.RawMessage(`""`)})
	require.Equal(t, http.StatusConflict, rec.Code, "the owner clears owner_email: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "ABO_BOOKS_IDENTITY_OWNER_EMAIL")
	require.JSONEq(t, owner, viewValue(t, "owner_email"), "the refused clear landed")
	require.Equal(t, before, w.writeState(t))
}

// TestOwnerProtectBoot_ResendingAnEmptyOwnerWhileNoOwnerIsSetStillSaves: the
// refusal above is for clearing an owner that is set. In a world with no owner, a
// whole-form save by an admin resends owner_email empty beside another
// setting, and goes through: it changes nothing about the owner.
func TestOwnerProtectBoot_ResendingAnEmptyOwnerWhileNoOwnerIsSetStillSaves(t *testing.T) {
	w := bootUnownedWorld(t)
	require.Empty(t, config.Snapshot().OwnerEmail)
	rec := w.legacyPut(t, w.session, map[string]any{"owner_email": json.RawMessage(`""`), "scan_on_startup": true})
	require.Equal(t, http.StatusOK, rec.Code, "a form save resending an empty owner with no owner set: %s", rec.Body.String())
	require.JSONEq(t, `true`, viewValue(t, "scan_on_startup"))
	require.Empty(t, config.Snapshot().OwnerEmail)
}
