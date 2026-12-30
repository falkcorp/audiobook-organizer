// file: internal/server/mcp/playlists.go
// guid: 4369c4c8-6244-47a0-b18a-7735e0161ec4

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/playlist"
)

const (
	kindFixed   = "fixed"
	kindDynamic = "dynamic"
	// maxPlaylistBooks bounds the books named in one playlist change.
	maxPlaylistBooks = 100
	// savedTitles is how many titles a saved playlist's answer names.
	savedTitles = 10
	// memberChunk is how many member books one worker reads at a time.
	memberChunk = 200
)

type playlistRow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind" jsonschema:"fixed holds chosen books; dynamic holds whatever matches its rule"`
	Description string `json:"description,omitempty"`
	Rule        string `json:"rule,omitempty" jsonschema:"a dynamic playlist's search"`
}

func playlistRowOf(pl *database.UserPlaylist) playlistRow {
	r := playlistRow{ID: pl.ID, Name: pl.Name, Kind: kindFixed, Description: pl.Description}
	if pl.Type == database.UserPlaylistTypeSmart {
		r.Kind, r.Rule = kindDynamic, pl.Query
	}
	return r
}

type listPlaylistsIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"playlists per page, 1 to 100; 20 when absent"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the last answer"`
}

type listPlaylistsOut struct {
	Playlists []playlistRow `json:"playlists"`
	Total     int           `json:"total"`
	Next      string        `json:"next_cursor,omitempty"`
}

func listPlaylists() Tool {
	return define(Tool{
		Name: "list_playlists", Title: "My playlists", Group: GroupRead, Needs: []auth.Permission{auth.PermLibraryView}, Own: true, ReadOnly: true,
		Description: "The person's own playlists. get_playlist shows the books of one.",
	}, func(c *Call, in listPlaylistsIn) (listPlaylistsOut, error) {
		out := listPlaylistsOut{Playlists: []playlistRow{}}
		limit, offset, err := window(in.Limit, in.Cursor)
		if err != nil {
			return out, err
		}
		all, total, err := c.Playlists.List(c.UserID, "", 0, 0)
		if err != nil {
			return out, err
		}
		slices.SortStableFunc(all, func(a, b database.UserPlaylist) int {
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		out.Total = total
		all, out.Next = cutPage(all, limit, offset)
		for i := range all {
			out.Playlists = append(out.Playlists, playlistRowOf(&all[i]))
		}
		return out, nil
	})
}

// playlist finds one of the caller's playlists by id or name.
func (c *Call) playlist(ref string) (*database.UserPlaylist, error) {
	if ref = strings.TrimSpace(ref); ref == "" {
		return nil, refuse("Give the playlist's name or id.")
	}
	pl, err := c.Playlists.Get(c.UserID, ref)
	if errors.Is(err, playlist.ErrNotFound) {
		pl, err = c.Playlists.Named(c.UserID, ref)
	}
	return pl, playlistRefusal(err)
}

// playlistRefusal turns what a playlist call refused into words for the caller.
func playlistRefusal(err error) error {
	if r, ok := errors.AsType[*playlist.RequestError](err); ok {
		return refuse(r.Msg + ".")
	}
	if r, ok := errors.AsType[*playlist.ConflictError](err); ok {
		return refuse(r.Msg + ".")
	}
	switch {
	case errors.Is(err, playlist.ErrNotFound):
		return refuse("The person has no playlist with that name or id. list_playlists shows them.")
	case errors.Is(err, playlist.ErrSearchIndexUnavailable):
		return refuse("The library's search is still loading, so this playlist's books are not known yet. Try again shortly.")
	case errors.Is(err, database.ErrUserPlaylistVersionConflict):
		return refuse("Someone else is changing this playlist. Try again.")
	}
	return err
}

// members are the books of a playlist the caller may see, in its order.
type members struct {
	books []database.Book
	// gone counts a fixed playlist's books that are not shown. A dynamic
	// one's are not counted: with a rule of the caller's choosing the number
	// would say whether a hidden book matches it.
	gone int
	note string
}

func (c *Call) members(pl *database.UserPlaylist) (members, error) {
	m, err := c.Playlists.Members(c.Ctx, c.UserID, pl)
	if err != nil {
		return members{}, playlistRefusal(err)
	}
	out := members{note: m.Unavailable}
	if m.Total > 0 {
		out.note = fmt.Sprintf("Only the first %d of %d books are kept.", len(m.IDs), m.Total)
	}
	chunks := slices.Collect(slices.Chunk(m.IDs, memberChunk))
	got := make([][]database.Book, len(chunks))
	g, ctx := errgroup.WithContext(c.Ctx)
	g.SetLimit(runtime.NumCPU())
	for i, ids := range chunks {
		g.Go(func() (err error) {
			if err = ctx.Err(); err == nil {
				got[i], err = c.Store.GetBooksByIDs(ids)
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return members{}, fmt.Errorf("playlist %s: books: %w", pl.ID, err)
	}
	byID := make(map[string]*database.Book, len(m.IDs))
	for i := range got {
		for j := range got[i] {
			byID[got[i][j].ID] = &got[i][j]
		}
	}
	fixed, aud := pl.Type != database.UserPlaylistTypeSmart, audience.FromContext(c.Ctx)
	for _, id := range m.IDs {
		b := byID[id]
		switch {
		case b == nil || !live(b) || !aud.Allows(b):
			if fixed {
				out.gone++
			}
		case !fixed && b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion:
			// Another copy of a book: find_books lists the main one.
		default:
			out.books = append(out.books, *b)
		}
	}
	return out, nil
}

type getPlaylistIn struct {
	Playlist string `json:"playlist" jsonschema:"its name or id"`
	Limit    int    `json:"limit,omitempty" jsonschema:"books per page, 1 to 100; 20 when absent"`
	Cursor   string `json:"cursor,omitempty" jsonschema:"next_cursor of the last answer"`
}

type getPlaylistOut struct {
	playlistRow
	Books []book `json:"books"`
	Total int    `json:"total"`
	Gone  int    `json:"not_available_to_you,omitempty" jsonschema:"books on the list that are gone or not shared with the person"`
	Note  string `json:"note,omitempty"`
	Next  string `json:"next_cursor,omitempty"`
}

func getPlaylist() Tool {
	return define(Tool{
		Name: "get_playlist", Title: "Look at a playlist", Group: GroupRead, Needs: []auth.Permission{auth.PermLibraryView}, Own: true, ReadOnly: true,
		Description: "The books of one of the person's playlists, in order. A dynamic playlist is worked out now.",
	}, func(c *Call, in getPlaylistIn) (getPlaylistOut, error) {
		limit, offset, err := window(in.Limit, in.Cursor)
		if err != nil {
			return getPlaylistOut{}, err
		}
		pl, err := c.playlist(in.Playlist)
		if err != nil {
			return getPlaylistOut{}, err
		}
		m, err := c.members(pl)
		if err != nil {
			return getPlaylistOut{}, err
		}
		out := getPlaylistOut{playlistRow: playlistRowOf(pl), Total: len(m.books), Gone: m.gone, Note: m.note}
		var shown []database.Book
		shown, out.Next = cutPage(m.books, limit, offset)
		out.Books, err = c.rows(shown)
		return out, err
	})
}

// rule writes the filter as a playlist's stored search. A dynamic playlist is
// matched by the search index, which holds words, so a value is searched as
// those words in a row and, when it is one word, as a part of a word too.
func (f bookFilter) rule() string {
	var terms []string
	for _, t := range f.textFields() {
		v := strings.TrimSpace(strings.ReplaceAll(t.Value, `"`, " ")) // the grammar cannot quote a quote
		if v == "" {
			continue
		}
		term := t.Field + `:"` + v + `"`
		if !strings.ContainsFunc(v, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			term = "(" + term + " OR " + t.Field + ":*" + v + "*)"
		}
		terms = append(terms, term)
	}
	if v := strings.TrimSpace(strings.ReplaceAll(f.Tag, `"`, " ")); v != "" {
		terms = append(terms, `tag:"`+v+`"`)
	}
	if f.Status != "" {
		terms = append(terms, "read_status:"+f.Status)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		if len(terms) == 0 {
			return q
		}
		terms = append(terms, "("+q+")")
	}
	return strings.Join(terms, " ")
}

// order is the filter's sort as a playlist stores it.
func (f bookFilter) order() (string, error) {
	field, ok := map[string]string{"": "title", "title": "title", "year": "year", "added_at": "date_added", "duration": "duration"}[f.Sort]
	if !ok {
		return "", refuse("A dynamic playlist can be sorted by title, year, added_at or duration.")
	}
	d := playlist.PlaylistSort{Field: field, Direction: "asc"}
	if f.Newest {
		d.Direction = "desc"
	}
	raw, err := json.Marshal([]playlist.PlaylistSort{d})
	return string(raw), err
}

type savePlaylistIn struct {
	Playlist    string    `json:"playlist,omitempty" jsonschema:"name or id of a playlist to change; absent makes a new one"`
	Name        string    `json:"name,omitempty" jsonschema:"the new playlist's name, or a new name"`
	Description *string   `json:"description,omitempty"`
	Books       []bookRef `json:"books,omitempty" jsonschema:"a fixed playlist's books, in order, at most 100 per call. Leave out for a dynamic one"`
	bookFilter
	Limit *int `json:"limit,omitempty" jsonschema:"a dynamic playlist keeps only the first so many; 0 is no limit"`
}

type savePlaylistOut struct {
	playlistRow
	Total int      `json:"total"`
	First []string `json:"first_titles"`
	Note  string   `json:"note,omitempty"`
}

func savePlaylist() Tool {
	return define(Tool{
		Name: "save_playlist", Title: "Save a playlist", Group: GroupPlaylists, Needs: []auth.Permission{auth.PermPlaylistsCreate, auth.PermLibraryView}, Own: true, Destructive: true,
		Description: "Make one of the person's own playlists, or change its name, description or rule. Give books for a fixed playlist, or the same filters as find_books for a dynamic one that keeps itself up to date (for example genre and status unstarted). To add or take out books of a fixed playlist use change_playlist_books. The answer names the first books: check that they are what the person meant.",
	}, func(c *Call, in savePlaylistIn) (savePlaylistOut, error) {
		var out savePlaylistOut
		if err := errors.Join(in.checkStatus(), checkQuery(in.Query)); err != nil {
			return out, err
		}
		rule := in.rule()
		if in.Books != nil && rule != "" {
			return out, refuse("Give books or filters, not both: a playlist is fixed or dynamic.")
		}
		if in.Limit != nil && *in.Limit < 0 {
			return out, refuse("limit cannot be negative.")
		}
		var pl *database.UserPlaylist
		var err error
		if in.Playlist != "" {
			pl, err = c.updatePlaylist(in, rule)
		} else {
			pl, err = c.createPlaylist(in, rule)
		}
		if errors.Is(err, database.ErrUserPlaylistNameInUse) {
			if own, e := c.Playlists.Named(c.UserID, in.Name); e == nil && own != nil {
				return out, refuse("The person already has a playlist with that name. Give it as playlist to change it, or choose another name.")
			}
			return out, refuse("That name is not available. Choose another.")
		}
		if err != nil {
			return out, playlistRefusal(err)
		}
		out.playlistRow, out.First = playlistRowOf(pl), []string{}
		m, err := c.members(pl)
		if err != nil {
			if r, ok := errors.AsType[*refusal](err); ok {
				out.Note = "It was saved. " + r.msg
				return out, nil
			}
			return out, err
		}
		out.Total, out.Note = len(m.books), m.note
		for _, b := range m.books[:min(len(m.books), savedTitles)] {
			out.First = append(out.First, b.Title)
		}
		if out.Total == 0 && out.Kind == kindDynamic && out.Note == "" {
			out.Note = "Nothing matches this rule now. It was saved, and fills itself when something does. If books were expected, try whole words in the filters."
		}
		return out, nil
	})
}

func (c *Call) createPlaylist(in savePlaylistIn, rule string) (*database.UserPlaylist, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, refuse("A new playlist needs a name.")
	}
	pl := &database.UserPlaylist{Name: in.Name, Type: database.UserPlaylistTypeStatic, Description: str(in.Description)}
	switch {
	case rule != "":
		order, err := in.order()
		if err != nil {
			return nil, err
		}
		pl.Type, pl.Query, pl.SortJSON = database.UserPlaylistTypeSmart, rule, order
		if in.Limit != nil {
			pl.Limit = *in.Limit
		}
	case in.Books == nil:
		return nil, refuse("Say what goes in it: books for a fixed playlist, or filters for a dynamic one.")
	case len(in.Books) > 0:
		books, err := c.resolve(in.Books, maxPlaylistBooks)
		if err != nil {
			return nil, err
		}
		pl.BookIDs = idsOf(books)
	}
	return c.Playlists.Create(c.Ctx, c.UserID, pl)
}

func (c *Call) updatePlaylist(in savePlaylistIn, rule string) (*database.UserPlaylist, error) {
	pl, err := c.playlist(in.Playlist)
	if err != nil {
		return nil, err
	}
	smart := pl.Type == database.UserPlaylistTypeSmart
	if in.Books != nil {
		return nil, refuse("change_playlist_books adds, removes and moves the books of a fixed playlist.")
	}
	if !smart && (rule != "" || in.Sort != "" || in.Newest || in.Limit != nil) {
		return nil, refuse("That playlist is fixed, so it has no filters, sort or limit. Make a new dynamic one instead.")
	}
	ch := playlist.Change{Description: in.Description, Limit: in.Limit}
	if in.Name != "" {
		ch.Name = &in.Name
	}
	if rule != "" {
		ch.Query = &rule
	}
	if in.Sort != "" || in.Newest {
		order, err := in.order()
		if err != nil {
			return nil, err
		}
		ch.SortJSON = &order
	}
	if ch == (playlist.Change{}) {
		return nil, refuse("Say what to change: name, description, filters, sort or limit.")
	}
	return c.Playlists.Update(c.Ctx, c.UserID, pl.ID, ch)
}

func idsOf(books []*database.Book) []string {
	out := make([]string, len(books))
	for i, b := range books {
		out[i] = b.ID
	}
	return out
}

type changePlaylistIn struct {
	Playlist string    `json:"playlist" jsonschema:"its name or id"`
	Action   string    `json:"action" jsonschema:"add, remove or move"`
	Books    []bookRef `json:"books" jsonschema:"at most 100 books; exactly one to move"`
	Position int       `json:"position,omitempty" jsonschema:"where to move the book to, 1 is first"`
}

func changePlaylistBooks() Tool {
	return define(Tool{
		Name: "change_playlist_books", Title: "Change a playlist's books", Group: GroupPlaylists, Needs: []auth.Permission{auth.PermPlaylistsCreate, auth.PermLibraryView}, Own: true, Destructive: true, Idempotent: true,
		Description: "Add books to the end of one of the person's fixed playlists, take books out, or move one. When one book is not found, nothing changes.",
	}, func(c *Call, in changePlaylistIn) (savePlaylistOut, error) {
		var out savePlaylistOut
		pl, err := c.playlist(in.Playlist)
		if err != nil {
			return out, err
		}
		if pl.Type == database.UserPlaylistTypeSmart {
			return out, refuse("That playlist is dynamic: its books follow from its rule. Change the rule with save_playlist.")
		}
		switch in.Action {
		case "add":
			books, err := c.resolve(in.Books, maxPlaylistBooks)
			if err != nil {
				return out, err
			}
			pl, err = c.Playlists.Add(c.Ctx, c.UserID, pl.ID, idsOf(books))
			if err != nil {
				return out, playlistRefusal(err)
			}
		case "remove", "move":
			if in.Action == "move" && (len(in.Books) != 1 || in.Position < 1) {
				return out, refuse("To move, give one book and a position of 1 or more.")
			}
			m, err := c.members(pl)
			if err != nil {
				return out, err
			}
			ids, err := namedIn(m.books, in.Books)
			if err != nil {
				return out, err
			}
			if in.Action == "move" {
				// The position is among the books the person sees.
				rest := slices.DeleteFunc(idsIn(m.books), func(id string) bool { return id == ids[0] })
				before := ""
				if in.Position <= len(rest) {
					before = rest[in.Position-1]
				}
				pl, err = c.Playlists.Move(c.Ctx, c.UserID, pl.ID, ids[0], before)
			} else {
				pl, err = c.Playlists.Remove(c.Ctx, c.UserID, pl.ID, ids...)
			}
			if err != nil {
				return out, playlistRefusal(err)
			}
		default:
			return out, refuse("action must be add, remove or move.")
		}
		m, err := c.members(pl)
		if err != nil {
			return out, err
		}
		out = savePlaylistOut{playlistRow: playlistRowOf(pl), Total: len(m.books), Note: m.note, First: []string{}}
		for _, b := range m.books[:min(len(m.books), savedTitles)] {
			out.First = append(out.First, b.Title)
		}
		return out, nil
	})
}

func idsIn(books []database.Book) []string {
	out := make([]string, len(books))
	for i := range books {
		out[i] = books[i].ID
	}
	return out
}

// namedIn finds the books refs name among a playlist's own.
func namedIn(books []database.Book, refs []bookRef) ([]string, error) {
	if len(refs) == 0 || len(refs) > maxPlaylistBooks {
		return nil, refuse(fmt.Sprintf("Give 1 to %d books.", maxPlaylistBooks))
	}
	var out []string
	for i, ref := range refs {
		var fit []string
		for _, b := range books {
			if ref.ID != "" && b.ID == ref.ID || ref.ID == "" && strings.EqualFold(strings.TrimSpace(b.Title), strings.TrimSpace(ref.Title)) {
				fit = append(fit, b.ID)
			}
		}
		switch len(fit) {
		case 0:
			return nil, refuse(fmt.Sprintf("Nothing was changed: book %d of the call is not on this playlist. get_playlist shows its books and their ids.", i+1))
		case 1:
			out = append(out, fit[0])
		default:
			return nil, refuse(fmt.Sprintf("Nothing was changed: %d books on this playlist are called %q. Give the id of one: %s.", len(fit), ref.Title, strings.Join(fit, ", ")))
		}
	}
	return out, nil
}
