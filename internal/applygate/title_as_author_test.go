// file: internal/applygate/title_as_author_test.go
// guid: 0cc76908-7ac4-4141-9eba-f5d29a9b06a7

package applygate

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The 2026-12-23 dry run let 39 chapter files of William Gibson's "Zero
// History" take an unrelated product with no length whose author field says
// "Zero History": the author's "surname" was found in the book's own title
// folder, and the title and the "author" made two agreements out of one fact.
func TestCheckEvidence_TitleRepeatedAsAuthorIsNotAuthorEvidence(t *testing.T) {
	cases := []struct {
		name   string
		book   database.Book
		author string
		cand   metafetch.MetadataCandidate
		want   string // "" = passes
	}{
		{
			name: "author field repeats the title and nothing confirms the length",
			book: database.Book{Title: "Zero History", FilePath: "/lib/William Gibson/Zero History/Zero History - 12.mp3", Duration: new(300)},
			cand: metafetch.MetadataCandidate{Title: "Zero History", Author: "Zero History"},
			want: ReasonInsufficientEvidence,
		},
		{
			name:   "the stored author repeats the title too",
			book:   database.Book{Title: "Zero History", FilePath: "/lib/Zero History/Zero History - 12.mp3", Duration: new(300)},
			author: "Zero History",
			cand:   metafetch.MetadataCandidate{Title: "Zero History", Author: "Zero History"},
			want:   ReasonInsufficientEvidence,
		},
		{
			name: "a self-titled book still passes when the length agrees",
			book: database.Book{Title: "Jane Doe", FilePath: "/lib/Jane Doe/Jane Doe.m4b", Duration: new(36000)},
			cand: metafetch.MetadataCandidate{Title: "Jane Doe", Author: "Jane Doe", DurationSec: 36000},
		},
		{
			name: "an author who shares one word with the title is still evidence",
			book: database.Book{Title: "The King", FilePath: "/lib/Stephen King/The King.m4b"},
			cand: metafetch.MetadataCandidate{Title: "The King", Author: "Stephen King"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var authors Authors
			if tc.author != "" {
				authors = Authors{tc.author}
			}
			v := CheckEvidenceInBatch(&tc.book, authors, database.ComputeBookRuntime(&tc.book, nil), &tc.cand, false, nil)
			if v.Pass != (tc.want == "") || v.Reason != tc.want {
				t.Fatalf("pass=%v reason=%q detail=%q, want reason %q; checks %+v", v.Pass, v.Reason, v.Detail, tc.want, v.Checks)
			}
		})
	}
}
