// file: internal/organizer/place.go
// guid: 2a10ad26-1d97-4917-ac30-800a46fa5084

package organizer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// beforePlace runs before each placement attempt. Tests set it to remove the
// target directory in the window another worker's rollback can; it is nil in
// production.
var beforePlace func(dst string)

// placeRecreatingDir runs place, which puts the file at src into dst, and runs
// it once more if it failed with "does not exist" while src is still there.
//
// Every caller has just made dst's directory, but an empty directory is not
// held by anyone: another worker's rollback removes a target directory it finds
// empty (unlinkCreated), and that can be the one made here. place must be
// exclusive and leave nothing at dst when it fails, as the link, clone and
// exclusive-create transfers in this package do. A missing source is not
// retried and no directory is made for it.
func placeRecreatingDir(src, dst string, place func() error) error {
	attempt := func() error {
		if beforePlace != nil {
			beforePlace(dst)
		}
		return place()
	}
	err := attempt()
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, serr := os.Lstat(src); serr != nil {
		return err
	}
	if mkErr := os.MkdirAll(filepath.Dir(dst), 0o775); mkErr != nil {
		return fmt.Errorf("%w (recreating the target directory also failed: %v)", err, mkErr)
	}
	return attempt()
}
