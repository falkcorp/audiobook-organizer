// file: internal/merge/visibility.go
// guid: 7d47dc62-e008-4b27-a96c-3920a2ef78a1

package merge

import (
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// strictVisibility is the narrowest "who may see this book" among the copies
// a merge or combine folds into one (internal/audience).
//
// Without it the book that stays visible kept only its own flags: merging a
// copy the owner hid or marked explicit into an unflagged survivor showed the
// book to everyone. A merge only ever narrows: the result is hidden if any
// copy was hidden, explicit if any copy was explicit, and shared only with the
// users every restricted copy was shared with.
type strictVisibility struct {
	restricted    bool
	hidden        bool
	explicit      bool
	explicitSetBy string
	sharedWith    []string
}

// strictestVisibility folds books' visibility flags. Nil entries are skipped.
func strictestVisibility(books []*database.Book) strictVisibility {
	var v strictVisibility
	first := true
	for _, b := range books {
		if b == nil {
			continue
		}
		explicit := b.Explicit != nil && *b.Explicit
		if !b.HiddenFromOthers && !explicit {
			continue
		}
		v.restricted = true
		v.hidden = v.hidden || b.HiddenFromOthers
		if explicit {
			if !v.explicit || b.ExplicitSetBy == database.ExplicitSetByOwner {
				v.explicitSetBy = b.ExplicitSetBy
			}
			v.explicit = true
		}
		if first {
			v.sharedWith = slices.Clone(b.SharedWith)
			first = false
		} else {
			v.sharedWith = slices.DeleteFunc(v.sharedWith, func(id string) bool {
				return !slices.Contains(b.SharedWith, id)
			})
		}
	}
	slices.Sort(v.sharedWith)
	if len(v.sharedWith) == 0 {
		v.sharedWith = nil
	}
	return v
}

// tighten narrows b to v. It never widens: an unrestricted v leaves b alone,
// a flag b already has stays, and b's shares only lose users.
func (v strictVisibility) tighten(b *database.Book) {
	if !v.restricted || b == nil {
		return
	}
	shared := v.sharedWith
	if b.HiddenFromOthers || b.Explicit != nil && *b.Explicit {
		// b is restricted itself: only users both sides share it with stay.
		shared = slices.DeleteFunc(slices.Clone(shared), func(id string) bool { return !slices.Contains(b.SharedWith, id) })
	}
	if v.hidden {
		b.HiddenFromOthers = true
	}
	if v.explicit && (b.Explicit == nil || !*b.Explicit) {
		on := true
		b.Explicit, b.ExplicitSetBy = &on, v.explicitSetBy
	}
	b.SharedWith = nil
	if len(shared) > 0 {
		b.SharedWith = slices.Clone(shared)
	}
}

// changes reports whether tighten would write anything to b.
func (v strictVisibility) changes(b *database.Book) bool {
	if !v.restricted || b == nil {
		return false
	}
	cp := *b
	v.tighten(&cp)
	return cp.HiddenFromOthers != b.HiddenFromOthers ||
		(cp.Explicit != nil) != (b.Explicit != nil) ||
		(cp.Explicit != nil && b.Explicit != nil && *cp.Explicit != *b.Explicit) ||
		!slices.Equal(cp.SharedWith, b.SharedWith)
}

// NarrowVisibility gives a book made from sources, or joining them as another
// copy, the narrowest visibility among them. Like a merge it only narrows b.
func NarrowVisibility(b *database.Book, sources ...*database.Book) {
	strictestVisibility(sources).tighten(b)
}
