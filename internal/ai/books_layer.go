// file: internal/ai/books_layer.go
// guid: c6a7665a-607f-48ca-acd1-ff0b57219035

package ai

import "github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"

// This file is what books' layer over core's AI router (internal/books/aicall,
// dark until the F7-09 flip) reuses from HEAD's client half, so the two paths
// decode a reply the same way. At the flip the types and decoders move with the
// layer and this file goes with the package.

// Facts is the audiobook parse's prompt input for this context.
func (c AudiobookContext) Facts() aiprompts.AudiobookFacts {
	return aiprompts.AudiobookFacts{
		FilePath: c.FilePath, Title: c.Title, AuthorName: c.AuthorName, Narrator: c.Narrator,
		FileCount: c.FileCount, TotalDuration: c.TotalDuration,
	}
}

// DecodeParsedMetadata decodes a one-book parse reply exactly as ParseFilename,
// ParseAudiobook and ParseCoverArt do (lenient numeric fields, wrapper and
// error-report rules), logging any numeric coercion against source. A reply it
// cannot use is a *ReplyParseError.
func DecodeParsedMetadata(source, content string) (*ParsedMetadata, error) {
	m, err := parseMetadataFromJSON(content)
	if err != nil {
		return nil, err
	}
	logNumericCoercions(source, m)
	return m, nil
}

// DecodeParsedBatch decodes a batch parse reply exactly as ParseBatch does:
// exactly len(sources) results, matched by position, or a *ReplyParseError
// (wrapping a *ResultCountError when the count is wrong).
func DecodeParsedBatch(sources []string, content string) ([]*ParsedMetadata, error) {
	results, err := parseBatchMetadataFromJSON(content, len(sources))
	if err != nil {
		return nil, err
	}
	for i, m := range results {
		logNumericCoercions(sources[i], m)
	}
	return results, nil
}

// NewReplyParseError is the error of a reply that answered but could not be
// used: err says why, and content is the reply, kept as a sanitized excerpt.
func NewReplyParseError(err error, content string) *ReplyParseError {
	return newReplyParseError(err, content)
}
