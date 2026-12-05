// file: internal/server/handlers/opsv3/file_move_test.go
// version: 1.0.0
// guid: a83c5d17-6e20-4b94-8f3a-1d70e95b2c68
// last-edited: 2026-12-04

package opsv3

import (
	"net/http"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
)

// The write-back defs declare library.edit_metadata only; a v3 start whose params
// ask to move or rename files also needs library.organize
// (opaccess.FileMoveStartPermissions, the rule the v2 routes ask too).
func TestStartWriteBackThatMovesFilesNeedsOrganize(t *testing.T) {
	defs := map[string]DefInfo{}
	for _, id := range []string{"metadata.batch-save", "library.bulk-write-back", "metadata.apply-when-scanned"} {
		defs[id] = DefInfo{ID: id, Title: id, Kind: "batch", Permissions: []auth.Permission{auth.PermLibraryEditMetadata}}
	}
	enq, _, _, h := startHarness(defs, nil)
	r := newRouter(h)
	tagEditor := caller{perms: auth.PermLibraryView + "," + auth.PermScanTrigger + "," + auth.PermLibraryEditMetadata, user: "u-ed", method: string(auth.MethodSession)}
	organizer := caller{perms: tagEditor.perms + "," + auth.PermLibraryOrganize, user: "u-org", method: string(auth.MethodSession)}

	cases := []struct{ id, move, tags string }{
		{"metadata.batch-save", `{"book_ids":["b1"],"organize":true}`, `{"book_ids":["b1"],"force":true}`},
		{"library.bulk-write-back", `{"book_ids":["b1"],"rename":true}`, `{"book_ids":["b1"]}`},
		{"metadata.apply-when-scanned", `{"kind":"write-back","book_id":"b1","rename":true}`, `{"kind":"write-back","book_id":"b1"}`},
	}
	want := 0
	for _, tc := range cases {
		byDef := "/api/v3/ops/defs/" + tc.id + "/runs"
		if w := do(t, r, tagEditor, http.MethodPost, byDef, `{"params":`+tc.move+`}`); w.Code != http.StatusForbidden {
			t.Errorf("%s move by a tag editor = %d, want 403: %s", tc.id, w.Code, w.Body.String())
		}
		// The unnested route names the def in the body.
		if w := do(t, r, tagEditor, http.MethodPost, "/api/v3/ops/runs", `{"def":"`+tc.id+`","params":`+tc.move+`}`); w.Code != http.StatusForbidden {
			t.Errorf("%s move by a tag editor, unnested route = %d, want 403: %s", tc.id, w.Code, w.Body.String())
		}
		if w := do(t, r, tagEditor, http.MethodPost, byDef, `{"params":`+tc.tags+`}`); w.Code != http.StatusAccepted {
			t.Errorf("%s tags only by a tag editor = %d, want 202: %s", tc.id, w.Code, w.Body.String())
		}
		want++
		if w := do(t, r, organizer, http.MethodPost, byDef, `{"params":`+tc.move+`}`); w.Code != http.StatusAccepted {
			t.Errorf("%s move by an organizer = %d, want 202: %s", tc.id, w.Code, w.Body.String())
		}
		want++
	}
	if n := enq.count(); n != want {
		t.Fatalf("enqueued %d runs, want %d (only the tag-only and the organizer starts)", n, want)
	}
}
