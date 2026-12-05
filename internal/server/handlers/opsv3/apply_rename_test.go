// file: internal/server/handlers/opsv3/apply_rename_test.go
// version: 1.0.0
// guid: c2f48a07-91d5-4e63-b7a0-5d38e1c60f29
// last-edited: 2026-12-04

package opsv3

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// A v3 start of an apply (metadata.batch-apply-cached, or metadata.apply-when-scanned
// of an apply kind) decides whether the run may rename files from the caller's
// permission, once, and records it in the run's params. The library's
// auto_rename_on_apply setting is read by the run after that, so with the setting
// ON a caller who holds library.edit_metadata but not library.organize, sending no
// rename param, gets a tags-only run on both start routes.
func TestStartApplyWithoutRenameCarriesTheCallersDecision(t *testing.T) {
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = true })

	defs := map[string]DefInfo{}
	for _, id := range []string{"metadata.batch-apply-cached", "metadata.apply-when-scanned"} {
		defs[id] = DefInfo{ID: id, Title: id, Kind: "batch", Permissions: []auth.Permission{auth.PermLibraryEditMetadata}}
	}
	tagEditor := caller{perms: auth.PermLibraryView + "," + auth.PermScanTrigger + "," + auth.PermLibraryEditMetadata, user: "u-ed", method: string(auth.MethodSession)}
	organizer := caller{perms: tagEditor.perms + "," + auth.PermLibraryOrganize, user: "u-org", method: string(auth.MethodSession)}

	cases := []struct{ id, unstated, withheld, allowed string }{
		{"metadata.batch-apply-cached", `{"book_ids":["b1"]}`, `{"book_ids":["b1"],"rename":false}`, `{"book_ids":["b1"],"rename":true}`},
		{"metadata.apply-when-scanned", `{"kind":"apply-candidate","book_id":"b1"}`, `{"kind":"op-result-candidate","book_id":"b1","rename":false}`, `{"kind":"apply-candidate","book_id":"b1","rename":true}`},
	}
	decisionOf := func(t *testing.T, raw json.RawMessage) *bool {
		t.Helper()
		var p struct {
			Rename *bool `json:"rename"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("enqueued params %s: %v", raw, err)
		}
		return p.Rename
	}

	for _, tc := range cases {
		routes := map[string]func(params string) (string, string){
			"nested": func(p string) (string, string) { return "/api/v3/ops/defs/" + tc.id + "/runs", `{"params":` + p + `}` },
			"unnested": func(p string) (string, string) {
				return "/api/v3/ops/runs", `{"def":"` + tc.id + `","params":` + p + `}`
			},
		}
		for name, route := range routes {
			t.Run(tc.id+"/"+name, func(t *testing.T) {
				enq, _, _, h := startHarness(defs, nil)
				r := newRouter(h)
				start := func(who caller, params string) int {
					path, body := route(params)
					return do(t, r, who, http.MethodPost, path, body).Code
				}
				last := func() *bool { return decisionOf(t, enq.calls[len(enq.calls)-1].params) }

				if code := start(tagEditor, tc.unstated); code != http.StatusAccepted {
					t.Fatalf("edit-only caller, no rename = %d, want 202", code)
				}
				if got := last(); got == nil || *got {
					t.Errorf("edit-only caller, no rename: run carries rename=%v, want false", got)
				}

				if code := start(organizer, tc.unstated); code != http.StatusAccepted {
					t.Fatalf("organizer, no rename = %d, want 202", code)
				}
				if got := last(); got == nil || !*got {
					t.Errorf("organizer, no rename: run carries rename=%v, want true", got)
				}

				before := len(enq.calls)
				if code := start(tagEditor, tc.allowed); code != http.StatusForbidden {
					t.Errorf("edit-only caller stating rename:true = %d, want 403", code)
				}
				if len(enq.calls) != before {
					t.Errorf("a refused start enqueued a run")
				}

				if code := start(organizer, tc.withheld); code != http.StatusAccepted {
					t.Fatalf("organizer withholding rename = %d, want 202", code)
				}
				if got := last(); got == nil || *got {
					t.Errorf("an explicit withhold must stay withheld, got rename=%v", got)
				}
			})
		}
	}
}

// The 202 says when the stamp withheld a rename the setting would have done
// (rename_skipped, the v1 routes' shape), on both start routes.
func TestStartApplyReportsAWithheldRename(t *testing.T) {
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })

	defs := map[string]DefInfo{}
	for _, id := range []string{"metadata.batch-apply-cached", "metadata.apply-when-scanned"} {
		defs[id] = DefInfo{ID: id, Title: id, Kind: "batch", Permissions: []auth.Permission{auth.PermLibraryEditMetadata}}
	}
	tagEditor := caller{perms: auth.PermLibraryView + "," + auth.PermScanTrigger + "," + auth.PermLibraryEditMetadata, user: "u-ed", method: string(auth.MethodSession)}
	organizer := caller{perms: tagEditor.perms + "," + auth.PermLibraryOrganize, user: "u-org", method: string(auth.MethodSession)}
	cases := []struct{ id, unstated, withheld string }{
		{"metadata.batch-apply-cached", `{"book_ids":["b1"]}`, `{"book_ids":["b1"],"rename":false}`},
		{"metadata.apply-when-scanned", `{"kind":"apply-candidate","book_id":"b1"}`, `{"kind":"apply-candidate","book_id":"b1","rename":false}`},
	}
	for _, tc := range cases {
		routes := map[string]func(params string) (string, string){
			"nested": func(p string) (string, string) { return "/api/v3/ops/defs/" + tc.id + "/runs", `{"params":` + p + `}` },
			"unnested": func(p string) (string, string) {
				return "/api/v3/ops/runs", `{"def":"` + tc.id + `","params":` + p + `}`
			},
		}
		for name, route := range routes {
			t.Run(tc.id+"/"+name, func(t *testing.T) {
				_, _, _, h := startHarness(defs, nil)
				r := newRouter(h)
				start := func(who caller, params string, policy bool) (bool, string) {
					config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = policy })
					path, body := route(params)
					w := do(t, r, who, http.MethodPost, path, body)
					if w.Code != http.StatusAccepted {
						t.Fatalf("start = %d, want 202: %s", w.Code, w.Body.String())
					}
					var out struct {
						RenameSkipped       bool   `json:"rename_skipped"`
						RenameSkippedReason string `json:"rename_skipped_reason"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
						t.Fatalf("body %s: %v", w.Body.String(), err)
					}
					return out.RenameSkipped, out.RenameSkippedReason
				}

				if skipped, reason := start(tagEditor, tc.unstated, true); !skipped || reason != "permission denied: library.organize" {
					t.Errorf("edit-only caller, setting on: rename_skipped=%v reason=%q, want true and the organize reason", skipped, reason)
				}
				if skipped, _ := start(organizer, tc.unstated, true); skipped {
					t.Errorf("an organizer must not be told its rename was skipped")
				}
				if skipped, _ := start(tagEditor, tc.unstated, false); skipped {
					t.Errorf("setting off: the setting would not have renamed, nothing was skipped")
				}
				if skipped, _ := start(tagEditor, tc.withheld, true); skipped {
					t.Errorf("a caller that withheld the rename itself is not told")
				}
			})
		}
	}
}
