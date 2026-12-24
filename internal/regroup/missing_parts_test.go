// file: internal/regroup/missing_parts_test.go
// guid: 0e2d8049-4a3f-4e81-bf1e-ac8ed6150639

package regroup

import (
	"fmt"
	"testing"
)

func TestRecommend_LoosePiecesAreNotCombined(t *testing.T) {
	const dir = shatterRoot + "/Author/The Long Tide/"
	originals := func(sec int, names ...string) (books []ShatterBook) {
		for i, name := range names {
			books = append(books, ShatterBook{FilePath: fmt.Sprintf("%s%02d.mp3", dir, i+1), OriginalName: name, DurationSec: sec})
		}
		return books
	}
	numbers := func(format string, ns ...int) (names []string) {
		for _, n := range ns {
			names = append(names, fmt.Sprintf(format, n))
		}
		return names
	}
	titled := originals(1200, "", "", "", "", "")
	for i, n := range []int{3, 9, 17, 18, 40} {
		titled[i].Title = fmt.Sprintf("The Long Tide - %d", n)
	}
	chapters := originals(3000, "150.mp3", "150.mp3")
	chapters[0].Title, chapters[1].Title = "The Long Tide - 1", "The Long Tide - 2"
	inFolders := func(sec int, ns ...int) []ShatterBook {
		books := originals(sec, make([]string, len(ns))...)
		for i, n := range ns {
			books[i].FilePath = fmt.Sprintf("%sThe Long Tide - %d/The Long Tide.mp3", dir, n)
			books[i].OriginalName, books[i].Title = "150.mp3", "The Long Tide"
		}
		return books
	}
	unknown := originals(1000, "", "", "", "", "", "")
	unknown[5].DurationSec = 0

	cases := []struct {
		name  string
		books []ShatterBook
		want  string
	}{
		{"every part", originals(1200, numbers("%02d Tide.mp3", 1, 2, 3, 4, 5)...), ActionCombine},
		{"counting from 0", originals(1200, numbers("%02d Tide.mp3", 0, 1, 2, 3, 4)...), ActionCombine},
		{"gaps", originals(1200, numbers("%02d Tide.mp3", 1, 4, 9, 12, 30)...), ActionInsufficientEvidence},
		{"the end is missing", originals(1200, numbers("Tide %03d of 012.mp3", 1, 2, 3, 4, 5)...), ActionInsufficientEvidence},
		{"gaps in the titles", titled, ActionInsufficientEvidence},
		{"a gap an unnumbered file can fill", originals(1500, "01 Tide.mp3", "02 Tide.mp3", "04 Tide.mp3", "Tide.mp3"), ActionCombine},
		{"most files have no number", originals(2000, "09 Tide.mp3", "Intro.mp3", "Tide.mp3"), ActionCombine},
		{"the number is the book's", originals(1500, "Tide 7.mp3", "Tide 7.mp3", "Tide 7.mp3", "Tide 7.mp3", "Tide 7.mp3"), ActionCombine},
		{"disc and track in one number", originals(1200, numbers("%d Tide.mp3", 101, 102, 103, 201, 202)...), ActionCombine},
		{"a disc is missing", originals(1200, numbers("%d Tide.mp3", 101, 102, 103, 301, 302)...), ActionInsufficientEvidence},
		{"too short for a book", originals(400, "", "", "", ""), ActionInsufficientEvidence},
		{"one length unknown", unknown, ActionCombine},
		{"one file under two names", originals(3000, "Tide.mp3", "Tide.mp3"), ActionVersionGroup},
		{"two chapters that had one file name", chapters, ActionCombine},
		{"every chapter in its own folder", inFolders(3000, 1, 2, 3), ActionCombine},
		{"two chapter folders of a longer book", inFolders(3000, 10, 109), ActionInsufficientEvidence},
		{"the first chapter folders are missing", inFolders(3000, 3, 4, 5), ActionInsufficientEvidence},
		{"one track twice", originals(3000, "Tide a.mp3", "Tide a.mp3", "Tide b.mp3"), ActionInsufficientEvidence},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m []memberInfo
			for _, b := range tc.books {
				m = append(m, memberInfo{book: b, structure: "flat"})
			}
			got, reason := recommendAction(gatherEvidence(m, 1, len(m), "flat"), m, 1)
			if got != tc.want {
				t.Fatalf("action=%q, want %q (%s)", got, tc.want, reason)
			}
		})
	}
}
