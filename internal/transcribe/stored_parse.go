// file: internal/transcribe/stored_parse.go
// guid: 4a80c9ec-fd95-4840-8648-741444f2a68c

package transcribe

import database "github.com/falkcorp/audiobook-organizer/internal/books/store"

// StoredParse is the stored form of a parse: whatever the clip grammar read,
// including a title announcement's fields, whether or not they agree with the
// identity stored on the row.
func StoredParse(p ClipParse) database.IntroParse {
	return database.IntroParse{
		Version:          ClipParserVersion,
		Kind:             string(p.Kind),
		ChapterNumber:    p.ChapterNumber,
		HasChapterNumber: p.HasChapterNumber,
		ChapterTitle:     p.ChapterTitle,
		PartNumber:       p.PartNumber,
		HasPartNumber:    p.HasPartNumber,
		Marker:           p.Marker,
		Title:            p.Title,
		Author:           p.Author,
		Narrator:         p.Narrator,
		Translator:       p.Translator,
		CoverArtist:      p.CoverArtist,
		Publisher:        p.Publisher,
		CollectionFrom:   p.CollectionFrom,
		CollectionTo:     p.CollectionTo,
	}
}

// IntroParseOf is the classification of a row's stored transcript: the stored one
// when it is from this grammar or a newer one, else the transcript parsed now. nil
// when the row holds no transcript. The parse is a pure function of the text, so a
// reader needs no maintenance.reparse-file-intros run first.
func IntroParseOf(f *database.BookFile) *database.IntroParse {
	if f.IntroTranscription == nil {
		return nil
	}
	if f.IntroParse != nil && f.IntroParse.Version >= ClipParserVersion {
		return f.IntroParse
	}
	p := StoredParse(ParseClip(*f.IntroTranscription))
	return &p
}
