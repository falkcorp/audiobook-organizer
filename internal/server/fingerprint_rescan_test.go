// file: internal/server/fingerprint_rescan_test.go
// guid: 3a8c1b59-7e6f-4d12-9b1a-2c4f5d8a9e6b

package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/serverdecode"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newRescanTestServer wires a Server with the bare minimum to exercise
// triggerFingerprintRescan; a test that starts a job sets taskClient.
func newRescanTestServer(t *testing.T) (*Server, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mockStore := mocks.NewMockStore(t)
	srv := &Server{store: mockStore}
	router := gin.New()
	router.POST("/rescan", srv.triggerFingerprintRescan)
	return srv, router
}

func postRescanJSON(t *testing.T, router *gin.Engine, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest("POST", "/rescan", &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestFingerprintRescan_RejectsBooksScopeWithoutIDs(t *testing.T) {
	_, router := newRescanTestServer(t)
	w := postRescanJSON(t, router, FingerprintRescanRequest{Scope: scopeBooks})
	assert.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
}

func TestFingerprintRescan_RejectsUnknownScope(t *testing.T) {
	_, router := newRescanTestServer(t)
	w := postRescanJSON(t, router, FingerprintRescanRequest{Scope: "garbage"})
	assert.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
}

func TestFingerprintRescan_RefusedWhereDecodingIsOff(t *testing.T) {
	t.Setenv(serverdecode.EnvVar, "")
	_, router := newRescanTestServer(t) // no task client: a start would be a 500
	w := postRescanJSON(t, router, struct{}{})
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "not allowed on this server")
}

// An empty body starts a rescan of the files missing a fingerprint, and the
// request's scope, ids and force reach the kind as sent.
func TestFingerprintRescan_StartsTheKind(t *testing.T) {
	t.Setenv(serverdecode.EnvVar, "1")
	if !fingerprint.Available() {
		t.Skip("no fingerprint backend on this machine")
	}
	for name, tc := range map[string]struct {
		body any
		want string
	}{
		"empty body": {struct{}{}, `books.acoustid.fingerprint-rescan live {"book_ids":null,"force":false,"scope":"missing"}`},
		"books":      {FingerprintRescanRequest{Scope: scopeBooks, BookIDs: []string{"b1"}, Force: true}, `books.acoustid.fingerprint-rescan live {"book_ids":["b1"],"force":true,"scope":"books"}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv, router := newRescanTestServer(t)
			client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
			srv.taskClient = client.Provider()
			w := postRescanJSON(t, router, tc.body)
			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"op_id":"run-1"`)
			require.Equal(t, []string{tc.want}, client.Lines())
		})
	}
}
