// file: core/internal/libfs/stat_unix.go
// guid: 19d9c01d-eaa9-4d32-82b2-f74906d4e383

//go:build unix

package libfs

import "syscall"

// unixStat is the platform's stat structure, the type FileInfo.Sys returns.
type unixStat = syscall.Stat_t
