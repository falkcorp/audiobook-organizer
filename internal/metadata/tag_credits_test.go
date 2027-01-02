// file: internal/metadata/tag_credits_test.go
// guid: 083117f0-2216-4dcb-a399-a51d1ffd2db5

package metadata

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
)

func mp4Text(s string) []byte { return mp4Data(1, []byte(s)) }

func TestExtractMetadata_NarratorFromOtherCredits(t *testing.T) {
	const author = "Rowan Pell"
	for name, tc := range map[string]struct{ artist, composer, narrator, want string }{
		"artist":                    {"Ada Marsh", "", "", "Ada Marsh"},
		"artist is the series":      {"The Lantern Files", "Ada Marsh, Tom Reed", "", "Ada Marsh, Tom Reed"},
		"artist is the title":       {"Low Tide", "", "", ""},
		"composer":                  {author, "Ada Marsh", "", "Ada Marsh"},
		"composer is the author":    {author, author, "", ""},
		"composer is no person":     {author, "Encoded with 3 tools", "", ""},
		"composer is the series":    {author, "Lantern Files", "", ""},
		"composer is surname first": {"The Lantern Files", "Marsh, Ada", "", ""},
		"composer is a company":     {author, "Harbour Audio LLC.", "", ""},
		"narrator tag before these": {"Ada Marsh", "Tom Reed", "Sue Hill", "Sue Hill"},
	} {
		t.Run(name, func(t *testing.T) {
			items := [][]byte{mp4Atom("\xa9nam", mp4Text("Low Tide")), mp4Atom("aART", mp4Text(author)),
				mp4Atom("\xa9ART", mp4Text(tc.artist)), mp4Atom("\xa9grp", mp4Text("Lantern Files"))}
			tags := map[string][]string{"TITLE": {"Low Tide"}, "ALBUMARTIST": {author}, "ARTIST": {tc.artist}, "SERIES": {"Lantern Files"}}
			if tc.composer != "" {
				items = append(items, mp4Atom("\xa9wrt", mp4Text(tc.composer)))
				tags["COMPOSER"] = []string{tc.composer}
			}
			if tc.narrator != "" {
				items = append(items, mp4Atom("\xa9nrt", mp4Text(tc.narrator)))
				tags["NARRATOR"] = []string{tc.narrator}
			}
			m, err := ExtractMetadata(writeTaggedMP4(t, items...), nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, m.Narrator)
			require.Equal(t, tc.want, BuildMetadataFromTaglibMap(tags, "x.m4b", nil).Narrator, "taglib")
		})
	}
}

// A composer that fills the narrator does not keep the number in the file's name
// from being read.
func TestExtractMetadata_ComposerNarratorKeepsFileNumber(t *testing.T) {
	m, err := ExtractMetadata(renamed(t, writeTaggedMP4(t, mp4Atom("\xa9nam", mp4Text("Low Tide")), mp4Atom("aART", mp4Text("Rowan Pell")),
		mp4Atom("\xa9wrt", mp4Text("Ada Marsh")), mp4Freeform("com.apple.iTunes", "SERIES", mp4Text("Lantern Files"))), "Lantern Files, Book 7.m4b"), nil)
	require.NoError(t, err)
	require.Equal(t, "Ada Marsh", m.Narrator)
	require.Equal(t, "Lantern Files", m.Series)
	require.Equal(t, 7, m.SeriesIndex)
}

func renamed(t *testing.T, path, name string) string {
	t.Helper()
	to := filepath.Join(filepath.Dir(path), name)
	require.NoError(t, os.Rename(path, to))
	return to
}

func TestCheckComposerNarrator(t *testing.T) {
	ev := NameEvidence{IsRatherAuthor: func(n string) bool { return n == "Ann Writer" || n == "Ben Writer" }}
	for name, tc := range map[string]struct {
		narrator string
		composer bool
		ev       NameEvidence
		want     string
	}{
		"author":               {"Ann Writer", true, ev, ""},
		"two authors":          {"Ann Writer, Ben Writer", true, ev, ""},
		"an author and a cast": {"Ann Writer, Ada Marsh", true, ev, "Ann Writer, Ada Marsh"},
		"from a narrator tag":  {"Ann Writer", false, ev, "Ann Writer"},
		"no library":           {"Ann Writer", true, NameEvidence{}, "Ann Writer"},
	} {
		t.Run(name, func(t *testing.T) {
			m := Metadata{Narrator: tc.narrator, NarratorFromComposer: tc.composer}
			m.checkComposerNarrator(tc.ev)
			require.Equal(t, tc.want, m.Narrator)
		})
	}
}

// tone and Libation keep an audiobook's tags under an owner of their own.
func TestExtractMetadata_ToneTags(t *testing.T) {
	tone := func(name, v string) []byte { return mp4Freeform("com.pilabor.tone", name, mp4Text(v)) }
	base := [][]byte{mp4Atom("\xa9nam", mp4Text("Low Tide")), mp4Atom("aART", mp4Text("Rowan Pell")),
		mp4Atom("\xa9nrt", mp4Text("Ada Marsh")), mp4Atom("\xa9pub", mp4Text("Harbour Audio")),
		tone("Series", "Lantern Files"), tone("PART", "29"), tone("LANGUAGE", "English"), tone("AUDIBLE_ASIN", "B0TESTAAA1")}
	m, err := ExtractMetadata(writeTaggedMP4(t, base...), nil)
	require.NoError(t, err)
	require.Equal(t, "Lantern Files", m.Series)
	require.Equal(t, 29, m.SeriesIndex)
	require.True(t, m.SeriesIndexTagged)
	require.False(t, m.SeriesGuessed)
	require.Equal(t, []string{"Ada Marsh", "Harbour Audio", "English", "B0TESTAAA1"},
		[]string{m.Narrator, m.Publisher, m.Language, m.FileTagASIN})

	// Another program's series stands, without tone's number.
	m, err = ExtractMetadata(writeTaggedMP4(t, append(base, mp4Freeform("com.apple.iTunes", "SERIES", mp4Text("Harbour Tales")))...), nil)
	require.NoError(t, err)
	require.Equal(t, "Harbour Tales", m.Series)
	require.Zero(t, m.SeriesIndex)

	// What the app writes is what it reads back.
	path := writeTaggedMP4(t, base...)
	require.NoError(t, writeMetadataWithTaglibInPlace(path, map[string]any{"title": "Low Tide", "artist": "Rowan Pell", "narrator": "Sue Hill",
		"publisher": "Pier Books", "series": "Harbour Tales", "series_index": 3, "language": "German"}, fileops.OperationConfig{}))
	m, err = ExtractMetadata(path, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"Sue Hill", "Pier Books", "Harbour Tales", "German"}, []string{m.Narrator, m.Publisher, m.Series, m.Language})
	require.Equal(t, 3, m.SeriesIndex)
}

// A file without tags or a name of its own leaves the folder's name to say all.
func TestAssembleBookMetadata_YearAuthorTitleFolder(t *testing.T) {
	row := func(name string) bool { return name == "Rowan Pell" }
	for name, tc := range map[string]struct {
		folder, title, author string
		ev                    NameEvidence
	}{
		"author by shape":      {"1993 - Rowan Pell - A Tide Upon the Pier [48k 23;45;11 489MB]", "A Tide Upon the Pier", "Rowan Pell", NameEvidence{}},
		"title like a name":    {"2007 - Rowan Pell - Lanterns End [64k 14;21;09 394MB]", "Lanterns End", "Rowan Pell", NameEvidence{IsAuthorRow: row}},
		"one word":             {"1978 - Rowan Pell - Harbour [48k 08;21;12 172MB]", "Harbour", "Rowan Pell", NameEvidence{IsAuthorRow: row}},
		"author at the end":    {"1978 - Night Harbour - Rowan Pell", "Night Harbour", "Rowan Pell", NameEvidence{IsAuthorRow: row}},
		"a series of the name": {"1978 - Rowan Pell - Harbour", "Rowan Pell", "", NameEvidence{IsAuthorRow: row, IsKnownSeries: row}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "Prize Winners - Part 2 of 3 MP3 AudioBooks", tc.folder)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			for _, f := range []string{"02.mp3", "03.mp3"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644))
			}
			bm, err := AssembleBookMetadataWith(dir, filepath.Join(dir, "02.mp3"), 2, 0, tc.ev)
			require.NoError(t, err)
			require.Equal(t, tc.title, bm.Title)
			require.Equal(t, tc.author, bm.PrimaryAuthor())
			require.Empty(t, bm.SeriesName)
		})
	}
}

func TestAssembleBookMetadata_SeriesFieldsFolderKeepsItsName(t *testing.T) {
	for kind, body := range map[string][]byte{"no tags": []byte("x"), "encoder tag": encoderTagOnly} {
		t.Run(kind, func(t *testing.T) {
			name := "Lantern Files - Harbour Wing - Low Tide"
			dir := filepath.Join(t.TempDir(), "Low Tide", "Lantern Files - Harbour Wing - Legends (abridged)", name)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			for _, f := range []string{"01.mp3", "02.mp3"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, f), body, 0o644))
			}
			bm, err := AssembleBookMetadataWith(dir, filepath.Join(dir, "01.mp3"), 2, 0,
				NameEvidence{IsKnownSeries: func(n string) bool { return n == "Lantern Files" }})
			require.NoError(t, err)
			require.Equal(t, name, bm.Title)
			require.Empty(t, bm.PrimaryAuthor())
		})
	}
}

func TestExtractMetadata_NumberOfATaggedBook(t *testing.T) {
	itunes := func(name, v string) []byte { return mp4Freeform("com.apple.iTunes", name, mp4Text(v)) }
	tone := func(name, v string) []byte { return mp4Freeform("com.pilabor.tone", name, mp4Text(v)) }
	series := itunes("SERIES", "Lantern Files")
	for name, tc := range map[string]struct {
		title, file string
		tags        [][]byte
		want        int
	}{
		"book in the file name":         {"Low Tide", "Low Tide - Lantern Files, Book 4.m4b", [][]byte{series}, 4},
		"hash in the file name":         {"Low Tide", "Rowan Pell-Lantern Files-#13-Low Tide.m4b", [][]byte{series}, 13},
		"half number":                   {"Low Tide", "Lantern Files, Book 8.5.m4b", [][]byte{series}, 0},
		"part of the book":              {"Low Tide", "Low Tide - Part 1.m4b", [][]byte{series}, 0},
		"several numbers":               {"Low Tide", "Lantern #1 Low Tide, #2 High Tide.m4b", [][]byte{series}, 0},
		"books in the file name":        {"Low Tide", "Lantern Files Books 1-3.m4b", [][]byte{series}, 0},
		"omnibus with a number tag":     {"Lantern Files Omnibus: Books 1-3", "a.m4b", [][]byte{series, itunes("PART", "1")}, 0},
		"set with a book of its own":    {"Lantern Files Omnibus", "a.m4b", [][]byte{series, itunes("SERIES_INDEX", "2")}, 2},
		"range with an index tag":       {"Lantern Files: Books 1-3", "a.m4b", [][]byte{series, itunes("SERIES_INDEX", "1")}, 0},
		"one book and a number title":   {"Lantern Files, Book 1 - 13 Lamps", "a.m4b", [][]byte{series}, 1},
		"tone series, number elsewhere": {"Low Tide", "a.m4b", [][]byte{tone("SERIES", "Lantern Files"), itunes("SERIES-PART", "5"), tone("PART", "9")}, 5},
	} {
		t.Run(name, func(t *testing.T) {
			atoms := append([][]byte{mp4Atom("\xa9nam", mp4Text(tc.title)), mp4Atom("aART", mp4Text("Rowan Pell")), mp4Atom("\xa9nrt", mp4Text("Ada Marsh"))}, tc.tags...)
			m, err := ExtractMetadata(renamed(t, writeTaggedMP4(t, atoms...), tc.file), nil)
			require.NoError(t, err)
			require.Equal(t, "Lantern Files", m.Series)
			require.Equal(t, tc.want, m.SeriesIndex)
		})
	}
}

func TestNamesSetOfBooks(t *testing.T) {
	for name, want := range map[string][2]bool{ // a set, and one that says which books
		"Lantern Files_Omnibus (1-3)":         {true, true},
		"Lantern Files: Series 1-4 - [XF]":    {true, true},
		"Lantern Files: Books 5 to 7":         {true, true},
		"Lantern Files Omnibus":               {true, false},
		"Lantern Files: The Complete Trilogy": {true, false},
		"Low Tide (Lantern Trilogy, Book 2)":  {false, false},
		"Lantern Trilogy":                     {false, false},
		"Lantern Files, Book 1 - 13 Lamps":    {false, false},
		"Lantern Files 4: Parts 1-3":          {false, false},
		"Lantern Files, Book 2-01 Chapter 1":  {false, false},
		"Lantern Files, Vol. 01-02":           {true, true},
		"Lantern Files, Series 2":             {false, false},
	} {
		require.Equal(t, want, [2]bool{NamesSetOfBooks(name), namesBookRange(name)}, name)
	}
}

// Files named only for their series take the folder's name, which says more.
func TestUntaggedFilesNamedForTheirSeries(t *testing.T) {
	const full = "Lantern Files - Harbour Wing - Low Tide"
	ev := NameEvidence{IsKnownSeries: func(n string) bool { return n == "Lantern Files" }}
	for name, tc := range map[string]struct {
		folder, file, want string
		ev                 NameEvidence
	}{
		"number behind":   {full, "Lantern Files 01.mp3", full, ev},
		"number in front": {full, "01 - Lantern Files.mp3", full, ev},
		"no number":       {full, "Lantern Files.mp3", full, ev},
		"own title":       {full, "Low Tide.mp3", "Low Tide", ev},
		"not a series":    {full, "Lantern Files.mp3", "Lantern Files", NameEvidence{}},
		"other folder":    {"incoming", "Lantern Files.mp3", "Lantern Files", ev},
		"series folder":   {"Lantern Files", "Lantern Files.mp3", "Lantern Files", ev},
	} {
		for kind, body := range map[string][]byte{"no tags": []byte("x"), "encoder tag": encoderTagOnly} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), tc.folder)
				require.NoError(t, os.MkdirAll(dir, 0o755))
				file := filepath.Join(dir, tc.file)
				require.NoError(t, os.WriteFile(file, body, 0o644))
				m, err := ExtractMetadata(file, nil)
				require.NoError(t, err)
				m.CheckWithLibrary(tc.ev, file)
				require.Equal(t, tc.want, m.Title)
				bm, err := AssembleBookMetadataWith(dir, file, 1, 0, tc.ev)
				require.NoError(t, err)
				require.Equal(t, tc.want, bm.Title)
			})
		}
	}
}

// A user-defined ID3 text may end in a NUL; the number in it is still one.
func TestExtractMetadata_ID3SeriesIndexWithNUL(t *testing.T) {
	frame := func(desc, v string) []byte {
		body := append([]byte{0}, (desc + "\x00" + v + "\x00")...)
		return append([]byte{'T', 'X', 'X', 'X', 0, 0, 0, byte(len(body)), 0, 0}, body...)
	}
	frames := append(frame("SERIES", "Lantern Files"), frame("SERIES_INDEX", "2")...)
	file := filepath.Join(t.TempDir(), "a.mp3")
	require.NoError(t, os.WriteFile(file, append(append([]byte("ID3\x03\x00\x00\x00\x00\x00"+string(rune(len(frames)))), frames...), make([]byte, 512)...), 0o644))
	m, err := ExtractMetadata(file, nil)
	require.NoError(t, err)
	require.Equal(t, "Lantern Files", m.Series)
	require.Equal(t, 2, m.SeriesIndex)
}
