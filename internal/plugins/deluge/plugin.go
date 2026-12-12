// file: internal/plugins/deluge/plugin.go
// guid: a1b2c3d4-e5f6-47a8-b9c0-d1e2f3a4b5c6

// Package deluge implements the UOS plugin for Deluge integration operations.
package deluge

// Plugin holds the Deluge plugin's native task kinds (kinds.go). Its v2 op
// shells and registry wiring were deleted at the tasks flip (F5-18 step 4b).
type Plugin struct{}
