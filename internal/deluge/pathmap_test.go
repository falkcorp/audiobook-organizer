// file: internal/deluge/pathmap_test.go
// version: 1.0.0
// guid: 0b7e3c94-2a6f-4d18-9c51-8e4d2f6a7b13
// last-edited: 2026-12-01

package deluge

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

func TestPathMapper_ToLocal(t *testing.T) {
	m := NewPathMapper([]config.DelugePathMap{
		{From: "/container", To: "/srv/batcave"},
		{From: "/container/downloads/incomplete", To: "/srv/arkham/incomplete"}, // longer From wins
		{From: "relative/from", To: "/srv/ignored"},                             // dropped: not absolute
		{From: "/gotham", To: "relative/to"},                                    // dropped: not absolute
	})
	cases := []struct {
		name, in, want string
		ok             bool
	}{
		{"exact prefix", "/container", "/srv/batcave", true},
		{"under prefix", "/container/downloads/gotham/Hush.m4b", "/srv/batcave/downloads/gotham/Hush.m4b", true},
		{"longest prefix wins", "/container/downloads/incomplete/Year One", "/srv/arkham/incomplete/Year One", true},
		{"trailing slash", "/container/downloads/", "/srv/batcave/downloads", true},
		{"segment boundary only", "/containerized/Hush.m4b", "/containerized/Hush.m4b", false},
		{"unmapped passes through", "/srv/other/Hush.m4b", "/srv/other/Hush.m4b", false},
		{"traversal never mapped", "/container/../etc/passwd", "/container/../etc/passwd", false},
		{"relative never mapped", "data/Hush.m4b", "data/Hush.m4b", false},
		{"empty", "", "", false},
		{"dropped relative row", "/gotham/Hush.m4b", "/gotham/Hush.m4b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := m.ToLocal(tc.in)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("ToLocal(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestPathMapper_RootFrom(t *testing.T) {
	m := NewPathMapper([]config.DelugePathMap{{From: "/", To: "/srv/batcave"}})
	if got, ok := m.ToLocal("/downloads/Hush.m4b"); !ok || got != "/srv/batcave/downloads/Hush.m4b" {
		t.Fatalf("root From: got (%q, %v)", got, ok)
	}
}

func TestPathMapper_NoRowsIsIdentity(t *testing.T) {
	if got, ok := NewPathMapper(nil).ToLocal("/container/Hush.m4b"); ok || got != "/container/Hush.m4b" {
		t.Fatalf("no rows: got (%q, %v)", got, ok)
	}
}

// setPathMappingsForTest installs deluge_path_mappings for one test.
func setPathMappingsForTest(t *testing.T, rows []config.DelugePathMap) {
	t.Helper()
	prev := config.Get().DelugePathMappings
	config.SetForTest(func(c *config.Config) { c.DelugePathMappings = rows })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.DelugePathMappings = prev }) })
}

func TestTorrentDetailAbsPath_Mapped(t *testing.T) {
	setPathMappingsForTest(t, []config.DelugePathMap{{From: "/container", To: "/srv/batcave"}})
	d := TorrentDetail{TorrentStatus: TorrentStatus{SavePath: "/container/incomplete", Name: "The Long Halloween"}}
	if got := d.AbsPath(TorrentFile{Path: "The Long Halloween/01.mp3"}); got != "/srv/batcave/incomplete/The Long Halloween/01.mp3" {
		t.Fatalf("AbsPath = %q", got)
	}
	if got := d.LocalContentPath(); got != "/srv/batcave/incomplete/The Long Halloween" {
		t.Fatalf("LocalContentPath = %q", got)
	}
}

// A torrent whose save path is reported only in Deluge's container spelling
// must protect the host folder it maps to. Before the mapping, the host file
// below was protected only if another torrent reported the host spelling.
func TestProtectedPathCache_ProtectsMappedSavePath(t *testing.T) {
	lf := func() (map[string]TorrentStatus, error) {
		return map[string]TorrentStatus{"aa": {SavePath: "/container/incomplete", Name: "Hush"}}, nil
	}
	hostFile := "/srv/batcave/incomplete/Hush/Hush.m4b"

	// Positive control: without a mapping the host file is not protected.
	if newTestCache(lf, nil).IsProtected(hostFile) {
		t.Fatalf("control: %s protected without a mapping", hostFile)
	}

	setPathMappingsForTest(t, []config.DelugePathMap{{From: "/container", To: "/srv/batcave"}})
	cache := newTestCache(lf, nil)
	if !cache.IsProtected(hostFile) {
		t.Fatalf("%s must be protected through the mapping", hostFile)
	}
	// The spelled form stays protected too: a mapping never protects less.
	if !cache.IsProtected("/container/incomplete/Hush/Hush.m4b") {
		t.Fatal("the Deluge-spelled save path must stay protected")
	}
	if got := cache.ProtectedBy(hostFile); got != ProtectedByDeluge {
		t.Fatalf("ProtectedBy = %q, want %q", got, ProtectedByDeluge)
	}
}
