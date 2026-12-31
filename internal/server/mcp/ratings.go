// file: internal/server/mcp/ratings.go
// guid: 8092ea32-eb88-47a4-8513-cc810c0739fa

package mcp

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/readstatus"
)

const (
	maxRatings = 50
	// maxListNotes keeps a page of books short; get_book gives a note whole.
	maxListNotes = 200
)

// rating is one person's rating as tools show it.
type rating struct {
	Overall     *float64 `json:"overall,omitempty"`
	Story       *float64 `json:"story,omitempty"`
	Performance *float64 `json:"performance,omitempty"`
	Notes       string   `json:"notes,omitempty" jsonschema:"their note, cut short in lists"`
}

func ratingFrom(r *database.UserRating, notes int) *rating {
	if !r.Rated() {
		return nil
	}
	return &rating{Overall: r.Overall, Story: r.Story, Performance: r.Performance, Notes: cut(r.Notes, notes)}
}

func ratingOf(st *database.UserBookState, notes int) *rating {
	if st == nil {
		return nil
	}
	return ratingFrom(st.Rating, notes)
}

type rateOne struct {
	bookRef
	Overall     *float64 `json:"overall,omitempty" jsonschema:"stars for the book, 0 to 5 in half steps"`
	Story       *float64 `json:"story,omitempty" jsonschema:"stars for the story, 0 to 5 in half steps"`
	Performance *float64 `json:"performance,omitempty" jsonschema:"stars for the narration, 0 to 5 in half steps"`
	Notes       *string  `json:"notes,omitempty" jsonschema:"their note, at most 2000 characters; it replaces the old one"`
	Clear       []string `json:"clear,omitempty" jsonschema:"what to take back: overall, story, performance, notes, or all"`
}

func (r rateOne) edit() (database.RatingEdit, error) {
	e := database.RatingEdit{Overall: r.Overall, Story: r.Story, Performance: r.Performance, Notes: r.Notes}
	for _, what := range r.Clear {
		switch what {
		case "overall":
			e.ClearOverall = true
		case "story":
			e.ClearStory = true
		case "performance":
			e.ClearPerf = true
		case "notes":
			e.ClearNotes = true
		case "all":
			e.ClearOverall, e.ClearStory, e.ClearPerf, e.ClearNotes = true, true, true, true
		default:
			return e, refuse("clear takes overall, story, performance, notes or all.")
		}
	}
	switch {
	case e.ClearOverall && e.Overall != nil, e.ClearStory && e.Story != nil, e.ClearPerf && e.Performance != nil, e.ClearNotes && e.Notes != nil:
		return e, refuse("The same part is both given and cleared.")
	case e == (database.RatingEdit{}):
		return e, refuse("Give overall, story, performance, notes or clear.")
	}
	if err := e.Check(); err != nil {
		return e, refuse(err.Error() + ".")
	}
	return e, nil
}

type rateBooksIn struct {
	Books []rateOne `json:"books" jsonschema:"1 to 50 books, each with its own rating"`
}

type rated struct {
	ID     string  `json:"id"`
	Title  string  `json:"title"`
	Before *rating `json:"before,omitempty" jsonschema:"absent when it was not rated"`
	After  *rating `json:"after,omitempty" jsonschema:"absent when it is no longer rated"`
}

type rateBooksOut struct {
	Books []rated `json:"books"`
}

func rateBooks() Tool {
	return define(Tool{
		Name: "rate_books", Title: "Rate books", Group: GroupMine, Needs: []auth.Permission{auth.PermLibraryView}, Own: true, Destructive: true, Idempotent: true,
		Description: "Give books the person's own stars and note, for them only. Rate only what the person told you to, never your own opinion. A part you leave out stays as it is. When one book or rating is not right, none is changed. The answer gives each rating before and after: use before to undo. Rating a book does not mark it read.",
	}, func(c *Call, in rateBooksIn) (rateBooksOut, error) {
		out := rateBooksOut{Books: []rated{}}
		if len(in.Books) == 0 || len(in.Books) > maxRatings {
			return out, refuse(fmt.Sprintf("Give 1 to %d books.", maxRatings))
		}
		var bad []string
		books, edits := make([]*database.Book, len(in.Books)), make([]database.RatingEdit, len(in.Books))
		for i, one := range in.Books {
			var err error
			if edits[i], err = one.edit(); err == nil {
				books[i], err = c.book(one.bookRef)
			}
			if err == nil && slices.ContainsFunc(books[:i], func(b *database.Book) bool { return b != nil && b.ID == books[i].ID }) {
				err = refuse("It is in the call twice.")
			}
			if r, ok := errors.AsType[*refusal](err); ok {
				bad = append(bad, fmt.Sprintf("Book %d of the call: %s", i+1, r.msg))
			} else if err != nil {
				return out, err
			}
		}
		if len(bad) > 0 {
			return out, refuse("Nothing was changed.\n" + strings.Join(bad, "\n"))
		}
		for i, b := range books {
			before, err := c.state(b.ID)
			var after *database.UserRating
			if err == nil {
				after, err = readstatus.SetRating(c.Store, c.UserID, b.ID, edits[i])
			}
			if err != nil {
				if i == 0 {
					return out, err
				}
				mcpLog.Error("rate_books stopped after %d of %d books: %v", i, len(books), err)
				var done []string
				for _, r := range out.Books {
					done = append(done, r.Title)
				}
				return out, refuse(fmt.Sprintf("Only %d of %d books were rated (%s): the server failed at %q. Try the rest again.",
					i, len(books), strings.Join(done, "; "), b.Title))
			}
			out.Books = append(out.Books, rated{ID: b.ID, Title: b.Title, Before: ratingOf(before, database.MaxRatingNotes), After: ratingFrom(after, database.MaxRatingNotes)})
		}
		return out, nil
	})
}
