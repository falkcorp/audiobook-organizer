// file: internal/config/classi_library.go
// guid: 0b9e6f2d-3c41-4a8e-8d27-5f1a6c9e4b30

package config

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// ITunesPathMappings is itunes.path_mappings, which left ITunesConfig at the
// F7-09 flip: core.library.mappings entries with Source "itunes", read
// through internal/libroot (From is the iTunes-side prefix, To the local one).
func ITunesPathMappings() []ITunesPathMap {
	maps := libroot.Mappings(libroot.SourceITunes)
	out := make([]ITunesPathMap, 0, len(maps))
	for _, m := range maps {
		out = append(out, ITunesPathMap{From: m.From, To: m.To})
	}
	return out
}

// SetITunesPathMappingsForTest installs rows as the iTunes path mappings
// (core.library.mappings, Source itunes) with no cleanup; the other sources'
// mappings answer nil. Test binaries only.
func SetITunesPathMappingsForTest(rows []ITunesPathMap) {
	if !testing.Testing() {
		panic("config.SetITunesPathMappingsForTest called outside a test binary")
	}
	maps := make([]libroot.PathMap, 0, len(rows))
	for _, r := range rows {
		maps = append(maps, libroot.PathMap{From: r.From, To: r.To})
	}
	libroot.TakeBaselineForTest("libroot.mappings", libroot.InstallMappings(func(src string) []libroot.PathMap {
		if src == libroot.SourceITunes {
			return maps
		}
		return nil
	}))
}
