// file: internal/metadata/mp4_tag_case_test.go
// guid: b16a75ae-57db-45ec-bb0a-24eb457c7d59

package metadata

import (
	"os"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/stretchr/testify/require"
)

// Files tagged by other programs name custom tags in lower case. A write
// replaces such a tag instead of adding a second one beside it, a removal
// removes it, and tags the write does not name stay as they are.
func TestWrite_MP4TagNamesInAnotherCase(t *testing.T) {
	free := func(mean, name, value string) []byte { return mp4Freeform(mean, name, mp4Data(1, []byte(value))) }
	path := writeTaggedMP4(t,
		mp4Atom("\xa9nam", mp4Data(1, []byte("Journeymage"))),
		free("com.apple.iTunes", "publisher", "Podium Publishing"),
		free("com.apple.iTunes", "Series", "Old Series"),
		free("com.apple.iTunes", "series_index", "9"),
		free("com.apple.iTunes", "SERIES_INDEX", "9"),
		free("com.apple.iTunes", "mood", "calm"),
		free("com.pilabor.tone", "publisher", "Podium Publishing"),
	)
	require.NoError(t, WriteMetadataToFileAtomic(path,
		map[string]any{"publisher": "Podium Audio", "series": "Spellmonger", "series_index": 13},
		fileops.OperationConfig{}, fileops.WriteTagsSafeOptions{}, tagger.SafeWriteDeps{ForceVerify: true}))

	raw, err := ReadRawTags(path)
	require.NoError(t, err)
	require.Equal(t, []string{"Podium Audio"}, raw["PUBLISHER"])
	require.Equal(t, []string{"Spellmonger"}, raw["SERIES"])
	require.Equal(t, []string{"13"}, raw["SERIES_INDEX"])
	require.Equal(t, []string{"calm"}, raw["MOOD"])
	md, err := ExtractMetadata(path, nil)
	require.NoError(t, err)
	require.Equal(t, "Podium Audio", md.Publisher)
	require.Equal(t, "Spellmonger", md.Series)
	require.Equal(t, 13, md.SeriesIndex)
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(b), "Old Series")
	require.Contains(t, string(b), "mood", "a tag the write does not name keeps its name")
	require.Contains(t, string(b), "com.pilabor.tone", "another program's namespace is left alone")

	path = writeTaggedMP4(t, free("com.apple.iTunes", "publisher", "Podium Publishing"))
	require.NoError(t, WriteTagProperties(path, map[string]string{"publisher": ""}))
	raw, err = ReadRawTags(path)
	require.NoError(t, err)
	require.Empty(t, raw["PUBLISHER"])
}
