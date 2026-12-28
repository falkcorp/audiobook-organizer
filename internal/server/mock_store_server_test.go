// file: internal/server/mock_store_server_test.go
// guid: da2783fc-959e-4fd1-9ec8-101f4ad31303

package server

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/mock"
)

// bootMockStoreServer builds a server over a mock store with no root directory.
func bootMockStoreServer(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	origCfg := config.Snapshot()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("") })
	t.Cleanup(func() { config.ReplaceForTest(origCfg) })

	store := mocks.NewMockStore(t)
	store.EXPECT().SetRootDir(mock.Anything).Return().Maybe()
	allowOpDefinitionUpserts(store)

	origStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	t.Cleanup(func() { database.SetGlobalStore(origStore) })

	srv := newTestServer(t, store)
	t.Cleanup(func() {
		if srv.fileIOPool != nil {
			srv.fileIOPool.Stop()
		}
	})
	return srv
}
