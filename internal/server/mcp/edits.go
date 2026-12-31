// file: internal/server/mcp/edits.go
// guid: 19d220d7-b8c2-4ade-8058-5d319b2c79b8

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/langnorm"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Editor changes books as the web app does. An error made with Refuse is for
// the person; any other is logged.
type Editor interface {
	Matcher
	Undoer
	Save(ctx context.Context, bookID string, payload map[string]any) (Files, error)
	// WritesFiles is whether a change of this book reaches its audio files.
	WritesFiles(b *database.Book) bool
	Record(e Edit)
	// Edits are a person's own, newest first.
	Edits(ctx context.Context, userID string, limit int) ([]Edit, error)
}

// Matcher finds a book's record in the metadata sources and applies it.
type Matcher interface {
	FindMatches(ctx context.Context, bookID, query, author string) ([]metafetch.MetadataCandidate, error)
	// MatchProblem says why a record cannot be applied, "" when it can.
	MatchProblem(bookID string, m *metafetch.MetadataCandidate) (string, error)
	PreviewMatch(bookID string, m metafetch.MetadataCandidate) (*metafetch.ApplyPreview, error)
	ApplyMatch(ctx context.Context, bookID string, m metafetch.MetadataCandidate) (Files, error)
}

// Undoer takes changes back. UndoField and UndoMatch only change the library;
// FinishUndo follows them.
type Undoer interface {
	UndoField(ctx context.Context, bookID, field string) (*metafetch.UndoApplyResult, error)
	UndoMatch(ctx context.Context, bookID string) (*metafetch.UndoApplyResult, error)
	FinishUndo(ctx context.Context, bookID string, since time.Time) (Files, error)
}

// Files is where a saved change is not yet.
type Files struct {
	Pending bool // still being written
	Behind  bool // something was not written; the log has the reason
}

func (f Files) note() string {
	switch {
	case f.Behind:
		return "Saved in the library, but not completely: the server's log says what is missing."
	case f.Pending:
		return "Saved; the audio files are still being written."
	}
	return "Saved."
}

// Edit is one change an AI app made for a person.
type Edit struct {
	At     time.Time `json:"at"`
	UserID string    `json:"-"`
	Via    string    `json:"via,omitempty"`
	BookID string    `json:"book_id"`
	What   string    `json:"what"`
	Title  string    `json:"title,omitempty"` // filled in on reading, for a book the person may see
}

// EditStore is what the edit tools read directly.
type EditStore interface {
	database.MetadataFieldStateReader
	GetAuthorByName(name string) (*database.Author, error)
	GetSeriesByName(name string, authorID *int) (*database.Series, error)
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
}

// details are a book's editable fields as text, by the names the tools use.
type details map[string]string

// field is one editable field: its name in the tools, in the field locks and in
// the history.
type field struct{ name, lock, history string }

// fields is every field an AI app may change, in the order they are shown and
// undone: a series before the number in it.
var fields = []field{
	{"title", database.FieldKeyTitle, database.FieldKeyTitle},
	{"authors", database.FieldKeyAuthorName, database.HistoryFieldAuthor},
	{"narrators", database.FieldKeyNarrator, database.FieldKeyNarrator},
	{"series", database.FieldKeySeriesName, database.HistoryFieldSeries},
	{"number_in_series", database.FieldKeySeriesPosition, database.HistoryFieldSeriesNo},
	{"year", database.FieldKeyAudiobookReleaseYear, database.FieldKeyAudiobookReleaseYear},
	{"language", database.FieldKeyLanguage, database.FieldKeyLanguage},
	{"genre", database.FieldKeyGenre, database.FieldKeyGenre},
	{"publisher", database.FieldKeyPublisher, database.FieldKeyPublisher},
	{"description", database.FieldKeyDescription, database.FieldKeyDescription},
	{"isbn10", database.FieldKeyISBN10, database.FieldKeyISBN10},
	{"isbn13", database.FieldKeyISBN13, database.FieldKeyISBN13},
	{"asin", database.FieldKeyASIN, database.FieldKeyASIN},
}

func fieldNames() string {
	var names []string
	for _, f := range fields {
		names = append(names, f.name)
	}
	return strings.Join(names, ", ")
}

type change struct {
	Field string `json:"field"`
	Old   string `json:"old"`
	New   string `json:"new"`
}

// diff lists what differs, long text cut short.
func diff(before, after details) []change {
	out := []change{}
	for _, f := range fields {
		if o, n := before[f.name], after[f.name]; o != n {
			out = append(out, change{f.name, cut(o, maxDescription), cut(n, maxDescription)})
		}
	}
	return out
}

func changed(cs []change) string {
	var names []string
	for _, c := range cs {
		names = append(names, strings.ReplaceAll(c.Field, "_", " "))
	}
	return strings.Join(names, ", ")
}

const nameSep = "; "

// details reads a book's fields, and who its authors are.
func (c *Call) details(b *database.Book) (details, []database.Author, error) {
	authors, err := c.Store.GetAuthorsByBookIDs(c.Ctx, []string{b.ID})
	if err != nil {
		return nil, nil, fmt.Errorf("authors: %w", err)
	}
	narrators, err := c.Store.GetNarratorsByBookIDs(c.Ctx, []string{b.ID})
	if err != nil {
		return nil, nil, fmt.Errorf("narrators: %w", err)
	}
	d := details{"title": b.Title, "number_in_series": seriesNumber(b), "language": str(b.Language), "genre": str(b.Genre),
		"publisher": str(b.Publisher), "description": str(b.Description), "isbn10": str(b.ISBN10), "isbn13": str(b.ISBN13), "asin": str(b.ASIN)}
	if y := b.AudiobookReleaseYear; y != nil && *y != 0 {
		d["year"] = strconv.Itoa(*y)
	}
	var names []string
	for _, a := range authors[b.ID] {
		names = append(names, a.Name)
	}
	for _, e := range c.Library.EnrichAudiobooksWithNames([]database.Book{*b}) {
		d["series"] = str(e.SeriesName)
		if len(names) == 0 && str(e.AuthorName) != "" {
			names = []string{*e.AuthorName}
		}
	}
	d["authors"] = strings.Join(names, nameSep)
	names = nil
	for _, n := range narrators[b.ID] {
		names = append(names, n.Name)
	}
	if len(names) == 0 && str(b.Narrator) != "" {
		names = util.SplitCreditNames(*b.Narrator)
	}
	d["narrators"] = strings.Join(names, nameSep)
	return d, authors[b.ID], nil
}

type editFields struct {
	Title       *string  `json:"title,omitempty"`
	Authors     []string `json:"authors,omitempty" jsonschema:"every author in order, one person per entry. This replaces the whole list, so keep the ones that stay"`
	Narrators   []string `json:"narrators,omitempty" jsonschema:"every narrator, one person per entry. This replaces the whole list"`
	Series      *string  `json:"series,omitempty" jsonschema:"empty takes the book out of its series. Moving to another series drops the number unless you give one"`
	Number      *string  `json:"number_in_series,omitempty" jsonschema:"such as 3 or 2.5; empty clears it"`
	Year        *int     `json:"year,omitempty" jsonschema:"when this recording came out; 0 clears it"`
	Language    *string  `json:"language,omitempty"`
	Genre       *string  `json:"genre,omitempty"`
	Publisher   *string  `json:"publisher,omitempty"`
	Description *string  `json:"description,omitempty"`
	ISBN        *string  `json:"isbn,omitempty" jsonschema:"10 or 13 digits; empty clears both"`
	ASIN        *string  `json:"asin,omitempty" jsonschema:"Audible's 10-character id; empty clears it"`
}

type previewEditIn struct {
	Book    bookRef    `json:"book"`
	Changes editFields `json:"changes" jsonschema:"only the fields to change. An empty text clears a field"`
}

type editPreview struct {
	ID       string    `json:"preview_id" jsonschema:"give this to apply_book_edit once the person agrees"`
	Expires  time.Time `json:"expires_at"`
	BookID   string    `json:"book_id"`
	Title    string    `json:"title"`
	Changes  []change  `json:"changes"`
	Creates  []string  `json:"creates,omitempty" jsonschema:"people and series the library does not have yet"`
	Locked   []string  `json:"locked,omitempty" jsonschema:"fields a person already set by hand"`
	Skipped  []string  `json:"skipped_locked,omitempty" jsonschema:"fields this record would change but a person locked; they stay as they are"`
	Files    bool      `json:"writes_audio_files" jsonschema:"whether the tags in the audio files change too"`
	Reminder string    `json:"note"`
}

// pendingEdit is a previewed change waiting for its yes.
type pendingEdit struct {
	bookID  string
	before  details
	payload map[string]any               // an edit by hand
	match   *metafetch.MetadataCandidate // or a provider's record
	want    details                      // what an edit by hand should leave
}

const maxPreviews = 20

func (c *Call) keep(b *database.Book, p pendingEdit, changes []change) editPreview {
	p.bookID = b.ID
	id, until := c.previews.put(c.UserID, p)
	return editPreview{ID: id, Expires: until, BookID: b.ID, Title: b.Title, Changes: changes, Files: c.Editor.WritesFiles(b),
		Reminder: "Nothing is saved yet. Show the person these changes; everyone who uses the library sees them."}
}

var editPerms = []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata}

func previewBookEdit() Tool {
	return define(Tool{
		Name: "preview_book_edit", Title: "Preview an edit of a book", Group: GroupEdits, Needs: editPerms, Own: true, ReadOnly: true,
		Description: "Check an edit of one book's details and show old and new values. Saves nothing: apply_book_edit does, with the preview_id, within 10 minutes. Edited fields are locked against automatic metadata updates.",
	}, func(c *Call, in previewEditIn) (editPreview, error) {
		b, err := c.book(in.Book)
		if err != nil {
			return editPreview{}, err
		}
		before, authors, err := c.details(b)
		if err != nil {
			return editPreview{}, err
		}
		p := pendingEdit{before: before}
		var creates []string
		if p.payload, p.want, creates, err = c.plan(b, before, authors, in.Changes); err != nil {
			return editPreview{}, err
		}
		changes := diff(before, p.want)
		if len(changes) == 0 {
			return editPreview{}, refuse("The book already says that; there is nothing to change.")
		}
		locks, err := database.LoadFieldLocks(c.Store, b.ID)
		if err != nil {
			return editPreview{}, err
		}
		out := c.keep(b, p, changes)
		out.Creates = creates
		for _, f := range fields {
			if locks.Locked(f.lock) && before[f.name] != p.want[f.name] {
				out.Locked = append(out.Locked, f.name)
			}
		}
		return out, nil
	})
}

// people checks a list of names, each of which must be one person.
func people(what string, names []string) ([]string, error) {
	var out []string
	for _, raw := range names {
		name, ok := personname.CleanAuthorNameForCreation(raw)
		if !ok {
			return nil, refuse(fmt.Sprintf("%q does not look like a person's name.", raw))
		}
		if len(util.SplitCreditNames(name)) != 1 {
			return nil, refuse(fmt.Sprintf("%q names several people. Give each one an entry of %s.", raw, what))
		}
		if !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, name) }) {
			out = append(out, name)
		}
	}
	return out, nil
}

// plan turns the wanted changes into what the update service takes, and what
// the book will say. Fields that already say so are left out.
func (c *Call) plan(b *database.Book, before details, authors []database.Author, in editFields) (payload map[string]any, want details, creates []string, err error) {
	payload, want = map[string]any{}, maps.Clone(before)
	text := func(name, key string, v *string) {
		if v == nil {
			return
		}
		if t := strings.TrimSpace(*v); t != before[name] {
			payload[key], want[name] = t, t
		}
	}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return nil, nil, nil, refuse("A book needs a title.")
	}
	text("title", "title", in.Title)
	text("genre", "genre", in.Genre)
	text("publisher", "publisher", in.Publisher)
	text("description", "description", in.Description)
	if in.Language != nil {
		text("language", "language", new(langnorm.Name(*in.Language)))
	}

	// A series belongs to its first author; -1 is one the edit makes.
	seriesAuthor := b.AuthorID
	if in.Authors != nil {
		names, err := people("authors", in.Authors)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(names) == 0 {
			return nil, nil, nil, refuse("A book needs an author. Give at least one.")
		}
		var first *database.Author
		for i, name := range names {
			a, err := c.Store.GetAuthorByName(name)
			if err == nil && a == nil {
				a, err = authorcredit.FindByAlias(c.Store, name)
			}
			if err != nil {
				return nil, nil, nil, fmt.Errorf("author: %w", err)
			}
			if a == nil {
				creates = append(creates, "author "+name)
				continue
			}
			if names[i] = a.Name; i == 0 {
				first = a
			}
		}
		if list := strings.Join(names, nameSep); list != before["authors"] {
			want["authors"] = list
			if seriesAuthor = new(-1); first != nil {
				seriesAuthor = &first.ID
			}
			joined := strings.Join(names, " & ")
			if !slices.Equal(util.SplitCreditNames(joined), names) {
				return nil, nil, nil, refuse("Those author names cannot be told apart once joined; a person has to set them in the web app.")
			}
			if len(names) == 1 && first != nil && len(authors) > 0 {
				// By id: the update service takes the name of the first author
				// alone for "unchanged", which is what the web form sends for a
				// book with several.
				payload["author_id"] = first.ID
			} else {
				payload["author_name"] = joined
			}
		}
	}
	if in.Narrators != nil {
		names, err := people("narrators", in.Narrators)
		if err != nil {
			return nil, nil, nil, err
		}
		if list := strings.Join(names, nameSep); list != before["narrators"] {
			joined := strings.Join(names, ", ")
			if len(names) > 0 && !slices.Equal(util.SplitCreditNames(joined), names) {
				joined = strings.Join(names, " & ")
			}
			payload["narrator"], want["narrators"] = joined, list
		}
	}

	if in.Series != nil {
		text("series", "series_name", in.Series)
		if name := want["series"]; name != before["series"] {
			if name != "" {
				s, err := c.Store.GetSeriesByName(name, seriesAuthor)
				if err != nil {
					return nil, nil, nil, fmt.Errorf("series: %w", err)
				}
				if s == nil {
					creates = append(creates, "series "+name)
				}
			}
			if before["series"] != "" && !strings.EqualFold(name, before["series"]) {
				want["number_in_series"] = ""
			}
		}
	}
	if in.Number != nil {
		n := strings.TrimSpace(*in.Number)
		if n != "" {
			if f, err := strconv.ParseFloat(n, 64); err != nil || f < 0 || f > 100000 {
				return nil, nil, nil, refuse("number_in_series must be a number such as 3 or 2.5.")
			}
			if want["series"] == "" {
				return nil, nil, nil, refuse("The book is in no series, so it cannot have a number in one. Give series too.")
			}
		}
		if want["number_in_series"] = n; n != before["number_in_series"] || want["series"] != before["series"] {
			payload["series_position"] = n
		}
	}
	if in.Year != nil {
		switch y := *in.Year; {
		case y == 0:
			if before["year"] != "" {
				payload["overrides"] = map[string]any{database.FieldKeyAudiobookReleaseYear: map[string]any{"value": nil, "locked": true}}
				want["year"] = ""
			}
		case y < 1850 || y > time.Now().Year()+2:
			return nil, nil, nil, refuse("That is not a year a recording can have come out in.")
		default:
			if s := strconv.Itoa(y); s != before["year"] {
				payload["audiobook_release_year"], want["year"] = y, s
			}
		}
	}
	if in.ISBN != nil {
		n := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(*in.ISBN))
		switch {
		case n == "":
			text("isbn10", "isbn10", &n)
			text("isbn13", "isbn13", &n)
		case len(n) == 10 && digits(n[:9]) && (n[9] == 'X' || digits(n[9:])):
			text("isbn10", "isbn10", &n)
		case len(n) == 13 && digits(n):
			text("isbn13", "isbn13", &n)
		default:
			return nil, nil, nil, refuse("isbn must be 10 or 13 digits.")
		}
	}
	if in.ASIN != nil {
		a := strings.ToUpper(strings.TrimSpace(*in.ASIN))
		if a != "" && (len(a) != 10 || strings.ContainsFunc(a, func(r rune) bool { return (r < '0' || r > '9') && (r < 'A' || r > 'Z') })) {
			return nil, nil, nil, refuse("asin must be 10 letters and digits.")
		}
		text("asin", "asin", &a)
	}
	return payload, want, creates, nil
}

func digits(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
}

const (
	maxMatchRows    = 10
	maxKeptMatches  = 100
	searchesPerMin  = 10
	maxMatchDetails = 300
)

// foundMatch is a provider's record find_metadata showed for one book.
type foundMatch struct {
	bookID string
	record metafetch.MetadataCandidate
}

type findMetadataIn struct {
	Book   bookRef `json:"book"`
	Title  string  `json:"search_title,omitempty" jsonschema:"what to search for when the book's own title is wrong"`
	Author string  `json:"search_author,omitempty"`
}

type matchRow struct {
	ID          string  `json:"match_id"`
	Title       string  `json:"title"`
	Author      string  `json:"author,omitempty"`
	Narrator    string  `json:"narrator,omitempty"`
	Series      string  `json:"series,omitempty"`
	Number      string  `json:"number_in_series,omitempty"`
	Year        int     `json:"year,omitempty"`
	Publisher   string  `json:"publisher,omitempty"`
	Language    string  `json:"language,omitempty"`
	Hours       float64 `json:"hours,omitempty"`
	ASIN        string  `json:"asin,omitempty"`
	ISBN        string  `json:"isbn,omitempty"`
	Source      string  `json:"source"`
	Description string  `json:"description_untrusted,omitempty"`
	Problem     string  `json:"cannot_be_applied,omitempty" jsonschema:"why preview_metadata_match would refuse it"`
}

type findMetadataOut struct {
	BookID  string     `json:"book_id"`
	Title   string     `json:"title"`
	Matches []matchRow `json:"matches"`
	Note    string     `json:"note,omitempty"`
}

func findMetadata() Tool {
	return define(Tool{
		Name: "find_metadata", Title: "Look a book up online", Group: GroupEdits, Needs: editPerms, Own: true, ReadOnly: true,
		Description: "Ask Audible and other providers for records of one book, best first. Compare narrator and hours with the book before choosing: a different edition is a different record. preview_metadata_match takes a match_id. At most 10 searches a minute.",
	}, func(c *Call, in findMetadataIn) (findMetadataOut, error) {
		b, err := c.book(in.Book)
		if err != nil {
			return findMetadataOut{}, err
		}
		if !c.searches.take(c.UserID) {
			return findMetadataOut{}, refuse("That is 10 searches in a minute. Wait a moment.")
		}
		found, err := c.Editor.FindMatches(c.Ctx, b.ID, strings.TrimSpace(in.Title), strings.TrimSpace(in.Author))
		if err != nil {
			return findMetadataOut{}, err
		}
		out := findMetadataOut{BookID: b.ID, Title: b.Title, Matches: []matchRow{}}
		if len(found) == 0 {
			out.Note = "Nothing was found. Try search_title with a shorter or corrected title."
		}
		for _, m := range found[:min(len(found), maxMatchRows)] {
			problem, err := c.Editor.MatchProblem(b.ID, &m)
			if err != nil {
				return findMetadataOut{}, err
			}
			row := matchRow{Title: m.Title, Author: m.Author, Narrator: m.Narrator, Series: m.Series, Number: m.SeriesPosition, Year: m.Year,
				Publisher: m.Publisher, Language: m.Language, ASIN: m.ASIN, ISBN: m.ISBN13, Source: m.Source, Description: cut(m.Description, maxMatchDetails), Problem: problem}
			if row.ISBN == "" {
				row.ISBN = m.ISBN
			}
			if m.DurationSec > 0 {
				row.Hours = hours(&m.DurationSec)
			}
			row.ID, _ = c.matches.put(c.UserID, foundMatch{b.ID, m})
			out.Matches = append(out.Matches, row)
		}
		return out, nil
	})
}

// matchFields are the tools' names of the fields an apply names otherwise.
var matchFields = map[string]string{"author": "authors", "narrator": "narrators", "series_position": "number_in_series", "audiobook_release_year": "year",
	database.FieldKeyAuthorName: "authors", database.FieldKeySeriesName: "series"}

func previewMetadataMatch() Tool {
	type in struct {
		Match string `json:"match_id" jsonschema:"from find_metadata"`
	}
	return define(Tool{
		Name: "preview_metadata_match", Title: "Preview taking over an online record", Group: GroupEdits, Needs: editPerms, Own: true, ReadOnly: true,
		Description: "Show what a record from find_metadata would change on its book. Saves nothing: apply_book_edit does, with the preview_id. Fields a person locked stay as they are, and so does the cover.",
	}, func(c *Call, in in) (editPreview, error) {
		m, ok := c.matches.get(c.UserID, in.Match, false)
		if !ok {
			return editPreview{}, refuse("There is no such match, or it is older than 10 minutes. Run find_metadata again.")
		}
		b, err := c.book(bookRef{ID: m.bookID})
		if err != nil {
			return editPreview{}, err
		}
		before, _, err := c.details(b)
		if err != nil {
			return editPreview{}, err
		}
		p, err := c.Editor.PreviewMatch(b.ID, m.record)
		if err != nil {
			return editPreview{}, err
		}
		named := func(f string) string {
			if n, ok := matchFields[f]; ok {
				return n
			}
			return f
		}
		after := maps.Clone(before)
		for _, f := range p.Changes {
			switch name := named(f.Field); name {
			case "authors", "narrators":
				after[name] = strings.Join(util.SplitCreditNames(f.New), nameSep)
			case "language":
				after[name] = langnorm.Name(f.New)
			default:
				after[name] = f.New
			}
		}
		changes := diff(before, after) // only what these tools show: no cover
		if len(changes) == 0 {
			return editPreview{}, refuse("That record would change nothing on this book.")
		}
		out := c.keep(b, pendingEdit{before: before, match: &m.record}, changes)
		for _, f := range p.SkippedLocked {
			if f != "cover_url" {
				out.Skipped = append(out.Skipped, named(f))
			}
		}
		return out, nil
	})
}

type editDone struct {
	BookID  string   `json:"book_id"`
	Title   string   `json:"title"`
	Changes []change `json:"changes" jsonschema:"what the book said before and says now"`
	Note    string   `json:"note"`
}

func applyBookEdit() Tool {
	type in struct {
		Preview string `json:"preview_id"`
	}
	return define(Tool{
		Name: "apply_book_edit", Title: "Save a previewed edit", Group: GroupEdits, Needs: editPerms, Own: true, Destructive: true,
		Description: "Save what preview_book_edit or preview_metadata_match showed, once the person agreed to it. Everyone who uses the library sees the change. Each preview works once. undo_book_edit takes it back.",
	}, func(c *Call, in in) (editDone, error) {
		p, ok := c.previews.get(c.UserID, in.Preview, true)
		if !ok {
			return editDone{}, refuse("There is no such preview: it was used, or it is older than 10 minutes. Preview the change again.")
		}
		b, err := c.book(bookRef{ID: p.bookID})
		if err != nil {
			return editDone{}, err
		}
		now, _, err := c.details(b)
		if err != nil {
			return editDone{}, err
		}
		if moved := diff(p.before, now); len(moved) > 0 {
			var sb strings.Builder
			sb.WriteString("Nothing was saved: the book changed since the preview. Preview it again.")
			for _, m := range moved {
				fmt.Fprintf(&sb, "\n- %s: %q is now %q", m.Field, cut(m.Old, maxMatchDetails), cut(m.New, maxMatchDetails))
			}
			return editDone{}, refuse(sb.String())
		}
		var files Files
		if p.match != nil {
			files, err = c.Editor.ApplyMatch(c.Ctx, b.ID, *p.match)
		} else {
			files, err = c.Editor.Save(c.Ctx, b.ID, p.payload)
		}
		if err != nil {
			return editDone{}, err
		}
		out, err := c.done(b, now, files)
		if err != nil {
			return editDone{}, err
		}
		if p.match != nil {
			c.recordEdit(b.ID, "Took over a record from "+p.match.Source)
		} else {
			c.recordEdit(b.ID, "Changed "+changed(out.Changes))
			var other []string
			for _, d := range out.Changes {
				if p.want[d.Field] != d.New && cut(p.want[d.Field], maxDescription) != d.New {
					other = append(other, d.Field)
				}
			}
			if len(other) > 0 {
				out.Note += " The library wrote " + strings.Join(other, ", ") + " differently than the preview said; see changes."
			}
		}
		return out, nil
	})
}

// done says what a saved change did, read back from the library.
func (c *Call) done(b *database.Book, before details, files Files) (editDone, error) {
	out := editDone{BookID: b.ID, Note: files.note()}
	saved, err := c.Store.GetBookByID(b.ID)
	if err == nil && saved == nil {
		err = errors.New("the book is gone")
	}
	if err != nil {
		return out, fmt.Errorf("saved, but %s was not read back: %w", b.ID, err)
	}
	after, _, err := c.details(saved)
	if err != nil {
		return out, fmt.Errorf("saved, but %s was not read back: %w", b.ID, err)
	}
	out.Title, out.Changes = saved.Title, diff(before, after)
	return out, nil
}

func (c *Call) recordEdit(bookID, what string) {
	c.Editor.Record(Edit{At: time.Now().UTC(), UserID: c.UserID, Via: c.Via, BookID: bookID, What: what})
}

type historyIn struct {
	Book  bookRef `json:"book"`
	Limit int     `json:"limit,omitempty" jsonschema:"changes to list, 1 to 100; 20 when absent"`
}

type historyRow struct {
	At      time.Time `json:"at"`
	By      string    `json:"by,omitempty" jsonschema:"absent for a job, and for changes before 2026-12-30"`
	Via     string    `json:"via,omitempty"`
	Kind    string    `json:"kind" jsonschema:"manual is a person's edit, undo took a change back; anything else is a record taken over or a job"`
	Source  string    `json:"source,omitempty"`
	Changes []change  `json:"changes"`
}

type historyOut struct {
	BookID string       `json:"book_id"`
	Title  string       `json:"title"`
	Items  []historyRow `json:"history" jsonschema:"newest first"`
}

func historyText(v *string) string {
	if v == nil {
		return ""
	}
	var x any
	if json.Unmarshal([]byte(*v), &x) != nil || x == nil {
		return ""
	}
	return cut(fmt.Sprint(x), maxMatchDetails)
}

func bookHistory() Tool {
	return define(Tool{
		Name: "book_history", Title: "What changed on a book", Group: GroupEdits, Needs: editPerms, Own: true, ReadOnly: true,
		Description: "The changes of one book's details, newest first: when, by whom, old and new values.",
	}, func(c *Call, in historyIn) (historyOut, error) {
		b, err := c.book(in.Book)
		if err != nil {
			return historyOut{}, err
		}
		limit, _, err := window(in.Limit, "")
		if err != nil {
			return historyOut{}, err
		}
		rows, err := c.Store.GetBookChangeHistory(b.ID, 1000)
		if err != nil {
			return historyOut{}, fmt.Errorf("history: %w", err)
		}
		slices.SortStableFunc(rows, func(a, b database.MetadataChangeRecord) int { return b.ChangedAt.Compare(a.ChangedAt) })
		names := map[string]string{"series_position_raw": "number_in_series"}
		for _, f := range fields {
			names[f.history] = f.name
		}
		out := historyOut{BookID: b.ID, Title: b.Title, Items: []historyRow{}}
		for _, r := range rows {
			name, ok := names[r.Field]
			if !ok {
				continue
			}
			row := historyRow{At: r.ChangedAt, Kind: r.ChangeType, Source: r.Source}
			if r.By != nil {
				row.By, row.Via = r.By.Name, r.By.Via
			}
			ch := change{name, historyText(r.PreviousValue), historyText(r.NewValue)}
			// Rows of one change share their time.
			if n := len(out.Items); n > 0 && out.Items[n-1].At.Equal(row.At) && out.Items[n-1].Kind == row.Kind {
				last := &out.Items[n-1]
				if i := slices.IndexFunc(last.Changes, func(o change) bool { return o.Field == name }); i < 0 {
					last.Changes = append(last.Changes, ch)
				} else if r.Field == "series_position_raw" { // as typed: 2.5, not 2
					last.Changes[i] = ch
				}
				continue
			}
			if len(out.Items) == limit {
				break
			}
			row.Changes = []change{ch}
			out.Items = append(out.Items, row)
		}
		return out, nil
	})
}

type undoIn struct {
	Book   bookRef  `json:"book"`
	Fields []string `json:"fields,omitempty" jsonschema:"take back the newest change of each of these fields, named as in book_history"`
	Match  bool     `json:"last_match,omitempty" jsonschema:"take back the last record that was taken over, all its fields"`
}

func undoBookEdit() Tool {
	return define(Tool{
		Name: "undo_book_edit", Title: "Take back an edit", Group: GroupEdits, Needs: editPerms, Own: true, Destructive: true,
		Description: "Put back what a book said before its newest change: of the fields you name, or of the last online record taken over. A field someone changed since is left alone. Look at book_history first: the newest change may be another person's, and then ask.",
	}, func(c *Call, in undoIn) (editDone, error) {
		if in.Match == (len(in.Fields) > 0) {
			return editDone{}, refuse("Give either fields or last_match.")
		}
		for _, name := range in.Fields {
			if !slices.ContainsFunc(fields, func(f field) bool { return f.name == name }) {
				return editDone{}, refuse("There is no field " + name + ". Use " + fieldNames() + ".")
			}
		}
		b, err := c.book(in.Book)
		if err != nil {
			return editDone{}, err
		}
		before, _, err := c.details(b)
		if err != nil {
			return editDone{}, err
		}
		started := time.Now()
		var left []string
		undone := 0
		if in.Match {
			res, err := c.Editor.UndoMatch(c.Ctx, b.ID)
			if err != nil {
				return editDone{}, err
			}
			undone = len(res.Reverted)
			for _, f := range slices.Concat(res.ChangedSince, res.Locked, res.Failed) {
				left = append(left, f+" was changed since or cannot be put back")
			}
		}
		for _, f := range fields {
			if !slices.Contains(in.Fields, f.name) {
				continue
			}
			res, err := c.Editor.UndoField(c.Ctx, b.ID, f.history)
			if r, ok := errors.AsType[*refusal](err); ok {
				left = append(left, f.name+": "+r.msg)
				continue
			}
			if err != nil {
				if undone == 0 {
					return editDone{}, err
				}
				mcpLog.Error("undo of %s stopped after %d fields: %v", f.name, undone, err)
				left = append(left, f.name+": the server failed")
				break
			}
			undone += len(res.Reverted)
		}
		if undone == 0 {
			return editDone{}, refuse(strings.TrimSpace("Nothing was put back. " + strings.Join(left, " ")))
		}
		files, err := c.Editor.FinishUndo(c.Ctx, b.ID, started)
		if err != nil {
			return editDone{}, err
		}
		out, err := c.done(b, before, files)
		if err != nil {
			return editDone{}, err
		}
		if len(left) > 0 {
			out.Note += " Not put back: " + strings.Join(left, "; ")
		}
		c.recordEdit(b.ID, "Took back a change of "+changed(out.Changes))
		return out, nil
	})
}
