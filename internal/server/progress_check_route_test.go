// file: internal/server/progress_check_route_test.go
// guid: d830d2cd-da0c-494b-873c-c2c1af9ab870

package server

import (
	"net/http"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/stretchr/testify/assert"
)

// POST /audiobooks/progress-check needs library.delete: it tells the caller that
// some user has listened to a book.
func TestProgressCheckRoute_Permission(t *testing.T) {
	f := setupCredGuardServer(t)
	_, viewerTok := f.viewerGoneSession(t)
	onlyDelete := f.exactPermGoneSession(t, "only-delete", auth.PermLibraryDelete)
	const route = "/api/v1/audiobooks/progress-check"
	body := map[string]any{"ids": []string{"no-such-book"}}

	w := f.do(t, viewerTok, http.MethodPost, route, body)
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	w = f.do(t, onlyDelete, http.MethodPost, route, body)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"progress_unknown":true`)
}
