// file: internal/scanner/change_time_linux.go
// guid: d38874a5-9544-4dd5-85bc-f3eaaa5c6a17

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
		return time.Unix(st.Ctim.Unix())
	}
	return time.Time{}
}
