// file: internal/server/mcp/reading.go
// guid: e0dcfd40-8748-4a90-a624-d6ce87e73081

package mcp

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/readinghistory"
	"github.com/falkcorp/audiobook-organizer/internal/readstatus"
)

type myReadingIn struct {
	Status   []string `json:"status,omitempty" jsonschema:"any of finished, in_progress, abandoned, unstarted; finished when absent"`
	From     string   `json:"finished_from,omitempty" jsonschema:"first day, such as 2026-01-01"`
	To       string   `json:"finished_to,omitempty" jsonschema:"last day, included"`
	TimeZone string   `json:"time_zone,omitempty" jsonschema:"the zone those days are in, such as America/New_York; UTC when absent"`
	Library  bool     `json:"library_only,omitempty" jsonschema:"leave out books the person read elsewhere"`
	Limit    int      `json:"limit,omitempty" jsonschema:"books per page, 1 to 100; 20 when absent"`
	Cursor   string   `json:"cursor,omitempty" jsonschema:"next_cursor of the last answer, with every other argument unchanged"`
}

type readRow struct {
	ID        string     `json:"id,omitempty" jsonschema:"absent for a book read elsewhere"`
	Title     string     `json:"title"`
	Authors   []string   `json:"authors,omitempty"`
	Series    string     `json:"series,omitempty"`
	Number    string     `json:"number_in_series,omitempty"`
	Narrators []string   `json:"narrators,omitempty"`
	Hours     float64    `json:"hours,omitempty"`
	Status    string     `json:"status"`
	Finished  *time.Time `json:"finished_at,omitempty" jsonschema:"absent when the date is not known"`
	Active    *time.Time `json:"last_activity_at,omitempty"`
	Progress  int        `json:"progress_percent"`
	Elsewhere bool       `json:"read_elsewhere,omitempty"`
	Rating    *rating    `json:"my_rating,omitempty"`
}

type myReadingOut struct {
	Books   []readRow `json:"books"`
	Total   int       `json:"total"`
	Undated int       `json:"finished_without_a_date" jsonschema:"finished books whose date is not known; a date range leaves them out"`
	Note    string    `json:"note,omitempty"`
	Next    string    `json:"next_cursor,omitempty"`
}

func myReading() Tool {
	return define(Tool{
		Name: "my_reading", Title: "My reading history", Group: GroupRead, Needs: []auth.Permission{auth.PermLibraryView}, Own: true, ReadOnly: true,
		Description: "What the person has read and when, newest first. Finish dates are only known for books finished since 2026-09-13 or given by the person, so a date range can miss books: always pass on finished_without_a_date.",
	}, func(c *Call, in myReadingIn) (myReadingOut, error) {
		out := myReadingOut{Books: []readRow{}}
		f := readinghistory.Filter{Elsewhere: !in.Library}
		for _, s := range in.Status {
			if !slices.Contains(readinghistory.Statuses, s) {
				return out, refuse("status must be any of " + strings.Join(readinghistory.Statuses, ", ") + ".")
			}
			if !slices.Contains(f.Statuses, s) {
				f.Statuses = append(f.Statuses, s)
			}
		}
		loc, err := time.LoadLocation(in.TimeZone)
		if err != nil || in.TimeZone == "Local" {
			return out, refuse("time_zone must be a name such as America/New_York.")
		}
		for _, b := range []struct {
			day  string
			to   *time.Time
			days int
		}{{in.From, &f.FinishedFrom, 0}, {in.To, &f.FinishedTo, 1}} {
			if b.day == "" {
				continue
			}
			d, err := time.ParseInLocation(time.DateOnly, b.day, loc)
			if err != nil {
				return out, refuse("Dates must be days such as 2026-01-31.")
			}
			*b.to = d.AddDate(0, 0, b.days)
		}
		limit, offset, err := window(in.Limit, in.Cursor)
		if err != nil {
			return out, err
		}
		res, err := readinghistory.For(c.Ctx, c.Store, c.Elsewhere, c.UserID, f)
		if err != nil {
			return out, err
		}
		out.Total, out.Undated = len(res.Rows), res.Undated
		var notes []string
		if res.Undated > 0 && in.From+in.To != "" {
			notes = append(notes, fmt.Sprintf("%d finished books have no known date and are not in this list.", res.Undated))
		}
		if res.MissingBooks > 0 {
			notes = append(notes, fmt.Sprintf("%d books are no longer in the library and are not in this list.", res.MissingBooks))
		}
		if res.Unreadable > 0 {
			notes = append(notes, fmt.Sprintf("%d records could not be read.", res.Unreadable))
		}
		var rows []readinghistory.Row
		if rows, out.Next = cutPage(res.Rows, limit, offset); out.Next != "" {
			notes = append(notes, fmt.Sprintf("%d in all; finished_from, finished_to or status shorten the list.", out.Total))
		}
		out.Note = strings.Join(notes, " ")
		for _, r := range rows {
			row := readRow{ID: r.BookID, Title: r.Title, Authors: r.Authors, Series: r.Series, Narrators: r.Narrators, Hours: hours(r.DurationSeconds),
				Status: r.Status, Finished: r.FinishedAt, Active: r.LastActivityAt, Progress: r.ProgressPct, Elsewhere: r.Source == readinghistory.SourceElsewhere,
				Rating: ratingFrom(r.Rating, maxListNotes)}
			if r.SeriesNumber != nil {
				row.Number = strconv.Itoa(*r.SeriesNumber)
			}
			out.Books = append(out.Books, row)
		}
		return out, nil
	})
}

// marks are the words mark_books takes, and the status each stores. "" goes
// back to the status worked out from listening.
var marks = map[string]string{
	"read": database.UserBookStatusFinished, "unread": database.UserBookStatusUnstarted,
	"reading": database.UserBookStatusInProgress, "abandoned": database.UserBookStatusAbandoned, "automatic": "",
}

const maxMarks = 50

type markBooksIn struct {
	Books    []bookRef `json:"books" jsonschema:"1 to 50 books"`
	Status   string    `json:"status" jsonschema:"read, unread, reading, abandoned, or automatic to go back to what listening shows"`
	Finished string    `json:"finished_on,omitempty" jsonschema:"the day they were finished, such as 2024-07-31, only with status read. Without it a new finish is dated now and a known date is kept"`
}

type mark struct {
	Status   string     `json:"status"`
	Finished *time.Time `json:"finished_at,omitempty"`
	Progress int        `json:"progress_percent"`
}

type marked struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Before mark   `json:"before"`
	After  mark   `json:"after"`
}

type markBooksOut struct {
	Books []marked `json:"books"`
}

func markOf(st *database.UserBookState) mark {
	if st == nil {
		return mark{Status: database.UserBookStatusUnstarted}
	}
	return mark{Status: cmp.Or(st.Status, database.UserBookStatusUnstarted), Finished: st.FinishedAt, Progress: st.ProgressPct}
}

func markBooks() Tool {
	return define(Tool{
		Name: "mark_books", Title: "Mark books read or unread", Group: GroupMine, Needs: []auth.Permission{auth.PermLibraryView}, Own: true, Destructive: true, Idempotent: true,
		Description: "Set the person's own reading status of books, for them only. When one book is not found, none is changed. Marking a book anything but read drops its finish date; the listening position always stays. The answer gives the status before and after: tell the person which finish date was used, and use before to undo.",
	}, func(c *Call, in markBooksIn) (markBooksOut, error) {
		out := markBooksOut{Books: []marked{}}
		status, ok := marks[in.Status]
		if !ok {
			return out, refuse("status must be read, unread, reading, abandoned or automatic.")
		}
		var on *time.Time
		if in.Finished != "" {
			at, err := readstatus.ParseFinishedOn(in.Finished, time.Now())
			if err != nil {
				return out, refuse(err.Error() + ".")
			}
			if status != database.UserBookStatusFinished {
				return out, refuse("finished_on only goes with status read.")
			}
			on = &at
		}
		books, err := c.resolve(in.Books, maxMarks)
		if err != nil {
			return out, err
		}
		for _, b := range books {
			before, err := c.state(b.ID)
			var after *database.UserBookState
			if err == nil {
				after, err = readstatus.SetManualStatusAt(c.Store, c.UserID, b.ID, status, on)
			}
			if err != nil {
				if len(out.Books) == 0 {
					return out, err
				}
				var done []string
				for _, m := range out.Books {
					done = append(done, m.Title)
				}
				mcpLog.Error("mark_books stopped after %d of %d books: %v", len(done), len(books), err)
				return out, refuse(fmt.Sprintf("Only %d of %d books were marked (%s): the server failed at %q. Try the rest again.",
					len(done), len(books), strings.Join(done, "; "), b.Title))
			}
			out.Books = append(out.Books, marked{ID: b.ID, Title: b.Title, Before: markOf(before), After: markOf(after)})
		}
		return out, nil
	})
}
