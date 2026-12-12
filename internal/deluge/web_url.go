// file: internal/deluge/web_url.go
// guid: 1d6f3c0a-58e2-4f7b-b1a4-9e2d7c5a3b86

package deluge

import "sync"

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
