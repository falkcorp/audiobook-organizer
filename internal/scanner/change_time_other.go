// file: internal/scanner/change_time_other.go
// guid: a9297c1e-5cc4-4a0f-9dfb-720f6518949a

//go:build !linux && !darwin

package scanner

import (
	"os"
	"time"
)

// changeTime is not read on this system; the modification time has to do.
func changeTime(os.FileInfo) time.Time { return time.Time{} }
