// file: internal/books/store/user_rating.go
// guid: 3df1d8ab-cc70-404e-bc09-8890fffa224a

package store

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

// UserRating is one person's rating of one book: stars from 0 to 5 and a note.
// A nil field was not rated. A rating the person took back stays as a row with
// only RatedAt, so an older rating cannot come back over it.
type UserRating struct {
	Overall     *float64  `json:"overall,omitempty"`
	Story       *float64  `json:"story,omitempty"`
	Performance *float64  `json:"performance,omitempty"`
	Notes       string    `json:"notes,omitempty"`
	RatedAt     time.Time `json:"rated_at,omitzero"`
}

// MaxRatingNotes bounds UserRating.Notes, in characters.
const MaxRatingNotes = 2000

// Rated reports whether r holds a rating or a note. nil does not.
func (r *UserRating) Rated() bool {
	return r != nil && (r.Overall != nil || r.Story != nil || r.Performance != nil || r.Notes != "")
}

// Equal compares times as instants, so a rating that went through JSON equals
// the one written.
func (r *UserRating) Equal(o *UserRating) bool {
	if r == nil || o == nil {
		return r == o
	}
	return sameStars(r.Overall, o.Overall) && sameStars(r.Story, o.Story) && sameStars(r.Performance, o.Performance) &&
		r.Notes == o.Notes && r.RatedAt.Equal(o.RatedAt)
}

func sameStars(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// CombineRatings is one person's rating after two books, or two accounts,
// become one. The later rating stands and the earlier fills what it left open,
// unless the later one took the rating back. A tie keeps kept's.
func CombineRatings(kept, other *UserRating) *UserRating {
	switch {
	case other == nil:
		return kept
	case kept == nil:
		return other
	}
	later, earlier := kept, other
	if other.RatedAt.After(kept.RatedAt) {
		later, earlier = other, kept
	}
	if !later.Rated() {
		return later
	}
	out := *later
	if out.Overall == nil {
		out.Overall = earlier.Overall
	}
	if out.Story == nil {
		out.Story = earlier.Story
	}
	if out.Performance == nil {
		out.Performance = earlier.Performance
	}
	if out.Notes == "" {
		out.Notes = earlier.Notes
	}
	return &out
}

// RatingEdit changes parts of a rating: a nil field stays as it is, a Clear
// flag empties its field.
type RatingEdit = UpdateBookRatingRequest

// RatingError says what is wrong with a rating, for the person who gave it.
type RatingError struct{ Msg string }

func (e *RatingError) Error() string { return e.Msg }

// Check refuses stars that are not half steps from 0 to 5 and a note that is too
// long.
func (e RatingEdit) Check() error {
	for _, f := range []struct {
		name  string
		stars *float64
	}{{"overall", e.Overall}, {"story", e.Story}, {"performance", e.Performance}} {
		if f.stars != nil && (!(*f.stars >= 0 && *f.stars <= 5) || math.Round(*f.stars*2) != *f.stars*2) {
			return &RatingError{f.name + " must be from 0 to 5 in half steps"}
		}
	}
	if e.Notes != nil && utf8.RuneCountInString(*e.Notes) > MaxRatingNotes {
		return &RatingError{fmt.Sprintf("notes: at most %d characters", MaxRatingNotes)}
	}
	return nil
}

// Apply returns cur with e's changes, rated at now, and whether anything
// changed. cur is not modified.
func (e RatingEdit) Apply(cur *UserRating, now time.Time) (*UserRating, bool) {
	var next UserRating
	if cur != nil {
		next = *cur
	}
	stars := func(dst **float64, set *float64, clear bool) {
		switch {
		case clear:
			*dst = nil
		case set != nil:
			v := *set
			*dst = &v
		}
	}
	stars(&next.Overall, e.Overall, e.ClearOverall)
	stars(&next.Story, e.Story, e.ClearStory)
	stars(&next.Performance, e.Performance, e.ClearPerf)
	if e.ClearNotes {
		next.Notes = ""
	} else if e.Notes != nil {
		next.Notes = strings.TrimSpace(*e.Notes)
	}
	if next.Equal(cur) || (cur == nil && !next.Rated()) {
		return cur, false
	}
	next.RatedAt = now.UTC()
	return &next, true
}
