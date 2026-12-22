// file: internal/metadata/taglib_tagmap_test.go
// guid: bf4f453b-dfa0-4df7-af7b-a864bfcfd6f9

package metadata

import "testing"

// Write-back drops the tags a file already has, so a book whose series is the
// only change is written without an album. That must not erase the file's album.
func TestBuildWriteTagMap_SeriesAloneLeavesAlbum(t *testing.T) {
	tags := buildWriteTagMap(map[string]any{"series": "Spiral Wars", "series_index": 8})
	if v, ok := tags["ALBUM"]; ok {
		t.Errorf("ALBUM = %q written for a series-only change; want it left out", v)
	}
	if got := tags["SERIES"]; len(got) != 1 || got[0] != "Spiral Wars" {
		t.Errorf("SERIES = %q", got)
	}
}
