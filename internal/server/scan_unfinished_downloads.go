// file: internal/server/scan_unfinished_downloads.go
// version: 1.0.0
// guid: c1f84d03-7e92-4a5b-b6d1-3f08a92e5c74
// last-edited: 2026-12-02

package server

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// delugeUnfinishedDownloads is the scanner's lookup of torrent content that is
// still downloading (scanner.UnfinishedDownloadsFunc): one torrent-list call to
// the Deluge client the app is configured with. With no client configured it
// answers "nothing unfinished" and the scan runs as it always did; an error is
// returned to the scanner, which fails open and says so in the scan log.
func delugeUnfinishedDownloads(ctx context.Context) ([]string, error) {
	c := deluge.GetClient()
	if c == nil {
		return nil, nil
	}
	paths, unplaceable, err := c.UnfinishedContentPaths(ctx)
	if err != nil {
		return nil, err
	}
	if unplaceable > 0 {
		// An unfinished torrent with no name or save path has no content path to
		// skip; its files cannot be told apart from finished ones.
		logger.New("scan").Warn("Partial-download check: %d unfinished torrent(s) have no name or save path, so their files cannot be skipped", unplaceable)
	}
	return paths, nil
}
