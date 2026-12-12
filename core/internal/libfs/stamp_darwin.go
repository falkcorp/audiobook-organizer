// file: core/internal/libfs/stamp_darwin.go
// guid: 12eb70eb-2fe0-4877-9db7-3ec94c2c878c

package libfs

import "os"

func changeTime(sys *unixStat) int64 { return sys.Ctimespec.Nano() }

// birthAndGeneration reads st_birthtime. macOS reports st_gen only to root, so
// there is no generation.
func birthAndGeneration(_ *os.File, sys *unixStat) (birth int64, gen uint32, hasGen bool) {
	return sys.Birthtimespec.Nano(), 0, false
}
