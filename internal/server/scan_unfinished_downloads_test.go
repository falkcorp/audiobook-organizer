// file: internal/server/scan_unfinished_downloads_test.go
// version: 1.0.0
// guid: 4e91a7c3-0b58-4d26-a3f7-8c15d09e6b42
// last-edited: 2026-12-02

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// useDelugeAt points the app's Deluge settings at url for one test and drops the
// cached global client on the way out (GetClient caches it process-wide).
func useDelugeAt(t *testing.T, url string) {
	t.Helper()
	// Only the Deluge fields are saved and put back. Restoring a whole-config
	// snapshot taken here would also reinstate whatever a server fixture built
	// earlier in the test had set (its temp-dir database paths), leaking them
	// into every later test.
	prev := config.Snapshot()
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.DelugeWebURL = prev.DelugeWebURL
			c.DelugeWebPassword = prev.DelugeWebPassword
			c.DownloadClient.Torrent.Deluge.Host = prev.DownloadClient.Torrent.Deluge.Host
		})
		deluge.ResetGlobalClientForTest()
	})
	deluge.ResetGlobalClientForTest()
	config.SetForTest(func(c *config.Config) {
		c.DelugeWebURL = url
		c.DelugeWebPassword = "deluge"
		c.DownloadClient.Torrent.Deluge.Host = ""
	})
}

// No Deluge configured is a configuration, not a fault: the scan is told
// "nothing is unfinished" and runs as it always did.
func TestDelugeUnfinishedDownloads_NoClientConfiguredMeansNothingUnfinished(t *testing.T) {
	useDelugeAt(t, "")
	paths, err := delugeUnfinishedDownloads(context.Background(), logger.New("test"))
	require.NoError(t, err)
	require.Empty(t, paths)
}

func TestDelugeUnfinishedDownloads_ReturnsContentPathsOfUnfinishedTorrents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any = true
		if req.Method == "core.get_torrents_status" {
			result = map[string]map[string]any{
				"a": {"hash": "a", "name": "Batman Year One", "save_path": "/dl", "progress": 100.0},
				"b": {"hash": "b", "name": "Hush", "save_path": "/dl", "progress": 31.5},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": nil})
	}))
	defer srv.Close()
	useDelugeAt(t, srv.URL)

	paths, err := delugeUnfinishedDownloads(context.Background(), logger.New("test"))
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join("/dl", "Hush")}, paths,
		"only the unfinished torrent's own content path, never the shared save path")
}

// An unreachable Deluge is returned as an error: the scanner fails OPEN on it
// and logs that nothing is being skipped, rather than this layer hiding it.
func TestDelugeUnfinishedDownloads_UnreachableClientIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more
	useDelugeAt(t, url)

	_, err := delugeUnfinishedDownloads(context.Background(), logger.New("test"))
	require.Error(t, err)
}

// The wiring: a Server installs the lookup the scanner uses, so a walk made
// after NewServer skips the folder of a torrent Deluge reports as unfinished
// and still reads the finished one beside it. Without the install call in
// NewServer the scanner has no source and fails open to "read everything", which
// every other test in this file would still pass.
func TestNewServerInstallsTheUnfinishedDownloadsLookupForScans(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	unfinished := filepath.Join(base, "Hush")
	finished := filepath.Join(base, "Batman Year One")
	for _, d := range []string{unfinished, finished} {
		require.NoError(t, os.MkdirAll(d, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(d, "01.mp3"), []byte("audio"), 0o644))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any = true
		if req.Method == "core.get_torrents_status" {
			result = map[string]map[string]any{
				"a": {"hash": "a", "name": "Batman Year One", "save_path": base, "progress": 100.0},
				"b": {"hash": "b", "name": "Hush", "save_path": base, "progress": 7.0},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": nil})
	}))
	defer srv.Close()

	scanner.SetUnfinishedDownloadsSource(nil)
	t.Cleanup(func() { scanner.SetUnfinishedDownloadsSource(nil) })
	_, cleanup := setupTestServer(t)
	defer cleanup()
	useDelugeAt(t, srv.URL)
	prevExts := config.Snapshot().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = prevExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })

	books, err := scanner.ScanDirectoryParallel(context.Background(), base, 2, logger.New("test"))
	require.NoError(t, err)
	var paths []string
	for _, b := range books {
		paths = append(paths, b.FilePath)
		paths = append(paths, b.SegmentFiles...)
	}
	for _, p := range paths {
		require.NotContains(t, p, "Hush", "the unfinished torrent's files were scanned: %v", paths)
	}
	found := false
	for _, p := range paths {
		if strings.Contains(p, "Batman Year One") {
			found = true
		}
	}
	require.True(t, found, "the finished torrent beside it must still be scanned: %v", paths)
}

// A torrent whose name is `.`, `..`, a path or an absolute path must not turn
// into a skip entry for the save folder, its parent or anywhere else: through
// the wiring a scan of the save folder still reads every finished torrent in it.
func TestDelugeUnfinishedDownloads_HostileTorrentNamesCannotSuppressAScan(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	finished := filepath.Join(base, "Batman Year One")
	require.NoError(t, os.MkdirAll(finished, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(finished, "01.mp3"), []byte("audio"), 0o644))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any = true
		if req.Method == "core.get_torrents_status" {
			result = map[string]map[string]any{
				"dot":      {"hash": "dot", "name": ".", "save_path": base, "progress": 1.0},
				"dotdot":   {"hash": "dotdot", "name": "..", "save_path": base, "progress": 1.0},
				"nested":   {"hash": "nested", "name": "a/b", "save_path": base, "progress": 1.0},
				"escape":   {"hash": "escape", "name": `..\x`, "save_path": base, "progress": 1.0},
				"absolute": {"hash": "absolute", "name": base, "save_path": base, "progress": 1.0},
				"good":     {"hash": "good", "name": "Hush", "save_path": base, "progress": 1.0},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": nil})
	}))
	defer srv.Close()
	useDelugeAt(t, srv.URL)

	paths, err := delugeUnfinishedDownloads(context.Background(), logger.New("test"))
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(base, "Hush")}, paths, "only the one well-formed name becomes a skip entry")

	scanner.SetUnfinishedDownloadsSource(delugeUnfinishedDownloads)
	t.Cleanup(func() { scanner.SetUnfinishedDownloadsSource(nil) })
	prevExts := config.Snapshot().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = prevExts }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
	books, err := scanner.ScanDirectoryParallel(context.Background(), base, 2, logger.New("test"))
	require.NoError(t, err)
	found := false
	for _, b := range books {
		if strings.Contains(b.FilePath, "Batman Year One") {
			found = true
		}
	}
	require.True(t, found, "the save folder must still be scanned")
}

// runLogRecorder keeps the Info and Warn lines the lookup writes, to show they
// go to the logger it was handed (the scan run's own) and nowhere else.
type runLogRecorder struct {
	logger.Logger
	infos, warns []string
}

func (l *runLogRecorder) Info(format string, args ...any) {
	l.infos = append(l.infos, fmt.Sprintf(format, args...))
}
func (l *runLogRecorder) Warn(format string, args ...any) {
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}

// Refused and stuck torrents are reported on the run's log, with the hostile
// name sanitized: the count at Warn, the sample at Info; a Paused or Error
// torrent at Warn with its state. Paused and Error torrents are still skipped.
func TestDelugeUnfinishedDownloads_ReportsRefusedAndStuckTorrentsOnTheRunLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any = true
		if req.Method == "core.get_torrents_status" {
			result = map[string]map[string]any{
				"bad":    {"hash": "bad", "name": "../Joker\nforged log line", "save_path": "/dl", "state": "Downloading", "progress": 5.0},
				"paused": {"hash": "paused", "name": "Hush", "save_path": "/dl", "state": "Paused", "progress": 40.0},
				"active": {"hash": "active", "name": "Knightfall", "save_path": "/dl", "state": "Downloading", "progress": 50.0},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": req.ID, "result": result, "error": nil})
	}))
	defer srv.Close()
	useDelugeAt(t, srv.URL)

	rec := &runLogRecorder{Logger: logger.New("test")}
	paths, err := delugeUnfinishedDownloads(context.Background(), rec)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join("/dl", "Hush"), filepath.Join("/dl", "Knightfall")}, paths,
		"a Paused torrent is still skipped; only the unsafe name is refused")

	all := strings.Join(append(append([]string{}, rec.warns...), rec.infos...), "\n")
	require.NotContains(t, all, "\nforged log line", "a newline in a torrent name must not start a log line")
	require.Len(t, rec.warns, 2, "%v", rec.warns)
	require.Contains(t, strings.Join(rec.warns, "\n"), "1 unfinished torrent(s) cannot be placed on disk")
	require.Contains(t, strings.Join(rec.warns, "\n"), "Paused or in Error")
	require.Contains(t, strings.Join(rec.warns, "\n"), `"Hush" (Paused, 40%)`)
	require.Len(t, rec.infos, 1, "%v", rec.infos)
	require.Contains(t, rec.infos[0], "refused torrents")
}
