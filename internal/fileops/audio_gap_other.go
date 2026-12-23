// file: internal/fileops/audio_gap_other.go
// guid: eb150fdf-fc3e-412f-89dd-fe5838d57713

//go:build !linux && !darwin

package fileops

import "os"

// nextHole finds nothing: this platform has no call here that lists holes.
func nextHole(*os.File, int64, int64) (hole, size int64, err error) { return 0, 0, nil }
