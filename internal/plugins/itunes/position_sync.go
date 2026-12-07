// file: internal/plugins/itunes/position_sync.go
// version: 2.0.0
// guid: f6a7b8c9-d0e1-2345-fghi-456789012345
// last-edited: 2026-12-06

package itunes

// positionSyncDefID is HEAD's def ID of itunes.position-sync (its v2 shell was
// deleted at the flip); the native kind is "books." + this (kinds.go).
const positionSyncDefID = "itunes.position-sync"

// positionSyncTitle and positionSyncHelp were the HEAD def's DisplayName and
// Description; the native kind carries them as its Title and Help.
const (
	positionSyncTitle = "iTunes Position Sync"
	positionSyncHelp  = "Sync reading positions between iTunes bookmarks and the app."
)

// positionSyncCore is the native kind's body (kinds.go). It reads and writes nothing, so it takes no env: the stub only
// refuses.
func positionSyncCore() error {
	// No implementation: iTunes is a one-time manual import (owner
	// decision), and the never-wired service-side PositionSync was deleted
	// on 2026-10-18. Whether to drop this stub op is the owner's call.
	return errNotImplemented(positionSyncDefID)
}
