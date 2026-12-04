// file: internal/server/handlers/opaccess/file_moves_test.go
// version: 1.0.0
// guid: 7d20b6e1-4c93-4f58-b2a9-e51c0d83f764
// last-edited: 2026-12-04

package opaccess

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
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
