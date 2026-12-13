// file: internal/config/scan_roots.go
// guid: e5a31c78-46b2-4d09-9f17-b20c8d64a3e1

package config

import (
	"path/filepath"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// ConfiguredScanRoots lists the local folders the app's scans are built on, from
// the current settings: the library root, the iTunes media root and the folders
// of the configured iTunes library files. Import paths live in the store, not
// here. Empty settings are left out; entries are as configured (an iTunes
// file:// URL or a Windows path may appear and is for the caller to ignore).
//
// It lives here so a scan-side guard can read the settings without taking one
// more use of the AppConfig/Snapshot/Get accessors the ratchet in internal/arch
// counts.
func ConfiguredScanRoots() []string { return Get().ConfiguredScanRoots() }

// ConfiguredScanRoots is the method form, over one snapshot.
func (c *Config) ConfiguredScanRoots() []string {
	var roots []string
	add := func(p string) {
		if p != "" {
			roots = append(roots, p)
		}
	}
	add(libroot.Dir())
	add(c.ITunes.MediaRoot)
	for _, f := range []string{
		c.ITunes.LibraryITLPath, c.ITunes.LibraryReadPath,
		c.ITunes.Libraries.Original.ITLPath, c.ITunes.Libraries.Original.XMLPath,
		c.ITunes.Libraries.AO.ITLPath, c.ITunes.Libraries.AO.XMLPath,
	} {
		if f != "" {
			add(filepath.Dir(f))
		}
	}
	return roots
}
