// file: internal/books/appconfig/deluge_path_mappings_test.go
// version: 1.0.0
// guid: 2e7c5a19-8b4d-4f36-9a01-6d3f8e2b7c54
// last-edited: 2026-12-01

package appconfig

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// deluge_path_mappings is a class-i row: after the flip it lives in the
// residual blob (until M6 carries it to core.library.mappings) and must still
// project into config.AppConfig, which every Deluge reader uses. Without this,
// a mapping saved after the flip would silently do nothing.
func TestEngine_DelugePathMappingsProjectFromResidual(t *testing.T) {
	res := newFakeResidual()
	res.vals["deluge_path_mappings"] = json.RawMessage(`[{"from":"/container/downloads","to":"/srv/batcave/downloads"}]`)
	e := New(newFake(), nil, WithResidual(res))
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []config.DelugePathMap{{From: "/container/downloads", To: "/srv/batcave/downloads"}}
	if got := e.Snapshot().DelugePathMappings; !slices.Equal(got, want) {
		t.Fatalf("projected deluge_path_mappings = %v, want %v", got, want)
	}
	if err := e.Mutate(func(c *config.Config) { c.DelugePathMappings = nil }); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	if got := e.Snapshot().DelugePathMappings; len(got) != 0 {
		t.Fatalf("after clearing, deluge_path_mappings = %v", got)
	}
}
