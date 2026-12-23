// file: internal/server/entity_cache_warmers_test.go
// guid: f96edd90-df76-4223-a2aa-328a9c80f7e8

package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeepAuthorGroups_FillsAndRefills(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.keepAuthorGroups(5 * time.Millisecond)
	}()

	filled := func() bool {
		v, ok := server.dedupCache.Get("author-duplicates")
		return ok && v["groups"] != nil
	}
	require.Eventually(t, filled, 5*time.Second, 5*time.Millisecond, "groups were not filled at boot")
	server.dedupCache.Invalidate("author-duplicates")
	assert.Eventually(t, filled, 5*time.Second, 5*time.Millisecond, "groups did not come back after an author write dropped them")

	server.bgCancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the refill did not stop with the server")
	}
}
