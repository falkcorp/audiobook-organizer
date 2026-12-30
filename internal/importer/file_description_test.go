// file: internal/importer/file_description_test.go
// guid: dbeda0e0-14d4-4ab8-8e79-e5d1771dd52b

package importer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// Both import routes build the book from here: a single file from its own tags,
// a folder through the assembled metadata.
func TestNewBookFromMetadata_KeepsTheFilesDescription(t *testing.T) {
	const blurb = "A stranded princess and a very patient blacksmith cross three kingdoms to return a borrowed crown, and learn on the way that nobody at home wants it back."
	is := &ImportService{}
	for name, meta := range map[string]metadata.Metadata{
		"file":   {Title: "Fair Princess", Comments: blurb},
		"folder": metadataFromAssembled(&metadata.AssembledMetadata{Title: "Fair Princess", Description: blurb}),
	} {
		book, _, err := is.newBookFromMetadata(meta, "/library/Fair Princess")
		require.NoError(t, err, name)
		require.NotNil(t, book.Description, name)
		require.Equal(t, blurb, *book.Description, name)
	}
	book, _, err := is.newBookFromMetadata(metadata.Metadata{Title: "Fair Princess", Comments: "Ripped with care"}, "/library/Fair Princess")
	require.NoError(t, err)
	require.Nil(t, book.Description)
}
