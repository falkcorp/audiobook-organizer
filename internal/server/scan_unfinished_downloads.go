// file: internal/server/scan_unfinished_downloads.go
// version: 1.0.0
// guid: c1f84d03-7e92-4a5b-b6d1-3f08a92e5c74
// last-edited: 2026-12-02

package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// delugeUnfinishedDownloads is the scanner's lookup of torrent content that is
// still downloading (scanner.UnfinishedDownloadsFunc): one torrent-list call to
// the Deluge client the app is configured with. With no client configured it
// answers "nothing unfinished" and the scan runs as it always did; an error is
// returned to the scanner, which fails open and says so in the scan log.
func delugeUnfinishedDownloads(ctx context.Context, log logger.Logger) ([]string, error) {
	c := deluge.GetClient()
	if c == nil {
		return nil, nil
	}
	found, err := c.UnfinishedContentPaths(ctx)
	if err != nil {
		return nil, err
	}
	if found.Unplaceable > 0 {
		// An unfinished torrent with no save path, or a name that is not one safe
		// path component, has no content path to skip; its files cannot be told
		// apart from finished ones. The names are torrent-file text, so they are
		// sanitized and quoted before they reach the log.
		log.Warn("Partial-download check: %d unfinished torrent(s) cannot be placed on disk (no save path, or an unsafe name), so their files cannot be skipped", found.Unplaceable)
		refused := make([]string, 0, len(found.UnplaceableSample))
		for _, u := range found.UnplaceableSample {
			refused = append(refused, fmt.Sprintf("%q (%s)", logger.SanitizeLogValue(u.Name), u.Reason))
		}
		log.Info("Partial-download check: refused torrents (sample of %d): %s", len(refused), strings.Join(refused, "; "))
	}
	if found.StuckTotal > 0 {
		stuck := make([]string, 0, len(found.StuckSample))
		for _, st := range found.StuckSample {
			stuck = append(stuck, fmt.Sprintf("%q (%s, %.0f%%)", logger.SanitizeLogValue(st.Name), logger.SanitizeLogValue(st.State), st.Progress))
		}
		log.Warn("Partial-download check: %d unfinished torrent(s) are Paused or in Error and will not finish by themselves; their files stay out of every scan until they finish or are removed from Deluge (sample: %s)",
			found.StuckTotal, strings.Join(stuck, "; "))
	}
	paths := found.Paths
	return paths, nil
}
