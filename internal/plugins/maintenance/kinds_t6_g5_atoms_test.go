// file: internal/plugins/maintenance/kinds_t6_g5_atoms_test.go
// guid: 684dc428-f2c3-4906-b566-b7309c6f9762

package maintenance_test

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestT6G5_StartRequirementMatchesAtomTable fails when the settings.manage
// scopes copied into the group's kinds drift from internal/books.AtomTable
// (internal/books imports this package, so the group cannot read the table).
func TestT6G5_StartRequirementMatchesAtomTable(t *testing.T) {
	var want []string
	for _, a := range books.AtomTable() {
		if a.Name == "settings.manage" {
			for _, p := range a.Route.Permissions() {
				want = append(want, string(p))
			}
		}
	}
	require.NotEmpty(t, want, "the atom table has a settings.manage row with scopes")
	var got []string
	for _, p := range maintenance.T6G5StartRequirement().Permissions() {
		got = append(got, string(p))
	}
	assert.Equal(t, want, got)
}

// TestT6G5_EveryKindStartsOnSettingsManage reads the Perms.Start each
// definition really declares (not just the helper): all 12 are AllOf over the
// same scopes, AllOf because HEAD's route requires every one of them.
func TestT6G5_EveryKindStartsOnSettingsManage(t *testing.T) {
	want := maintenance.T6G5StartRequirement()
	defs := maintenance.T6G5Kinds()
	require.Len(t, defs, 12)
	for _, d := range defs {
		start := tasks.CommonOf(d).Perms.Start
		assert.Equal(t, rbac.KindAllOf, start.Kind(), "%s: every scope is required", d.Kind())
		wantScopes := want.Permissions()
		if slices.Contains(taskkit.ScanStartKinds, d.Kind()) {
			// Scheduled, so no start floor: Start carries books:scan itself.
			wantScopes = append(slices.Clone(wantScopes), taskkit.ScanScope)
		}
		assert.Equal(t, wantScopes, start.Permissions(), "%s", d.Kind())
		assert.Equal(t, taskmanage.Requirement(), tasks.CommonOf(d).Perms.Manage, "%s: Manage is the books task-manage requirement", d.Kind())
	}
}
