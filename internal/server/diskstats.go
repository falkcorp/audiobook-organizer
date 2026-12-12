// file: internal/server/diskstats.go
// guid: c3d4e5f6-a7b8-9012-cdef-123456789012

package server

import "github.com/falkcorp/mediacore/library"

// getDiskStats returns total, free bytes for the given path.
//
// The build-tagged syscall implementations moved to core/library so
// internal/backup can run a pre-flight free-space check without importing
// internal/server. This stays as a thin alias because it is injected as a func
// value into the system handler (wire_handlers.go), and that seam is worth
// keeping stable.
func getDiskStats(path string) (total, free uint64, err error) {
	return library.Stats(path)
}
