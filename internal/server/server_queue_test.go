// file: internal/server/server_queue_test.go
// guid: b1c2d3e4-f5a6-7890-bcde-f01234567890

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// TestGetOperationsActive verifies GET /operations/active returns 410 Gone (UOS-14 removal).
func TestGetOperationsActive(t *testing.T) {
	gin.SetMode(gin.TestMode)

	srv := &Server{router: gin.New()}
	if err := srv.setupRoutes(); err != nil {
		t.Fatalf("setupRoutes: %v", err)
	}

	req := httptest.NewRequest("GET", "/api/v1/operations/active", nil)
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusGone, w.Code)
	assert.Contains(t, w.Body.String(), "gone")
}
