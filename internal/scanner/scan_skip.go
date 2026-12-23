// file: internal/scanner/scan_skip.go
// guid: c12af7b2-7dde-4408-8fc9-4cdc08574b90

package scanner

import (
	"io/fs"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// takenOffItsBook reports whether the audio file at path was taken off its book on
// purpose (database.ScanSkip), so a scan must not add it again. A lookup that fails
// leaves the file out as well: the next scan asks again, while a file added to a
// book by mistake plays there. A store without the records skips nothing.
func takenOffItsBook(store any, path string, d fs.DirEntry, log logger.Logger) bool {
	r, ok := database.AsCapability[database.ScanSkipReader](store)
	if !ok {
		return false
	}
	skip, err := r.GetScanSkip(path)
	if err != nil {
		log.Warn("scan: could not ask whether %s was taken off its book, leaving it for the next scan: %v", logger.SanitizeLogValue(path), err)
		return true
	}
	if skip == nil {
		return false
	}
	info, err := d.Info()
	return err == nil && info.Size() == skip.Size
}
