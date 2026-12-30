// file: internal/server/mcp/browse.go
// guid: 6aea15ff-63e0-4dec-9df1-0b801324107d

package mcp

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/readinghistory"
)

type browseIn struct {
	Kind       string `json:"kind" jsonschema:"authors, series, narrators or tags"`
	Contains   string `json:"contains,omitempty" jsonschema:"part of the name"`
	Unfinished bool   `json:"unfinished_only,omitempty" jsonschema:"series only: those the person has finished at least one book of, with books left to finish"`
	MostBooks  bool   `json:"most_books_first,omitempty" jsonschema:"order by number of books instead of by name"`
	Limit      int    `json:"limit,omitempty" jsonschema:"names per page, 1 to 100; 20 when absent"`
	Cursor     string `json:"cursor,omitempty" jsonschema:"next_cursor of the last answer, with every other argument unchanged"`
}

type browseRow struct {
	Name     string `json:"name"`
	Author   string `json:"author,omitempty"`
	Books    int    `json:"books,omitempty" jsonschema:"absent for narrators"`
	Finished int    `json:"i_finished,omitempty" jsonschema:"series: how many of them the person finished"`
}

type browseOut struct {
	Names []browseRow `json:"names"`
	Total int         `json:"total"`
	Note  string      `json:"note,omitempty"`
	Next  string      `json:"next_cursor,omitempty"`
}

func browse() Tool {
	return define(Tool{
		Name: "browse", Title: "Browse names", Group: GroupRead, Needs: []auth.Permission{auth.PermLibraryView}, ReadOnly: true,
		Description: "List the library's authors, series, narrators or tags, with book counts. Use a name with find_books to see its books.",
	}, func(c *Call, in browseIn) (browseOut, error) {
		out := browseOut{Names: []browseRow{}}
		limit, offset, err := window(in.Limit, in.Cursor)
		if err != nil {
			return out, err
		}
		if in.Unfinished && in.Kind != "series" {
			return out, refuse("unfinished_only is for kind series.")
		}
		if in.Unfinished && !c.SignedIn {
			return out, refuse("Nobody is signed in, so nothing is known to be finished.")
		}
		all, err := c.namesOf(in.Kind)
		if err != nil {
			return out, err
		}
		contains := strings.ToLower(strings.TrimSpace(in.Contains))
		all = slices.DeleteFunc(all, func(r browseRow) bool {
			return !strings.Contains(strings.ToLower(r.Name), contains) ||
				in.Unfinished && (r.Finished == 0 || r.Finished >= r.Books)
		})
		slices.SortStableFunc(all, func(a, b browseRow) int {
			if in.MostBooks && a.Books != b.Books {
				return b.Books - a.Books
			}
			return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		out.Total = len(all)
		rows, next := cutPage(all, limit, offset)
		out.Names, out.Next = append(out.Names, rows...), next
		if next != "" {
			out.Note = fmt.Sprintf("%d in all; contains shortens the list.", out.Total)
		}
		return out, nil
	})
}

// namesOf lists every name of a kind that has a book the caller may see.
func (c *Call) namesOf(kind string) ([]browseRow, error) {
	var rows []browseRow
	switch kind {
	case "authors":
		l, err := c.Names.AuthorList(c.Ctx)
		if err != nil || l == nil {
			return nil, err
		}
		for _, a := range l.Items {
			if a.BookCount > 0 {
				rows = append(rows, browseRow{Name: a.Name, Books: a.BookCount})
			}
		}
	case "series":
		l, err := c.Names.SeriesList(c.Ctx)
		if err != nil || l == nil {
			return nil, err
		}
		done, err := c.finishedBySeries()
		if err != nil {
			return nil, err
		}
		for _, s := range l.Items {
			if s.BookCount > 0 {
				rows = append(rows, browseRow{Name: s.Name, Author: s.AuthorName, Books: s.BookCount, Finished: done[s.ID]})
			}
		}
	case "narrators":
		l, err := c.Names.NarratorList(c.Ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range l {
			rows = append(rows, browseRow{Name: n.Name})
		}
	case "tags":
		tags, err := c.Library.ListAllUserTags()
		if err != nil {
			return nil, err
		}
		hidden, err := audiobooks.HiddenCreditsFrom(c.Ctx, c.Store)
		if err != nil {
			return nil, err
		}
		for _, t := range hidden.NarrowTags(tags) {
			rows = append(rows, browseRow{Name: t.Tag, Books: t.Count})
		}
	default:
		return nil, refuse("kind must be authors, series, narrators or tags.")
	}
	return rows, nil
}

// finishedBySeries counts the books of each series the person finished. Two
// copies of one number in a series count once.
func (c *Call) finishedBySeries() (map[int]int, error) {
	if !c.SignedIn {
		return nil, nil
	}
	res, err := readinghistory.For(c.Ctx, c.Store, nil, c.UserID, readinghistory.Filter{Statuses: []string{database.UserBookStatusFinished}})
	if err != nil {
		return nil, err
	}
	type place struct{ series, number int }
	seen, out := map[place]bool{}, map[int]int{}
	for _, r := range res.Rows {
		if r.SeriesID == nil {
			continue
		}
		if r.SeriesNumber != nil {
			p := place{*r.SeriesID, *r.SeriesNumber}
			if seen[p] {
				continue
			}
			seen[p] = true
		}
		out[*r.SeriesID]++
	}
	return out, nil
}
