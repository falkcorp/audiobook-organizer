// file: internal/fileops/audio_gap_unix.go
// guid: 581b9b79-ff75-46a7-badd-d310bf5f01a5

//go:build linux || darwin

package fileops

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// nextHole is the first hole in [off, end) of f, cut to that range; size is 0
// when there is none. A file system without holes to report has none.
func nextHole(f *os.File, off, end int64) (hole, size int64, err error) {
	hole, err = f.Seek(off, unix.SEEK_HOLE)
	switch {
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.ENXIO):
		return 0, 0, nil
	case err != nil:
		return 0, 0, err
	case hole >= end:
		return 0, 0, nil
	}
	data, err := f.Seek(hole, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) || errors.Is(err, io.EOF) { // nothing but hole to the end
		data, err = end, nil
	}
	if err != nil {
		return 0, 0, err
	}
	return hole, min(data, end) - hole, nil
}
