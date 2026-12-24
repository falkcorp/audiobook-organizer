// file: internal/scanner/whole_copy_test.go
// guid: 69827c6c-6a47-4673-948e-cd818441c586

package scanner

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func tideTags(track func(i int) string) func(int, *layoutFile) {
	return func(i int, f *layoutFile) {
		f.artist, f.album, f.track = "Mara Quill", "The Copper Tide", track(i)
	}
}

// TestWholeCopy: a whole-book file beside the same book in chapters was stored
// as one book that plays everything twice. They are two versions of one book.
func TestWholeCopy(t *testing.T) {
	chapters := tideFiles("The Copper Tide - %02d.m4b", 6, 5000, tideTags(func(int) string { return "" }))
	whole := func(name string, sec int) layoutFile {
		return layoutFile{path: tideDir + "/" + name, artist: "Mara Quill", album: "The Copper Tide", title: "The Copper Tide", sec: sec, size: wholeBookMinBytes}
	}
	checkTwoVersions := func(t *testing.T, li *layoutImport) {
		t.Helper()
		all, err := li.store.GetAllBooksCore(0, 0)
		require.NoError(t, err)
		require.Len(t, all, 2)
		primaries := 0
		for _, b := range all {
			require.Equal(t, "The Copper Tide", b.Title)
			require.NotNil(t, b.VersionGroupID)
			require.Equal(t, *all[0].VersionGroupID, *b.VersionGroupID)
			if database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) {
				primaries++
			}
		}
		require.Equal(t, 1, primaries)
		got := li.books()
		require.ElementsMatch(t, []int{1, 6}, []int{len(got[0].Files), len(got[1].Files)})
	}
	bothScans(t, "together", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(append(chapters, whole("The Copper Tide.m4b", 30_100))...)
		for range 2 {
			li.scan(perFolder)
			checkTwoVersions(t, li)
		}
	})
	bothScans(t, "whole file later", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(chapters...)
		li.scan(perFolder)
		li.add(whole("The Copper Tide.m4b", 30_100))
		for range 2 {
			li.scan(perFolder)
			checkTwoVersions(t, li)
		}
	})
	bothScans(t, "chapters later", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(whole("The Copper Tide.m4b", 30_100))
		li.scan(perFolder)
		li.add(chapters...)
		for range 2 {
			li.scan(perFolder)
			checkTwoVersions(t, li)
		}
	})
	bothScans(t, "a long unnumbered chapter is a chapter", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(append(chapters, whole("Afterword.m4b", 9000))...)
		li.scan(perFolder)
		got := li.books()
		require.Len(t, got, 1)
		require.Len(t, got[0].Files, 7)
	})
	bothScans(t, "a book that owns both keeps both", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(append(chapters, whole("The Copper Tide.m4b", 30_100))...)
		disableGroupingRule(t, ruleWholeCopy)
		li.scan(perFolder)
		before := li.books()
		require.Len(t, before, 1)
		disabledGroupingRules.Store(0)
		li.scan(perFolder)
		require.Equal(t, before, li.books())
	})
}
