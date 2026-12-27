// file: internal/scanner/change_time_darwin.go
// guid: e8d536d2-dc8d-49d8-914d-95483ea1f9a4

package scanner

import (
	"os"
	"syscall"
	"time"
)

// changeTime is when the file's content or metadata last changed. No copy can
// carry an old one over, unlike the modification time.
func changeTime(info os.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Ctimespec.Unix())
	}
	return time.Time{}
}
