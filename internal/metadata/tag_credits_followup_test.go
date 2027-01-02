// file: internal/metadata/tag_credits_followup_test.go
// guid: 5e0c7b12-94d8-4f3a-8a61-d27f0b6e9c35

package metadata

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// readBoth reads tags with both tag readers from a file at dir/name.
func readBoth(t *testing.T, dir, name string, tags map[string]string) map[string]Metadata {
	t.Helper()
	path := filepath.Join(t.TempDir(), dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	atoms := map[string]string{"TITLE": "\xa9nam", "ALBUM": "\xa9alb", "ARTIST": "\xa9ART", "ALBUMARTIST": "aART", "COMPOSER": "\xa9wrt"}
	var boxes [][]byte
	tl := map[string][]string{}
	for k, v := range tags {
		tl[k] = []string{v}
		if a := atoms[k]; a != "" {
			boxes = append(boxes, mp4Atom(a, mp4Text(v)))
		} else {
			boxes = append(boxes, mp4Freeform("com.apple.iTunes", k, mp4Text(v)))
		}
	}
	body, err := os.ReadFile(writeTaggedMP4(t, boxes...))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0o644))
	m, err := ExtractMetadata(path, nil)
	require.NoError(t, err)
	return map[string]Metadata{"dhowden": m, "taglib": BuildMetadataFromTaglibMap(tl, path, nil)}
}

func TestNarratorCredits(t *testing.T) {
	for name, tc := range map[string]struct {
		dir, file        string
		tags             map[string]string
		author, narrator string
	}{
		"narratedby tag": {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Rowan Pell", "NARRATEDBY": "Ada Marsh"}, "Rowan Pell", "Ada Marsh"},
		"narratedby without a name": {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Rowan Pell", "NARRATEDBY": "ARRATEDBY", "COMPOSER": "Ada Marsh"},
			"Rowan Pell", "Ada Marsh"},
		"narratedby a studio": {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Rowan Pell", "NARRATEDBY": "Graphic Audio"}, "Rowan Pell", ""},
		"series beside the reader": {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Star Trek - The Next Generation", "COMPOSER": "Ada Marsh"},
			"Star Trek - The Next Generation", "Ada Marsh"},
		"narrator tag first": {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Rowan Pell", "NARRATOR": "Sue Hill", "NARRATEDBY": "Ada Marsh"},
			"Rowan Pell", "Sue Hill"},
		"read by as album artist": {"Read By Ada Marsh", "01 Low Tide.m4b", map[string]string{"ARTIST": "Rowan Pell",
			"ALBUMARTIST": "Read By Ada Marsh", "COMPOSER": "Read By Ada Marsh"}, "Rowan Pell", "Ada Marsh"},
		"in the file name": {"Low Tide", "Low Tide - Unknown Author - read by Ada Marsh, Sue Hill.m4b", map[string]string{"ARTIST": "Rowan Pell"},
			"Rowan Pell", "Ada Marsh, Sue Hill"},
		"in the folder name": {"Rowan Pell - Low Tide (Lanterns 3)  (Read by  Ada Marsh )", "Low Tide.m4b", map[string]string{"ARTIST": "Rowan Pell"},
			"Rowan Pell", "Ada Marsh"},
		"the name before the composer": {"Low Tide", "Low Tide - read by Ada Marsh_copy2.m4b", map[string]string{"ARTIST": "Rowan Pell", "COMPOSER": "Sue Hill"},
			"Rowan Pell", "Ada Marsh"},
		"a tag before the name": {"Low Tide", "Low Tide - read by Ada Marsh.m4b", map[string]string{"ARTIST": "Rowan Pell", "NARRATOR": "Sue Hill"},
			"Rowan Pell", "Sue Hill"},
		"placeholder":       {"Low Tide", "Low Tide - Rowan Pell - read by narrator.m4b", map[string]string{"ARTIST": "Rowan Pell"}, "Rowan Pell", ""},
		"a title":           {"Read by Moonlight", "01.m4b", map[string]string{"ARTIST": "Rowan Pell"}, "Rowan Pell", ""},
		"studio's writer":   {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Harbour Lane Productions", "COMPOSER": "Ben Writer"}, "Harbour Lane Productions", ""},
		"author's reader":   {"Low Tide", "01.m4b", map[string]string{"ARTIST": "Rowan Pell", "COMPOSER": "Ada Marsh"}, "Rowan Pell", "Ada Marsh"},
		"track label":       {"Low Tide", "01.m4b", map[string]string{"ALBUMARTIST": "Track", "ARTIST": "Rowan Pell"}, "Rowan Pell", ""},
		"numbered disc":     {"Low Tide", "01.m4b", map[string]string{"ALBUMARTIST": "Disc 11", "ARTIST": "Rowan Pell"}, "Rowan Pell", ""},
		"one-word pen name": {"Low Tide", "01.m4b", map[string]string{"ARTIST": "tidewright"}, "tidewright", ""},
	} {
		t.Run(name, func(t *testing.T) {
			tc.tags["TITLE"], tc.tags["ALBUM"] = "Low Tide", "Low Tide"
			for reader, m := range readBoth(t, tc.dir, tc.file, tc.tags) {
				require.Equal(t, [2]string{tc.author, tc.narrator}, [2]string{m.Artist, m.Narrator}, reader)
			}
		})
	}
}

func TestGuessedSeriesName(t *testing.T) {
	for guess, want := range map[string]struct {
		name     string
		position int
	}{
		"Lantern Files (Unabridged)":              {"Lantern Files", 0},
		"Lantern Files (Disc 1)":                  {"Lantern Files", 0},
		"Lantern Files CD 2 of 9":                 {"Lantern Files", 0},
		"Series: Lantern Files":                   {"Lantern Files", 0},
		"Low Tide (Lantern Files":                 {"Lantern Files", 0},
		"Pell, R: 7 Low Tide (Lantern's Files 7)": {"Lantern's Files", 7},
		"Low Tide [Lantern Files, 7.5]":           {"Lantern Files", 7},
		"Low Tide (5 of 5)":                       {"Low Tide (5 of 5)", 0},
		"Lantern Files (A LitRPG series":          {"Lantern Files", 0},
		"Low Tide (Part 2)":                       {"Low Tide (Part 2)", 0},
		"Low Tide (Season 2)":                     {"Low Tide (Season 2)", 0},
		"Low Tide (1987)":                         {"Low Tide (1987)", 0},
		"Low Tide (A Lantern Novel)":              {"Low Tide (A Lantern Novel)", 0},
		"Lantern Files":                           {"Lantern Files", 0},
		"Unabridged":                              {"Unabridged", 0},
		"Disco 7":                                 {"Disco 7", 0},
		"":                                        {"", 0},
	} {
		name, position := guessedSeriesName(guess)
		require.Equal(t, want.name, name, guess)
		require.Equal(t, want.position, position, guess)
	}
}

func TestSeriesGuessedFromAlbum(t *testing.T) {
	for name, tc := range map[string]struct {
		tags   map[string]string
		series string
		number int
	}{
		"bracket with a marker": {map[string]string{"ALBUM": "Low Tide (Lantern Files, Book 5)"}, "Lantern Files", 5},
		"a series tag stays":    {map[string]string{"ALBUM": "Low Tide", "SERIES": "Lantern Files (Unabridged)"}, "Lantern Files (Unabridged)", 0},
	} {
		t.Run(name, func(t *testing.T) {
			tc.tags["TITLE"], tc.tags["ARTIST"] = "Low Tide", "Rowan Pell"
			for reader, m := range readBoth(t, "Low Tide", "01.m4b", tc.tags) {
				require.Equal(t, tc.series, m.Series, reader)
				require.Equal(t, tc.number, m.SeriesIndex, reader)
			}
		})
	}
}
