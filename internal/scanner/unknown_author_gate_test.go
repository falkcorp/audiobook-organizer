// file: internal/scanner/unknown_author_gate_test.go
// guid: 3d9a5f71-2e84-4c06-b1f3-6a05e97c2db4

package scanner

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestExtractInfoFromPathDoesNotLaunderThePlaceholder uses the exact shape of a
// real production path, because the loop only closes on organized files: the
// organizer writes ".../Unknown Author/<title>/<title> - Unknown Author.mp3",
// and the next scan parses the author back out of that filename.
//
// Measured against production on 2026-08-25, before the fix, this returned
// Author="Unknown Author" for the path below.
func TestExtractInfoFromPathDoesNotLaunderThePlaceholder(t *testing.T) {
	b := &Book{FilePath: "/mnt/bigdata/books/audiobook-organizer/Unknown Author/Pratchett 036/Pratchett 036 - Unknown Author.mp3"}
	extractInfoFromPath(b)

	require.Empty(t, b.Author,
		"the scan read the organizer's own placeholder back out of the filename and kept it "+
			"as an author; that non-nil AuthorID then closes the AI nomination gate forever")

	// The converse, so the fix cannot pass by simply breaking extraction: the
	// title half of the same parse is still wanted.
	require.Equal(t, "Pratchett 036", b.Title,
		"clearing the placeholder author must not discard the title parsed from the same filename")
}

// A real author in the same filename position must survive untouched -- without
// this, clearing the author unconditionally would also pass the test above.
func TestExtractInfoFromPathKeepsARealAuthor(t *testing.T) {
	b := &Book{FilePath: "/mnt/bigdata/books/audiobook-organizer/Terry Pratchett/Mort/Mort - Terry Pratchett.mp3"}
	extractInfoFromPath(b)

	require.Equal(t, "Terry Pratchett", b.Author,
		"a real author was dropped: the placeholder guard is matching too broadly")
}

// TestExtractInfoFromPathDoesNotSubstituteTheTitleForTheAuthor pins a regression
// this fix introduced and then backed out.
//
// Clearing the placeholder BEFORE the directory fallback (rather than on the
// defer, after it) opens that fallback for organized books. The organizer's
// layout is <root>/<author>/<title>/<file>, so the immediate parent is the
// TITLE, and the book ends up attributed to itself: Author = "Pratchett 036".
//
// That is worse than the bug being fixed. The placeholder at least announces
// itself -- authorname.IsPlaceholder can find it, and this whole change is built
// on being able to. A title masquerading as an author closes the same gate and
// is indistinguishable from a real one.
func TestExtractInfoFromPathDoesNotSubstituteTheTitleForTheAuthor(t *testing.T) {
	b := &Book{FilePath: "/mnt/bigdata/books/audiobook-organizer/Unknown Author/Pratchett 036/Pratchett 036 - Unknown Author.mp3"}
	extractInfoFromPath(b)

	require.NotEqual(t, "Pratchett 036", b.Author,
		"the book's own title was recorded as its author -- the directory fallback fired on an "+
			"organized path, where the immediate parent is the title, not the author")
	require.Empty(t, b.Author, "expected no author at all for a book whose author is genuinely unknown")
}
