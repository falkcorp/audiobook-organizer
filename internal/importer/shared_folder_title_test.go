// file: internal/importer/shared_folder_title_test.go
// guid: 2c69bc2c-ecae-449a-8da9-a930dc0ceeec

package importer

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// id3v23 is an ID3v2.3 tag (under 128 bytes long) with the given text frames.
func id3v23(frames ...[2]string) []byte {
	var body []byte
	for _, f := range frames {
		h := make([]byte, 11)
		copy(h, f[0])
		binary.BigEndian.PutUint32(h[4:], uint32(1+len(f[1])))
		body = append(append(body, h...), f[1]...)
	}
	return append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, byte(len(body) >> 7), byte(len(body) & 127)}, body...)
}

// TestImportFile_ANumberedFileIsNotNamedAfterAnotherBook imports "95.mp3" from
// an author's folder whose first file is another book's.
func TestImportFile_ANumberedFileIsNotNamedAfterAnotherBook(t *testing.T) {
	withSupportedExt(t)
	dir := filepath.Join(t.TempDir(), "Jane Doe")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	write := func(name, album string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, append(id3v23([2]string{"TIT2", album}, [2]string{"TPE1", "Jane Doe"}, [2]string{"TALB", album}), "audio of "+name...), 0o600))
		return p
	}
	write("001_FIRST_TALE.mp3", "First Tale")
	path := write("95.mp3", "Winter Storm")

	var rows []*database.BookFile
	store := importStore(t, dir, &rows)
	store.CreateAuthorFunc = func(name string) (*database.Author, error) { return &database.Author{ID: 1, Name: name}, nil }
	create := store.CreateBookFunc
	var title string
	store.CreateBookFunc = func(b *database.Book) (*database.Book, error) {
		title = b.Title
		return create(b)
	}
	_, err := NewImportService(store).ImportFile(&ImportFileRequest{FilePath: path})
	require.NoError(t, err)
	require.Equal(t, "Winter Storm", title)
}
