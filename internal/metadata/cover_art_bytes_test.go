// file: internal/metadata/cover_art_bytes_test.go
// guid: 5e52b42e-26c0-4071-9c2d-632cec1144d3

package metadata

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// mp4Atom is one MP4 atom: 32-bit size, name, body.
func mp4Atom(name string, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	out := binary.BigEndian.AppendUint32(nil, uint32(len(b)+8))
	return append(append(out, name...), b...)
}

// mp4Data is an ilst "data" atom of the given type.
func mp4Data(kind uint32, value []byte) []byte {
	return mp4Atom("data", binary.BigEndian.AppendUint32(nil, kind), make([]byte, 4), value)
}

// mp4Freeform is a "----" tag; data nil leaves its data atom out.
func mp4Freeform(mean, name string, data []byte) []byte {
	parts := [][]byte{
		mp4Atom("mean", make([]byte, 4), []byte(mean)),
		mp4Atom("name", make([]byte, 4), []byte(name)),
	}
	if data != nil {
		parts = append(parts, data)
	}
	return mp4Atom("----", parts...)
}

// writeTaggedMP4 writes an audio-less MP4 holding the given ilst items.
func writeTaggedMP4(t *testing.T, items ...[]byte) string {
	t.Helper()
	hdlr := mp4Atom("hdlr", make([]byte, 8), []byte("mdirappl"), make([]byte, 9))
	meta := mp4Atom("meta", make([]byte, 4), hdlr, mp4Atom("ilst", items...))
	path := filepath.Join(t.TempDir(), "book.m4b")
	file := bytes.Join([][]byte{
		mp4Atom("ftyp", []byte("M4B "), make([]byte, 4), []byte("M4B mp42")),
		mp4Atom("moov", mp4Atom("udta", meta)),
		mp4Atom("mdat", make([]byte, 64)),
	}, nil)
	require.NoError(t, os.WriteFile(path, file, 0o600))
	return path
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 300, 300)), nil))
	return buf.Bytes()
}

// The first tag reader misses the picture of M4B files with these tags in front
// of it: it loses its place after a "----" tag it does not know (no picture, no
// error), and gives up on a genre with data type 18. Ten of the seventeen books
// left without a cover in a 100-book preview (2026-12-24) had one of them.
func TestExtractCoverArtBytes_TagsTheFirstReaderFailsOn(t *testing.T) {
	pic := testJPEG(t)
	covr := mp4Atom("covr", mp4Data(13, pic))
	cases := []struct {
		name   string
		before []byte
	}{
		{"nothing special", mp4Atom("\xa9nam", mp4Data(1, []byte("Title")))},
		{"unknown freeform owner", mp4Freeform("com.pilabor.tone", "PART", mp4Data(1, []byte("1")))},
		{"freeform tag without data", mp4Freeform("com.apple.iTunes", "ENCODING PARAMS", nil)},
		{"genre of type 18", mp4Atom("\xa9gen", mp4Data(18, []byte("Fantasy")))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, mime, err := ExtractCoverArtBytes(writeTaggedMP4(t, tc.before, covr))
			require.NoError(t, err)
			require.True(t, bytes.Equal(pic, data), "picture bytes differ: got %d, want %d", len(data), len(pic))
			require.Equal(t, "image/jpeg", mime)
		})
	}
}

func TestExtractCoverArtBytes_NoPicture(t *testing.T) {
	// Readable tags without a picture: none, and no error.
	data, _, err := ExtractCoverArtBytes(writeTaggedMP4(t, mp4Atom("\xa9nam", mp4Data(1, []byte("Title")))))
	require.NoError(t, err)
	require.Empty(t, data)

	// Tags neither reader understands stay an error.
	path := filepath.Join(t.TempDir(), "noise.mp3")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("noise"), 400), 0o600))
	data, _, err = ExtractCoverArtBytes(path)
	require.Error(t, err)
	require.Empty(t, data)
}
