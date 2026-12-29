// file: internal/metafetch/protected_list.go
// guid: df4ac3b5-5890-45da-9eff-4ae9d3bd11ba

package metafetch

import "github.com/falkcorp/audiobook-organizer/internal/tagger"

// ProtectedListLoaded reports whether the list of files Deluge is sharing is
// loaded. Until it is, every file counts as protected and no tag is written.
func (mfs *Service) ProtectedListLoaded() bool {
	return tagger.ProtectedListLoaded(mfs.safeWriteDeps.ProtectedCache)
}
