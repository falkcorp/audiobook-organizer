// file: internal/deluge/unfinished_test.go
// version: 1.0.0
// guid: d4a7e0b3-9158-4c26-b3f9-e60a1c8d5927
// last-edited: 2026-12-02

package deluge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnfinishedContentPaths_OnlyBelowHundredPercent(t *testing.T) {
	torrents := map[string]TorrentStatus{
		"a": {Name: "Batman Year One", SavePath: "/dl", Progress: 100},
		"b": {Name: "The Long Halloween", SavePath: "/dl", Progress: 99.9},
		"c": {Name: "Hush", SavePath: "/dl", Progress: 0},
		"d": {Name: "Knightfall", SavePath: "/dl/Bane", Progress: 42.5},
	}
	got, unplaceable := UnfinishedContentPaths(torrents)
	// Sorted, so a scan's log and its sample are stable run to run.
	want := []string{
		filepath.Join("/dl/Bane", "Knightfall"),
		filepath.Join("/dl", "Hush"),
		filepath.Join("/dl", "The Long Halloween"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths = %v, want %v", got, want)
	}
	if unplaceable != 0 {
		t.Fatalf("unplaceable = %d, want 0", unplaceable)
	}
}

// A torrent's save_path is usually a folder shared with every other torrent. The
// answer must be the torrent's own content path, never the shared folder, or a
// finished torrent saved beside an unfinished one would be skipped too.
func TestUnfinishedContentPaths_NeverReturnsTheSharedSavePath(t *testing.T) {
	torrents := map[string]TorrentStatus{
		"done":    {Name: "Batman Year One", SavePath: "/dl", Progress: 100},
		"partial": {Name: "Hush", SavePath: "/dl", Progress: 12},
	}
	got, _ := UnfinishedContentPaths(torrents)
	for _, p := range got {
		if p == "/dl" {
			t.Fatalf("returned the shared save_path %q", p)
		}
	}
	if len(got) != 1 || got[0] != filepath.Join("/dl", "Hush") {
		t.Fatalf("paths = %v", got)
	}
}

// With no name or no save_path the content path would collapse to the shared
// folder (or "."), so the torrent is counted as unplaceable instead.
func TestUnfinishedContentPaths_UnplaceableTorrentsAreCountedNotGuessed(t *testing.T) {
	torrents := map[string]TorrentStatus{
		"noname": {Name: "", SavePath: "/dl", Progress: 10},
		"nopath": {Name: "Hush", SavePath: "", Progress: 10},
		"fine":   {Name: "Bane", SavePath: "/dl", Progress: 10},
	}
	got, unplaceable := UnfinishedContentPaths(torrents)
	if unplaceable != 2 {
		t.Fatalf("unplaceable = %d, want 2", unplaceable)
	}
	if len(got) != 1 || got[0] != filepath.Join("/dl", "Bane") {
		t.Fatalf("paths = %v", got)
	}
}

func newTorrentServer(t *testing.T, calls *atomic.Int32, torrents map[string]TorrentStatus) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "auth.login":
			_ = json.NewEncoder(w).Encode(rpcResponse{ID: req.ID, Result: json.RawMessage(`true`)})
		case "core.get_torrents_status":
			calls.Add(1)
			data, _ := json.Marshal(torrents)
			_ = json.NewEncoder(w).Encode(rpcResponse{ID: req.ID, Result: data})
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "deluge")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientUnfinishedContentPaths_OneListCall(t *testing.T) {
	var calls atomic.Int32
	c := newTorrentServer(t, &calls, map[string]TorrentStatus{
		"a": {Name: "Hush", SavePath: "/dl", Progress: 50},
		"b": {Name: "Bane", SavePath: "/dl", Progress: 100},
	})
	paths, unplaceable, err := c.UnfinishedContentPaths(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("torrent list fetched %d times, want exactly 1", calls.Load())
	}
	if unplaceable != 0 || len(paths) != 1 || paths[0] != filepath.Join("/dl", "Hush") {
		t.Fatalf("paths=%v unplaceable=%d", paths, unplaceable)
	}
}

// The scan bounds its one torrent-list round trip with a context; a Deluge that
// does not answer must surface as an error instead of hanging for the client's
// own multi-minute transport timeout.
func TestListTorrentsContext_HonoursCancellation(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "auth.login" {
			// Login answers at once, so the call is stuck in the LIST request
			// itself, not in the login.
			_ = json.NewEncoder(w).Encode(rpcResponse{ID: req.ID, Result: json.RawMessage(`true`)})
			return
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)

	c, err := New(srv.URL, "deluge")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, lerr := c.ListTorrentsContext(ctx)
		done <- lerr
	}()
	select {
	case lerr := <-done:
		if lerr == nil {
			t.Fatal("expected an error from a cancelled list call")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ListTorrentsContext ignored its context")
	}
}
