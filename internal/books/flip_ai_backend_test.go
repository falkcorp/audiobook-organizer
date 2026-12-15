// file: internal/books/flip_ai_backend_test.go
// guid: 6c2f8d91-3a47-4e05-b8d6-1f9e0a7c5b34

package books

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

var settingsAdmin = config.Actor{Subject: "user:alfred", Interactive: true, Owner: true, Can: func(string) bool { return true }}

// TestUnchangedSave_OverTheRealCoreStore: a save that sends back every value the
// page just read is accepted whole and changes nothing: no generation moved, no
// value different afterwards. The one refusal is a key an operator layer forces
// (database_path: core.storage.path is never stored), which core refuses even with
// the value it holds; the page drops such a key from its diff, so the test names
// the set and drops it the same way. A new read-only key fails here until it is
// named, which is when the page needs to know about it too.
func TestUnchangedSave_OverTheRealCoreStore(t *testing.T) {
	// The world has an owner, as a deployment's does: the auth switches are
	// owner-only, so with none even an unchanged resend of them is refused.
	c := bootFlippedFresh(t, "ABO_BOOKS_IDENTITY_OWNER_EMAIL=bruce@example.test")
	f := config.Current()
	require.NotNil(t, f)
	in := c.mod.boundConfig.Load()
	require.NotNil(t, in, "the boot bound no Facade")
	// Core keeps a fail-closed key's value as a stored row even when it equals the
	// default (05-config 1.3.5: the stored row is what the fail-closed rule weighs
	// against an operator value), so sending one back writes its row and moves the
	// generation. That is by design and in the restrictive direction; they are
	// checked below on their own, and this set is exactly those two.
	failClosed := map[string]bool{"enable_auth": true, "basic_auth_enabled": true}
	set := map[string]json.RawMessage{}
	for _, k := range f.View().Keys {
		if k.Class != config.KeyClassKey || k.Value == nil || k.LockedBy != "" || failClosed[k.Name] {
			continue
		}
		set[k.Name] = k.Value
	}
	require.NotEmpty(t, set)
	sent := maps.Clone(set)
	gen := f.Generation()
	var readOnly []string
	for range 3 {
		_, err := f.Update(t.Context(), settingsAdmin, config.Update{Set: set})
		if err == nil {
			break
		}
		require.True(t, errors.Is(err, config.ErrKeyReadOnly) || errors.Is(err, coreconfig.ErrUnknownKey), "an unchanged save was refused: %v", err)
		names := err.Error()[strings.LastIndex(err.Error(), ": ")+2:]
		for n := range strings.SplitSeq(names, ", ") {
			require.Contains(t, set, n)
			delete(set, n)
			delete(sent, n)
			readOnly = append(readOnly, n)
		}
	}
	// maintenance.* maps to core.tasks.windows.nightly.*, which core's kernel
	// registers on every composition (core_sections.go, tasksSettings), so those
	// keys are writable;
	// database_path is the one key core refuses to rewrite (it is the store the
	// boot opened, not a setting).
	slices.Sort(readOnly)
	require.Equal(t, []string{"database_path"}, readOnly,
		"the set of keys core refuses to rewrite changed")
	require.Equal(t, gen, f.Generation(), "an unchanged save moved the generation")
	for _, k := range f.View().Keys {
		if want, ok := sent[k.Name]; ok {
			require.JSONEq(t, string(want), string(k.Value), k.Name)
		}
	}
	// A fail-closed key sent back unchanged keeps its value and commits its row:
	// core's store generation (one per committed Apply) and HEAD's both move.
	// Nothing drops it as unchanged (appconfig dropUnchangedOwnerKeys leaves a
	// fail-closed key to core), so a caller who is not the owner is refused for
	// enable_auth even then; the owner's world here is why this save may send it.
	for name := range failClosed {
		var want json.RawMessage
		for _, k := range f.View().Keys {
			if k.Name == name {
				want = k.Value
			}
		}
		require.NotNil(t, want, name)
		coreGen, headGen := in.acc.Generation(), f.Generation()
		_, err := f.Update(t.Context(), settingsAdmin, config.Update{Set: map[string]json.RawMessage{name: want}})
		require.NoError(t, err, name)
		require.Greater(t, in.acc.Generation(), coreGen, "%s: the resend committed no row", name)
		require.Greater(t, f.Generation(), headGen, "%s: the resend did not move the generation", name)
		for _, k := range f.View().Keys {
			if k.Name == name {
				require.JSONEq(t, string(want), string(k.Value), name)
			}
		}
	}
}
