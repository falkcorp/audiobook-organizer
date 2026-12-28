// file: internal/importer/service_test.go
// guid: e1f2a3b4-c5d6-7e8f-9a0b-1c2d3e4f5b6c

package importer

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/assert"
)

func TestImportService_ImportFile_MissingFile(t *testing.T) {
	mockDB := &database.MockStore{}
	is := NewImportService(mockDB)

	req := &ImportFileRequest{
		FilePath: "/nonexistent/file.m4b",
	}

	_, err := is.ImportFile(req)

	if err == nil {
		t.Error("expected error for missing file")
	}
}

func TestImportService_ImportFile_UnsupportedExtension(t *testing.T) {
	mockDB := &database.MockStore{}
	is := NewImportService(mockDB)

	req := &ImportFileRequest{
		FilePath: "test.txt",
	}

	_, err := is.ImportFile(req)

	if err == nil {
		t.Error("expected error for unsupported file type")
	}
}

// A series named after the book's author, or one person of its credit, is the
// "Author - Title" split read as "Series - Title" and is never created.
func TestSeriesNamesAuthor(t *testing.T) {
	assert.True(t, seriesNamesAuthor("read by narrator", "Brandon Sanderson", nil))
	assert.True(t, seriesNamesAuthor("Elantris - Brandon Sanderson - read by Jack Garrett", "", nil))
	assert.False(t, seriesNamesAuthor("Read by Moonlight", "", nil))
	assert.True(t, seriesNamesAuthor("Brandon Sanderson", "Brandon Sanderson", nil))
	assert.True(t, seriesNamesAuthor("Terry Pratchett", "", []database.Author{{Name: "Neil Gaiman"}, {Name: "Terry Pratchett"}}))
	assert.False(t, seriesNamesAuthor("Mistborn", "Brandon Sanderson", []database.Author{{Name: "Brandon Sanderson"}}))
}
