// file: internal/plugins/maintenance/cover_twins.go
// guid: 376bf16d-2743-4f4b-86db-3661fb9c07ce

package maintenance

import (
	"fmt"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
)

// coverTwins finds other entries of a book that have a cover. An entry is the
// same book when it is
//   - in the same version group with the same real title, and no length says
//     otherwise (coverLengthFits);
//   - in the same version group with the same length, when one of the two titles
//     is junk or a narrator credit; or
//   - outside it, with the same real title, author and length.
//
// Being in one group is not enough: of 1,699 pairs (2026-12-23) 81 have the same
// length under two real titles, and "Appalachian Overthrow" shares a group with
// "Tale of the Thunderbolt".
//
// It is a snapshot, read only after it is built, so workers share it.
type coverTwins struct {
	byGroup map[string][]database.BookCore
	byWork  map[string][]database.BookCore
}

func loadCoverTwins(store t6g3CoverBookReader) (*coverTwins, error) {
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	t := &coverTwins{byGroup: map[string][]database.BookCore{}, byWork: map[string][]database.BookCore{}}
	for i := range all {
		b := all[i]
		if b.IsRetired() || dcStr(b.CoverURL) == "" {
			continue
		}
		if g := dcStr(b.VersionGroupID); g != "" {
			t.byGroup[g] = append(t.byGroup[g], b)
		}
		if k := coverWorkKey(b.Title, b.AuthorID); k != "" {
			t.byWork[k] = append(t.byWork[k], b)
		}
	}
	return t, nil
}

// coverWorkKey is a real title with its author row, or "".
func coverWorkKey(title string, authorID *int) string {
	k := realTitleKey(title)
	if authorID == nil || k == "" {
		return ""
	}
	return fmt.Sprintf("%d %s", *authorID, k)
}

// realTitleKey folds a title for comparison; "" for a junk title or a narrator
// credit ("read by narrator"), which name no book.
func realTitleKey(title string) string {
	if metadata.ClassifyJunkTitle(title) != metadata.JunkNone || metadata.IsCreditSeriesName(title) {
		return ""
	}
	return personname.LettersKey(title)
}

// coverLengthFits reports whether two lengths can belong to one book: they are
// equal, one is unknown, or one entry holds the recording two or three times.
func coverLengthFits(a, b *int) bool {
	if a == nil || b == nil || *a <= 0 || *b <= 0 {
		return true
	}
	short, long := min(*a, *b), max(*a, *b)
	for n := 1; n <= 3; n++ {
		if part := short * n; sameLength(&part, &long) {
			return true
		}
	}
	return false
}

// sameLength reports whether two known lengths differ by at most 1%.
func sameLength(a, b *int) bool {
	if a == nil || b == nil || *a <= 0 || *b <= 0 {
		return false
	}
	return 100*max(*a-*b, *b-*a) <= max(*a, *b)
}

// of returns b's twins, those of its own version group first.
func (t *coverTwins) of(b *database.Book) []database.BookCore {
	pick := func(from []database.BookCore, same func(*database.BookCore) bool) []database.BookCore {
		var out []database.BookCore
		for i := range from {
			if from[i].ID != b.ID && same(&from[i]) {
				out = append(out, from[i])
			}
		}
		slices.SortFunc(out, func(x, y database.BookCore) int {
			// The same length first: that is the same recording.
			if a, c := sameLength(b.Duration, x.Duration), sameLength(b.Duration, y.Duration); a != c {
				if a {
					return -1
				}
				return 1
			}
			return strings.Compare(x.ID, y.ID)
		})
		return out
	}
	var out []database.BookCore
	work := coverWorkKey(b.Title, b.AuthorID)
	if g := dcStr(b.VersionGroupID); g != "" {
		title := realTitleKey(b.Title)
		out = pick(t.byGroup[g], func(o *database.BookCore) bool {
			other := realTitleKey(o.Title)
			if title == "" || other == "" {
				return sameLength(b.Duration, o.Duration)
			}
			return title == other && coverLengthFits(b.Duration, o.Duration)
		})
	}
	if work != "" {
		out = append(out, pick(t.byWork[work], func(o *database.BookCore) bool { return sameLength(b.Duration, o.Duration) })...)
	}
	return out
}
