// file: internal/deluge/unfinished_test.go
// version: 1.0.0
// guid: d4a7e0b3-9158-4c26-b3f9-e60a1c8d5927
// last-edited: 2026-12-02

package deluge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

func TestUnfinishedContentPaths_OnlyBelowHundredPercent(t *testing.T) {
	torrents := map[string]TorrentStatus{
		"a": {Name: "Batman Year One", SavePath: "/dl", Progress: 100},
		"b": {Name: "The Long Halloween", SavePath: "/dl", Progress: 99.9},
		"c": {Name: "Hush", SavePath: "/dl", Progress: 0},
		"d": {Name: "Knightfall", SavePath: "/dl/Bane", Progress: 42.5},
	}
	r := UnfinishedContentPaths(torrents)
	got, unplaceable := r.Paths, r.Unplaceable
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
	got := UnfinishedContentPaths(torrents).Paths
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
	r := UnfinishedContentPaths(torrents)
	got, unplaceable := r.Paths, r.Unplaceable
	if unplaceable != 2 {
		t.Fatalf("unplaceable = %d, want 2", unplaceable)
	}
	if len(got) != 1 || got[0] != filepath.Join("/dl", "Bane") {
		t.Fatalf("paths = %v", got)
	}
}

// A torrent name is text from the .torrent file. Anything that is not one safe
// path component must be refused and counted, so a hostile name can never make
// the skip set name a save folder, a library root or a parent directory. The
// reason is asserted per row: it is what tells the guards apart, so removing
// any one of them changes a row's reason (or lets it through).
func TestUnfinishedContentPaths_RefusesUnsafeNames(t *testing.T) {
	tests := []struct {
		name   string
		reason string
	}{
		{".", reasonDotName},
		{"..", reasonDotName},
		{"a/b", reasonSeparator},
		{"../x", reasonSeparator},
		{`..\x`, reasonSeparator},
		{`a\b`, reasonSeparator},
		{"/etc", reasonAbsoluteName},
		{"/", reasonAbsoluteName},
		{"", reasonEmptyName},
		{"Hush\x00Returns", reasonNULName},
		{"\x00", reasonNULName},
	}
	for _, tc := range tests {
		t.Run(tc.reason+"/"+strings.ReplaceAll(tc.name, "\x00", "NUL"), func(t *testing.T) {
			torrents := map[string]TorrentStatus{
				"hostile": {Name: tc.name, SavePath: "/dl", Progress: 10},
			}
			r := UnfinishedContentPaths(torrents)
			paths, unplaceable, sample := r.Paths, r.Unplaceable, r.UnplaceableSample
			if len(paths) != 0 {
				t.Fatalf("name %q produced content paths %v, want none", tc.name, paths)
			}
			if unplaceable != 1 {
				t.Fatalf("unplaceable = %d, want 1", unplaceable)
			}
			if len(sample) != 1 || sample[0].Reason != tc.reason || sample[0].Name != tc.name {
				t.Fatalf("sample = %+v, want reason %q", sample, tc.reason)
			}
			if got := unsafeTorrentName(tc.name); got != tc.reason {
				t.Fatalf("unsafeTorrentName(%q) = %q, want %q", tc.name, got, tc.reason)
			}
		})
	}
}

// Names that merely resemble the dangerous ones are ordinary components and
// stay: refusing them would drop a real torrent from the skip set. These rows
// kill a too-broad guard such as HasPrefix(name, "..").
func TestUnfinishedContentPaths_KeepsLegitimateNames(t *testing.T) {
	for _, name := range []string{
		"Batman Year One", "...", "..Extras", "a..b", ".hidden", "Batman: Hush (2002)",
		"Bruce Wayne \u2013 Origins", "Hush.m4b", " spaced ",
	} {
		torrents := map[string]TorrentStatus{"t": {Name: name, SavePath: "/dl", Progress: 10}}
		r := UnfinishedContentPaths(torrents)
		paths, unplaceable, sample := r.Paths, r.Unplaceable, r.UnplaceableSample
		want := filepath.Join("/dl", name)
		if unplaceable != 0 || len(sample) != 0 || len(paths) != 1 || paths[0] != want {
			t.Fatalf("name %q: paths=%v unplaceable=%d sample=%v, want [%s]", name, paths, unplaceable, sample, want)
		}
	}
}

// A refused name must not take a good torrent down with it, and the sample is
// bounded and sorted so the log line is small and stable.
func TestUnfinishedContentPaths_SampleIsBoundedAndSorted(t *testing.T) {
	torrents := map[string]TorrentStatus{"ok": {Name: "Hush", SavePath: "/dl", Progress: 1}}
	for i := 0; i < UnplaceableSampleSize+4; i++ {
		torrents[fmt.Sprintf("bad%d", i)] = TorrentStatus{Name: fmt.Sprintf("../x%d", i), SavePath: "/dl", Progress: 1}
	}
	r := UnfinishedContentPaths(torrents)
	paths, unplaceable, sample := r.Paths, r.Unplaceable, r.UnplaceableSample
	if len(paths) != 1 || paths[0] != filepath.Join("/dl", "Hush") {
		t.Fatalf("paths = %v", paths)
	}
	if unplaceable != UnplaceableSampleSize+4 {
		t.Fatalf("unplaceable = %d", unplaceable)
	}
	if len(sample) != UnplaceableSampleSize {
		t.Fatalf("sample has %d entries, want %d", len(sample), UnplaceableSampleSize)
	}
	if !sort.SliceIsSorted(sample, func(i, j int) bool { return sample[i].Name < sample[j].Name }) {
		t.Fatalf("sample not sorted: %+v", sample)
	}
}

// contentPath keeps the joined path strictly below the save path even if the
// name rules were relaxed: equal to it, or outside it, is refused.
func TestContentPath_RequiresStrictlyBelowSavePath(t *testing.T) {
	if p, r := contentPath("/dl", "Hush"); p != filepath.Join("/dl", "Hush") || r != "" {
		t.Fatalf("legit: %q %q", p, r)
	}
	if _, r := contentPath("", "Hush"); r != reasonNoSavePath {
		t.Fatalf("no save path: reason %q", r)
	}
	// The strictness itself, on the predicate contentPath relies on.
	for _, tc := range []struct{ save, joined string }{
		{"/dl", "/dl"}, {"/dl", "/"}, {"/dl", "/dl/.."}, {"/dl", "/other/Hush"}, {"/dl", "/dlx/Hush"},
	} {
		if pathutil.IsUnderRoot(tc.save, tc.joined) {
			t.Fatalf("IsUnderRoot(%q, %q) = true, want false", tc.save, tc.joined)
		}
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
	res, err := c.UnfinishedContentPaths(context.Background())
	paths, unplaceable := res.Paths, res.Unplaceable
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

// A torrent that is below 100% but not downloading (Paused, Error) keeps its
// files out of every scan until an operator deals with it, so it is reported
// separately. Downloading and queued torrents are not stuck.
func TestUnfinishedContentPaths_ReportsStuckTorrents(t *testing.T) {
	torrents := map[string]TorrentStatus{
		"p":  {Name: "Hush", SavePath: "/dl", State: "Paused", Progress: 40},
		"e":  {Name: "Knightfall", SavePath: "/dl", State: "error", Progress: 3},
		"d":  {Name: "Bane", SavePath: "/dl", State: "Downloading", Progress: 50},
		"q":  {Name: "Robin", SavePath: "/dl", State: "Queued", Progress: 0},
		"ok": {Name: "Done", SavePath: "/dl", State: "Paused", Progress: 100},
		// Paused but unplaceable: it has no content path to skip, so it belongs
		// to the unplaceable report, not the stuck one.
		"bad": {Name: "../Joker", SavePath: "/dl", State: "Paused", Progress: 10},
	}
	r := UnfinishedContentPaths(torrents)
	if r.StuckTotal != 2 || len(r.StuckSample) != 2 {
		t.Fatalf("stuck = %d %+v, want the Paused and Error ones only", r.StuckTotal, r.StuckSample)
	}
	if r.StuckSample[0].Name != "Hush" || r.StuckSample[1].Name != "Knightfall" {
		t.Fatalf("sample not sorted by name: %+v", r.StuckSample)
	}
	if r.Unplaceable != 1 {
		t.Fatalf("unplaceable = %d, want the unsafe name", r.Unplaceable)
	}
	// Stuck torrents are still skipped: reporting them does not release them.
	if len(r.Paths) != 4 {
		t.Fatalf("paths = %v, want all four unfinished torrents", r.Paths)
	}
}

// An unfinished torrent whose save_path Deluge reports in its container
// spelling must be skipped at the host path the scanner walks. Without the
// mapping the skip set names a folder no host file is under and the partial
// download is scanned as if it were finished.
func TestUnfinishedContentPaths_MapsSavePathThroughDelugePathMappings(t *testing.T) {
	torrents := map[string]TorrentStatus{
		"a": {Name: "Hush", SavePath: "/container/incomplete", Progress: 40},
		"b": {Name: "Knightfall", SavePath: "/srv/arkham/incomplete", Progress: 10}, // no row covers it
		"c": {Name: "Year One", SavePath: "/container/done", Progress: 100},         // finished: never listed
		"d": {Name: "Zero Hour", SavePath: "", Progress: 5},                         // no save path: still unplaceable
	}

	// Positive control: with no rows the paths are Deluge's own spelling.
	before := UnfinishedContentPaths(torrents)
	wantBefore := []string{
		filepath.Join("/container/incomplete", "Hush"),
		filepath.Join("/srv/arkham/incomplete", "Knightfall"),
	}
	if !reflect.DeepEqual(before.Paths, wantBefore) {
		t.Fatalf("control (no rows): Paths = %v, want %v", before.Paths, wantBefore)
	}

	setPathMappingsForTest(t, []config.DelugePathMap{{From: "/container", To: "/srv/batcave"}})
	got := UnfinishedContentPaths(torrents)
	want := []string{
		filepath.Join("/srv/arkham/incomplete", "Knightfall"),
		filepath.Join("/srv/batcave/incomplete", "Hush"),
	}
	if !reflect.DeepEqual(got.Paths, want) {
		t.Fatalf("mapped: Paths = %v, want %v", got.Paths, want)
	}
	if got.Unplaceable != 1 || got.UnplaceableSample[0].Reason != reasonNoSavePath {
		t.Fatalf("mapped: Unplaceable = %d %+v, want 1 (%q)", got.Unplaceable, got.UnplaceableSample, reasonNoSavePath)
	}
}
