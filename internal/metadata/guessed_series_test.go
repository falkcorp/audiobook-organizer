// file: internal/metadata/guessed_series_test.go
// guid: 009514c0-d112-470d-9f88-64b9879e16fb

package metadata

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// encoderTagOnly is an ID3v2.3 tag that names only the encoder, as ffmpeg
// writes for a file without tags.
var encoderTagOnly = append([]byte("ID3\x03\x00\x00\x00\x00\x00\x13TSSE\x00\x00\x00\x09\x00\x00\x00Lavf60.1"), make([]byte, 512)...)

// Untagged files named by their number: the number is no series, the folder
// above is (issue 6068).
func TestAssembleBookMetadata_TrackNumberIsNoSeries(t *testing.T) {
	for _, tc := range []struct{ dir, series string }{
		{"Eve Rowan Pell/The Tidewater Cycle/24 - Glass Harbour", "The Tidewater Cycle"},
		{"ZZ Eve Rowan Pell/The Tidewater Cycle/24 - Glass Harbour", "The Tidewater Cycle"},
	} {
		dir := filepath.Join(t.TempDir(), tc.dir)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		for _, f := range []string{"01.mp3", "02.mp3", "03.mp3"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, f), encoderTagOnly, 0o644))
		}
		first := filepath.Join(dir, "01.mp3")
		m, err := ExtractMetadata(first, nil)
		require.NoError(t, err)
		require.Empty(t, m.Series, "guessed from the file name")
		bm, err := AssembleBookMetadataWith(dir, first, 3, 0, NameEvidence{})
		require.NoError(t, err)
		require.Equal(t, "Glass Harbour", bm.Title)
		require.Equal(t, tc.series, bm.SeriesName, tc.dir)
		require.Equal(t, 24, bm.SeriesPosition)
		t.Log(bm.Authors)
	}
}

func TestReadNumberedFolder_LongerAuthorName(t *testing.T) {
	for dir, want := range map[string]string{
		"/lib/Eve Rowan Pell/The Tidewater Cycle/24 - Glass Harbour":      "The Tidewater Cycle",
		"/lib/Rowan Pell & Bo Ash/The Tidewater Cycle/24 - Glass Harbour": "The Tidewater Cycle",
		"/lib/Eve Rowan Pell - The Tidewater Cycle/24 - Glass Harbour":    "The Tidewater Cycle",
		"/lib/Rowan Ash/The Tidewater Cycle/24 - Glass Harbour":           "",
		"/lib/Downloads 2026/The Tidewater Cycle/24 - Glass Harbour":      "",
	} {
		f, ok := ReadNumberedFolder(dir, []string{"Rowan Pell"})
		require.Equal(t, want != "", ok, dir)
		require.Equal(t, want, f.Series, dir)
	}
}

func TestTaglibMetadata_TrackNumberIsNoSeries(t *testing.T) {
	m := BuildMetadataFromTaglibMap(map[string][]string{"ALBUM": {"01 - Glass Harbour"}}, "/lib/x/01.mp3", nil)
	require.Empty(t, m.Series)
	m = BuildMetadataFromTaglibMap(map[string][]string{"ALBUM": {"Glass Harbour"}, "SERIES": {"86"}}, "/lib/x/01.mp3", nil)
	require.Equal(t, "86", m.Series, "a series tag is kept")
}
