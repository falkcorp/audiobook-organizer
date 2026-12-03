// file: internal/server/deluge_stranded_test.go
// version: 1.0.0
// guid: 3c8a1f72-6e4b-4d09-b5a3-9f2e7c1d8b64
// last-edited: 2026-12-01

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
)

// Stranded downloads: torrents Deluge finished (or lost the metadata of) whose
// content is in no book. The fixtures model the two shapes seen in the field:
// a save path spelled in Deluge's container namespace, and a torrent with no
// size and no file list.

// strandedTorrent is one torrent the fake Deluge serves.
type strandedTorrent struct {
	hash, name, savePath, state string
	progress                    float64
	totalSize                   int64
	timeAdded                   float64  // Unix seconds; 0 = not reported
	files                       []string // relative to savePath; nil = metadata lost
}

// newStrandedFakeDeluge serves torrents (all labeled "audiobooks") for
// core.get_torrents_status and core.get_torrent_status. Any other method,
// move_storage and remove_torrent included, fails the test.
func newStrandedFakeDeluge(t *testing.T, torrents ...strandedTorrent) *httptest.Server {
	t.Helper()
	byHash := map[string]strandedTorrent{}
	for _, tr := range torrents {
		byHash[tr.hash] = tr
	}
	status := func(tr strandedTorrent) map[string]any {
		files := make([]map[string]any, 0, len(tr.files))
		for i, p := range tr.files {
			files = append(files, map[string]any{"index": i, "path": p, "size": 9})
		}
		return map[string]any{
			"hash": tr.hash, "name": tr.name, "save_path": tr.savePath, "state": tr.state,
			"progress": tr.progress, "label": "audiobooks", "total_size": tr.totalSize, "files": files,
			"time_added": tr.timeAdded,
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			ID     int64  `json:"id"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result})
		}
		switch req.Method {
		case "auth.login":
			reply(true)
		case "core.get_torrents_status":
			all := map[string]any{}
			for h, tr := range byHash {
				all[h] = status(tr)
			}
			reply(all)
		case "core.get_torrent_status":
			id, _ := req.Params[0].(string)
			tr, ok := byHash[id]
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID,
					"error": map[string]any{"code": 4, "message": "InvalidTorrentError: torrent_id not in session."}})
				return
			}
			reply(status(tr))
		default:
			t.Errorf("stranded discovery must never call %s", req.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// mapDelugeForTest maps Deluge's container prefix to dir for one test.
func mapDelugeForTest(t *testing.T, from, dir string) {
	t.Helper()
	prev := config.Get().DelugePathMappings
	config.SetForTest(func(c *config.Config) { c.DelugePathMappings = []config.DelugePathMap{{From: from, To: dir}} })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.DelugePathMappings = prev }) })
}

const (
	hushHash    = "1111111111111111111111111111111111111111"
	yearOneHash = "2222222222222222222222222222222222222222"
	killingHash = "3333333333333333333333333333333333333333"
	arkhamHash  = "4444444444444444444444444444444444444444"
)

// A metadata-lost single-file torrent (no files, no size) whose content path,
// mapped to this host, IS the imported file: the import links it.
func TestDiscoverImport_MetadataLost_LinksByContentPath(t *testing.T) {
	env := newLinkImportEnv(t)
	mapDelugeForTest(t, "/container/incomplete", env.dlDir)
	srv := newStrandedFakeDeluge(t, strandedTorrent{
		hash: linkTestHash, name: "Example Book.m4b", savePath: "/container/incomplete", state: "Downloading", progress: 100,
	})
	env.useClient(t, srv.URL)

	w := env.post(t, map[string]string{"content_path": env.content, "torrent_hash": linkTestHash})
	require.Equal(t, http.StatusCreated, w.Code, "body: %s", w.Body.String())
	resp := decodeLinkResp(t, w)
	assert.True(t, resp.TorrentLinked, "a metadata-lost torrent must link by its content path")
	ver, err := env.store.GetBookVersionByTorrentHash(linkTestHash)
	require.NoError(t, err)
	require.NotNil(t, ver)
	assert.Equal(t, resp.Book.ID, ver.BookID)
}

// The fallback is the torrent's own content path and nothing wider.
func TestDiscoverImport_MetadataLost_RefusesOtherPaths(t *testing.T) {
	cases := map[string]strandedTorrent{
		// Same folder, different name: another torrent's content.
		"other name": {name: "Batman Year One.m4b", savePath: "/container/incomplete"},
		// A name of "." would make the whole shared save folder its content.
		"dot name": {name: ".", savePath: "/container/incomplete"},
		// Unmapped container path: nothing on this host is its content.
		"unmapped save path": {name: "Example Book.m4b", savePath: "/elsewhere"},
		// The fallback is for an EMPTY file list only: a torrent that still
		// has its metadata must match a listed file.
		"has a file list": {name: "Example Book.m4b", savePath: "/container/incomplete", files: []string{"Other.m4b"}, totalSize: 9},
	}
	for name, tr := range cases {
		t.Run(name, func(t *testing.T) {
			env := newLinkImportEnv(t)
			mapDelugeForTest(t, "/container/incomplete", env.dlDir)
			tr.hash, tr.state, tr.progress = linkTestHash, "Downloading", 100
			env.useClient(t, newStrandedFakeDeluge(t, tr).URL)

			w := env.post(t, map[string]string{"content_path": env.content, "torrent_hash": linkTestHash})
			require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
			assert.Contains(t, w.Body.String(), "content_path is not a file of that torrent")
			assert.Zero(t, env.bookCount(t))
		})
	}
}

// A metadata-lost FOLDER torrent: the torrent's name is the folder, and a file
// inside it links; a file in a sibling folder that merely shares the name as a
// prefix does not.
func TestDiscoverImport_MetadataLost_FolderTorrent(t *testing.T) {
	cases := []struct {
		name       string
		rel        string // file under the save folder, as the import's content_path
		wantStatus int
	}{
		{"file in the torrent folder", "Batman Year One/Part 1.m4b", http.StatusCreated},
		{"file nested deeper in the torrent folder", "Batman Year One/Disc 2/Part 1.m4b", http.StatusCreated},
		{"file in a sibling folder sharing the name as a prefix", "Batman Year One Two/Part 1.m4b", http.StatusBadRequest},
		{"file beside the folder sharing the name as a prefix", "Batman Year One Part 1.m4b", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newLinkImportEnv(t)
			mapDelugeForTest(t, "/container/incomplete", env.dlDir)
			content := filepath.Join(env.dlDir, filepath.FromSlash(tc.rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(content), 0o755))
			require.NoError(t, os.WriteFile(content, []byte("audiodata"), 0o644))
			env.useClient(t, newStrandedFakeDeluge(t, strandedTorrent{
				hash: yearOneHash, name: "Batman Year One", savePath: "/container/incomplete",
				state: "Downloading", progress: 100, // metadata lost: no size, no files
			}).URL)

			w := env.post(t, map[string]string{"content_path": content, "torrent_hash": yearOneHash})
			require.Equal(t, tc.wantStatus, w.Code, "body: %s", w.Body.String())
			if tc.wantStatus == http.StatusCreated {
				assert.True(t, decodeLinkResp(t, w).TorrentLinked, "a file of a metadata-lost folder torrent must link")
				return
			}
			assert.Contains(t, w.Body.String(), "content_path is not a file of that torrent")
			assert.Zero(t, env.bookCount(t))
		})
	}
}

// underMetadataLessContent decides on strings alone: the content path must be
// the torrent's own path or lie under it as a whole path segment.
func TestUnderMetadataLessContent(t *testing.T) {
	dir := t.TempDir()
	mapDelugeForTest(t, "/container/incomplete", dir)
	status := func(name string) deluge.TorrentStatus {
		return deluge.TorrentStatus{Name: name, SavePath: "/container/incomplete"}
	}
	sep := string(filepath.Separator)
	cases := []struct {
		name string
		t    deluge.TorrentStatus
		want string
		ok   bool
	}{
		{"the content path itself", status("Hush"), filepath.Join(dir, "Hush"), true},
		{"a file under the folder", status("Hush"), filepath.Join(dir, "Hush", "Part 1.m4b"), true},
		{"a file deeper under the folder", status("Hush"), filepath.Join(dir, "Hush", "Disc 2", "Part 1.m4b"), true},
		// The prefix check must end at a path separator: "Hush Two" and
		// "Hush.m4b" begin with "Hush" but are other torrents' content.
		{"a sibling folder sharing the name as a prefix", status("Hush"), filepath.Join(dir, "Hush Two", "Part 1.m4b"), false},
		{"the sibling folder itself", status("Hush"), filepath.Join(dir, "Hush Two"), false},
		{"a sibling file sharing the name as a prefix", status("Hush"), filepath.Join(dir, "Hush.m4b"), false},
		{"the save folder", status("Hush"), dir, false},
		{"a sibling whose name only extends the torrent name", status("Hush"), dir + sep + "Hushed", false},
		// A name carrying a separator is never trusted, even when the joined
		// path would contain want.
		{"a name containing a slash", status("Hush/Two"), filepath.Join(dir, "Hush", "Two", "Part 1.m4b"), false},
		{"a name containing a slash, content path itself", status("Hush/Two"), filepath.Join(dir, "Hush", "Two"), false},
		{"a name climbing out with dot-dot", status("../Hush"), filepath.Join(filepath.Dir(dir), "Hush", "Part 1.m4b"), false},
		{"a name containing a backslash", status(`Hush\Two`), filepath.Join(dir, `Hush\Two`), false},
		{"an empty name", status(""), filepath.Join(dir, "Part 1.m4b"), false},
		{"a dot name", status("."), filepath.Join(dir, "Part 1.m4b"), false},
		{"a dot-dot name", status(".."), filepath.Join(filepath.Dir(dir), "Part 1.m4b"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.ok, underMetadataLessContent(tc.t, tc.want))
		})
	}
}

// A magnet Deluge was given moments ago reports no size until the swarm supplies
// the metadata. It is still downloading, not stranded, and above all not blamed
// on a missing path mapping; the same torrent added long ago is metadata-lost.
func TestDiscover_FreshMagnetIsNotStranded(t *testing.T) {
	env := newLinkImportEnv(t)
	mapDelugeForTest(t, "/container/incomplete", env.dlDir)
	require.NoError(t, os.MkdirAll(filepath.Join(env.dlDir, "Batman Year One"), 0o755))
	now := float64(time.Now().Unix())
	day := float64(24 * 60 * 60)
	env.useClient(t, newStrandedFakeDeluge(t,
		// Fresh and unmapped: its content cannot exist yet, whatever the mapping.
		strandedTorrent{hash: killingHash, name: "The Killing Joke.m4b", savePath: "/container/only", state: "Downloading",
			timeAdded: now - 60},
		// Old, no size, content on disk: metadata lost.
		strandedTorrent{hash: yearOneHash, name: "Batman Year One", savePath: "/container/incomplete", state: "Downloading",
			progress: 100, timeAdded: now - 90*day},
		// Old, no size, unmapped: a real mapping problem, still reported as one.
		strandedTorrent{hash: hushHash, name: "Hush.m4b", savePath: "/container/only", state: "Downloading",
			timeAdded: now - 90*day},
		// No add time reported: not exempted on no evidence.
		strandedTorrent{hash: arkhamHash, name: "Arkham Asylum.m4b", savePath: "/container/only", state: "Downloading"},
	).URL)

	code, all := getDiscover(t, env, "?label=audiobooks")
	require.Equal(t, http.StatusOK, code)
	byHash := map[string]deluge.DiscoveredTorrent{}
	for _, d := range all.Candidates {
		byHash[d.Hash] = d
	}
	require.Len(t, byHash, 4)
	assert.Equal(t, deluge.DiscoveryStatusDownloading, byHash[killingHash].Status)
	assert.NotContains(t, byHash[killingHash].Reason, "deluge_path_mappings")
	assert.Contains(t, byHash[killingHash].Reason, "metadata")
	assert.Equal(t, deluge.DiscoveryStatusMetadataLost, byHash[yearOneHash].Status)
	assert.Equal(t, deluge.DiscoveryStatusNotOnDisk, byHash[hushHash].Status)
	assert.Contains(t, byHash[hushHash].Reason, "deluge_path_mappings")
	assert.Equal(t, deluge.DiscoveryStatusNotOnDisk, byHash[arkhamHash].Status)

	code, stranded := getDiscover(t, env, "?label=audiobooks&stranded=true")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, 3, stranded.Count)
	for _, d := range stranded.Candidates {
		assert.NotEqual(t, killingHash, d.Hash, "a fresh magnet is not stranded")
	}
}

// A torrent with its metadata but a container-spelled save path links through
// the mapping, and is refused without it.
func TestDiscoverImport_ContainerSavePath_LinksOnlyWhenMapped(t *testing.T) {
	for _, mapped := range []bool{true, false} {
		t.Run(map[bool]string{true: "mapped", false: "unmapped"}[mapped], func(t *testing.T) {
			env := newLinkImportEnv(t)
			if mapped {
				mapDelugeForTest(t, "/container/incomplete", env.dlDir)
			}
			env.useClient(t, newStrandedFakeDeluge(t, strandedTorrent{
				hash: linkTestHash, name: "Example Book.m4b", savePath: "/container/incomplete", state: "Seeding",
				progress: 100, totalSize: 9, files: []string{"Example Book.m4b"},
			}).URL)

			w := env.post(t, map[string]string{"content_path": env.content, "torrent_hash": linkTestHash})
			if mapped {
				require.Equal(t, http.StatusCreated, w.Code, "body: %s", w.Body.String())
				assert.True(t, decodeLinkResp(t, w).TorrentLinked)
				return
			}
			require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
		})
	}
}

// discoverResp is GET /deluge/discover's payload.
type discoverResp struct {
	Candidates []deluge.DiscoveredTorrent `json:"candidates"`
	Count      int                        `json:"count"`
}

func getDiscover(t *testing.T, env *linkImportEnv, query string) (int, discoverResp) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodGet, "/api/v1/deluge/discover"+query, nil)
	env.srv.handleDelugeDiscover(c)
	var out struct {
		Data discoverResp `json:"data"`
	}
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), "body: %s", w.Body.String())
	}
	return w.Code, out.Data
}

// The stranded preview classifies each candidate from this host's disk and
// filters out the ones still downloading. It never writes: the fake fails the
// test on any method but the two status reads.
func TestDiscover_StrandedPreview(t *testing.T) {
	env := newLinkImportEnv(t)
	mapDelugeForTest(t, "/container/incomplete", env.dlDir)
	require.NoError(t, os.WriteFile(filepath.Join(env.dlDir, "Hush.m4b"), []byte("hush"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(env.dlDir, "Batman Year One"), 0o755))
	env.useClient(t, newStrandedFakeDeluge(t,
		strandedTorrent{hash: hushHash, name: "Hush.m4b", savePath: "/container/incomplete", state: "Queued",
			progress: 100, totalSize: 4, files: []string{"Hush.m4b"}},
		strandedTorrent{hash: yearOneHash, name: "Batman Year One", savePath: "/container/incomplete", state: "Downloading",
			progress: 100}, // metadata lost
		strandedTorrent{hash: killingHash, name: "The Killing Joke.m4b", savePath: "/container/only", state: "Downloading",
			progress: 100}, // unmapped: not on this host
		strandedTorrent{hash: arkhamHash, name: "Arkham Asylum.m4b", savePath: "/container/incomplete", state: "Downloading",
			progress: 40, totalSize: 9, files: []string{"Arkham Asylum.m4b"}},
	).URL)

	code, all := getDiscover(t, env, "?label=audiobooks")
	require.Equal(t, http.StatusOK, code)
	byHash := map[string]deluge.DiscoveredTorrent{}
	for _, d := range all.Candidates {
		byHash[d.Hash] = d
	}
	require.Len(t, byHash, 4, "every untracked labeled torrent is a candidate")
	assert.Equal(t, deluge.DiscoveryStatusFinished, byHash[hushHash].Status)
	assert.Equal(t, filepath.Join(env.dlDir, "Hush.m4b"), byHash[hushHash].ContentPath, "content_path is the host path")
	assert.Equal(t, "/container/incomplete/Hush.m4b", byHash[hushHash].RemoteContentPath)
	assert.Equal(t, deluge.DiscoveryStatusMetadataLost, byHash[yearOneHash].Status)
	assert.Equal(t, deluge.DiscoveryStatusNotOnDisk, byHash[killingHash].Status)
	assert.Contains(t, byHash[killingHash].Reason, "deluge_path_mappings")
	assert.Equal(t, deluge.DiscoveryStatusDownloading, byHash[arkhamHash].Status)

	code, stranded := getDiscover(t, env, "?label=audiobooks&stranded=true")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, 3, stranded.Count)
	for _, d := range stranded.Candidates {
		assert.NotEqual(t, arkhamHash, d.Hash, "a torrent still downloading is not stranded")
	}

	code, _ = getDiscover(t, env, "?stranded=maybe")
	assert.Equal(t, http.StatusBadRequest, code)
}

// A book already holding the host path of a container-spelled torrent is
// tracked by tier 2 once the path is mapped; without the mapping it was
// re-offered as unimported forever.
func TestDiscover_MappedPathIsTracked(t *testing.T) {
	env := newLinkImportEnv(t)
	srv := newStrandedFakeDeluge(t, strandedTorrent{
		hash: linkTestHash, name: "Example Book.m4b", savePath: "/container/incomplete", state: "Seeding",
		progress: 100, totalSize: 9, files: []string{"Example Book.m4b"},
	})
	env.useClient(t, srv.URL)
	// Import without a hash, so tier 1 cannot match: only the path can.
	w := env.post(t, map[string]string{"content_path": env.content})
	require.Equal(t, http.StatusCreated, w.Code, "body: %s", w.Body.String())

	// Positive control: unmapped, the container spelling matches no book.
	_, before := getDiscover(t, env, "?label=audiobooks")
	require.Equal(t, 1, before.Count)

	mapDelugeForTest(t, "/container/incomplete", env.dlDir)
	_, after := getDiscover(t, env, "?label=audiobooks")
	assert.Zero(t, after.Count, "the mapped content path is a book's file: tracked")
}
