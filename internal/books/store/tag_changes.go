// file: internal/books/store/tag_changes.go
// guid: fef7a364-815c-42f6-93cb-a746185aaec0

package store

import "time"

func differentTag[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a != b
	}
	return *a != *b
}

// MarkTagChanges runs inside the existing write stripe for metadata edits.
// Scanner and tag imports deliberately bypass it. The comparison mirrors
// BuildFullTagMap plus the credited authors, narrators and release year.
// Track numbers and the book identifier are derived during file processing.
func MarkTagChanges(before, after *Book, creditsChanged bool) {
	if creditsChanged || before.Title != after.Title ||
		differentTag(before.AuthorID, after.AuthorID) || differentTag(before.Narrator, after.Narrator) ||
		differentTag(before.AudiobookReleaseYear, after.AudiobookReleaseYear) ||
		differentTag(before.PrintYear, after.PrintYear) || differentTag(before.Language, after.Language) ||
		differentTag(before.Publisher, after.Publisher) || differentTag(before.Description, after.Description) ||
		differentTag(before.ISBN10, after.ISBN10) || differentTag(before.ISBN13, after.ISBN13) ||
		differentTag(before.ASIN, after.ASIN) || differentTag(before.SeriesID, after.SeriesID) ||
		differentTag(before.SeriesSequence, after.SeriesSequence) || differentTag(before.OpenLibraryID, after.OpenLibraryID) ||
		differentTag(before.HardcoverID, after.HardcoverID) || differentTag(before.GoogleBooksID, after.GoogleBooksID) ||
		differentTag(before.Edition, after.Edition) {
		now := time.Now()
		after.MetadataUpdatedAt = &now
	}
}
