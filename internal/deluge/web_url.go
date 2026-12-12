// file: internal/deluge/web_url.go
// guid: 1d6f3c0a-58e2-4f7b-b1a4-9e2d7c5a3b86

package deluge

import (
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// deluge_web_url and download_client.torrent.deluge.{host,port} left
// config.Config at the F7-09 flip: they are the download/deluge integration
// instance's url. Books installs a reader over the integrations Registry
// (internal/books/classi_sources.go); with none installed Deluge is not
// configured and GetClient answers nil.
//
// TODO(F7-09 stage 4): the Deluge callers move onto core's download pool
// (Deps.Downloads, the core deluge adapter) and this reader goes.
var (
	webURLMu sync.RWMutex
	webURLFn func() string
)

// InstallWebURL sets the Deluge Web UI URL reader and returns a func that puts
// the previous one back.
func InstallWebURL(fn func() string) (restore func()) {
	webURLMu.Lock()
	prev := webURLFn
	webURLFn = fn
	webURLMu.Unlock()
	return func() {
		webURLMu.Lock()
		webURLFn = prev
		webURLMu.Unlock()
	}
}

// WebURL is the configured Deluge Web UI URL, "" when Deluge is not
// configured.
func WebURL() string {
	webURLMu.RLock()
	fn := webURLFn
	webURLMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn()
}

// SetWebURLForTest installs url as the Deluge Web UI URL with no cleanup.
// Test binaries only.
func SetWebURLForTest(url string) {
	if !testing.Testing() {
		panic("deluge.SetWebURLForTest called outside a test binary")
	}
	libroot.TakeBaselineForTest("deluge.web_url", InstallWebURL(func() string { return url }))
}

// SetPathMappingsForTest installs rows as the Deluge path mappings
// (core.library.mappings, Source download:deluge) with no cleanup; the other
// sources' mappings answer nil. Test binaries only.
func SetPathMappingsForTest(rows []config.DelugePathMap) {
	if !testing.Testing() {
		panic("deluge.SetPathMappingsForTest called outside a test binary")
	}
	maps := make([]libroot.PathMap, 0, len(rows))
	for _, r := range rows {
		maps = append(maps, libroot.PathMap{From: r.From, To: r.To})
	}
	libroot.TakeBaselineForTest("libroot.mappings", libroot.InstallMappings(func(src string) []libroot.PathMap {
		if src == libroot.SourceDeluge {
			return maps
		}
		return nil
	}))
}

// ConfiguredPathMapperRowsForTest is the Deluge path mappings as rows, for a
// test that saves and restores them. Test binaries only.
func ConfiguredPathMapperRowsForTest() []config.DelugePathMap {
	if !testing.Testing() {
		panic("deluge.ConfiguredPathMapperRowsForTest called outside a test binary")
	}
	var rows []config.DelugePathMap
	for _, m := range libroot.Mappings(libroot.SourceDeluge) {
		rows = append(rows, config.DelugePathMap{From: m.From, To: m.To})
	}
	return rows
}
