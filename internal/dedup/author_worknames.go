// file: internal/dedup/author_worknames.go
// guid: f347a881-48f6-44ca-bb70-8034f507e36a

package dedup

import (
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// WorkNamedAuthors returns the ids of author records that the library says
// are a work, not a person: the name is the title of other authors' books or
// the name of a series ("Wyrd Sisters", "Cobra Alliance", "Mythos"; 2026-12-21
// prod survey), or every book the record is primary on is titled with the
// name itself. It asks authorjunk.Classify with that evidence.
//
// A person-shaped name that is also credited with a book whose title and
// series are not the name is kept: the series and title tables hold swapped
// fields too (a series named "Brandon Sanderson"), and hiding a real author
// from the dupes page is worse than showing a junk one. The junk-author fixer
// in Repairs judges every record with fuller evidence; this only keeps the
// dupes page to people.
//
// So is one Audible or the owner's lists know as an author (known), or that carries
// an Audible author id: his books may all be filed under a co-author, or under a
// swapped row (prod 2026-12-22: "Richard Dawkins", "C.J. Cherryh").
//
// A book counts as the record's own other work only when its title is a real
// title of something else: not the name with a part number ("Wyrd Sisters
// 03") and not a track or file label ("Track 1").
//
// Books are matched on their primary author id. One pass over books and
// series; no per-author scan.
func WorkNamedAuthors(authors []database.Author, books []database.BookCore, series []database.Series, known authority.Lookup) map[int]bool {
	seriesName := make(map[int]string, len(series))
	for _, s := range series {
		seriesName[s.ID] = util.FoldKey(s.Name)
	}
	type use struct{ titleBy, seriesBy map[int]int }
	byKey := map[string]*use{}
	at := func(k string) *use {
		u := byKey[k]
		if u == nil {
			u = &use{titleBy: map[int]int{}, seriesBy: map[int]int{}}
			byKey[k] = u
		}
		return u
	}
	type own struct{ books, named int }
	owned := map[int]*own{}
	nameKey := make(map[int]string, len(authors))
	for _, a := range authors {
		nameKey[a.ID] = util.FoldKey(a.Name)
	}
	for _, b := range books {
		author := 0
		if b.AuthorID != nil {
			author = *b.AuthorID
		}
		tk := util.FoldKey(b.Title)
		sk := ""
		if b.SeriesID != nil {
			sk = seriesName[*b.SeriesID]
		}
		if tk != "" {
			at(tk).titleBy[author]++
		}
		if sk != "" {
			at(sk).seriesBy[author]++
		}
		if author != 0 {
			o := owned[author]
			if o == nil {
				o = &own{}
				owned[author] = o
			}
			o.books++
			if k := nameKey[author]; k != "" && (tk == k || sk == k || !realWorkTitle(b.Title, k)) {
				o.named++
			}
		}
	}
	out := map[int]bool{}
	for _, a := range authors {
		k := nameKey[a.ID]
		u := byKey[k]
		o := owned[a.ID]
		if k == "" || (u == nil && o == nil) {
			continue
		}
		var ev authorjunk.Evidence
		if u != nil {
			for id, n := range u.titleBy {
				if id != a.ID {
					ev.TitleOfOtherAuthor += n
				}
			}
			for id, n := range u.seriesBy {
				if id != a.ID {
					ev.SeriesOfOtherAuthor += n
				}
			}
		}
		ev.OwnTitles = o != nil && o.books > 0 && o.named == o.books
		if !authorjunk.Classify(a.Name, ev).Junk() {
			continue
		}
		if personname.LooksLikePersonName(a.Name) && ((o != nil && o.books > o.named) || len(a.ASINs) > 0 || provenAuthor(known, a.Name)) {
			continue
		}
		out[a.ID] = true
	}
	return out
}

// provenAuthor reports whether the authority lists hold name as an author on
// Audible's or the owner's word.
func provenAuthor(known authority.Lookup, name string) bool {
	e := known.Person(name)
	return e.Qualifies(authority.RoleAuthor) && (e.Tier == authority.TierO || e.Tier == authority.TierA)
}

// realWorkTitle reports whether title names a work other than the author key
// k: not k followed by a part number or label, and not itself a label.
func realWorkTitle(title, k string) bool {
	tk := util.FoldKey(title)
	if tk == "" || strings.HasPrefix(tk, k) {
		return false
	}
	return !personname.IsLoneMarkerPhrase(title) && !personname.HasPartTrackMarker(title)
}
