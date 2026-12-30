// file: internal/server/deluge_torrents_content_path_test.go
// guid: 66a3887a-0f0f-460c-9918-46bdeb28a08b

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// The torrent list names where each download is on this host, not only where
// Deluge (often in a container) sees it: that is the path an import needs.
func TestHandleDelugeListTorrents_NamesTheLocalContentPath(t *testing.T) {
	env := newLinkImportEnv(t)
	prev := deluge.ConfiguredPathMapperRowsForTest()
	deluge.SetPathMappingsForTest([]config.DelugePathMap{{From: "/container", To: "/srv/downloads"}})
	t.Cleanup(func() { deluge.SetPathMappingsForTest(prev) })
	env.useClient(t, newLinkFakeDeluge(t, "/container/done").srv.URL)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/deluge/torrents", nil)
	env.srv.handleDelugeListTorrents(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var body struct {
		Data struct {
			Torrents map[string]struct {
				Name        string `json:"name"`
				SavePath    string `json:"save_path"`
				ContentPath string `json:"content_path"`
			} `json:"torrents"`
			Count int `json:"count"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, 1, body.Data.Count)
	got := body.Data.Torrents[linkTestHash]
	require.Equal(t, "Example Book", got.Name)
	require.Equal(t, "/container/done", got.SavePath)
	require.Equal(t, "/srv/downloads/done/Example Book", got.ContentPath)
}
