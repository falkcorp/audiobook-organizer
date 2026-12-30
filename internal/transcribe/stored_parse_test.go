// file: internal/transcribe/stored_parse_test.go
// guid: 55df426a-4405-404c-9a85-82adcbad3ab8

package transcribe

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func TestIntroParseOf(t *testing.T) {
	text := "Batman: Year One. Written by Alfred Pennyworth. Narrated by Lucius Fox."
	require.Nil(t, IntroParseOf(&database.BookFile{}), "no transcript, nothing to classify")

	got := IntroParseOf(&database.BookFile{IntroTranscription: &text})
	require.NotNil(t, got)
	require.Equal(t, StoredParse(ParseClip(text)), *got)
	require.Equal(t, "Alfred Pennyworth", got.Author)

	older := &database.IntroParse{Version: ClipParserVersion - 1, Kind: "narration"}
	require.Equal(t, got, IntroParseOf(&database.BookFile{IntroTranscription: &text, IntroParse: older}),
		"a parse from an older grammar is redone")

	newer := &database.IntroParse{Version: ClipParserVersion + 1, Kind: "narration"}
	require.Same(t, newer, IntroParseOf(&database.BookFile{IntroTranscription: &text, IntroParse: newer}),
		"a parse from a newer grammar is served as stored")
}
