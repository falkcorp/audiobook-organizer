// file: internal/books/tasks_reach_boot_test.go
// version: 0.3.0
// guid: e9d7f1df-3bcd-4046-be74-ed41c8fce038
// last-edited: 2026-12-06

package books

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// The task routes' reach through the composed app's root handler under the
// tasks flip (F5-18), which the switch commit turned on for good. Flip commit
// 5 mounted core's task server (core/kernel/task_routes.go) and deleted
// HEAD's run and task routes (internal/server routesDeletedAtTheTasksFlip),
// so this is the per-route reach table the mount had to bring (route reach
// audit 2026-11-28, R1-R4):
//
//   - R1: /schedules and every other control (pause, unpause, a schedule
//     change, a start of a core kind) needs core:tasks.manage. The viewer
//     answers 403 and the session admin passes.
//   - R2 and R3: /counts, /timeline and every run read honour the kind's
//     View, including retired kinds. The unit cells are core's
//     (taskhttp reach_test.go, counts_reach_test.go); here the viewer, whose
//     library.view carries core:tasks.view, reads a real run on every read
//     route.
//   - R4: a caller's own run is not theirs to discard. Discard takes the
//     cancel rule (taskhttp control.go discardRun), so the viewer is refused
//     on a run that exists. The admin's cells there are unasserted: the run
//     ends in moments, and whether it has ended decides cancel's 404 and
//     discard's answer, which say nothing about reach.
//
// HEAD's routes the flip deleted answer 404 to everyone. Deleting a row here
// to make a change pass is the regression this guards.
//
// Every request comes from its own address (192.0.2.0/24, TEST-NET-1): the
// /api limiter buckets per client and class (core/internal/httpmw/ratelimit.go
// rateLimit), and a shared address turned the mutating rows into 429s that
// measured the limiter, not the route. The product limiter is not touched.

// tasksReachViewerScopes are library.view's scopes as a key carries them:
// books:view plus the core:tasks.view library.view grants.
var tasksReachViewerScopes = []string{"books:view", "core:tasks.view"}

type tasksReachCell struct {
	method, path, body string
	viewer             int
	// admin is the session admin's status; 0 leaves it unasserted.
	admin int
}

// tasksReachRunID stands for the id of the run the admin starts first; the
// cells that name it are asserted on that real run.
const tasksReachRunID = "{run}"

// tasksReachMounted is every route core's task server mounts
// (core/internal/taskhttp/routes.go). A route added or lost there must come
// with its reach row.
var tasksReachMounted = []string{
	"DELETE /api/core/v1/tasks/runs/{id}",
	"GET /api/core/v1/tasks/counts",
	"GET /api/core/v1/tasks/definitions",
	"GET /api/core/v1/tasks/definitions/{kind}",
	"GET /api/core/v1/tasks/pause",
	"GET /api/core/v1/tasks/runs",
	"GET /api/core/v1/tasks/runs/{id}",
	"GET /api/core/v1/tasks/runs/{id}/items",
	"GET /api/core/v1/tasks/runs/{id}/log",
	"GET /api/core/v1/tasks/runs/{id}/log/download",
	"GET /api/core/v1/tasks/runs/{id}/rows",
	"GET /api/core/v1/tasks/schedules",
	"GET /api/core/v1/tasks/timeline",
	"PATCH /api/core/v1/tasks/schedules/{kind}",
	"POST /api/core/v1/tasks/definitions/{kind}/runs",
	"POST /api/core/v1/tasks/pause",
	"POST /api/core/v1/tasks/runs/{id}/approve",
	"POST /api/core/v1/tasks/runs/{id}/cancel",
	"POST /api/core/v1/tasks/runs/{id}/decide",
	"POST /api/core/v1/tasks/unpause",
}

// tasksReachTable is the reach under the flip, in request order: the start
// row runs first and its run is the one the {run} rows name.
var tasksReachTable = []tasksReachCell{
	// R1: controls need core:tasks.manage.
	{"POST", "/api/core/v1/tasks/definitions/core.tasks.prune/runs", `{}`, http.StatusForbidden, http.StatusAccepted},
	{"GET", "/api/core/v1/tasks/schedules", "", http.StatusForbidden, http.StatusOK},
	{"POST", "/api/core/v1/tasks/pause", `{"reason":"Joker"}`, http.StatusForbidden, http.StatusOK},
	{"POST", "/api/core/v1/tasks/unpause", `{}`, http.StatusForbidden, http.StatusOK},
	{"PATCH", "/api/core/v1/tasks/schedules/core.tasks.prune", `{"enabled":false}`, http.StatusForbidden, http.StatusOK},

	// R2 and R3: reads honour the kind's View, which library.view meets for
	// a core kind.
	{"GET", "/api/core/v1/tasks/counts", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/timeline", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/definitions", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/definitions/core.tasks.prune", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/pause", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs/" + tasksReachRunID, "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs/" + tasksReachRunID + "/rows", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs/" + tasksReachRunID + "/items", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs/" + tasksReachRunID + "/log", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs/" + tasksReachRunID + "/log?tail=5", "", http.StatusOK, http.StatusOK},
	{"GET", "/api/core/v1/tasks/runs/" + tasksReachRunID + "/log/download", "", http.StatusOK, http.StatusOK},

	// R4: the viewer may neither cancel nor discard a run that exists.
	{"POST", "/api/core/v1/tasks/runs/" + tasksReachRunID + "/cancel", `{}`, http.StatusForbidden, 0},
	{"DELETE", "/api/core/v1/tasks/runs/" + tasksReachRunID, "", http.StatusForbidden, 0},
	// A run that does not exist answers 404 to both.
	{"POST", "/api/core/v1/tasks/runs/run-gotham/cancel", `{}`, http.StatusNotFound, http.StatusNotFound},
	{"DELETE", "/api/core/v1/tasks/runs/run-gotham", "", http.StatusNotFound, http.StatusNotFound},

	// HEAD's run and task routes, deleted by the flip.
	{"GET", "/api/v1/tasks", "", http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v1/maintenance-window/status", "", http.StatusNotFound, http.StatusNotFound},
	{"POST", "/api/v1/operations/pause", `{}`, http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v1/operations/pause", "", http.StatusNotFound, http.StatusNotFound},
	{"POST", "/api/v1/operations/v2/run-gotham/finish", `{}`, http.StatusNotFound, http.StatusNotFound},
	{"POST", "/api/v1/operations/v2/run-gotham/retry", `{}`, http.StatusNotFound, http.StatusNotFound},
	{"DELETE", "/api/v1/operations/v2/run-gotham/record", "", http.StatusNotFound, http.StatusNotFound},
	{"DELETE", "/api/v1/operations/v2/run-gotham", "", http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v1/operations/timeline", "", http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v3/ops/defs", "", http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v3/ops/counts", "", http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v3/ops/timeline", "", http.StatusNotFound, http.StatusNotFound},
	{"GET", "/api/v3/ops/runs", "", http.StatusNotFound, http.StatusNotFound},
	{"POST", "/api/v3/ops/runs/run-gotham/cancel", `{}`, http.StatusNotFound, http.StatusNotFound},
	{"POST", "/api/v3/ops/runs/run-gotham/approve", `{}`, http.StatusNotFound, http.StatusNotFound},
	{"POST", "/api/v3/ops/defs/db_optimize/runs", `{}`, http.StatusNotFound, http.StatusNotFound},
}

// tasksReachRun boots the composed app with auth on and asserts the table.
// It returns the core run list's total as the viewer reads it.
func tasksReachRun(t *testing.T, label string) (coreTotal int) {
	t.Helper()
	r := runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, nil, nil, nil)
	admin := newCoreAdmin(t, r)
	viewer, _ := admin.mintKey("oracle-clocktower-viewer", tasksReachViewerScopes)

	var mounted []string
	for ri := range r.app.Routes() {
		if strings.HasPrefix(ri.Pattern, "/api/core/v1/tasks") {
			mounted = append(mounted, ri.Method+" "+ri.Pattern)
		}
	}
	sort.Strings(mounted)
	if !slices.Equal(mounted, tasksReachMounted) {
		t.Errorf("%s: core's task routes mounted %v; want %v", label, mounted, tasksReachMounted)
	}

	addr := 0
	do := func(method, path, body, bearer string, withCookie bool) *httptest.ResponseRecorder {
		addr++
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.RemoteAddr = "192.0.2." + strconv.Itoa(10+addr) + ":41000"
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if withCookie {
			req.AddCookie(admin.cookie)
		}
		rec := httptest.NewRecorder()
		r.app.Handler().ServeHTTP(rec, req)
		return rec
	}
	runID := ""
	for _, c := range tasksReachTable {
		path := c.path
		if strings.Contains(path, tasksReachRunID) {
			if runID == "" {
				t.Errorf("%s %s %s: no run to name; the start row must pass first", label, c.method, c.path)
				continue
			}
			path = strings.ReplaceAll(path, tasksReachRunID, runID)
		}
		v := do(c.method, path, c.body, viewer, false)
		a := do(c.method, path, c.body, "", true)
		t.Logf("%s cell %-6s %-55s viewer=%d admin=%d", label, c.method, c.path, v.Code, a.Code)
		if v.Code == http.StatusTooManyRequests || a.Code == http.StatusTooManyRequests {
			t.Errorf("%s %s %s: 429, the cell measured the limiter, not the route", label, c.method, c.path)
			continue
		}
		if v.Code != c.viewer {
			t.Errorf("%s %s %s: viewer %d %s; want %d", label, c.method, c.path, v.Code, credExcerpt(v), c.viewer)
		}
		if c.admin != 0 && a.Code != c.admin {
			t.Errorf("%s %s %s: admin %d %s; want %d", label, c.method, c.path, a.Code, credExcerpt(a), c.admin)
		}
		if strings.HasSuffix(c.path, "/runs") && c.method == "POST" && a.Code == http.StatusAccepted {
			var out struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(a.Body.Bytes(), &out); err != nil || out.ID == "" {
				t.Errorf("%s: start body: %v %s", label, err, credExcerpt(a))
			}
			runID = out.ID
		}
		if c.method == "GET" && c.path == "/api/core/v1/tasks/runs" && v.Code == http.StatusOK {
			var out struct {
				Runs []json.RawMessage `json:"runs"`
			}
			if err := json.Unmarshal(v.Body.Bytes(), &out); err != nil {
				t.Errorf("%s: core runs body: %v %s", label, err, credExcerpt(v))
			}
			coreTotal = len(out.Runs)
		}
	}
	return coreTotal
}

// TestTasksReachBoot_FlipOnReach: the reach table under the flip.
//
// It also pins UI-PARITY ITEM UP-1 (F5-18 lead plan, "UI parity list") as
// closed: HEAD's /api/v3/ops lists read HEAD's op store, which stopped
// receiving runs at the flip, and the operations pages listed nothing until
// step 6 moved the SPA onto core's task routes. The viewer now reads core's
// run list, which holds the boot's own runs.
func TestTasksReachBoot_FlipOnReach(t *testing.T) {
	if parent, out := inFreshProcess(t); parent {
		logCells(t, out)
		return
	}
	if total := tasksReachRun(t, "on"); total == 0 {
		t.Errorf("on: the viewer's /api/core/v1/tasks/runs lists no run; UI-parity item UP-1 is closed only while the operations pages read core's runs")
	}
}

// logCells relays the child's cell lines to the parent's log.
func logCells(t *testing.T, out string) {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, " cell ") || strings.Contains(l, "mounted") || strings.Contains(l, "want ") {
			t.Log(strings.TrimSpace(l))
		}
	}
}
