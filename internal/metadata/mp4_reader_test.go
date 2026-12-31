// file: internal/metadata/mp4_reader_test.go
// guid: b1cd7b10-0a04-4cd2-9670-6ffaffd503a8

package metadata

import (
	"bytes"
	"os"
	"testing"

	"github.com/dhowden/tag"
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
		{"unknown freeform owner", mp4Freeform("org.libation", "AUDIBLE_LOCALE", text("us"))},
		{"freeform tag without data", mp4Freeform("com.apple.iTunes", "ENCODING PARAMS", nil)},
		{"empty tag", mp4Atom("\xa9cmt")},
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

// A cover of data type 0 leaves its format to the reader, which knew only PNG:
// a JPEG failed the whole file, and any other tag of that type did too.
func TestTagReader_MP4ImplicitDataType(t *testing.T) {
	pic := testJPEG(t)
	path := writeTaggedMP4(t,
		mp4Atom("covr", mp4Data(0, pic)),
		mp4Atom("\xa9too", mp4Data(0, []byte("encoder"))),
		mp4Atom("\xa9nam", mp4Data(1, []byte("Title"))))
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	m, err := tag.ReadFrom(f)
	require.NoError(t, err)
	require.Equal(t, "Title", m.Title())
	require.NotNil(t, m.Picture())
	require.Equal(t, "image/jpeg", m.Picture().MIMEType)
	require.True(t, bytes.Equal(pic, m.Picture().Data))
}

// A plain ASIN tag, as rippers write it, is kept apart from the ASIN this app
// writes: it is evidence of an edition, not the book's own identifier.
func TestExtractMetadata_PlainASINTagIsEvidence(t *testing.T) {
	text := func(s string) []byte { return mp4Data(1, []byte(s)) }
	title := mp4Atom("\xa9nam", text("Batman Year One"))
	for name, tc := range map[string]struct {
		items           [][]byte
		own, fromTheTag string
	}{
		"asin":         {[][]byte{mp4Freeform("com.apple.iTunes", "ASIN", text("B0GOTHAM99"))}, "", "B0GOTHAM99"},
		"audible_asin": {[][]byte{mp4Freeform("com.apple.iTunes", "AUDIBLE_ASIN", text("B0GOTHAM99"))}, "", "B0GOTHAM99"},
		"a word":       {[][]byte{mp4Freeform("com.apple.iTunes", "ASIN", text("Batmobiles"))}, "", ""},
		"both": {[][]byte{mp4Freeform("com.apple.iTunes", "ASIN", text("B0GOTHAM99")),
			mp4Freeform("com.apple.iTunes", TagASIN, text("B0WAYNE001"))}, "B0WAYNE001", "B0GOTHAM99"},
	} {
		m, err := ExtractMetadata(writeTaggedMP4(t, append([][]byte{title}, tc.items...)...), nil)
		require.NoError(t, err, name)
		require.Equal(t, tc.own, m.ASIN, name)
		require.Equal(t, tc.fromTheTag, m.FileTagASIN, name)
	}
}
