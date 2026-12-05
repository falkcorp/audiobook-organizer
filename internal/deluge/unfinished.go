// file: internal/deluge/unfinished.go
// version: 1.0.0
// guid: 8b3f6a52-1c0d-4e97-a5b4-d62e90c7f138
// last-edited: 2026-12-02

package deluge

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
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
// A torrent that cannot be placed is left out and counted, never guessed at.
// That is a torrent with no save_path, or whose name is not one safe path
// component (see unsafeTorrentName). The name is attacker-controlled text
// (it comes from the .torrent file), so `.`, `..`, a separator or an absolute
// name could make the content path equal the save path or climb out of it,
// and a skip set that names a whole save folder, library root or import root
// would silence the scan of everything beside or under it. The count is in the
// result so a caller can say that part of the answer is unknown, with a
// bounded, sorted sample of what was refused and why, for the log.
//
// Paths are returned as THIS host sees them: each torrent's save_path is
// translated through deluge_path_mappings (PathMapper) before the name is
// joined on, exactly as DiscoverUnimported and ProtectedPathCache do. The
// scanner compares these paths to files it walks on this host, so a
// container-spelled save_path left untranslated would name a folder no host
// file is under and the unfinished torrent would not be skipped. With no rows
// configured (or no row covering a save_path) the path is Deluge's own
// spelling, the old behaviour. The mapper is read once per call, so every
// torrent in one answer is translated against the same configuration.
func UnfinishedContentPaths(torrents map[string]TorrentStatus) UnfinishedTorrents {
	var out UnfinishedTorrents
	mapper := ConfiguredPathMapper()
	for _, t := range torrents {
		if t.Progress >= torrentCompletePct {
			continue
		}
		savePath, _ := mapper.ToLocal(t.SavePath)
		p, reason := contentPath(savePath, t.Name)
		if reason != "" {
			out.Unplaceable++
			out.UnplaceableSample = append(out.UnplaceableSample, UnplaceableTorrent{Name: t.Name, Reason: reason})
			continue
		}
		// Counted only once the torrent is placeable: the stuck report says its
		// files stay out of every scan, which is false for one that has no
		// content path to skip.
		if isStuckState(t.State) {
			out.StuckTotal++
			out.StuckSample = append(out.StuckSample, StuckTorrent{Name: t.Name, State: t.State, Progress: t.Progress})
		}
		out.Paths = append(out.Paths, p)
	}
	sort.Strings(out.Paths)
	sort.Slice(out.UnplaceableSample, func(i, j int) bool {
		x, y := out.UnplaceableSample[i], out.UnplaceableSample[j]
		if x.Name != y.Name {
			return x.Name < y.Name
		}
		return x.Reason < y.Reason
	})
	sort.Slice(out.StuckSample, func(i, j int) bool {
		x, y := out.StuckSample[i], out.StuckSample[j]
		if x.Name != y.Name {
			return x.Name < y.Name
		}
		return x.State < y.State
	})
	if len(out.UnplaceableSample) > UnplaceableSampleSize {
		out.UnplaceableSample = out.UnplaceableSample[:UnplaceableSampleSize]
	}
	if len(out.StuckSample) > UnplaceableSampleSize {
		out.StuckSample = out.StuckSample[:UnplaceableSampleSize]
	}
	return out
}

// UnfinishedTorrents is what UnfinishedContentPaths found.
type UnfinishedTorrents struct {
	// Paths are the content paths of the placeable unfinished torrents, sorted.
	Paths []string
	// Unplaceable counts unfinished torrents left out for want of a save path or
	// a safe name; UnplaceableSample names up to UnplaceableSampleSize of them.
	Unplaceable       int
	UnplaceableSample []UnplaceableTorrent
	// StuckTotal counts unfinished torrents that are not downloading at all
	// (Paused or in Error); StuckSample names up to UnplaceableSampleSize. Their
	// files stay out of every scan until the torrent finishes or is removed from
	// Deluge, which only an operator can do, so the log has to say so.
	StuckTotal  int
	StuckSample []StuckTorrent
}

// StuckTorrent is an unfinished torrent that is not making progress. Name is raw
// Deluge text: sanitize it before logging.
type StuckTorrent struct {
	Name     string
	State    string
	Progress float64
}

// isStuckState reports whether a Deluge torrent state means the torrent will not
// finish by itself.
func isStuckState(state string) bool {
	return strings.EqualFold(state, "Paused") || strings.EqualFold(state, "Error")
}

// UnplaceableSampleSize bounds how many refused torrents UnfinishedContentPaths
// reports by name.
const UnplaceableSampleSize = 5

// UnplaceableTorrent is one unfinished torrent whose content path could not be
// built, and why. Name is raw Deluge text: sanitize it before logging.
type UnplaceableTorrent struct {
	Name   string
	Reason string
}

// Reasons a torrent cannot be placed.
const (
	reasonNoSavePath   = "no save path"
	reasonEmptyName    = "empty name"
	reasonDotName      = "name is . or .."
	reasonNULName      = "name contains NUL"
	reasonAbsoluteName = "name is an absolute path"
	reasonSeparator    = "name contains a path separator"
	reasonEscapes      = "content path is not strictly below the save path"
)

// unsafeTorrentName says why name is not a single safe path component, or
// returns "" when it is. Both '/' and '\' count as separators on every
// platform: on Linux `..\x` is one odd filename, but it is not a name a
// torrent client would produce for content and is refused all the same.
// Names that merely look like dot names ("...", "..Extras") are components
// like any other and stay.
func unsafeTorrentName(name string) string {
	switch {
	case name == "":
		return reasonEmptyName
	case name == "." || name == "..":
		return reasonDotName
	case strings.ContainsRune(name, 0):
		return reasonNULName
	case filepath.IsAbs(name) || filepath.VolumeName(name) != "":
		return reasonAbsoluteName
	case strings.ContainsAny(name, `/\`):
		return reasonSeparator
	}
	return ""
}

// contentPath is save_path joined with name, or a reason it cannot be built.
// The joined path must lie strictly below save_path: equal to it would name
// the whole shared folder, and outside it would name somebody else's files.
// With a name that passed unsafeTorrentName the second test cannot fail; it is
// kept so that a future relaxation of the name rules cannot reopen the hole.
func contentPath(savePath, name string) (path, reason string) {
	if savePath == "" {
		return "", reasonNoSavePath
	}
	if r := unsafeTorrentName(name); r != "" {
		return "", r
	}
	joined := filepath.Join(savePath, name)
	if !pathutil.IsUnderRoot(savePath, joined) {
		return "", reasonEscapes
	}
	return joined, ""
}

// UnfinishedContentPaths fetches the torrent list once, bound to ctx, and
// returns UnfinishedContentPaths of it.
func (c *Client) UnfinishedContentPaths(ctx context.Context) (UnfinishedTorrents, error) {
	torrents, err := c.ListTorrentsContext(ctx)
	if err != nil {
		return UnfinishedTorrents{}, err
	}
	return UnfinishedContentPaths(torrents), nil
}
