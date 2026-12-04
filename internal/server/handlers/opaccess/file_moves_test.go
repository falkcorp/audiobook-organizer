// file: internal/server/handlers/opaccess/file_moves_test.go
// version: 1.0.0
// guid: 7d20b6e1-4c93-4f58-b2a9-e51c0d83f764
// last-edited: 2026-12-04

package opaccess

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

func TestFileMoveStartPermissions(t *testing.T) {
	organize := []auth.Permission{auth.PermLibraryOrganize}
	cases := []struct {
		name   string
		defID  string
		params string
		want   []auth.Permission
	}{
		// batch save: organize
		{"batch save with organize", BatchSaveDefID, `{"book_ids":["b1"],"organize":true}`, organize},
		{"batch save native kind with organize", BatchSaveNativeKind, `{"book_ids":["b1"],"organize":true}`, organize},
		{"batch save tags only", BatchSaveDefID, `{"book_ids":["b1"],"organize":false}`, nil},
		{"batch save organize omitted", BatchSaveDefID, `{"book_ids":["b1"],"force":true}`, nil},
		// encoding/json matches field names case-insensitively, so the run
		// honors a spelling a map lookup would not see.
		{"batch save Organize spelling", BatchSaveDefID, `{"Organize":true}`, organize},
		{"batch save ORGANIZE spelling", BatchSaveDefID, `{"ORGANIZE":true}`, organize},
		// batch save ignores rename (the run has no such field)
		{"batch save rename is not read", BatchSaveDefID, `{"rename":true}`, nil},
		// bulk write-back: rename
		{"bulk write-back with rename", BulkWriteBackDefID, `{"book_ids":["b1"],"rename":true}`, organize},
		{"bulk write-back native kind with rename", BulkWriteBackNativeKind, `{"rename":true}`, organize},
		{"bulk write-back Rename spelling", BulkWriteBackDefID, `{"Rename":true}`, organize},
		{"bulk write-back tags only", BulkWriteBackDefID, `{"book_ids":["b1"],"rename":false}`, nil},
		{"bulk write-back organize is not read", BulkWriteBackDefID, `{"organize":true}`, nil},
		// queued single-book apply
		{"apply-when-scanned write-back with rename", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1","rename":true}`, organize},
		{"apply-when-scanned native kind with rename", ApplyWhenScannedNativeKind, `{"kind":"write-back","book_id":"b1","rename":true}`, organize},
		{"apply-when-scanned tags only", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1"}`, nil},
		{"apply-when-scanned rename false", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1","rename":false}`, nil},
		// absent params ask for nothing; params the run could not read fail closed
		{"empty params", BatchSaveDefID, ``, nil},
		{"null params", BulkWriteBackDefID, `null`, nil},
		{"empty object", BatchSaveDefID, `{}`, nil},
		{"unreadable params", BatchSaveDefID, `{"organize":`, organize},
		{"wrong type", BulkWriteBackDefID, `{"rename":"yes"}`, organize},
		{"not an object", ApplyWhenScannedDefID, `[1]`, organize},
		// any other definition is not this rule's
		{"another def", "library.organize", `{"organize":true,"rename":true}`, nil},
		{"unknown def", "nope.missing", `{"organize":true}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FileMoveStartPermissions(tc.defID, []byte(tc.params))
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("FileMoveStartPermissions(%q, %s) = %v, want %v", tc.defID, tc.params, got, tc.want)
			}
		})
	}
}

// An apply's rename is the library's policy (auto_rename_on_apply), so a start
// whose run is a metadata apply asks library.organize while the policy renames,
// unless the params withhold it (rename:false, "tags only"). rename:true asks
// for it whatever the policy says, because the policy can change before the run
// does.
func TestFileMoveStartPermissions_ApplyRenameFollowsThePolicy(t *testing.T) {
	organize := []auth.Permission{auth.PermLibraryOrganize}
	cases := []struct {
		name   string
		defID  string
		params string
		policy bool
		want   []auth.Permission
	}{
		// the cached bulk apply
		{"batch apply, policy renames, rename unset", BatchApplyCachedDefID, `{"book_ids":["b1"]}`, true, organize},
		{"batch apply native kind, policy renames, rename unset", BatchApplyCachedNativeKind, `{"book_ids":["b1"]}`, true, organize},
		{"batch apply, policy renames, rename withheld", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":false}`, true, nil},
		{"batch apply, policy renames, rename allowed", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":true}`, true, organize},
		{"batch apply, policy off, rename unset", BatchApplyCachedDefID, `{"book_ids":["b1"]}`, false, nil},
		{"batch apply, policy off, rename allowed", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":true}`, false, organize},
		{"batch apply, policy off, rename withheld", BatchApplyCachedDefID, `{"book_ids":["b1"],"rename":false}`, false, nil},
		{"batch apply Rename spelling", BatchApplyCachedDefID, `{"Rename":true}`, false, organize},
		{"batch apply unreadable params", BatchApplyCachedDefID, `{"rename":"yes"}`, false, organize},
		// a queued apply kind
		{"queued apply, policy renames, rename unset", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1"}`, true, organize},
		{"queued apply native kind, policy renames, rename unset", ApplyWhenScannedNativeKind, `{"kind":"apply-candidate","book_id":"b1"}`, true, organize},
		{"queued apply, policy renames, rename withheld", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1","rename":false}`, true, nil},
		{"queued apply, policy off, rename unset", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1"}`, false, nil},
		{"queued apply, policy off, rename allowed", ApplyWhenScannedDefID, `{"kind":"apply-candidate","book_id":"b1","rename":true}`, false, organize},
		{"queued op-result apply, policy renames, rename unset", ApplyWhenScannedDefID, `{"kind":"op-result-candidate","book_id":"b1","operation_id":"op1"}`, true, organize},
		{"queued op-result apply, policy renames, rename withheld", ApplyWhenScannedDefID, `{"kind":"op-result-candidate","book_id":"b1","rename":false}`, true, nil},
		{"queued Kind spelling", ApplyWhenScannedDefID, `{"KIND":"apply-candidate","book_id":"b1"}`, true, organize},
		// the kinds that do not reach the apply pipeline are not policy renames
		{"queued write-back follows its own flag, policy renames", ApplyWhenScannedDefID, `{"kind":"write-back","book_id":"b1"}`, true, nil},
		{"queued fetch, policy renames", ApplyWhenScannedDefID, `{"kind":"fetch","book_id":"b1"}`, true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := config.Snapshot()
			t.Cleanup(func() { config.ReplaceForTest(orig) })
			config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = tc.policy })
			got := FileMoveStartPermissions(tc.defID, []byte(tc.params))
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("FileMoveStartPermissions(%q, %s) with policy %v = %v, want %v", tc.defID, tc.params, tc.policy, got, tc.want)
			}
		})
	}
}
