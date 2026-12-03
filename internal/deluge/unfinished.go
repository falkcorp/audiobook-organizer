// file: internal/deluge/unfinished.go
// version: 1.0.0
// guid: 8b3f6a52-1c0d-4e97-a5b4-d62e90c7f138
// last-edited: 2026-12-02

package deluge

import (
	"context"
	"path/filepath"
	"sort"
)

// torrentCompletePct is Deluge's `progress` value for a finished torrent.
// Deluge reports progress as a percentage, 0 to 100 (the client_test fixtures
// use 100 for a seeding torrent), not as a 0 to 1 fraction.
const torrentCompletePct = 100

// UnfinishedContentPaths returns where the content of every torrent below 100%
// lives on disk: save_path joined with the torrent's name, which is the file
// of a single-file torrent and the folder of a multi-file one. It is the same
// content path DiscoverUnimported builds.
//
// It is the content path and never the bare save_path on purpose. A save_path
// is usually a folder shared by many torrents, so returning it would also name
// every finished torrent saved beside the unfinished one.
//
// A torrent with no save_path or no name is left out: with either missing the
// content path degenerates to a shared folder (or to "."), which is the very
// thing this must not return. The count of those is the second result so a
// caller can say that part of the answer is unknown.
//
// Paths are as Deluge reports them. The app and Deluge are taken to see the
// same filesystem, as ProtectedPathCache and DiscoverUnimported already do:
// there is no Deluge path-mapping setting to translate with.
func UnfinishedContentPaths(torrents map[string]TorrentStatus) (paths []string, unplaceable int) {
	for _, t := range torrents {
		if t.Progress >= torrentCompletePct {
			continue
		}
		if t.SavePath == "" || t.Name == "" {
			unplaceable++
			continue
		}
		paths = append(paths, filepath.Join(t.SavePath, t.Name))
	}
	sort.Strings(paths)
	return paths, unplaceable
}

// UnfinishedContentPaths fetches the torrent list once, bound to ctx, and
// returns UnfinishedContentPaths of it.
func (c *Client) UnfinishedContentPaths(ctx context.Context) (paths []string, unplaceable int, err error) {
	torrents, err := c.ListTorrentsContext(ctx)
	if err != nil {
		return nil, 0, err
	}
	paths, unplaceable = UnfinishedContentPaths(torrents)
	return paths, unplaceable, nil
}
