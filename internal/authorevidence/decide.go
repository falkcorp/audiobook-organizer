// file: internal/authorevidence/decide.go
// guid: d122b828-aeea-46d8-ae18-64c265caaa6b

package authorevidence

import (
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authority"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Candidate is one live author record that could be a book's main author.
type Candidate struct {
	ID    int
	Name  string
	ASINs []string
}

// Tier is which rule decided, best first.
type Tier string

const (
	// TierASIN: the applied metadata lists the candidate by Audible author id.
	TierASIN Tier = "audible_author_id"
	// TierApplied: the applied metadata lists the candidate by name.
	TierApplied Tier = "applied_metadata"
	// TierTag: the file tags name the candidate.
	TierTag Tier = "file_tag"
)

// Evidence is what a book's own metadata says about its authors.
type Evidence struct {
	Applied AppliedAuthors
	// Tags holds the names of each distinct artist or album-artist value the
	// book's files carry, in the value's order, the book's narrators left out.
	Tags [][]string
	// TaggedNarrators are the names left out of Tags because the book credits
	// them as narrator.
	TaggedNarrators []string
	// TagsUnread: a file of the book has no stored tags at all, so what its tags
	// say is unknown.
	TagsUnread bool
}

// Verdict is Decide's answer. Winner is 0 when nobody wins outright; Why always
// says what decided, or what tied or was missing.
type Verdict struct {
	Winner int
	Tier   Tier
	Why    string
	// TagDisagrees: the winner is not named by the file tags, so the next scan
	// of an unlocked field may read the tag back.
	TagDisagrees bool
}

// artistTagKeys are the raw tag keys, lower case, that name a file's artist or
// album artist across the tag readers (normalized names, ID3 frames, MP4 atoms).
var artistTagKeys = map[string]bool{
	"artist": true, "album_artist": true, "albumartist": true, "album artist": true,
	"tpe1": true, "tpe2": true, "©art": true, "aart": true,
}

// artistKey is a raw tag key as artistTagKeys spells it. The © of an MP4 atom is
// the byte 0xA9, which is not UTF-8: stored as JSON it became U+FFFD.
func artistKey(k string) string {
	return strings.Replace(strings.ToLower(k), "\ufffd", "©", 1)
}

type bookFilesReader interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// Read gathers a book's evidence.
func Read(store any, book *database.Book) (Evidence, error) {
	applied, err := Applied(store, book)
	if err != nil {
		return Evidence{}, err
	}
	ev := Evidence{Applied: applied}
	fr, ok := database.AsCapability[bookFilesReader](store)
	if !ok {
		return ev, nil
	}
	files, err := fr.GetBookFiles(book.ID)
	if err != nil {
		return Evidence{}, fmt.Errorf("read files of %s: %w", book.ID, err)
	}
	// An artist tag often holds the reader. A name the book credits as narrator
	// says nothing about who wrote it.
	narrators := map[string]bool{}
	for _, n := range authorcredit.LooseParts(deref(book.Narrator)) {
		narrators[util.FoldKey(n)] = true
	}
	seen := map[string]bool{}
	for i := range files {
		ev.TagsUnread = ev.TagsUnread || files[i].RawTags == ""
		for k, v := range files[i].RawTags.All() {
			if !artistTagKeys[artistKey(k)] || seen[v] {
				continue
			}
			seen[v] = true
			var names []string
			for _, n := range authorcredit.LooseParts(v) {
				switch fk := util.FoldKey(n); {
				case fk == "":
				case !narrators[fk]:
					names = append(names, n)
				case !slices.Contains(ev.TaggedNarrators, n):
					ev.TaggedNarrators = append(ev.TaggedNarrators, n)
				}
			}
			if len(names) > 0 {
				ev.Tags = append(ev.Tags, names)
			}
		}
	}
	slices.SortFunc(ev.Tags, slices.Compare) // map order: one answer per state
	slices.Sort(ev.TaggedNarrators)
	return ev, nil
}

// Decide picks the book's main author among cands, or nobody.
//
// The applied metadata's authors are read in the provider's order and the first
// one who is a candidate wins: by Audible author id, else by name. A name match
// is refused when the listed author has an id and the candidate a different one,
// or when more than one live record carries the name (live counts them by
// util.FoldKey): those are namesakes. Metadata that lists none of the candidates
// contradicts them all, so the tags are not asked. Without applied metadata the
// file tags decide when they agree on one candidate. A tag never picks a name that
// is nobody's (NamesPerson) or a known reader's (OnlyNarrates); the applied metadata may, because some books really
// are credited to "Various Authors".
//
// lookup supplies the Audible id of a listed author the provider gave none for,
// when the authority lists hold exactly one at tier O or A. The authority lists
// alone never pick a winner: they prove a candidate is a real author, not that
// they wrote this book.
//
// The caller leaves placeholders and combined records out of cands.
func Decide(cands []Candidate, ev Evidence, live func(foldKey string) int, lookup authority.Lookup) Verdict {
	v := decide(cands, ev, live, lookup)
	if v.Winner != 0 && len(ev.Tags) > 0 {
		v.TagDisagrees = true
		for _, c := range cands {
			if c.ID == v.Winner && tagsName(ev.Tags, util.FoldKey(c.Name)) {
				v.TagDisagrees = false
			}
		}
	}
	return v
}

func decide(cands []Candidate, ev Evidence, live func(string) int, lookup authority.Lookup) Verdict {
	namesakes := func(name string, matches int) (string, bool) {
		if n := max(matches, live(util.FoldKey(name))); n > 1 {
			return fmt.Sprintf("%d authors in the library are named %q", n, name), true
		}
		return "", false
	}
	var listed []string
	for _, l := range ev.Applied.Authors {
		listed = append(listed, l.Name)
		asin := l.ASIN
		if asin == "" {
			asin = authorityASIN(lookup, l.Name)
		}
		if asin != "" {
			for _, c := range cands {
				if slices.ContainsFunc(c.ASINs, func(a string) bool { return strings.EqualFold(a, asin) }) {
					return Verdict{Winner: c.ID, Tier: TierASIN, Why: fmt.Sprintf("%s lists %q, Audible author %s", ev.Applied.Source, l.Name, asin)}
				}
			}
		}
		same := byName(cands, util.FoldKey(l.Name))
		if len(same) == 0 {
			continue
		}
		if why, tie := namesakes(l.Name, len(same)); tie {
			return Verdict{Why: fmt.Sprintf("%s lists %q, but %s", ev.Applied.Source, l.Name, why)}
		}
		if asin != "" && len(same[0].ASINs) > 0 {
			return Verdict{Why: fmt.Sprintf("%s lists %q as Audible author %s, but the record of that name (id %d) is another Audible author",
				ev.Applied.Source, l.Name, asin, same[0].ID)}
		}
		return Verdict{Winner: same[0].ID, Tier: TierApplied, Why: fmt.Sprintf("%s lists %q", ev.Applied.Source, l.Name)}
	}
	if len(listed) > 0 {
		return Verdict{Why: fmt.Sprintf("%s lists %s, none of the candidates", ev.Applied.Source, strings.Join(listed, ", "))}
	}

	var tagged []Candidate
	for _, names := range ev.Tags {
		for _, n := range names {
			if clean, ok := authorjunk.CleanedName(n); ok {
				n = clean // a tagger's sort prefix: "zzJim Butcher"
			}
			if !NamesPerson(n) || OnlyNarrates(lookup, n) {
				continue
			}
			same := byName(cands, util.FoldKey(n))
			if len(same) == 0 {
				continue
			}
			for _, c := range same {
				if !slices.ContainsFunc(tagged, func(t Candidate) bool { return t.ID == c.ID }) {
					tagged = append(tagged, c)
				}
			}
			break // the value's first candidate is its main author
		}
	}
	switch len(tagged) {
	case 0:
		return Verdict{Why: ev.Applied.Missing + "; the file tags name none of the candidates"}
	case 1:
		if why, tie := namesakes(tagged[0].Name, 1); tie {
			return Verdict{Why: fmt.Sprintf("%s; the file tags name %q, but %s", ev.Applied.Missing, tagged[0].Name, why)}
		}
		return Verdict{Winner: tagged[0].ID, Tier: TierTag, Why: fmt.Sprintf("%s; the file tags name %q", ev.Applied.Missing, tagged[0].Name)}
	}
	return Verdict{Why: ev.Applied.Missing + "; the file tags name more than one of the candidates"}
}

// NamesPerson reports whether name can be one person's: not a stand-in
// ("Audiobook", "Various"), a title, a studio, a part marker, or a name behind a
// tagger's mark ("zzJim Butcher").
func NamesPerson(name string) bool {
	if ok, _ := personname.IsPlausibleAuthorName(name); !ok {
		return false
	}
	if _, marked := authorjunk.CleanedName(name); marked {
		return false
	}
	return !personname.HasPartTrackMarker(name) && !authorjunk.ClassifyName(name).Junk()
}

// OnlyNarrates reports whether the authority lists know name as a narrator and
// not as an author.
func OnlyNarrates(lookup authority.Lookup, name string) bool {
	e := lookup.Person(name)
	return e.Qualifies(authority.RoleNarrator) && !e.Qualifies(authority.RoleAuthor)
}

func byName(cands []Candidate, key string) []Candidate {
	var out []Candidate
	for _, c := range cands {
		if key != "" && util.FoldKey(c.Name) == key {
			out = append(out, c)
		}
	}
	return out
}

func tagsName(tags [][]string, key string) bool {
	return slices.ContainsFunc(tags, func(names []string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return util.FoldKey(n) == key })
	})
}

// authorityASIN is the one Audible author id the authority lists tie to name at
// tier O or A, "" when they hold none, several, or weaker evidence.
func authorityASIN(lookup authority.Lookup, name string) string {
	e := lookup.Person(name)
	if e == nil || e.HomonymASINs || len(e.ASINs) != 1 || !e.Qualifies(authority.RoleAuthor) ||
		(e.Tier != authority.TierO && e.Tier != authority.TierA) {
		return ""
	}
	return strings.ToUpper(e.ASINs[0])
}
