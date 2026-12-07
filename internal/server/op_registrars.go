// file: internal/server/op_registrars.go
// version: 1.1.1
// guid: e1f2a3b4-c5d6-7e8f-9a0b-1c2d3e4f5a6b
// last-edited: 2026-12-07

// op_registrars holds the adapted v2 registration path, which registerAll
// (server.go) runs at startup. Since the tasks flip (F5-18 step 4b) no
// production file appends to it: core runs the native kinds. Only this
// package's HEAD-mode test fixtures do (head_op_registrars_test.go,
// maintenance_plugin_head_test.go, maintenance_job_op_head_test.go). Step 4c
// deletes this path with the engine.

package server

import opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"

// opRegistrar is a function that registers one or more OperationDefs with the
// UOS-02 registry.
type opRegistrar func(s *Server, reg *opsregistry.Registry) error

var opRegistrars []opRegistrar

// addOpRegistrar appends a registration function to the global slice. Only
// test files call it.
func addOpRegistrar(fn opRegistrar) {
	opRegistrars = append(opRegistrars, fn)
}
