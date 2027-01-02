// file: internal/metadata/custom_tags.go
// guid: a1b2c3d4-e5f6-7a8b-9c0d-1e2f3a4b5c6d

package metadata

// Custom tag key constants for embedding audiobook organizer metadata in audio files.
// All keys use the AUDIOBOOK_ORGANIZER_ prefix to avoid collisions with standard tags.
const (
	TagBookID      = "AUDIOBOOK_ORGANIZER_ID"
	TagVersion     = "AUDIOBOOK_ORGANIZER_VERSION"
	TagISBN10      = "AUDIOBOOK_ORGANIZER_ISBN10"
	TagISBN13      = "AUDIOBOOK_ORGANIZER_ISBN13"
	TagASIN        = "AUDIOBOOK_ORGANIZER_ASIN"
	TagOpenLibrary = "AUDIOBOOK_ORGANIZER_OPENLIBRARY"
	TagHardcover   = "AUDIOBOOK_ORGANIZER_HARDCOVER"
	TagGoogleBooks = "AUDIOBOOK_ORGANIZER_GOOGLEBOOKS"
	TagEdition     = "AUDIOBOOK_ORGANIZER_EDITION"
	TagPrintYear   = "AUDIOBOOK_ORGANIZER_PRINT_YEAR"

	// TagSeriesPart holds the book's number in its series a second time, next to
	// SERIES_INDEX: it is the name Audiobookshelf's own file scanner reads
	// (series-part; its other name is the movement tags, which are kept out of
	// files on purpose, see movement_atom_cleanup.go).
	TagSeriesPart = "SERIES-PART"

	// CustomTagVersion is the current schema version for custom tags.
	CustomTagVersion = "1"
)
