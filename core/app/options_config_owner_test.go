// file: core/app/options_config_owner_test.go
// version: 1.0.0
// guid: 30dfc8b0-c215-4931-a3db-1421e7337bb4
// last-edited: 2026-11-29

package app

import "testing"

// TestConfigOptions_CarriesOwnerKeysOperatorOnlyUntilOwnerSet: the app's choice
// of the admin-writable rule (false) or the operator-only rule (true) reaches
// config.Options, the only place config reads it.
func TestConfigOptions_CarriesOwnerKeysOperatorOnlyUntilOwnerSet(t *testing.T) {
	if (Options{}).configOptions().OwnerKeysOperatorOnlyUntilOwnerSet {
		t.Error("an app that did not ask for operator-only owner keys got them")
	}
	if !(Options{OwnerKeysOperatorOnlyUntilOwnerSet: true}).configOptions().OwnerKeysOperatorOnlyUntilOwnerSet {
		t.Error("Options.OwnerKeysOperatorOnlyUntilOwnerSet did not reach config.Options")
	}
}
