// file: internal/applygate/near_miss_test.go
// guid: 912073b6-5e79-4b13-b7cc-cfe215038a93

package applygate

import (
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

func nearMissBook() database.Book {
	return database.Book{ID: "b1", Title: "Honor 5: Honor Reclaimed", Duration: new(33000),
		FilePath:         "/lib/Radclyffe/Honor 5_ Honor Reclaimed/Honor 5_ Honor Reclaimed.m4b",
		TranscribedTitle: new("Honor Reclaimed"), TranscribedAuthor: new("Radcliffe")}
}

func nearMissMatch() metafetch.MetadataCandidate {
	return metafetch.MetadataCandidate{Title: "Honor Reclaimed", Author: "Radclyffe", Series: "Honor", SeriesPosition: "5",
		DurationSec: 32940, Score: 1.5, ASIN: "B00TEST001", Source: "Audible"}
}

// misheardAuthor is a match whose title shares no word with the title heard,
// under an author heard one letter off.
func misheardAuthor(b *database.Book, c *metafetch.MetadataCandidate) {
	b.FilePath = "/lib/Aurora Rey/Honor 5_ Honor Reclaimed/Honor 5_ Honor Reclaimed.m4b"
	b.TranscribedTitle, b.TranscribedAuthor = new("Summers Cove"), new("Aurora Ray")
	c.Author, c.Narrator = "Aurora Rey", "Lisa Cordileone"
}

// seriesNamedBook is book 1 of a series named after it, titled by its author.
func seriesNamedBook(b *database.Book, c *metafetch.MetadataCandidate) {
	b.Title, b.TranscribedTitle, b.TranscribedAuthor, b.SeriesSequence = "Radclyffe", nil, nil, new(1)
	b.FilePath = "/lib/Radclyffe/The Honor Chronicles/Radclyffe/Radclyffe.m4b"
	c.Title, c.Subtitle, c.Series, c.SeriesPosition = "The Honor Chronicles", "Honor, Book 1", "The Honor Chronicles", "1"
}

// numberInTitle is a match with its series and volume in its title, for a book
// that has the volume in its series field alone.
func numberInTitle(b *database.Book, c *metafetch.MetadataCandidate) {
	b.Title, b.TranscribedTitle, b.TranscribedAuthor, b.SeriesSequence = "Radclyffe", nil, nil, new(2)
	b.FilePath = "/lib/Radclyffe/Honor Reclaimed - Honor/Radclyffe/Radclyffe.m4b"
	c.Title, c.Series, c.SeriesPosition = "Honor Reclaimed (Honor #2)", "Honor Series", "2"
}

func TestLiftNearMiss(t *testing.T) {
	stale := metafetch.ErrStaleMetadataCache
	cases := []struct {
		name      string
		edit      func(b *database.Book, c *metafetch.MetadataCandidate)
		identity  error
		explained bool
		lifts     bool
	}{
		{name: "a misheard author", lifts: true},
		{name: "a stale row the caller explains", identity: stale, explained: true, lifts: true},
		{name: "a stale row nobody explains", identity: stale},
		{name: "a wrong stored series number", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.SeriesSequence = new(1)
		}},
		{name: "length 1.5% off", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.DurationSec = 32500 }},
		{name: "no length on the match", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.DurationSec = 0 }},
		{name: "another language", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Language, c.Language = new("English"), "german"
		}},
		{name: "another ASIN on the book", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { b.ASIN = new("B00OTHER01") }},
		{name: "a review-only source", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Source = "Open Library" }},
		{name: "found by the series", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			c.SearchQuerySource = metafetch.SearchQuerySourceSeriesVolume
		}},
		{name: "a score below the floor", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Score = 0.5 }},
		{name: "another author", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Author = "Jane Roe" }},
		{name: "a title word we never saw", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Title = "Honor Reclaimed Again" }},
		{name: "only the series name", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Title = "Honor: A Story" }},
		{name: "the series name in front of the book's own", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			c.Title = "Honor: Reclaimed"
		}},
		{name: "the series name in front of another book's", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			c.Title = "Honor: Guarded"
		}},
		{name: "a dramatization of a GraphicAudio book", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.FilePath = "/lib/GraphicAudio [Radclyffe]/Honor 5_ Honor Reclaimed/Honor 5_ Honor Reclaimed.m4b"
			c.Title = "Honor Reclaimed (Dramatized Adaptation)"
		}},
		{name: "a dramatization of a book that is none", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			c.Title = "Honor Reclaimed (Dramatized Adaptation)"
		}},
		{name: "one part of a dramatization", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.FilePath = "/lib/GraphicAudio [Radclyffe]/Honor 1 of 5_ Honor Reclaimed/Honor 5_ Honor Reclaimed 1 3.m4b"
			c.Title = "Honor Reclaimed (1 of 3) [Dramatized Adaptation]"
		}},
		{name: "a folder named only for the author, the title one higher", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.TranscribedTitle = "Radclyffe", nil
			b.FilePath = "/lib/Radclyffe/Honor Reclaimed/Radclyffe/Radclyffe.m4b"
		}},
		{name: "the whole series name heard, the title misheard", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.TranscribedTitle, b.TranscribedAuthor = new("On a Wreck Claimed, The Honor Guard Series Book Five"), new("Radclyffe")
			c.Series = "Honor Guard"
		}},
		{name: "titled by the author, no folder with the title", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.TranscribedTitle = "Radclyffe", nil
			b.FilePath = "/lib/x/Honor Bound/Radclyffe/Radclyffe.m4b"
		}},
		{name: "a book and its author both named like the match", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.TranscribedTitle = "Zero History", nil
			b.FilePath = "/lib/x/Zero History/Zero History/01.mp3"
			c.Title, c.Author, c.Series, c.SeriesPosition = "Zero History", "Zero History", "", ""
		}},
		{name: "a one-word title heard as two", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.FilePath = "Earthside", "/lib/Radclyffe/Earthside/Earthside.m4b"
			b.TranscribedTitle, b.TranscribedAuthor = new("Earth Side, Quantum Earth Book Five"), new("Radclyffe")
			c.Title, c.Series = "Earthside", "Star"
		}},
		{name: "a possessive heard without its apostrophe", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.FilePath = "Dreamer's Throne 5", "/lib/Radclyffe/Dreamer's Throne 5/Dreamer's Throne 5.m4b"
			b.TranscribedTitle, b.TranscribedAuthor = new("The Dreamersthrone Five"), new("Radclyffe")
			c.Title, c.Series = "Dreamer's Throne 5", "Star"
		}},
		{name: "a short title inside other words", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.FilePath = "Reach", "/lib/Radclyffe/Reach/Reach.m4b"
			b.TranscribedTitle, b.TranscribedAuthor = new("Preacher"), new("Radclyffe")
			c.Title, c.Series = "Reach", "Star"
		}},
		{name: "the series name heard, only a number left of the title", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.Title, b.FilePath = "Honor Guard 5", "/lib/Radclyffe/Honor Guard 5/Honor Guard 5.m4b"
			b.TranscribedTitle, b.TranscribedAuthor = new("Tantor Audio Presents Honor Guard V"), new("Radclyffe")
			c.Title, c.Series = "Honor Guard 5", "Honor Guard"
		}},
		{name: "the first book named like its series, the volume agreed", lifts: true, edit: seriesNamedBook},
		{name: "a book named like its series, another volume", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			seriesNamedBook(b, c)
			b.SeriesSequence = new(2)
		}},
		{name: "a book named like its series, no volume of ours", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			seriesNamedBook(b, c)
			b.SeriesSequence = nil
		}},
		{name: "a book named like its series, no volume in the subtitle", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			seriesNamedBook(b, c)
			c.Subtitle = "A Novel"
		}},
		{name: "a volume number only our series field has", lifts: true, edit: numberInTitle},
		{name: "a volume number our series field contradicts", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			numberInTitle(b, c)
			b.SeriesSequence = new(3)
		}},
		{name: "a number in the title that is not the volume", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			numberInTitle(b, c)
			c.Title = "Honor Reclaimed 1944 (Honor #2)"
		}},
		{name: "a part the book is not", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Subtitle = "Part 3" }},
		{name: "a special edition", edit: func(b *database.Book, c *metafetch.MetadataCandidate) { c.Title = "Honor Reclaimed: Booktrack Edition" }},
		{name: "the audio names another volume", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.TranscribedTitle = new("Honor Reclaimed, Volume 3")
		}},
		{name: "the audio names another book by the author", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.TranscribedTitle, b.TranscribedAuthor = new("Summers Cove"), new("Radclyffe")
		}},
		{name: "the audio names another book that shares a series word", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.TranscribedTitle, b.TranscribedAuthor = new("Honor Bound"), new("Radclyffe")
		}},
		{name: "the audio names only the series", lifts: true, edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			b.TranscribedTitle, b.TranscribedAuthor = new("The Honor Series"), new("Radclyffe")
			c.Series = "Honor Series"
		}},
		{name: "another book, the author misheard, the narrator heard right", edit: func(b *database.Book, c *metafetch.MetadataCandidate) {
			misheardAuthor(b, c)
			b.TranscribedNarrator = new("Lisa Cordileone and Jo Smith")
		}},
		{name: "a title heard as other words, nobody heard right", lifts: true, edit: misheardAuthor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, c := nearMissBook(), nearMissMatch()
			if tc.edit != nil {
				tc.edit(&b, &c)
			}
			rt := database.ComputeBookRuntime(&b, nil)
			v := Evaluate(&b, nil, rt, &c, tc.identity)
			if v.Allowed {
				t.Fatal("the gate already allows this pair, so the case tests nothing")
			}
			got, ok := LiftNearMiss(v, &b, rt, &c, tc.explained)
			if ok != tc.lifts || got.Allowed != tc.lifts || (got.NearMiss != nil) != tc.lifts {
				t.Fatalf("lifted=%v allowed=%v near_miss=%+v, want %v; refusals %v", ok, got.Allowed, got.NearMiss, tc.lifts, v.AllRefusals(&c))
			}
		})
	}
}

// The folder above the book's own is read only when its own is just the author.
func TestNearMissOwnText_FolderAbove(t *testing.T) {
	for path, want := range map[string]bool{
		"/lib/Radclyffe/Honor Reclaimed/Radclyffe/Radclyffe.m4b":         true,
		"/lib/Radclyffe/Honor Reclaimed/Radclyffe":                       true,
		"/lib/Radclyffe/Honor Reclaimed/Honor Guarded/Honor Guarded.m4b": false,
	} {
		b, c := nearMissBook(), nearMissMatch()
		b.Title, b.FilePath = "x", path
		if got := strings.Contains(nearMissOwnText(&b, &c, ""), "Honor Reclaimed"); got != want {
			t.Errorf("%s: folder above read = %v, want %v", path, got, want)
		}
	}
}

// Two volumes of one series with the same title: only the audio tells them
// apart (2026-12-23, "The Retired S Ranked Adventurer").
func TestLiftNearMiss_HeardVolumeBeatsAnEqualTitle(t *testing.T) {
	b := database.Book{ID: "b1", Title: "The Retired S Ranked Adventurer", Duration: new(21300),
		FilePath:         "/lib/Wolfe Locke/The Retired S Ranked Adventurer/The Retired S Ranked Adventurer.m4b",
		TranscribedTitle: new("The Retired S-Ranked Adventurer, Volume 4"), TranscribedAuthor: new("Wolf Lock")}
	c := metafetch.MetadataCandidate{Title: "The Retired S Ranked Adventurer", Author: "Wolfe Locke, James Falcon",
		DurationSec: 21240, Score: 2, ASIN: "1666115665", Source: "Audible"}
	rt := database.ComputeBookRuntime(&b, nil)
	if _, ok := LiftNearMiss(Evaluate(&b, nil, rt, &c, nil), &b, rt, &c, false); ok {
		t.Fatal("a match for volume 1 was let through for a book whose audio says volume 4")
	}
}
