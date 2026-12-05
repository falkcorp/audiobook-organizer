// file: internal/scanner/chapter_fold_formats_test.go
// version: 1.0.0
// guid: 0c5e8a41-7d3b-4f26-9a18-b6d2e4f01c73
// last-edited: 2026-12-03

package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// batmanHushChapters returns "Batman Hush 01.<ext>" .. "Batman Hush NN.<ext>".
func batmanHushChapters(n int, ext string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("Batman Hush %02d.%s", i+1, ext)
	}
	return out
}

// A folder holding the book twice -- twelve album-tagged mp3 chapters and the
// same twelve chapters as untagged m4a -- is two books. Both runs are short
// enough to pass the duration evidence, which is all the fold asked for, so
// before the fold learned about formats and positions it made ONE 24-segment
// mixed-format book with the chapters interleaved at double duration.
func TestGroupFilesIntoBooks_TaggedAndUntaggedCopiesInTwoFormatsStayTwoBooks(t *testing.T) {
	stubChapterDurations(t, 300, nil)
	dir := t.TempDir()
	mp3 := batmanHushChapters(12, "mp3")
	m4a := batmanHushChapters(12, "m4a")
	names := slices.Concat(mp3, m4a)
	paths := writeDirFixture(t, dir, names, "Batman Hush", func(i int) bool { return strings.HasSuffix(names[i], ".mp3") })

	books := groupFilesIntoBooks(context.Background(), paths)

	require.Len(t, books, 2, "the two formats are two copies of the book: %v", booksSummary(books))
	for _, b := range books {
		segs := b.SegmentFiles
		if len(segs) == 0 {
			t.Fatalf("book %s claims no segment list: %v", b.FilePath, booksSummary(books))
		}
		require.Len(t, segs, 12, "each format is its own 12-chapter book: %v", booksSummary(books))
		ext := filepath.Ext(segs[0])
		for _, s := range segs {
			require.Equal(t, ext, filepath.Ext(s), "a book mixes formats: %v", segs)
		}
	}
}

func booksSummary(books []Book) []string {
	out := make([]string, len(books))
	for i, b := range books {
		out[i] = fmt.Sprintf("%s (%d segs)", filepath.Base(b.FilePath), len(b.SegmentFiles))
	}
	return out
}

// The rest of a tagged book still folds in: tagged chapters 1-8 and untagged
// chapters 9-12, one format, distinct positions.
func TestFoldUntaggedIntoAlbum_SameFormatDistinctPositionsStillFold(t *testing.T) {
	stubChapterDurations(t, 300, nil)
	const dir = "/lib/Batman/Hush"
	all := pathsIn(dir, batmanHushChapters(12, "mp3")...)
	tagged, untagged := all[:8], all[8:]

	grown, rest, err := foldUntaggedIntoAlbum(context.Background(), tagged, untagged, 600)

	require.NoError(t, err)
	require.Len(t, grown, 12)
	require.Empty(t, rest)
	require.Equal(t, tagged[0], grown[0], "the tagged group's first file stays first: it is the lookup key")
}

// A joiner whose position a tagged member (or an earlier joiner) already holds
// is not the rest of that book, whatever its format.
func TestJoinersOfOneBook(t *testing.T) {
	const a, b = "/lib/Batman/Hush", "/lib/Batman/Hush Copy"
	tagged := pathsIn(a, "Batman Hush 01.mp3", "Batman Hush 02.mp3", "Batman Hush 03.mp3")
	cases := []struct {
		name    string
		tagged  []string
		joiners []string
		want    []string
	}{
		{"new positions join", tagged,
			pathsIn(a, "Batman Hush 04.mp3", "Batman Hush 05.mp3"),
			pathsIn(a, "Batman Hush 04.mp3", "Batman Hush 05.mp3")},
		{"a held position stays out, the rest join", tagged,
			pathsIn(b, "Batman Hush 02.mp3", "Batman Hush 04.mp3"),
			pathsIn(b, "Batman Hush 04.mp3")},
		{"a position repeated among joiners joins once, first in arrival order", tagged,
			append(pathsIn(a, "Batman Hush 04.mp3"), pathsIn(b, "Batman Hush 04.mp3")...),
			pathsIn(a, "Batman Hush 04.mp3")},
		{"another format stays out", tagged,
			pathsIn(a, "Batman Hush 04.m4a", "Batman Hush 05.mp3"),
			pathsIn(a, "Batman Hush 05.mp3")},
		{"extension case does not make a format", tagged,
			pathsIn(a, "Batman Hush 04.MP3"),
			pathsIn(a, "Batman Hush 04.MP3")},
		{"tagged files of two formats have no format to fold into",
			pathsIn(a, "Batman Hush 01.mp3", "Batman Hush 02.m4a"),
			pathsIn(a, "Batman Hush 03.mp3"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, joinersOfOneBook(tc.tagged, tc.joiners))
		})
	}
}
