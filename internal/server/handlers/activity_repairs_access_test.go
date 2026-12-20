// file: internal/server/handlers/activity_repairs_access_test.go
// guid: c7d2f9a1-3b84-4e60-91a5-0d6e8f2b4c37

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
)

// How the activity handler decides what a caller may read of a Repairs
// operation when the records it normally resolves the operation from are
// missing or only one of them exists. The server-level tests
// (internal/server/repairs_op_visibility_followup_test.go) drive the same
// handler through the wired router with both records present.

type activityFixer struct{ repairs.Fixer }

func (activityFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{auth.PermUsersManage}
}

type activityFixers map[string]repairs.Fixer

func (m activityFixers) Get(id string) (repairs.Fixer, bool) { f, ok := m[id]; return f, ok }

// fakeActivityLog applies the parts of a filter the handler sets.
type fakeActivityLog struct{ entries []database.ActivityEntry }

func (f *fakeActivityLog) Query(_ context.Context, flt database.ActivityFilter) ([]database.ActivityEntry, int, error) {
	var out []database.ActivityEntry
	for _, e := range f.entries {
		if flt.OperationID != "" && !database.EntryOperationIDs(e, func(id string) bool { return id == flt.OperationID }) {
			continue
		}
		if flt.ExcludeEntry != nil && flt.ExcludeEntry(e) {
			continue
		}
		out = append(out, e)
	}
	return out, len(out), nil
}

// GetDistinctSources counts the entries per source that survive ExcludeEntry,
// as the store does.
func (f *fakeActivityLog) GetDistinctSources(_ context.Context, flt database.ActivityFilter) ([]database.SourceCount, error) {
	counts := map[string]int{}
	for _, e := range f.entries {
		if flt.ExcludeEntry != nil && flt.ExcludeEntry(e) {
			continue
		}
		counts[e.Source]++
	}
	var out []database.SourceCount
	for src, n := range counts {
		out = append(out, database.SourceCount{Source: src, Count: n})
	}
	return out, nil
}

type v2Rows map[string]*database.OperationV2Row

func (m v2Rows) GetOperationV2(id string) (*database.OperationV2Row, error) { return m[id], nil }

type v3Runs map[string]*database.RunRecord

func (m v3Runs) GetRunV3(id string) (*database.RunRecord, error) { return m[id], nil }

const (
	marker         = "REPAIRS-LOG-LINE"
	plainMarker    = "PLAIN-LOG-LINE"
	corruptOp      = "corrupt"
	corruptPlain   = "CORRUPT-OP-PLAIN-LINE"
	corruptRepairs = "CORRUPT-OP-REPAIRS-LINE"
)

// failingRows is v2Rows whose read of corruptOp fails (an undecodable record),
// counting how often it was asked.
type failingRows struct {
	v2Rows
	asked int
}

func (m *failingRows) GetOperationV2(id string) (*database.OperationV2Row, error) {
	if id == corruptOp {
		m.asked++
		return nil, errors.New("operations_v2 row cannot be decoded")
	}
	return m.v2Rows[id], nil
}

func activityRouter(rows ActivityOperationReader, runs ActivityRunReader) *gin.Engine {
	return activityRouterFor(func(log *fakeActivityLog) *ActivityHandler {
		return NewActivityHandler(log, nil, WithActivityRepairsAccess(
			opaccess.NewRepairs(activityFixers{"needs.users": activityFixer{}}, rows, func(c *gin.Context, p auth.Permission) bool {
				return auth.Can(c.Request.Context(), p)
			}), rows, runs))
	})
}

// activityRouterFor serves the handler build makes over the shared fixture log.
func activityRouterFor(build func(log *fakeActivityLog) *ActivityHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	log := &fakeActivityLog{entries: []database.ActivityEntry{
		// Reporter rows of a repairs op nothing is recorded for: the entry's own
		// type and def: tag are all there is to go on.
		{Summary: marker + " gone", Type: repairs.ApplyOpID, OperationID: "gone", Tags: []string{"def:" + repairs.ApplyOpID}},
		{Summary: plainMarker + " gone", Type: "library.scan", OperationID: "gone", Tags: []string{"def:library.scan"}},
		// Operations that have one record.
		{Summary: marker + " v3only", Type: repairs.PlanOpID, OperationID: "v3only", Tags: []string{"def:" + repairs.PlanOpID}},
		{Summary: marker + " v2only", Type: repairs.PlanOpID, OperationID: "v2only", Tags: []string{"def:" + repairs.PlanOpID}},
		{Summary: plainMarker + " scan", Type: "library.scan", OperationID: "scan", Tags: []string{"def:library.scan"}},
		// A repairs-looking row that names no operation at all.
		{Summary: marker + " orphan", Type: repairs.ApplyOpID, Tags: []string{"def:" + repairs.ApplyOpID}},
		// Two rows of an operation whose record cannot be read (corruptOp): one
		// of a plain definition, one that says repairs.
		{Summary: corruptPlain, Type: "library.scan", OperationID: corruptOp, Tags: []string{"def:library.scan"}},
		{Summary: corruptRepairs, Type: repairs.ApplyOpID, OperationID: corruptOp, Tags: []string{"def:" + repairs.ApplyOpID}},
	}}
	h := build(log)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if ps := c.GetHeader("X-Perms"); ps != "" {
			c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), strings.Split(ps, ",")))
		}
		c.Next()
	})
	r.GET("/activity", h.ListActivity)
	r.GET("/activity/sources", h.ListActivitySources)
	r.GET("/operations/:id/activity", h.ListOperationActivity)
	r.POST("/operations/activity/merged", h.ListMergedOperationActivity)
	return r
}

func activityGet(r http.Handler, method, path, perms, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Perms", perms)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

const (
	viewerPerms = auth.PermLibraryView
	adminPerms  = auth.PermLibraryView + "," + auth.PermUsersManage
)

func fixerParams() string { return `{"fixer_id":"needs.users"}` }

// An operation whose v2 row is gone is not an unknown operation if its v3 run
// remains: that record says which fixer it belongs to.
func TestActivityRepairsAccess_V3RunDecidesWhenTheV2RowIsMissing(t *testing.T) {
	r := activityRouter(v2Rows{}, v3Runs{"v3only": {ID: "v3only", DefID: repairs.PlanOpID, Params: []byte(fixerParams())}})
	if w := activityGet(r, http.MethodGet, "/operations/v3only/activity", viewerPerms, ""); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), marker) {
		t.Fatalf("viewer reading an op known only by its v3 run = %d %s, want 403", w.Code, w.Body.String())
	}
	if w := activityGet(r, http.MethodGet, "/operations/v3only/activity", adminPerms, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), marker) {
		t.Fatalf("permitted caller = %d %s, want the entries", w.Code, w.Body.String())
	}
	if w := activityGet(r, http.MethodGet, "/activity", viewerPerms, ""); strings.Contains(w.Body.String(), "v3only") {
		t.Fatalf("viewer's /activity names the op known only by its v3 run: %s", w.Body.String())
	}
	if w := activityGet(r, http.MethodPost, "/operations/activity/merged", viewerPerms, `{"ids":["v3only"]}`); w.Code != http.StatusForbidden {
		t.Fatalf("merged read of only that op = %d, want 403", w.Code)
	}
}

// An operation nothing is recorded for is not a plain operation: its entries are
// judged by their own type and def: tag, and one that says repairs is refused,
// to everyone (nothing says whose fixer it was).
func TestActivityRepairsAccess_UnknownOperationFailsClosedForRepairsEntries(t *testing.T) {
	r := activityRouter(v2Rows{}, v3Runs{})
	for _, perms := range []string{viewerPerms, adminPerms} {
		w := activityGet(r, http.MethodGet, "/operations/gone/activity", perms, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), marker) || !strings.Contains(w.Body.String(), plainMarker) {
			t.Fatalf("%s: /operations/gone/activity = %d %s, want the plain entry and not the repairs one", perms, w.Code, w.Body.String())
		}
		w = activityGet(r, http.MethodPost, "/operations/activity/merged", perms, `{"ids":["gone","scan"]}`)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), marker) || !strings.Contains(w.Body.String(), plainMarker) {
			t.Fatalf("%s: merged = %d %s, want no repairs entry", perms, w.Code, w.Body.String())
		}
		w = activityGet(r, http.MethodGet, "/activity", perms, "")
		if strings.Contains(w.Body.String(), marker) || !strings.Contains(w.Body.String(), plainMarker) {
			t.Fatalf("%s: /activity = %s, want the plain entries only (the orphan repairs row included in the refusal)", perms, w.Body.String())
		}
	}
}

// A handler built without WithActivityRepairsAccess cannot look an operation up,
// so every operation is one nothing is recorded for: a row that says repairs is
// hidden from everyone (it used to show every row), and the plain ones stay.
func TestActivityRepairsAccess_UnwiredHandlerFailsClosedForRepairsEntries(t *testing.T) {
	r := activityRouterFor(func(log *fakeActivityLog) *ActivityHandler { return NewActivityHandler(log, nil) })
	for _, perms := range []string{viewerPerms, adminPerms} {
		w := activityGet(r, http.MethodGet, "/activity", perms, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), marker) || !strings.Contains(w.Body.String(), plainMarker) {
			t.Fatalf("%s: unwired /activity = %d %s, want the plain entries only", perms, w.Code, w.Body.String())
		}
		w = activityGet(r, http.MethodGet, "/operations/gone/activity", perms, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), marker) || !strings.Contains(w.Body.String(), plainMarker) {
			t.Fatalf("%s: unwired /operations/gone/activity = %d %s, want the plain entry only", perms, w.Code, w.Body.String())
		}
		w = activityGet(r, http.MethodPost, "/operations/activity/merged", perms, `{"ids":["gone","v2only","scan"]}`)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), marker) || !strings.Contains(w.Body.String(), plainMarker) {
			t.Fatalf("%s: unwired merged = %d %s, want no repairs entry", perms, w.Code, w.Body.String())
		}
	}
}

// Operations that are not Repairs ones are unchanged, with or without records.
func TestActivityRepairsAccess_OtherOperationsUnchanged(t *testing.T) {
	r := activityRouter(v2Rows{"scan": {ID: "scan", DefID: "library.scan"}}, v3Runs{})
	w := activityGet(r, http.MethodGet, "/operations/scan/activity", viewerPerms, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), plainMarker+" scan") {
		t.Fatalf("plain op = %d %s", w.Code, w.Body.String())
	}
}

// An operation whose record cannot be read must not take every row of an
// unrelated operation out of the log, for admins included, and must not stay
// silent: its rows are judged by their own type and def: tag (the Repairs-looking
// one is hidden, the plain one shown), the store is asked once for it however many
// rows it has, and the failure is logged once. The by-id read still fails closed.
func TestActivityRepairsAccess_UnreadableRecordFallsBackToTheEntryAndLogsOnce(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(prev)

	rows := &failingRows{v2Rows: v2Rows{}}
	r := activityRouter(rows, v3Runs{})
	for _, perms := range []string{viewerPerms, adminPerms} {
		rows.asked = 0
		logged.Reset()
		w := activityGet(r, http.MethodGet, "/activity", perms, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), corruptPlain) || strings.Contains(w.Body.String(), corruptRepairs) {
			t.Fatalf("%s: /activity = %d %s, want the plain row of the unreadable operation and not its repairs row", perms, w.Code, w.Body.String())
		}
		if rows.asked != 1 {
			t.Fatalf("%s: the unreadable record was read %d times in one request, want once", perms, rows.asked)
		}
		if n := strings.Count(logged.String(), "operation lookup failed"); n != 1 || !strings.Contains(logged.String(), corruptOp) {
			t.Fatalf("%s: the failure was logged %d times (%q), want once, naming the operation", perms, n, logged.String())
		}
	}
	if w := activityGet(r, http.MethodGet, "/operations/"+corruptOp+"/activity", adminPerms, ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("by-id read of the unreadable operation = %d, want a 500 (fails closed)", w.Code)
	}
}

// GET /activity/sources counts what GET /activity would list for the same
// caller: a viewer's counts leave out the Repairs entries they may not read, an
// admin's include them.
func TestActivityRepairsAccess_SourcesCountsMatchWhatTheCallerMayRead(t *testing.T) {
	r := activityRouter(v2Rows{}, v3Runs{})
	sum := func(perms string) int {
		w := activityGet(r, http.MethodGet, "/activity/sources", perms, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: /activity/sources = %d %s", perms, w.Code, w.Body.String())
		}
		var resp struct {
			Data struct {
				Sources []database.SourceCount `json:"sources"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: decode %s: %v", perms, w.Body.String(), err)
		}
		n := 0
		for _, sc := range resp.Data.Sources {
			n += sc.Count
		}
		return n
	}
	// Unknown operations, so the entry's own type and def: tag decide: every
	// repairs-looking entry is hidden from everyone (fail closed), the three
	// plain ones stay. A count that ignored the predicate would say 8.
	for _, perms := range []string{viewerPerms, adminPerms} {
		if got := sum(perms); got != 3 {
			t.Fatalf("%s: /activity/sources counts %d entries, want the 3 /activity lists", perms, got)
		}
	}
}

// coreVisible is ActivityCoreRuns over one run id, viewable only by a caller
// who may manage users, as core's view rule for a fixer kind would answer.
type coreVisible struct{ id string }

func (v coreVisible) Visible(ctx context.Context, id string) error {
	if id != v.id {
		return tasks.ErrRunNotFound
	}
	if !auth.Can(ctx, auth.PermUsersManage) {
		return tasks.ErrNotPermitted
	}
	return nil
}

const coreRunMarker = "CORE-RUN-LINE"

// Under the tasks flip an id that names neither record is asked of core: its
// view rule decides the run's mirrored entries like a record's would.
func TestActivityRepairsAccess_CoreRunDecidesWhenNeitherRecordExists(t *testing.T) {
	r := activityRouterFor(func(log *fakeActivityLog) *ActivityHandler {
		log.entries = append(log.entries, database.ActivityEntry{
			Summary: coreRunMarker, Type: "books.repairs.needs.users", OperationID: "corerun", Tags: []string{"def:books.repairs.needs.users"},
		})
		rows := v2Rows{}
		return NewActivityHandler(log, nil, WithActivityRepairsAccess(
			opaccess.NewRepairs(activityFixers{"needs.users": activityFixer{}}, rows, func(c *gin.Context, p auth.Permission) bool {
				return auth.Can(c.Request.Context(), p)
			}), rows, v3Runs{}), WithActivityCoreRuns(coreVisible{id: "corerun"}))
	})
	if w := activityGet(r, http.MethodGet, "/operations/corerun/activity", viewerPerms, ""); w.Code != http.StatusForbidden {
		t.Fatalf("viewer reading a core run it may not view = %d %s, want 403", w.Code, w.Body.String())
	}
	if w := activityGet(r, http.MethodGet, "/activity", viewerPerms, ""); strings.Contains(w.Body.String(), coreRunMarker) {
		t.Fatalf("viewer's /activity shows the core run's entries: %s", w.Body.String())
	}
	if w := activityGet(r, http.MethodGet, "/operations/corerun/activity", adminPerms, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), coreRunMarker) {
		t.Fatalf("permitted caller = %d %s, want the entries", w.Code, w.Body.String())
	}
	if w := activityGet(r, http.MethodGet, "/operations/gone/activity", viewerPerms, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), plainMarker) {
		t.Fatalf("an id core does not know stays judged by its entries: %d %s", w.Code, w.Body.String())
	}
}

// coreFailing is ActivityCoreRuns whose every lookup fails with err, counting
// how often it was asked.
type coreFailing struct {
	err   error
	asked *atomic.Int64
}

func (f coreFailing) Visible(context.Context, string) error {
	f.asked.Add(1)
	return f.err
}

// coreFailingRouter lists n extra operations that name no record, so each is
// asked of core.
func coreFailingRouter(n int, core coreFailing) *gin.Engine {
	return activityRouterFor(func(log *fakeActivityLog) *ActivityHandler {
		for i := range n {
			log.entries = append(log.entries, database.ActivityEntry{
				Summary: plainMarker + " many", Type: "books.metadata.batch-apply-cached", OperationID: fmt.Sprintf("many-%02d", i),
			})
		}
		rows := v2Rows{}
		return NewActivityHandler(log, nil, WithActivityRepairsAccess(
			opaccess.NewRepairs(activityFixers{"needs.users": activityFixer{}}, rows, func(c *gin.Context, p auth.Permission) bool {
				return auth.Can(c.Request.Context(), p)
			}), rows, v3Runs{}), WithActivityCoreRuns(core))
	})
}

func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logged
}

// A lookup can be canceled independently of the live HTTP request. One abandoned
// activity page wrote 58,410 "context canceled" warnings in seven minutes, one
// per operation on the page.
func TestActivityRepairsAccess_CancelledLookupsAreNotWarned(t *testing.T) {
	logged := captureWarnings(t)
	for _, err := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("core run lookup: %w", context.Canceled), fmt.Errorf("core run lookup: %w", context.DeadlineExceeded)} {
		logged.Reset()
		asked := new(atomic.Int64)
		r := coreFailingRouter(30, coreFailing{err: err, asked: asked})
		if w := activityGet(r, http.MethodGet, "/activity", adminPerms, ""); w.Code != http.StatusOK {
			t.Fatalf("%v: /activity = %d %s", err, w.Code, w.Body.String())
		}
		if asked.Load() == 0 {
			t.Fatalf("%v: test did not exercise a lookup", err)
		}
		if strings.Contains(logged.String(), "operation lookup failed") {
			t.Fatalf("%v: a cancelled lookup was logged: %q", err, logged.String())
		}
	}
}

// Once the request's context is done no operation is looked up at all.
func TestActivityRepairsAccess_LookupStopsOnceTheRequestIsGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	asked := new(atomic.Int64)
	h := &ActivityHandler{opRows: v2Rows{}, opRuns: v3Runs{}, coreRuns: coreFailing{err: errors.New("unreachable"), asked: asked}}
	v := &opVisibility{h: h, ctx: ctx, seen: map[string]opVerdict{}, failed: map[string]struct{}{}, resolve: true}
	for i := range 10 {
		if _, err := v.lookup(fmt.Sprintf("op-%d", i), false); err == nil {
			t.Fatalf("lookup under a cancelled request succeeded")
		}
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("core was asked %d times after the request was gone, want 0", n)
	}
}

// A store fault is still reported, once per request however many operations it
// breaks; the rest go to debug.
func TestActivityRepairsAccess_StoreFaultWarnsOncePerRequest(t *testing.T) {
	logged := captureWarnings(t)
	asked := new(atomic.Int64)
	r := coreFailingRouter(30, coreFailing{err: errors.New("core run store unreadable"), asked: asked})
	if w := activityGet(r, http.MethodGet, "/activity", adminPerms, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), plainMarker+" many") {
		t.Fatalf("/activity = %d %s, want the rows judged by their own type", w.Code, w.Body.String())
	}
	if asked.Load() < 30 {
		t.Fatalf("core was asked %d times, want each of the 30 operations", asked.Load())
	}
	if n := strings.Count(logged.String(), "operation lookup failed"); n != 1 {
		t.Fatalf("store fault warned %d times, want once per request: %q", n, logged.String())
	}
}
