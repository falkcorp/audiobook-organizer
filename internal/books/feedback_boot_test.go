// file: internal/books/feedback_boot_test.go
// guid: df512dbc-5544-4cee-9bb2-f7a04550f147

package books

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// TestFeedback_FullBoot: a report sent to the real app is stored, the operator's
// repository and token reach the sender, and no settings answer holds the
// token. The repository name is one the sender refuses after it has both
// values and before it calls GitHub, so the test sends nothing anywhere.
func TestFeedback_FullBoot(t *testing.T) {
	const token = "feedback-token-not-a-secret"
	t.Setenv("ABO_BOOKS_FEEDBACK_GITHUB_REPO", "wayne-manor")
	t.Setenv("ABO_BOOKS_FEEDBACK_GITHUB_TOKEN", token)
	r := runComposedWith(t, func(cfg *config.Config) { cfg.EnableAuth = true }, nil, nil, nil)
	h := r.app.Handler()
	name, pass := redeemBootstrap(t, r.composed)
	ck := idLogin(t, h, name, pass)

	call := func(method, path string, body any, cookie bool) *httptest.ResponseRecorder {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if cookie {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	report := map[string]any{"client_id": "d1", "kind": "idea", "message": "a sleep timer", "page": "/books/library"}
	assert.Equal(t, http.StatusUnauthorized, call(http.MethodPost, "/api/v1/feedback", report, false).Code)
	rec := call(http.MethodPost, "/api/v1/feedback", report, true)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool {
		rec = call(http.MethodGet, "/api/v1/feedback/status", nil, true)
		return bytes.Contains(rec.Body.Bytes(), []byte("not in the form owner/name"))
	}, 20*time.Second, 50*time.Millisecond, "the sender never saw the operator's repository and token: %s", rec.Body)
	assert.Contains(t, rec.Body.String(), `"waiting":1`)

	settings := call(http.MethodGet, "/api/v1/config", nil, true)
	require.Equal(t, http.StatusOK, settings.Code)
	assert.NotContains(t, settings.Body.String(), token)
}
