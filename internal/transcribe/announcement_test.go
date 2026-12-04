// file: internal/transcribe/announcement_test.go
// version: 1.0.0
// guid: 0e9b3d71-c4a5-4f28-8d16-3b7a52e9c0f1
// last-edited: 2026-12-03

package transcribe

import "testing"

func TestParseAnnouncement(t *testing.T) {
	tests := []struct {
		name string
		in   string
		ok   bool
		want Announcement
	}{
		{"digits with title", "Chapter 5. The Joker's Gambit. Bruce stared.", true,
			Announcement{Keyword: "chapter", Class: AnnouncementChapter, Number: 5, HasNumber: true, Title: "The Joker's Gambit"}},
		{"spelled compound", "chapter twenty-one", true,
			Announcement{Keyword: "chapter", Class: AnnouncementChapter, Number: 21, HasNumber: true}},
		{"part roman", "Part II. Year Two", true,
			Announcement{Keyword: "part", Class: AnnouncementPart, Number: 2, HasNumber: true, Title: "Year Two"}},
		{"matter", "Prologue. Gotham", true,
			Announcement{Keyword: "prologue", Class: AnnouncementMatter, Title: "Gotham"}},
		{"bare number heading", "12. The Cowl", true,
			Announcement{Keyword: "chapter", Class: AnnouncementChapter, Number: 12, HasNumber: true, FromBareNumber: true, Title: "The Cowl"}},
		{"prose after keyword", "Part of me wondered", false, Announcement{}},
		{"keyword without number", "Chapter the best of Gotham", false, Announcement{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseAnnouncement(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (got %+v)", ok, tc.ok, got)
			}
			if !ok {
				return
			}
			got.Rest = "" // Rest is untrimmed trailing text; the other fields are the contract
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
