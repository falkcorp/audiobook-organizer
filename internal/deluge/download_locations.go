// file: internal/deluge/download_locations.go
// version: 1.0.0
// guid: 3d9a6e41-72b5-4c08-b1f3-5e0a8c7d2f64
// last-edited: 2026-12-03

package deluge

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
)

// downloadLocationKeys are the Deluge core settings that name the folder a
// torrent downloads into while it is unfinished (download_location) and the one
// a finished torrent is moved to (move_completed_path).
var downloadLocationKeys = []string{"download_location", "move_completed_path"}

// DownloadLocations is where Deluge keeps torrent data, as its own settings say.
type DownloadLocations struct {
	// Incomplete is download_location: the folder an unfinished torrent lives
	// in. A copy made from a file there was made from unfinished data, and the
	// torrent has since moved on (Deluge moves a finished torrent to
	// move_completed_path), so no torrent in a listing points at it any more.
	Incomplete string
	// Completed is move_completed_path ("" when Deluge has none set).
	Completed string
}

// DownloadLocationsContext reads Deluge's download_location and
// move_completed_path, bound to ctx. A setting Deluge does not return, or
// returns as something other than text, is "". The call is a read of two
// configuration values; it writes nothing.
func (c *Client) DownloadLocationsContext(ctx context.Context) (DownloadLocations, error) {
	if err := c.LoginContext(ctx); err != nil {
		return DownloadLocations{}, err
	}
	result, err := c.callAuthedCtx(ctx, "core.get_config_values", downloadLocationKeys)
	if err != nil {
		return DownloadLocations{}, err
	}
	var m map[string]any
	if err := json.Unmarshal(result, &m); err != nil {
		return DownloadLocations{}, fmt.Errorf("decode deluge config: %w", err)
	}
	str := func(k string) string {
		s, _ := m[k].(string)
		return s
	}
	return DownloadLocations{Incomplete: str("download_location"), Completed: str("move_completed_path")}, nil
}

// TorrentContentPath is where a torrent's content lives on disk: save_path
// joined with the torrent's name (the file of a single-file torrent, the folder
// of a multi-file one), the path UnfinishedContentPaths and DiscoverUnimported
// build. ok is false when the torrent cannot be placed (no save_path, or a name
// that is not one safe path component); such a torrent is never guessed at.
func TorrentContentPath(savePath, name string) (path string, ok bool) {
	p, reason := contentPath(savePath, name)
	return filepath.Clean(p), reason == ""
}
