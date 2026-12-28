// file: internal/server/repairs_op_visibility_followup_test.go
// guid: 3e8a51c7-b240-4d96-9f1a-7c05d2e8b463

// The activity log and the recent-operations panels as the server wires them, driven through the real router: a Repairs run (repairs.plan,
// repairs.apply) and everything the activity log recorded about it is readable
// only by a caller who holds the permissions of the run's fixer. Other runs and
// their activity are unchanged for a viewer. Same fixture as
// repairs_op_access_wiring_test.go.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

func decodeAs[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var v T
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &v), w.Body.String())
	return v
}

// whoMayRead is what each seeded op's fixer allows, per role. The op that
// states no fixer is readable by no one, and the unknown-fixer op needs the
// fallback set (admins only).
func (f *repairsOpAccessFixture) readable(who string) []string {
	switch who {
	case "viewer":
		return []string{f.plainScan}
	case "editor":
		return []string{f.defaultApply, f.plainScan}
	default: // admin
		return []string{f.scopedPlan, f.defaultApply, f.unknownFixer, f.plainScan}
	}
}

func (f *repairsOpAccessFixture) token(who string) string {
	switch who {
	case "viewer":
		return f.viewer
	case "editor":
		return f.editor
	}
	return f.admin
}

var allRoles = []string{"viewer", "editor", "admin"}

// ---- activity log ----

// recordActivityFor writes what an operation leaves in the activity log: the
// reporter's row (own OperationID plus def: tag) and the slog "system" row (the
// engine's own log line: OperationID, no def: tag), both naming secondaryUserID
// for a repairs op. Returns the summaries written.
func recordActivityFor(t *testing.T, f *repairsOpAccessFixture, base time.Time, id, def string) (reporter, system string) {
	t.Helper()
	svc := f.srv.activityService
	require.NotNil(t, svc)
	reporter, system = "reporter:"+id, "system:"+id
	if id != f.plainScan {
		reporter += " " + secondaryUserID
		system += " " + secondaryUserID
	}
	require.NoError(t, svc.Record(database.ActivityEntry{
		Timestamp: base, Tier: "change", Type: def, Level: "info", Source: "operation",
		OperationID: id, Summary: reporter, Tags: []string{"def:" + def},
	}))
	require.NoError(t, svc.Record(database.ActivityEntry{
		Timestamp: base.Add(time.Second), Tier: "debug", Type: "system", Level: "info", Source: "slog",
		OperationID: id, Summary: system,
	}))
	return reporter, system
}

type activityFixture struct {
	*repairsOpAccessFixture
	summaries map[string][]string // op id -> the summaries recorded for it
	noOp      string
	digest    string
}

func newActivityFixture(t *testing.T) *activityFixture {
	t.Helper()
	f := &activityFixture{repairsOpAccessFixture: newRepairsOpAccessFixture(t), summaries: map[string][]string{}}
	base := time.Now().UTC().Add(-time.Hour)
	for i, id := range append(slices.Clone(f.allRepairsOps), f.plainScan) {
		def := repairs.ApplyOpID
		switch id {
		case f.scopedPlan:
			def = repairs.PlanOpID
		case f.plainScan:
			def = "library.scan"
		}
		r, s := recordActivityFor(t, f.repairsOpAccessFixture, base.Add(time.Duration(i)*time.Minute), id, def)
		f.summaries[id] = []string{r, s}
	}
	f.noOp = "no operation: housekeeping"
	require.NoError(t, f.srv.activityService.Record(database.ActivityEntry{
		Timestamp: base.Add(30 * time.Minute), Tier: "change", Type: "system", Level: "info", Source: "x", Summary: f.noOp,
	}))
	// A digest names several operations by tag; one the caller may not read
	// takes the whole row.
	f.digest = "digest of many runs"
	require.NoError(t, f.srv.activityService.Record(database.ActivityEntry{
		Timestamp: base.Add(31 * time.Minute), Tier: "change", Type: "digest", Level: "info", Source: "summarize",
		Summary: f.digest, Tags: []string{"op:" + f.plainScan, "op:" + f.scopedPlan},
	}))
	return f
}

// visibleSummaries is what the caller may see in the log: the rows of every
// readable op, the op-less row, and the digest only for who may read all it names.
func (f *activityFixture) visibleSummaries(who string) []string {
	out := []string{f.noOp}
	for _, id := range f.readable(who) {
		out = append(out, f.summaries[id]...)
	}
	if slices.Contains(f.readable(who), f.scopedPlan) {
		out = append(out, f.digest)
	}
	return out
}

// requireNamesNoHiddenOp fails if body names the id of a repairs op the caller
// may not read (every row of an op carries its id, so this also covers the
// summary and the tags).
func (f *activityFixture) requireNamesNoHiddenOp(t *testing.T, who, body string) {
	t.Helper()
	for _, id := range append(slices.Clone(f.allRepairsOps), f.plainScan) {
		if !slices.Contains(f.readable(who), id) {
			require.NotContains(t, body, id, "%s: names an op the caller may not read", who)
		}
	}
}

type activityPage struct {
	Entries []struct {
		Summary string `json:"summary"`
	} `json:"entries"`
	Total int `json:"total"`
}

func (p activityPage) summaries() []string {
	out := make([]string, 0, len(p.Entries))
	for _, e := range p.Entries {
		out = append(out, e.Summary)
	}
	return out
}

// TestActivity_ListLeavesOutWhatTheCallerMayNotRead: GET /activity carries no
// row of a repairs op the caller may not read, whichever shape the row has
// (reporter row with a def tag, engine log line with none, digest naming it),
// its total counts only what is shown, and paging walks exactly those rows.
// Not parallel: it swaps the process-wide config.
func TestActivity_ListLeavesOutWhatTheCallerMayNotRead(t *testing.T) {
	f := newActivityFixture(t)
	for _, who := range allRoles {
		want := f.visibleSummaries(who)
		w := getAs(f.srv, f.token(who), "/api/v1/activity?limit=200")
		page := decodeAs[struct {
			Data activityPage `json:"data"`
		}](t, w).Data
		require.ElementsMatch(t, want, page.summaries(), who)
		require.Equal(t, len(want), page.Total, "%s: total counts hidden rows", who)
		f.requireNamesNoHiddenOp(t, who, w.Body.String())

		var walked []string
		for off := 0; off < len(want); off += 2 {
			w := getAs(f.srv, f.token(who), "/api/v1/activity?limit=2&offset="+strconv.Itoa(off))
			p := decodeAs[struct {
				Data activityPage `json:"data"`
			}](t, w).Data
			walked = append(walked, p.summaries()...)
		}
		require.ElementsMatch(t, want, walked, "%s: paged walk", who)
	}
}

// TestActivity_OperationReadsNeedTheFixersPermissions: GET
// /operations/:id/activity is a 403 for a repairs op the caller may not read
// (nothing of its rows in the refusal), the rows for one they may, and a plain
// op's rows for a viewer. The merged read leaves unreadable members out, names
// only the readable ones in operation_ids, and is a 403 when none is readable.
// Not parallel: it swaps the process-wide config.
func TestActivity_OperationReadsNeedTheFixersPermissions(t *testing.T) {
	f := newActivityFixture(t)
	for _, who := range allRoles {
		may := f.readable(who)
		for _, id := range append(slices.Clone(f.allRepairsOps), f.plainScan) {
			w := getAs(f.srv, f.token(who), "/api/v1/operations/"+id+"/activity")
			if slices.Contains(may, id) {
				require.Equal(t, http.StatusOK, w.Code, "%s %s: %s", who, id, w.Body.String())
				for _, s := range f.summaries[id] {
					require.Contains(t, w.Body.String(), s, "%s %s", who, id)
				}
				continue
			}
			require.Equal(t, http.StatusForbidden, w.Code, "%s %s: %s", who, id, w.Body.String())
			require.NotContains(t, w.Body.String(), secondaryUserID, "%s %s", who, id)
		}
	}

	merged := func(who string, ids ...string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"ids": ids})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/operations/activity/merged", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+f.token(who))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.srv.router.ServeHTTP(w, req)
		return w
	}
	all := append(slices.Clone(f.allRepairsOps), f.plainScan)
	for _, who := range allRoles {
		w := merged(who, all...)
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", who, w.Body.String())
		for _, id := range all {
			if slices.Contains(f.readable(who), id) {
				require.Contains(t, w.Body.String(), id, "%s: merged read drops a readable member", who)
				continue
			}
			require.NotContains(t, w.Body.String(), id, "%s: merged read names a member the caller may not read", who)
		}
		f.requireNamesNoHiddenOp(t, who, w.Body.String())
	}
	w := merged("viewer", f.scopedPlan, f.defaultApply)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), secondaryUserID)
}

// TestWireHandlers_ActivityRepairsAccessIsInstalled: the activity handler was
// given the check and the store to resolve operations with. Without them the
// activity of a repairs op is open to a viewer, so a viewer being refused a
// repairs op's activity (and an admin reading it) is the oracle that the
// server's wiring passes both in.
// Not parallel: it swaps the process-wide config.
func TestWireHandlers_ActivityRepairsAccessIsInstalled(t *testing.T) {
	f := newActivityFixture(t)
	w := getAs(f.srv, f.viewer, "/api/v1/operations/"+f.scopedPlan+"/activity")
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	w = getAs(f.srv, f.admin, "/api/v1/operations/"+f.scopedPlan+"/activity")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), f.summaries[f.scopedPlan][0])
	w = getAs(f.srv, f.viewer, "/api/v1/activity?limit=200")
	require.NotContains(t, w.Body.String(), f.summaries[f.scopedPlan][1])
}

// TestActivity_CompactedDigestLeavesOutWhatTheCallerMayNotRead: the activity
// rows of a repairs op survive in a nightly daily digest after compaction
// deletes them, as items carrying the op id, type and summary. The digest is
// built here by the real CompactByDay over rows written the way the reporter and
// the slog bridge write them, not hand-shaped, and a caller's tier=digest read
// carries the items of the ops they may read and none of the others. The digest
// row itself stays for every caller; its totals are the caller's share.
// Not parallel: it swaps the process-wide config.
func TestActivity_CompactedDigestLeavesOutWhatTheCallerMayNotRead(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(time.Hour)
	summaries := map[string][]string{}
	for i, id := range append(slices.Clone(f.allRepairsOps), f.plainScan) {
		def := repairs.ApplyOpID
		switch id {
		case f.scopedPlan:
			def = repairs.PlanOpID
		case f.plainScan:
			def = "library.scan"
		}
		r, s := recordActivityFor(t, f, day.Add(time.Duration(i)*time.Minute), id, def)
		summaries[id] = []string{r, s}
	}
	svc := f.srv.activityService
	res, err := svc.CompactByDay(context.Background(), time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)
	require.Positive(t, res.DaysCompacted, "nothing was compacted")

	type digestPage struct {
		Entries []struct {
			Type    string `json:"type"`
			Summary string `json:"summary"`
			Details struct {
				OriginalCount      int            `json:"original_count"`
				AggregatesWithheld bool           `json:"aggregates_withheld"`
				Counts             map[string]int `json:"counts"`
				Items              []struct {
					OperationID string `json:"operation_id"`
					Summary     string `json:"summary"`
				} `json:"items"`
			} `json:"details"`
		} `json:"entries"`
		Total int `json:"total"`
	}
	read := func(who string) (digestPage, string) {
		w := getAs(f.srv, f.token(who), "/api/v1/activity?tier=digest&limit=50")
		return decodeAs[struct {
			Data digestPage `json:"data"`
		}](t, w).Data, w.Body.String()
	}

	adminPage, _ := read("admin")
	require.Equal(t, 1, adminPage.Total, "one day was compacted into one digest")
	for _, who := range allRoles {
		page, body := read(who)
		require.Equal(t, adminPage.Total, page.Total, "%s: the digest row went missing or the total moved", who)
		require.Len(t, page.Entries, 1, who)
		require.Equal(t, "daily_digest", page.Entries[0].Type, who)
		// Two rows per op, and only the ops the caller may read are counted: the
		// totals are subtracted per caller (activity_digest_aggregates.go).
		readableOps := 0
		for _, id := range append(slices.Clone(f.allRepairsOps), f.plainScan) {
			if slices.Contains(f.readable(who), id) {
				readableOps++
			}
		}
		require.Equal(t, 2*readableOps, page.Entries[0].Details.OriginalCount, "%s: the digest counts rows of ops the caller may not read (two rows per op)", who)
		countSum := 0
		for _, n := range page.Entries[0].Details.Counts {
			countSum += n
		}
		require.Equal(t, page.Entries[0].Details.OriginalCount, countSum, "%s: the per-type counts disagree with original_count", who)
		require.Contains(t, page.Entries[0].Summary, fmt.Sprintf("(%d entries)", 2*readableOps), "%s: the summary names a different total", who)
		require.False(t, page.Entries[0].Details.AggregatesWithheld, "%s: a freshly compacted digest never withholds", who)
		require.NotContains(t, body, "op_aggregates", who)
		require.NotContains(t, body, "no_op_aggregate", who)

		var itemOps []string
		for _, it := range page.Entries[0].Details.Items {
			itemOps = append(itemOps, it.OperationID)
		}
		for _, id := range append(slices.Clone(f.allRepairsOps), f.plainScan) {
			if slices.Contains(f.readable(who), id) {
				require.Contains(t, itemOps, id, "%s: the digest lost an item of an op the caller may read", who)
				for _, sm := range summaries[id] {
					require.Contains(t, body, sm, "%s %s", who, id)
				}
				continue
			}
			require.NotContains(t, body, id, "%s: the digest names an op the caller may not read", who)
			for _, sm := range summaries[id] {
				require.NotContains(t, body, sm, "%s %s", who, id)
			}
		}
		if who == "viewer" {
			require.NotContains(t, body, secondaryUserID, "viewer: the digest carries a user id of a repairs run")
		}
	}
}

// TestDashboard_RecentOperationsLeaveOutRepairsRuns: GET /dashboard, which needs
// only library.view, lists the newest operations without the repairs runs the
// caller may not read (their result, error text and actor named the target user),
// still fills its list from older operations when the newest ones are hidden, and
// serves no operation's result_data to anyone. It also pins that the server wires
// the check into the system handler: without it every repairs run is left out, so
// an admin seeing one is the oracle.
// Not parallel: it swaps the process-wide config.
func TestDashboard_RecentOperationsLeaveOutRepairsRuns(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	store, ok := f.srv.storeForWiring().(*database.PebbleStore)
	require.True(t, ok)

	// A failed settings.manage-fixer run, the newest operation of all, whose
	// error text and actor name the target user; and five more behind it, so the
	// five newest operations are all repairs runs a viewer may not read.
	const failedID = "op-repairs-apply-failed"
	now := time.Now().UTC()
	errText := "apply failed for target_user_id=" + secondaryUserID
	actor := secondaryUserID
	hidden := []string{failedID}
	require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
		ID: failedID, DefID: repairs.ApplyOpID, Plugin: "test", Status: "failed",
		Params: `{"fixer_id":"` + scopedFixerID + `"}`, ErrorMessage: &errText, ActorUserID: &actor,
		QueuedAt: now.Add(10 * time.Minute),
	}))
	for i := range 5 {
		id := "op-repairs-plan-newer-" + strconv.Itoa(i)
		hidden = append(hidden, id)
		res := `{"params":{"target_user_id":"` + secondaryUserID + `"}}`
		require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
			ID: id, DefID: repairs.PlanOpID, Plugin: "test", Status: "completed",
			Params: `{"fixer_id":"` + scopedFixerID + `"}`, ResultData: &res,
			QueuedAt: now.Add(time.Duration(2+i) * time.Minute), CompletedAt: &now,
		}))
	}

	type dash struct {
		Data struct {
			Recent []map[string]any `json:"recent_operations"`
		} `json:"data"`
	}
	ids := func(d dash) []string {
		out := []string{}
		for _, op := range d.Data.Recent {
			id, _ := op["id"].(string)
			out = append(out, id)
		}
		return out
	}

	for _, who := range allRoles {
		w := getAs(f.srv, f.token(who), "/api/v1/dashboard")
		d := decodeAs[dash](t, w)
		body := w.Body.String()
		require.NotContains(t, body, "result_data", "%s: the dashboard serves an operation's result", who)
		require.NotContains(t, body, `{\"scanned\":3}`, who)
		require.LessOrEqual(t, len(d.Data.Recent), 5, who)

		mayRead := slices.Contains(f.readable(who), f.scopedPlan) // settings.manage fixer: admin only
		for _, id := range hidden {
			if mayRead {
				require.Contains(t, ids(d), failedID, "%s: the run a settings.manage caller may read is missing", who)
				break
			}
			require.NotContains(t, body, id, "%s: the dashboard names a repairs run the caller may not read", who)
		}
		if mayRead {
			continue
		}
		require.NotContains(t, body, secondaryUserID, "%s: the dashboard carries the target user of a repairs run", who)
		require.NotContains(t, body, "target_user_id", who)
		// The five newest operations are hidden from this caller; the list is
		// still filled from the ones behind them.
		require.NotEmpty(t, d.Data.Recent, "%s: hidden runs emptied the list", who)
		require.Contains(t, ids(d), f.plainScan, who)
	}
}

// TestSystemStatus_RecentOperationsLeaveOutRepairsRuns: GET /system/status (the
// Dashboard page's source, settings.manage) lists the newest operations without
// the Repairs runs the caller may not read and without any operation's
// result_data. A custom role with settings.manage but not users.manage passes
// the route's gate and must still not see the Audible read-status runs (the plan
// result carries a user's listening state, owner decision 2026-10-24); the admin
// sees them, which is the oracle that the server wires the check in. The list is
// still filled from the older operations behind the hidden ones.
// Not parallel: it swaps the process-wide config.
func TestSystemStatus_RecentOperationsLeaveOutRepairsRuns(t *testing.T) {
	const ars = "maintenance.audible-read-status"
	f := newRepairsOpAccessFixture(t)
	mgr := opsManagerToken(t, f)
	store, ok := f.srv.storeForWiring().(*database.PebbleStore)
	require.True(t, ok)

	now := time.Now().UTC()
	hidden := []string{}
	for i := range 6 {
		id := "op-ars-plan-newer-" + strconv.Itoa(i)
		hidden = append(hidden, id)
		res := `{"params":{"target_user_id":"` + secondaryUserID + `"}}`
		require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
			ID: id, DefID: repairs.PlanOpID, Plugin: "test", Status: "completed",
			Params: `{"fixer_id":"` + ars + `"}`, ResultData: &res,
			QueuedAt: now.Add(time.Duration(2+i) * time.Minute), CompletedAt: &now,
		}))
	}

	type status struct {
		Data struct {
			Operations struct {
				Recent []map[string]any `json:"recent"`
			} `json:"operations"`
		} `json:"data"`
	}
	for who, token := range map[string]string{"ops manager": mgr, "admin": f.admin} {
		w := getAs(f.srv, token, "/api/v1/system/status")
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", who, w.Body.String())
		body := w.Body.String()
		recent := decodeAs[status](t, w).Data.Operations.Recent
		ids := []string{}
		for _, op := range recent {
			id, _ := op["id"].(string)
			ids = append(ids, id)
		}
		require.NotContains(t, body, "result_data", "%s: the status serves an operation's result", who)
		require.LessOrEqual(t, len(recent), 5, who)
		if who == "admin" {
			require.Contains(t, ids, hidden[len(hidden)-1], "the admin reads the Audible read-status runs")
			continue
		}
		for _, id := range hidden {
			require.NotContains(t, body, id, "%s: the status names a run of a fixer the caller may not use", who)
		}
		require.NotContains(t, body, secondaryUserID, who)
		require.NotEmpty(t, recent, "%s: hidden runs emptied the list", who)
		require.Contains(t, ids, f.plainScan, who)
	}
}

// opsManagerToken is a session for a custom role that holds everything the
// generic start routes ask for (library.view, scan.trigger, settings.manage) and
// library.edit_metadata, but not users.manage.
func opsManagerToken(t *testing.T, f *repairsOpAccessFixture) string {
	t.Helper()
	store, ok := f.srv.storeForWiring().(*database.PebbleStore)
	require.True(t, ok)
	_, err := store.CreateRole(&database.Role{
		ID: "role-ops-manager", Name: "ops-manager",
		Permissions: []auth.Permission{auth.PermLibraryView, auth.PermScanTrigger, auth.PermLibraryEditMetadata, auth.PermSettingsManage},
	})
	require.NoError(t, err)
	u, err := store.CreateUser("opsmgr", "opsmgr@example.invalid", "bcrypt", "hash", []string{"role-ops-manager"}, "active")
	require.NoError(t, err)
	sess, err := store.CreateSession(u.ID, "192.0.2.11", "test", time.Hour, 0)
	require.NoError(t, err)
	return sess.ID
}

func postJSONAs(srv *Server, token, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)
	return w
}

// TestPlanResultParams_NamingATargetUserNeedsUsersManage: a plan whose params
// name a target user (repairs.PlanResult.Params carries target_user_id into the
// op's result_data and its params) is read only by a caller who holds users.manage,
// on every generic route that serves the op's result: the Audible read-status
// and master-list-import fixers are scoped to users.manage, so an editor, a
// viewer and a custom role with settings.manage but not users.manage are refused
// and the refusal names no user, while the admin reads the same body. The
// admin's read is the oracle that the ops are really the ones the roles are
// refused.
// Not parallel: it swaps the process-wide config.
func TestPlanResultParams_NamingATargetUserNeedsUsersManage(t *testing.T) {
	f := newRepairsOpAccessFixture(t)
	mgr := opsManagerToken(t, f)
	store, ok := f.srv.storeForWiring().(*database.PebbleStore)
	require.True(t, ok)

	now := time.Now().UTC()
	for _, fixer := range []string{"maintenance.audible-read-status", "master-list-import"} {
		plan, err := json.Marshal(repairs.PlanResult{
			FixerID: fixer, Params: json.RawMessage(`{"target_user_id":"` + secondaryUserID + `"}`),
			PlannedAt: now, Total: 3, Applicable: 2, SkippedByKind: map[string]int{},
		})
		require.NoError(t, err)
		res := string(plan)
		id := "op-plan-" + strings.ReplaceAll(fixer, ".", "-")
		require.NoError(t, store.InsertOperationV2(database.OperationV2Row{
			ID: id, DefID: repairs.PlanOpID, Plugin: "test", Status: "completed",
			Params: `{"fixer_id":"` + fixer + `"}`, ResultData: &res,
			QueuedAt: now, CompletedAt: &now,
		}))
		for _, route := range []string{"result"} {
			path := opReadPaths(id)[route]
			for who, token := range map[string]string{"viewer": f.viewer, "editor": f.editor, "ops manager": mgr} {
				w := getAs(f.srv, token, path)
				require.Equal(t, http.StatusForbidden, w.Code, "%s %s %s: %s", who, fixer, route, w.Body.String())
				require.NotContains(t, w.Body.String(), secondaryUserID, "%s %s %s", who, fixer, route)
				require.NotContains(t, w.Body.String(), "target_user_id", "%s %s %s", who, fixer, route)
			}
		}
		w := getAs(f.srv, f.admin, opReadPaths(id)["result"])
		require.Equal(t, http.StatusOK, w.Code, "%s admin: %s", fixer, w.Body.String())
		require.Contains(t, w.Body.String(), secondaryUserID, "%s: the admin reads the plan's target user", fixer)
	}
}
