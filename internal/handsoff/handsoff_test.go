// file: internal/handsoff/handsoff_test.go
// version: 1.0.0
// guid: 3a9d6b15-c8e2-4f70-b1a4-6d0e92c7f358
// last-edited: 2026-12-04

package handsoff

import "testing"

func TestManualOnly_NamesTheFirstFieldThatTrips(t *testing.T) {
	cases := []struct {
		name      string
		in        Fields
		wantField string
	}{
		{"path", Fields{Paths: []string{"/lib/Big Finish/Hush.m4b"}}, FieldPath},
		{"series", Fields{SeriesName: "Torchwood"}, FieldSeries},
		{"title", Fields{Title: "Doctor Who: The Killing Joke"}, FieldTitle},
		{"publisher", Fields{Publisher: "Big Finish Productions"}, FieldPublisher},
		{"author", Fields{Authors: []string{"Bruce Wayne", "Big Finish Productions"}}, FieldAuthor},
		{"narrator", Fields{Narrators: []string{"Big Finish Productions"}}, FieldNarrator},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			field, value, ok := ManualOnly(tc.in)
			if !ok || field != tc.wantField || value == "" {
				t.Fatalf("ManualOnly = (%q, %q, %t), want field %q", field, value, ok, tc.wantField)
			}
		})
	}
}

func TestManualOnly_NeutralBookIsNotHeld(t *testing.T) {
	in := Fields{
		Paths:      []string{"/lib/Gotham/The Dark Knight.m4b", ""},
		SeriesName: "Gotham Central",
		Title:      "Batman: Year One",
		Publisher:  "DC",
		Authors:    []string{"Bruce Wayne"},
		Narrators:  []string{"Alfred Pennyworth"},
	}
	if field, value, ok := ManualOnly(in); ok {
		t.Fatalf("a neutral book was held by %s %q", field, value)
	}
	if ManualOnlyCredit("") || ManualOnlyPath("", "") {
		t.Fatal("an empty value must never match")
	}
}

func TestITunesPath(t *testing.T) {
	if !ITunesPath("/lib/Gotham/books/itunes/Hush/Hush.m4b") {
		t.Fatal("a file under books/itunes/** is iTunes")
	}
	if ITunesPath("/lib/Gotham/books/Hush/Hush.m4b") || ITunesPath("") {
		t.Fatal("a plain library path is not iTunes")
	}
	if !AnyITunesPath([]string{"/lib/a.m4b", "/lib/Gotham/books/itunes/b.m4b"}) || AnyITunesPath(nil) {
		t.Fatal("AnyITunesPath must be true for any member and false for none")
	}
}
