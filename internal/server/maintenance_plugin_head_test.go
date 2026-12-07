// file: internal/server/maintenance_plugin_head_test.go
// version: 1.0.0
// guid: 8eb1a204-4a9b-4a9e-96d3-9dfe0236da2c
// last-edited: 2026-12-07

package server

import (
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	maintenanceplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
)

// Production stopped registering the maintenance plugin's HEAD op defs at the
// tasks flip (F5-18 step 4b): core runs each one's native kind, and a start by
// HEAD ID reaches it through the registry's forward. This package's HEAD-mode
// fixtures (a server built off the flip, driving an op through HEAD's registry
// or reading HEAD's catalog) still boot with them until step 4c deletes those
// fixtures with the registry.
func init() {
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error {
		return maintenanceplugin.New(s).Register(reg)
	})
}
