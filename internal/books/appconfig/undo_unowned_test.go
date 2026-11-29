// file: internal/books/appconfig/undo_unowned_test.go
// version: 1.0.0
// guid: 3e7a91c4-6d02-4b58-9f13-a0c8d5e72b64
// last-edited: 2026-11-29

package appconfig

import (
	"errors"
	"strings"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
)

// TestUpdate_ClearingTheOwnerThenFailingALaterStepCannotRestoreTheOwner pins a
// known gap. The owner saves a form that clears owner_email and also sets a
// secret; the core Apply commits (the owner is set when it runs), and then the
// secret put fails. The compensation re-applies the owner_email it replaced, but
// by then no owner is set, and core refuses every caller an owner-only key while
// no owner is set (Options.OwnerKeysOperatorOnlyUntilOwnerSet), whoever the actor
// claims to be. The undo of the core keys is refused, the error says so
// (ErrRollbackIncomplete), and the store is left with the owner cleared: the
// failed save did change a trust-root key. Filed in todo.d; the other steps'
// undo still ran (the secret put never committed, so there is none to run).
func TestUpdate_ClearingTheOwnerThenFailingALaterStepCannotRestoreTheOwner(t *testing.T) {
	e, f := ownerRig(t, "alfred@wayne.example")
	f.ownerOnly = map[coreconfig.Path]bool{ownerKey: true}
	f.ownerKey = ownerKey
	f.putFail[secretName(t, "openai_api_key")] = true

	_, err := e.Update(t.Context(), adminActor, set("owner_email", `""`, "openai_api_key", `"harley"`))
	if err == nil {
		t.Fatal("the secret put failed but the save was reported done")
	}
	if !errors.Is(err, ErrRollbackIncomplete) {
		t.Fatalf("a compensation core refused must be reported as incomplete: %v", err)
	}
	// compensate reports a failed step by its text, so the cause is read from it.
	if !strings.Contains(err.Error(), "the core keys") || !strings.Contains(err.Error(), coreconfig.OperatorOnlyUntilOwnerSetMessage) {
		t.Fatalf("the undo was not refused for want of an owner: %v", err)
	}
	if got := string(f.vals[ownerKey]); got != `""` {
		t.Fatalf("the owner was restored (%s): the gap this cell pins is closed, so update the cell and the todo.d fragment", got)
	}
}
