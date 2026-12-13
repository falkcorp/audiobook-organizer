// file: internal/server/handlers/aibackends/aibackends_test.go
// guid: 8d4e0f32-5b6c-4a7d-8e9f-2b3c4d5e6f7a

package aibackendshandler_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	aibackendshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/aibackends"
)

func TestHandlerPullModelRequiresModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := aibackendshandler.New(nil, nil)
	r := gin.New()
	r.POST("/ai/backends/pull-model", h.PullModel)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/ai/backends/pull-model", nil)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandlerPullModelNoRegistryReturnsUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := aibackendshandler.New(nil, nil)
	r := gin.New()
	r.POST("/ai/backends/pull-model", h.PullModel)

	w := httptest.NewRecorder()
	body := []byte(`{"model":"bge-m3"}`)
	req, _ := http.NewRequest(http.MethodPost, "/ai/backends/pull-model", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestHandlerPullModelRejectsArgvInjection(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := aibackendshandler.New(nil, nil)
	r := gin.New()
	r.POST("/ai/backends/pull-model", h.PullModel)

	for _, bad := range []string{"--insecure", "-q", "a b", "a;b", "a$(x)", ":tag", "/leading", "a//b"} {
		w := httptest.NewRecorder()
		body := strings.NewReader(`{"model":"` + bad + `"}`)
		req, _ := http.NewRequest(http.MethodPost, "/ai/backends/pull-model", body)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		require.Equalf(t, http.StatusBadRequest, w.Code, "model %q must be rejected", bad)
	}
}
