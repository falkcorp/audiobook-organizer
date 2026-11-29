// file: core/app/options_config_owner_test.go
// version: 1.0.0
// guid: 30dfc8b0-c215-4931-a3db-1421e7337bb4
// last-edited: 2026-11-29

package app

import "testing"

// TestConfigOptions_CarriesOwnerSet: Options.OwnerSet reaches
// config.Options.OwnerSet, the only place config learns whether an owner is
// set. Without it every ProtectOwner key is checked as an admin key.
func TestConfigOptions_CarriesOwnerSet(t *testing.T) {
	if got := (Options{}).configOptions().OwnerSet; got != nil {
		t.Error("an app that sets no OwnerSet got one")
	}
	set := false
	got := Options{OwnerSet: func() bool { return set }}.configOptions().OwnerSet
	if got == nil {
		t.Fatal("Options.OwnerSet did not reach config.Options.OwnerSet")
	}
	if got() {
		t.Error("OwnerSet answered true while the app's reader says no owner")
	}
	set = true // read lazily, at write time
	if !got() {
		t.Error("OwnerSet did not follow the app's reader")
	}
}
