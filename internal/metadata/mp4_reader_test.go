// file: internal/metadata/mp4_reader_test.go
// guid: b1cd7b10-0a04-4cd2-9670-6ffaffd503a8

package metadata

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A "----" tag the MP4 reader does not use, or a tag of a type it does not
// know, must not cost the tags after it. In 42 of 300 M4B files (2026-12-24)
// the reader lost its place there without an error, and the scan took title and
// author from the file name instead.
func TestExtractMetadata_MP4TagsAfterOneItCannotUse(t *testing.T) {
	text := func(s string) []byte { return mp4Data(1, []byte(s)) }
	cases := []struct {
		name  string
		first []byte
	}{
		{"unknown freeform owner", mp4Freeform("com.pilabor.tone", "PART", text("1"))},
		{"freeform tag without data", mp4Freeform("com.apple.iTunes", "ENCODING PARAMS", nil)},
		{"genre of type 18", mp4Atom("\xa9gen", mp4Data(18, []byte("Fantasy")))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTaggedMP4(t, tc.first,
				mp4Atom("\xa9nam", text("Rise of the Hero 2")),
				mp4Atom("aART", text("Simon Archer")),
				mp4Freeform("com.apple.iTunes", "SERIES", text("Rise of the Hero")))
			got, err := ExtractMetadata(path, nil)
			require.NoError(t, err)
			require.Equal(t, "Rise of the Hero 2", got.Title)
			require.Equal(t, "Simon Archer", got.Artist)
			require.Equal(t, "Rise of the Hero", got.Series)
			require.NotContains(t, got.AuthorSource, "taglib", "the fallback answered, not the reader")
		})
	}
}
