// file: internal/deluge/pathmap.go
// guid: 6f0c2a51-9d3e-4b87-a2c4-5e1f7d9b3a60

package deluge

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"path/filepath"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// PathMapper translates a path as Deluge reports it into the path this host
// sees the same bytes under (config.DelugePathMap).
//
// Why it exists: Deluge often runs in a container, so a torrent's save_path is
// spelled in the container's namespace. Before this, every reader used that
// spelling verbatim: discovery could not tell such a torrent was already in
// the library and handed import a path that does not exist here; hash
// verification compared the torrent's files against the wrong tree; and the
// protected-path cache protected a prefix no host file is under, so the seeding
// files of such a torrent were protected only when another torrent happened to
// report the host spelling of the same folder.
//
// Semantics match core/integrations/download's mapper (05-download §4.4), which
// replaces this one at the F7 fold: longest From first, on a separator boundary
// only, never inside a segment, and a path holding a ".." segment is never
// mapped. A path no row covers is returned unchanged (ok false): with no rows
// configured Deluge's paths ARE this host's paths, which is the old behaviour.
type PathMapper struct {
	rows []config.DelugePathMap // cleaned, longest From first; relative rows dropped
}

// NewPathMapper builds a mapper over rows. A row whose From or To is not
// absolute is dropped (config validation refuses it at boot and on save).
func NewPathMapper(rows []config.DelugePathMap) PathMapper {
	var out []config.DelugePathMap
	for _, r := range rows {
		if !filepath.IsAbs(r.From) || !filepath.IsAbs(r.To) {
			continue
		}
		out = append(out, config.DelugePathMap{From: filepath.Clean(r.From), To: filepath.Clean(r.To)})
	}
	slices.SortStableFunc(out, func(a, b config.DelugePathMap) int { return len(b.From) - len(a.From) })
	return PathMapper{rows: out}
}

// ConfiguredPathMapper is the mapper over the live config's
// deluge_path_mappings. It is read per call so a settings change takes effect
// on the next refresh without a restart.
func ConfiguredPathMapper() PathMapper {
	maps := libroot.Mappings(libroot.SourceDeluge)
	rows := make([]config.DelugePathMap, 0, len(maps))
	for _, m := range maps {
		rows = append(rows, config.DelugePathMap{From: m.From, To: m.To})
	}
	return NewPathMapper(rows)
}

// ToLocal maps remote to this host. ok reports whether a row covered it; when
// it did not, local is remote unchanged.
func (m PathMapper) ToLocal(remote string) (local string, ok bool) {
	if remote == "" || !filepath.IsAbs(remote) || hasDotDot(remote) {
		return remote, false
	}
	clean := filepath.Clean(remote)
	for _, r := range m.rows {
		if rest, hit := underPrefix(clean, r.From); hit {
			return filepath.Join(r.To, rest), true
		}
	}
	return remote, false
}

// LocalPath is ConfiguredPathMapper().ToLocal(remote) without the flag.
func LocalPath(remote string) string {
	local, _ := ConfiguredPathMapper().ToLocal(remote)
	return local
}

// underPrefix reports whether clean is prefix or under it on a separator
// boundary, and the remainder after it.
func underPrefix(clean, prefix string) (string, bool) {
	if clean == prefix {
		return "", true
	}
	if prefix == string(filepath.Separator) {
		return strings.TrimPrefix(clean, prefix), true
	}
	if strings.HasPrefix(clean, prefix+string(filepath.Separator)) {
		return clean[len(prefix)+1:], true
	}
	return "", false
}

// hasDotDot reports a ".." segment: a traversal is never mapped, since
// cleaning it first would let a remote path climb out of the mapped prefix.
func hasDotDot(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..")
}
