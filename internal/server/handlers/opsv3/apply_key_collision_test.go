// file: internal/server/handlers/opsv3/apply_key_collision_test.go
// version: 1.0.0
// guid: 4b8e2d97-0c15-4f63-a7d9-e3a61f05c8b2
// last-edited: 2026-12-04

package opsv3

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

var (
	applyEditor = caller{perms: auth.PermLibraryView + "," + auth.PermScanTrigger + "," + auth.PermLibraryEditMetadata, user: "u-ed", method: string(auth.MethodSession)}
	applyOrg    = caller{perms: applyEditor.perms + "," + auth.PermLibraryOrganize, user: "u-org", method: string(auth.MethodSession)}
)

func applyDefs(extra map[string]DefInfo) map[string]DefInfo {
	defs := map[string]DefInfo{
		"library.scan": {ID: "library.scan", Title: "Scan", Kind: "batch", ReadOnly: true, Permissions: []auth.Permission{auth.PermScanTrigger}},
	}
	for _, id := range []string{"metadata.batch-apply-cached", "metadata.apply-when-scanned"} {
		defs[id] = DefInfo{ID: id, Title: id, Kind: "batch", Permissions: []auth.Permission{auth.PermLibraryEditMetadata}}
	}
	for k, v := range extra {
		defs[k] = v
	}
	return defs
}

// A security review's probes. Two params keys that differ only in case are one
// field to encoding/json (the later wins) and two to the map that mode
// resolution and every resume re-serialize through (sorted, so another one
// wins), which let the permission check and the run read opposite decisions
// out of the same bytes. Every start route refuses them, for every definition,
// before anything is judged or queued, whatever the caller may do.
func TestStartRefusesCaseVariantParamKeys(t *testing.T) {
	probes := []struct{ name, def, params string }{
		{"kind twice (rename by policy)", "metadata.apply-when-scanned", `{"kind":"apply-candidate","KIND":"write-back","book_id":"b1"}`},
		{"rename twice (tags only as sent)", "metadata.apply-when-scanned", `{"kind":"write-back","rename":true,"RENAME":false}`},
		{"batch apply rename twice", "metadata.batch-apply-cached", `{"book_ids":["b1"],"rename":true,"RENAME":false}`},
		{"nested", "metadata.batch-apply-cached", `{"book_ids":["b1"],"pins":{"b1":{"hash":"x","Hash":"y"}}}`},
		{"a read-only def", "library.scan", `{"limit":1,"Limit":2}`},
	}
	for _, tc := range probes {
		routes := map[string]func(mode string) (string, string){
			"nested": func(mode string) (string, string) {
				return "/api/v3/ops/defs/" + tc.def + "/runs", `{"mode":"` + mode + `","params":` + tc.params + `}`
			},
			"unnested": func(mode string) (string, string) {
				return "/api/v3/ops/runs", `{"def":"` + tc.def + `","mode":"` + mode + `","params":` + tc.params + `}`
			},
		}
		for name, route := range routes {
			for _, who := range []caller{applyEditor, applyOrg} {
				t.Run(tc.name+"/"+name+"/"+who.user, func(t *testing.T) {
					enq, _, _, h := startHarness(applyDefs(nil), nil)
					r := newRouter(h)
					path, body := route("live")
					w := do(t, r, who, http.MethodPost, path, body)
					if w.Code != http.StatusBadRequest {
						t.Fatalf("start = %d, want 400: %s", w.Code, w.Body.String())
					}
					if len(enq.calls) != 0 {
						t.Fatalf("a refused start was queued: %v", enq.calls)
					}
				})
			}
		}
	}
}

// A start under a former id (FormerIDs) is judged as the definition it resolves
// to: the stamp and the rename permission apply however the id was spelled.
func TestStartFormerDefIDIsJudgedAsTheCanonicalDef(t *testing.T) {
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = true })

	const former = "metadata.old-batch-apply"
	defs := applyDefs(map[string]DefInfo{
		// the catalog resolves the former id and hands back the canonical def
		former: {ID: "metadata.batch-apply-cached", Title: "Cached apply", Kind: "batch", Permissions: []auth.Permission{auth.PermLibraryEditMetadata}},
	})
	routes := map[string]func(params string) (string, string){
		"nested": func(p string) (string, string) { return "/api/v3/ops/defs/" + former + "/runs", `{"params":` + p + `}` },
		"unnested": func(p string) (string, string) {
			return "/api/v3/ops/runs", `{"def":"` + former + `","params":` + p + `}`
		},
	}
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			enq, _, _, h := startHarness(defs, nil)
			r := newRouter(h)
			start := func(who caller, params string) int {
				path, body := route(params)
				return do(t, r, who, http.MethodPost, path, body).Code
			}
			decision := func() *bool {
				var p struct {
					Rename *bool `json:"rename"`
				}
				if err := json.Unmarshal(enq.calls[len(enq.calls)-1].params, &p); err != nil {
					t.Fatal(err)
				}
				return p.Rename
			}

			if code := start(applyEditor, `{"book_ids":["b1"]}`); code != http.StatusAccepted {
				t.Fatalf("edit-only caller = %d, want 202", code)
			}
			if got := decision(); got == nil || *got {
				t.Errorf("edit-only caller under the former id: run carries rename=%v, want false", got)
			}
			if code := start(applyOrg, `{"book_ids":["b1"]}`); code != http.StatusAccepted {
				t.Fatalf("organizer = %d, want 202", code)
			}
			if got := decision(); got == nil || !*got {
				t.Errorf("organizer under the former id: run carries rename=%v, want true", got)
			}
			before := len(enq.calls)
			if code := start(applyEditor, `{"book_ids":["b1"],"rename":true}`); code != http.StatusForbidden {
				t.Errorf("edit-only caller stating rename under the former id = %d, want 403", code)
			}
			if len(enq.calls) != before {
				t.Errorf("a refused start was queued")
			}
		})
	}
}
