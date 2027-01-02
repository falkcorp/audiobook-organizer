// file: internal/tagger/keep_atoms_test.go
// guid: 0b6e5a52-5a86-4d3e-b6a7-7a1c9e0f4d12

package tagger

import (
	"context"
	"encoding/binary"
	"os"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/stretchr/testify/require"
	taglib "go.senan.xyz/taglib"
)

func box(kind string, parts ...string) string {
	body := ""
	for _, p := range parts {
		body += p
	}
	return string(binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))) + kind + body
}

func dataBox(kind byte, value string) string {
	return box("data", "\x00\x00\x00", string([]byte{kind}), "\x00\x00\x00\x00", value)
}

func freeform(name string, values ...string) string {
	parts := []string{box("mean", "\x00\x00\x00\x00com.apple.iTunes"), box("name", "\x00\x00\x00\x00", name)}
	for _, v := range values {
		parts = append(parts, dataBox(1, v))
	}
	return box("----", parts...)
}

// taggedM4B is a small MP4 whose tag list holds items.
func taggedM4B(t *testing.T, items ...string) string {
	t.Helper()
	data, err := os.ReadFile(copyFixture(t, "test_sample.m4b"))
	require.NoError(t, err)
	// The fixture's own tag list is hidden, and this one put in a moov at the end
	// of which the sound's place does not depend: the old moov is renamed.
	var out []byte
	var moov string
	for rest := data; len(rest) >= 8; {
		size := binary.BigEndian.Uint32(rest)
		if string(rest[4:8]) == "moov" {
			for in := rest[8:size]; len(in) >= 8; {
				n := binary.BigEndian.Uint32(in)
				if string(in[4:8]) != "udta" {
					moov += string(in[:n])
				}
				in = in[n:]
			}
			copy(rest[4:], "free")
		}
		out = append(out, rest[:size]...)
		rest = rest[size:]
	}
	hdlr := box("hdlr", "\x00\x00\x00\x00\x00\x00\x00\x00mdirappl", "\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	out = append(out, box("moov", moov, box("udta", box("meta", "\x00\x00\x00\x00", hdlr, box("ilst", items...))))...)
	path := t.TempDir() + "/book.m4b"
	require.NoError(t, os.WriteFile(path, out, 0o600))
	return path
}

func TestWriteKeepsOrRefusesMP4Atoms(t *testing.T) {
	title := box("\xa9nam", dataBox(1, "Old"))
	for name, tc := range map[string]struct {
		items []string
		tags  map[string][]string
		lost  string
	}{
		"two genre tags":            {items: []string{freeform("GENRE", "A"), freeform("GENRE", "B")}, lost: "GENRE"},
		"two genre tags, replaced":  {items: []string{freeform("GENRE", "A"), freeform("GENRE", "B")}, tags: map[string][]string{"GENRE": {"C"}}},
		"the same genre twice":      {items: []string{freeform("GENRE", "A"), freeform("GENRE", "A")}},
		"one tag with two values":   {items: []string{freeform("NARRATOR", "A", "B")}},
		"custom and own genre":      {items: []string{box("\xa9gen", dataBox(1, "A")), freeform("GENRE", "B")}},
		"genre by number":           {items: []string{box("gnre", dataBox(0, "\x00\x15"))}},
		"empty rating":              {items: []string{box("rati", dataBox(0, "\x00\x00"))}},
		"disc in eight bytes":       {items: []string{box("disk", dataBox(0, "\x00\x00\x00\x02\x00\x03\x00\x00"))}},
		"track, tempo, compilation": {items: []string{box("trkn", dataBox(0, "\x00\x00\x00\x02\x00\x03\x00\x00")), box("tmpo", dataBox(21, "\x00\x78")), box("cpil", dataBox(21, "\x01"))}},
		"media kind":                {items: []string{box("stik", dataBox(21, "\x02")), box("pgap", dataBox(21, "\x01"))}},
		"lower-case custom tag":     {items: []string{freeform("publisher", "P")}, tags: map[string][]string{"PUBLISHER": {"Q"}}},
		"MusicBrainz id":            {items: []string{freeform("MusicBrainz Album Id", "x")}},
		"cover":                     {items: []string{box("covr", dataBox(13, "\xff\xd8\xff\xe0pic"))}},
		"description":               {items: []string{box("desc", dataBox(1, "about")), box("ldes", dataBox(1, "long")), box("\xa9nrt", dataBox(1, "Reader"))}},
	} {
		t.Run(name, func(t *testing.T) {
			path := taggedM4B(t, append([]string{title}, tc.items...)...)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			tags := map[string][]string{"SERIES": {"S"}}
			for k, v := range tc.tags {
				tags[k] = v
			}
			err = WriteTagsSafe(context.Background(), path, tags, 0, SafeWriteDeps{})
			if tc.lost != "" {
				require.ErrorIs(t, err, ErrTagsLost)
				require.ErrorContains(t, err, tc.lost)
				after, rerr := os.ReadFile(path)
				require.NoError(t, rerr)
				require.Equal(t, before, after)
				return
			}
			require.NoError(t, err)
			got, err := taglib.ReadTags(path)
			require.NoError(t, err)
			require.Equal(t, []string{"S"}, got["SERIES"])
			require.Equal(t, []string{"Old"}, got["TITLE"])
		})
	}
}

// What TagLib does with atoms it has no reader for is its own business, but a
// value may not go unnoticed: it is still in the file, or the write is refused.
func TestNoUnknownMP4AtomVanishesUnnoticed(t *testing.T) {
	for name, item := range map[string]string{
		"rati": box("rati", dataBox(0, "\x00\x05")), "rati text": box("rati", dataBox(1, "5")),
		"role": box("role", dataBox(1, "Narrator")), "tagc": box("tagc", dataBox(0, "x")),
		"wmrk": box("wmrk", "\x00\x00\x00\x01mark"), "foreign": box("----", box("mean", "\x00\x00\x00\x00org.example"), box("name", "\x00\x00\x00\x00x"), dataBox(1, "v")),
	} {
		t.Run(name, func(t *testing.T) {
			path := taggedM4B(t, item)
			before, err := audioutil.MP4Tags(path)
			require.NoError(t, err)
			require.Len(t, before, 1)
			werr := WriteTagsSafe(context.Background(), path, map[string][]string{"SERIES": {"S"}}, 0, SafeWriteDeps{})
			after, err := audioutil.MP4Tags(path)
			require.NoError(t, err)
			require.Subset(t, after, before)
			t.Logf("write: %v", werr)
			if werr != nil {
				require.ErrorIs(t, werr, ErrTagsLost)
			}
		})
	}
}
