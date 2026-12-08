// file: internal/plugins/metafetch/plugin.go
// version: 1.5.4
// guid: 9c4d1f0a-2b7e-4c61-8a3d-5e9f0b1c2d34
// last-edited: 2026-12-06

// Package metafetch is the plugin for metadata-fetch maintenance/analysis
// tasks: calibrate-scoring, asin-backfill and pcache-sweep, run as native
// books kinds (kinds.go). Its v2 op shells went at the tasks flip (F5-18 step
// 4b); the plugin keeps the metafetch service and store the ASIN backfill
// queue needs (register.go).
package metafetch

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// Plugin is the metafetch plugin's live state: the metafetch.Service, whose
// ASIN backfill queue it wires, and the store whose no-match markers that
// queue clears.
type Plugin struct {
	store pluginStore
	mfs   *metafetch.Service
}

// New constructs a metafetch Plugin. Either dependency may be nil (e.g. the
// metafetch service failed to build); the ops return a descriptive error at
// run time rather than panicking.
func New(store pluginStore, mfs *metafetch.Service) *Plugin {
	return &Plugin{store: store, mfs: mfs}
}

// pluginStore is what this plugin reads, measured with an empty-interface
// compiler probe under -gcflags=-e: two methods, no forwarding constraints. It
// was pluginStore -- 398 methods -- until 2026-08-19.
type pluginStore interface {
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetMetadataFieldStates(bookID string) ([]database.MetadataFieldState, error)
	// GetBookFiles feeds the calibration replay's book runtime
	// (database.LoadBookRuntime), the same runtime production scoring uses.
	GetBookFiles(bookID string) ([]database.BookFile, error)
}
