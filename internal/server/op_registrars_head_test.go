// file: internal/server/op_registrars_head_test.go
// version: 1.0.0
// guid: 590542dd-f534-468e-a06f-fcdf08334ab7
// last-edited: 2026-12-07

// op_registrars holds the adapted v2 registration path, which registerAll
// (server.go) runs at startup. Since the tasks flip (F5-18 step 4b) no
// production file appends to it: core runs the native kinds. Only this
// package's HEAD-mode test fixtures do (head_op_registrars_test.go,
// maintenance_plugin_head_test.go, maintenance_job_op_head_test.go). Step 4c
// deletes this path with the engine.

package server

// addOpRegistrar appends a registration function to the global slice. Only
// test files call it.
func addOpRegistrar(fn opRegistrar) {
	opRegistrars = append(opRegistrars, fn)
}
