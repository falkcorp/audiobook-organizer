// file: internal/plugins/itunes/plugin.go
// version: 2.0.0
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890
// last-edited: 2026-12-06

// Package itunes holds the iTunes plugin's native task kind (kinds.go). Its v2
// operation shells (itunes.position-sync's OperationDef, the never-registered
// itunes.import stub) and its service-registry entry were deleted at the tasks
// flip (F5-18 step 4b): nothing registers HEAD operations any more, and the
// one kind needs no service.
package itunes

// Plugin is the receiver of the plugin's kind list (Kinds). It holds nothing:
// the one kind's core is a refusal and reads no service.
type Plugin struct{}
