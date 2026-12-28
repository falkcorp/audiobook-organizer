// file: internal/server/handlers/activity_compact_test.go
// guid: e2c7a9f3-4b61-4d0e-8f5a-6c3b9d1e7a48

package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/tasks"
	"slices"
)

type fakeActiveLister struct{ rows []database.OperationV2Row }

func (f fakeActiveLister) ListActiveOperationsV2() ([]database.OperationV2Row, error) {
	return f.rows, nil
}

func postCompact(t *testing.T, h *handlers.ActivityCompactHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/activity/compact", h.CompactActivity)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/activity/compact", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestCompactActivity_EnqueuesAndReturns202(t *testing.T) {
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-123"}}
	h := handlers.NewActivityCompactHandler(taskstart.New(client.Provider()), fakeActiveLister{})

	w := postCompact(t, h, `{"older_than_days": 14}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body %s; want 202", w.Code, w.Body.String())
	}
	if got, want := client.Lines(), []string{`books.maintenance.compact-activity-log live {"older_than_days":14}`}; !slices.Equal(got, want) {
		t.Errorf("started %q, want %q", got, want)
	}

	var body struct {
		Data handlers.CompactStartedResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Data.OperationID != "op-123" || body.Data.DefID != maintenance.CompactActivityLogDefID || body.Data.Status != "queued" {
		t.Errorf("data = %+v", body.Data)
	}
}

func TestCompactActivity_RejectsNegativeDays(t *testing.T) {
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-123"}}
	h := handlers.NewActivityCompactHandler(taskstart.New(client.Provider()), fakeActiveLister{})

	w := postCompact(t, h, `{"older_than_days": -3}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400", w.Code)
	}
	if got := client.Lines(); got != nil {
		t.Errorf("an invalid request started %q", got)
	}
}

func TestCompactActivity_DayCountValidation(t *testing.T) {
	const wholeMsg = "older_than_days must be a whole number of days"
	const negMsg = "older_than_days must be zero or positive"
	const rangeMsg = "older_than_days must be between 0 and 36500"
	const reqMsg = "older_than_days is required (0 compacts everything up to now)"
	cases := []struct {
		name     string
		body     string
		wantCode int
		wantMsg  string
		wantDays int
	}{
		{"fraction", `{"older_than_days": 1.75}`, http.StatusBadRequest, wholeMsg, 0},
		{"string", `{"older_than_days": "3"}`, http.StatusBadRequest, wholeMsg, 0},
		{"exponent", `{"older_than_days": 1e3}`, http.StatusBadRequest, wholeMsg, 0},
		{"negative", `{"older_than_days": -1}`, http.StatusBadRequest, negMsg, 0},
		{"above max", `{"older_than_days": 36501}`, http.StatusBadRequest, rangeMsg, 0},
		{"AddDate wrap to now", `{"older_than_days": 213503982334601}`, http.StatusBadRequest, rangeMsg, 0},
		{"int64 max", `{"older_than_days": 9223372036854775807}`, http.StatusBadRequest, rangeMsg, 0},
		{"beyond int64", `{"older_than_days": 99999999999999999999}`, http.StatusBadRequest, rangeMsg, 0},
		{"missing", `{}`, http.StatusBadRequest, reqMsg, 0},
		{"null", `{"older_than_days": null}`, http.StatusBadRequest, reqMsg, 0},
		{"malformed", `{"older_than_days":`, http.StatusBadRequest, "request body must be a JSON object", 0},
		{"explicit zero means everything", `{"older_than_days": 0}`, http.StatusAccepted, "", 0},
		{"whole", `{"older_than_days": 7}`, http.StatusAccepted, "", 7},
		{"max", `{"older_than_days": 36500}`, http.StatusAccepted, "", 36500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-1"}}
			h := handlers.NewActivityCompactHandler(taskstart.New(client.Provider()), fakeActiveLister{})

			w := postCompact(t, h, tc.body)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, body %s; want %d", w.Code, w.Body.String(), tc.wantCode)
			}
			if tc.wantCode != http.StatusAccepted {
				if !strings.Contains(w.Body.String(), tc.wantMsg) {
					t.Errorf("body %s; want message containing %q", w.Body.String(), tc.wantMsg)
				}
				if got := client.Lines(); got != nil {
					t.Errorf("an invalid request started %q", got)
				}
				return
			}
			want := []string{fmt.Sprintf(`books.maintenance.compact-activity-log live {"older_than_days":%d}`, tc.wantDays)}
			if got := client.Lines(); !slices.Equal(got, want) {
				t.Errorf("started %q, want %q", got, want)
			}
		})
	}
}

func TestCompactActivity_409WhenDedupedOntoRunningOp(t *testing.T) {
	// Core hands back the id of the run already in flight; the handler
	// recognises it from the active rows it saw before starting.
	client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "op-running"}}
	lister := fakeActiveLister{rows: []database.OperationV2Row{
		{ID: "op-running", DefID: maintenance.CompactActivityLogDefID, Status: "running"},
	}}
	h := handlers.NewActivityCompactHandler(taskstart.New(client.Provider()), lister)

	w := postCompact(t, h, `{"older_than_days": 0}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, body %s; want 409", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "op-running") {
		t.Errorf("409 body should name the running op: %s", w.Body.String())
	}
}

func TestCompactActivity_500WithoutATaskClient(t *testing.T) {
	h := handlers.NewActivityCompactHandler(taskstart.Starter{}, nil)
	w := postCompact(t, h, `{"older_than_days": 0}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500", w.Code)
	}
}
