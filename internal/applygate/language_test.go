// file: internal/applygate/language_test.go
// guid: 7ce0ea5b-c2dc-4350-9f93-65987c57fe9c

package applygate

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// The 2026-12-23 dry run would have made "Ender's Game" the Danish "Enders
// strategi" (length 2% off) and "Check & Mate" its French edition.
func TestCheckEvidence_LanguageMismatch(t *testing.T) {
	cases := []struct {
		name         string
		stored, cand string
		want         string // "" = passes
	}{
		{"known and different", "English", "danish", ReasonLanguageMismatch},
		{"same language, other case", "english", "English", ""},
		{"same language, other spelling", "eng", "en-US", ""},
		{"stored language unknown", "", "french", ""},
		{"candidate language unknown", "English", "", ""},
		{"a stored value that names no language", "audiobook", "english", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			book := database.Book{Title: "Ender's Game", Duration: new(40252),
				FilePath: "/lib/Orson Scott Card/Ender01/Ender's Game"}
			if tc.stored != "" {
				book.Language = new(tc.stored)
			}
			cand := metafetch.MetadataCandidate{Title: "Ender's Game", Author: "Orson Scott Card", DurationSec: 39420, Language: tc.cand}
			v := CheckEvidenceInBatch(&book, nil, database.ComputeBookRuntime(&book, nil), &cand, false, nil)
			if v.Pass != (tc.want == "") || v.Reason != tc.want {
				t.Fatalf("pass=%v reason=%q detail=%q, want reason %q", v.Pass, v.Reason, v.Detail, tc.want)
			}
		})
	}
}
