// file: internal/books/cutover/m3/flipshape_sources_test.go
// guid: 50dc673c-07c5-4140-80ac-1b3027ad58e6

package m3

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
)

// TestShapeMatchesIdentityPrefixes holds flipshape's frozen copy of M3's source
// prefixes equal to M3's own, for as long as M3 exists (R3 deletes it).
func TestShapeMatchesIdentityPrefixes(t *testing.T) {
	if !slices.Equal(flipshape.IdentitySourcePrefixes, identityPrefixes) {
		t.Errorf("flipshape.IdentitySourcePrefixes = %q, M3's source prefixes are %q", flipshape.IdentitySourcePrefixes, identityPrefixes)
	}
}
