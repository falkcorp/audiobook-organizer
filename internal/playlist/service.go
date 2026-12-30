// file: internal/playlist/service.go
// guid: 454b9764-2c79-41d9-8a86-a1121f2f5594

package playlist

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// ErrNotFound is a playlist that does not exist or belongs to someone else.
// The two are one answer on purpose: which ids exist is nobody else's business.
var ErrNotFound = errors.New("playlist not found")

// RequestError is a refusal whose text is for the person who asked.
type RequestError struct{ Msg string }

func (e *RequestError) Error() string { return e.Msg }

// ConflictError refuses a change made from an outdated copy of the playlist.
type ConflictError struct{ Msg string }

func (e *ConflictError) Error() string { return e.Msg }

func badRequest(format string, args ...any) error {
	return &RequestError{fmt.Sprintf(format, args...)}
}

// ServiceStore is what a Service reads and writes.
type ServiceStore interface {
	playlistEvalStore
	GetUserPlaylist(id string) (*database.UserPlaylist, error)
	ListUserPlaylistsForUser(userID, playlistType string, limit, offset int) ([]database.UserPlaylist, int, error)
	CreateUserPlaylist(pl *database.UserPlaylist) (*database.UserPlaylist, error)
	UpdateUserPlaylist(pl *database.UserPlaylist) error
}

// Service is one person's playlists: what the web routes and the AI tools do
// to them. Every method acts for the user it is given and answers ErrNotFound
// for a playlist of someone else.
type Service struct {
	store ServiceStore
	index func() *searchindex.Searcher
}

// NewService builds a Service. index is asked per call and may answer nil: the
// index opens after the server starts.
func NewService(store ServiceStore, index func() *searchindex.Searcher) *Service {
	return &Service{store: store, index: index}
}

// owns: a playlist with no owner predates ownership and is everyone's.
func owns(userID string, pl *database.UserPlaylist) bool {
	return pl != nil && (pl.CreatedByUserID == "" || pl.CreatedByUserID == userID)
}

// Get reads one playlist.
func (s *Service) Get(userID, id string) (*database.UserPlaylist, error) {
	pl, err := s.store.GetUserPlaylist(id)
	if err != nil {
		return nil, err
	}
	if !owns(userID, pl) {
		return nil, ErrNotFound
	}
	return pl, nil
}

// List lists userID's playlists; playlistType "" is both types, limit 0 all.
func (s *Service) List(userID, playlistType string, limit, offset int) ([]database.UserPlaylist, int, error) {
	return s.store.ListUserPlaylistsForUser(userID, playlistType, limit, offset)
}

// Named finds one of userID's playlists by name, by the rule that keeps names
// unique.
func (s *Service) Named(userID, name string) (*database.UserPlaylist, error) {
	lists, _, err := s.List(userID, "", 0, 0)
	if err != nil {
		return nil, err
	}
	want := util.NormalizeString(name)
	for i := range lists {
		if util.NormalizeString(lists[i].Name) == want {
			return &lists[i], nil
		}
	}
	return nil, ErrNotFound
}

// Members are the books of a playlist, in its order.
type Members struct {
	IDs []string
	// Total is how many books there are when IDs was cut to
	// database.MaxMaterializedMembers, else 0.
	Total int
	// Unavailable says why a smart playlist's stored query or sort cannot be
	// evaluated. IDs is then empty, which does not mean that nothing matches.
	Unavailable string
}

// Members reads pl's books for userID. A smart playlist is evaluated now and
// its stored list refreshed, which is what Audiobookshelf apps are served.
func (s *Service) Members(ctx context.Context, userID string, pl *database.UserPlaylist) (Members, error) {
	if pl.Type != database.UserPlaylistTypeSmart {
		m := Members{IDs: pl.BookIDs}
		// A snapshot cut to the member bound says how many books its query
		// matched. Only a list still at the bound is reported, and the store
		// drops the count when the books it holds change.
		if pl.MaterializedTotal > len(pl.BookIDs) && len(pl.BookIDs) == database.MaxMaterializedMembers {
			m.Total = pl.MaterializedTotal
		}
		return m, nil
	}
	ids, err := s.evaluate(ctx, userID, pl)
	var m Members
	switch {
	case err == nil:
		m.IDs, m.Total = database.CapMembers(ids)
	case errors.Is(err, ErrSearchIndexUnavailable) || !IsDefinitionError(err):
		return Members{}, err
	default:
		// The stored definition is what is wrong, so the old list goes too:
		// nothing may keep answering it.
		m = Members{IDs: []string{}, Unavailable: UnavailableMessage(err)}
	}
	if !slices.Equal(pl.MaterializedBookIDs, m.IDs) || pl.MaterializedTotal != m.Total {
		pl.MaterializedBookIDs, pl.MaterializedTotal = m.IDs, m.Total
		_ = s.store.UpdateUserPlaylist(pl) // only a cache: the next read tries again
	}
	return m, nil
}

func (s *Service) evaluate(ctx context.Context, userID string, pl *database.UserPlaylist) ([]string, error) {
	return EvaluateSmartPlaylist(ctx, s.store, s.index(), pl.Query, pl.SortJSON, pl.Limit, userID)
}

// Create stores a new playlist for userID. Every book must be one ctx's person
// can see. A smart playlist is evaluated once, so an app that serves its stored
// list has it from the start.
func (s *Service) Create(ctx context.Context, userID string, pl *database.UserPlaylist) (*database.UserPlaylist, error) {
	pl.Name = strings.TrimSpace(pl.Name)
	if pl.Name == "" {
		return nil, badRequest("name is required")
	}
	switch pl.Type {
	case database.UserPlaylistTypeStatic:
		if pl.Query != "" {
			return nil, badRequest("static playlist must not have a query")
		}
		if err := s.checkBooks(ctx, nil, pl.BookIDs); err != nil {
			return nil, err
		}
	case database.UserPlaylistTypeSmart:
		if len(pl.BookIDs) > 0 {
			return nil, badRequest("smart playlist must not have explicit book_ids")
		}
		if err := checkDefinition(pl.Query, pl.SortJSON); err != nil {
			return nil, err
		}
		if err := s.refresh(ctx, userID, pl); err != nil {
			return nil, err
		}
	default:
		return nil, badRequest("type must be static or smart")
	}
	pl.CreatedByUserID, pl.Dirty = userID, true
	return s.store.CreateUserPlaylist(pl)
}

// refresh evaluates a smart playlist into pl. When it cannot be evaluated now
// (the index is still loading) the stored list is left empty: the next read
// fills it. A definition that cannot be evaluated is refused.
func (s *Service) refresh(ctx context.Context, userID string, pl *database.UserPlaylist) error {
	pl.MaterializedBookIDs, pl.MaterializedTotal = nil, 0
	ids, err := s.evaluate(ctx, userID, pl)
	if err != nil {
		if !errors.Is(err, ErrSearchIndexUnavailable) && IsDefinitionError(err) {
			return badRequest("%s", err)
		}
		return ctx.Err()
	}
	pl.MaterializedBookIDs, pl.MaterializedTotal = database.CapMembers(ids)
	return nil
}

// checkBooks refuses ids that name no book ctx's person can see, except those
// already in have. A hidden book and a missing one get the same answer.
func (s *Service) checkBooks(ctx context.Context, have, ids []string) error {
	known := make(map[string]bool, len(have)+len(ids))
	for _, id := range have {
		known[id] = true
	}
	aud := audience.FromContext(ctx)
	for _, id := range ids {
		if id == "" || known[id] {
			continue
		}
		b, err := s.store.GetBookByID(id)
		if err != nil {
			return fmt.Errorf("playlist: read book %s: %w", id, err)
		}
		if b == nil || b.IsSoftDeleted() || !aud.Allows(b) {
			return badRequest("there is no book with the id %q; nothing was changed", id)
		}
		known[id] = true
	}
	return nil
}

// Change is what Update applies; a nil field stays as it is.
type Change struct {
	Name, Description, Query, SortJSON *string
	Limit                              *int
	// BookIDs reorders a static playlist and may add books. A list that leaves
	// out a stored book is refused: it was built from an older copy. Books are
	// taken out with Remove.
	BookIDs *[]string
}

// Update changes a playlist's own fields.
func (s *Service) Update(ctx context.Context, userID, id string, ch Change) (*database.UserPlaylist, error) {
	return s.mutate(ctx, userID, id, func(pl *database.UserPlaylist) error {
		smart := pl.Type == database.UserPlaylistTypeSmart
		if ch.Name != nil {
			if pl.Name = strings.TrimSpace(*ch.Name); pl.Name == "" {
				return badRequest("name is required")
			}
		}
		if ch.Description != nil {
			pl.Description = *ch.Description
		}
		if ch.BookIDs != nil {
			if smart {
				return badRequest("book_ids only valid for static playlists")
			}
			if omitted := database.MemberListOmitted(pl.BookIDs, *ch.BookIDs, nil); len(omitted) > 0 {
				return &ConflictError{"book_ids omits books currently in this playlist (it may have changed since you loaded it); reload and retry, and use DELETE /playlists/:id/books/:bookID to remove books"}
			}
			if err := s.checkBooks(ctx, pl.BookIDs, *ch.BookIDs); err != nil {
				return err
			}
			pl.BookIDs = database.MergeMemberListNoLoss(pl.BookIDs, *ch.BookIDs)
		}
		if ch.Query != nil && !smart {
			return badRequest("query only valid for smart playlists")
		}
		// Only what changed is checked: a rename that resends a stored query
		// must not be refused for a query it did not touch.
		if ch.Query != nil && *ch.Query != pl.Query {
			if err := ValidateQuery(*ch.Query); err != nil {
				return badRequest("%s", err)
			}
			pl.Query = *ch.Query
		}
		if ch.SortJSON != nil {
			if smart && *ch.SortJSON != pl.SortJSON {
				if err := ValidateSortJSON(*ch.SortJSON); err != nil {
					return badRequest("%s", err)
				}
			}
			pl.SortJSON = *ch.SortJSON
		}
		if ch.Limit != nil {
			pl.Limit = *ch.Limit
		}
		return nil
	})
}

// Add appends books to a static playlist, skipping those it holds.
func (s *Service) Add(ctx context.Context, userID, id string, bookIDs []string) (*database.UserPlaylist, error) {
	return s.mutate(ctx, userID, id, func(pl *database.UserPlaylist) error {
		if pl.Type != database.UserPlaylistTypeStatic {
			return badRequest("cannot add books to smart playlist")
		}
		if err := s.checkBooks(ctx, pl.BookIDs, bookIDs); err != nil {
			return err
		}
		for _, b := range bookIDs {
			if b != "" && !slices.Contains(pl.BookIDs, b) {
				pl.BookIDs = append(pl.BookIDs, b)
			}
		}
		return nil
	})
}

// Remove takes books out of a static playlist; one it does not hold is no error.
func (s *Service) Remove(ctx context.Context, userID, id string, bookIDs ...string) (*database.UserPlaylist, error) {
	return s.mutate(ctx, userID, id, func(pl *database.UserPlaylist) error {
		if pl.Type != database.UserPlaylistTypeStatic {
			return badRequest("cannot remove books from smart playlist")
		}
		pl.BookIDs = slices.DeleteFunc(pl.BookIDs, func(b string) bool { return slices.Contains(bookIDs, b) })
		return nil
	})
}

// Move puts one book of a static playlist right before another, or last when
// before is "".
func (s *Service) Move(ctx context.Context, userID, id, bookID, before string) (*database.UserPlaylist, error) {
	return s.mutate(ctx, userID, id, func(pl *database.UserPlaylist) error {
		if pl.Type != database.UserPlaylistTypeStatic {
			return badRequest("cannot reorder smart playlist")
		}
		if !slices.Contains(pl.BookIDs, bookID) {
			return badRequest("that book is not in this playlist")
		}
		rest := slices.DeleteFunc(pl.BookIDs, func(b string) bool { return b == bookID })
		to := len(rest)
		if before != "" {
			if to = slices.Index(rest, before); to < 0 {
				return &ConflictError{"the playlist changed; read it again and retry"}
			}
		}
		pl.BookIDs = slices.Insert(rest, to, bookID)
		return nil
	})
}

// Reorder replaces the order of a static playlist, which must keep its books.
func (s *Service) Reorder(ctx context.Context, userID, id string, bookIDs []string) (*database.UserPlaylist, error) {
	return s.mutate(ctx, userID, id, func(pl *database.UserPlaylist) error {
		if pl.Type != database.UserPlaylistTypeStatic {
			return badRequest("cannot reorder smart playlist")
		}
		// Against the current row on every attempt: a concurrent add makes this
		// a refusal, not a lost book.
		if !slices.Equal(slices.Sorted(slices.Values(pl.BookIDs)), slices.Sorted(slices.Values(bookIDs))) {
			return badRequest("reorder must keep the same book set")
		}
		pl.BookIDs = slices.Clone(bookIDs)
		return nil
	})
}

// mutate is the read-modify-write behind every edit. It must stay on
// database.UpdateUserPlaylistWithRetry: several surfaces write these rows, and
// the helper re-applies change to the fresh row when another write landed
// first, so concurrent edits add up instead of erasing each other.
func (s *Service) mutate(ctx context.Context, userID, id string, change func(*database.UserPlaylist) error) (*database.UserPlaylist, error) {
	pl, err := database.UpdateUserPlaylistWithRetry(s.store, id, func(pl *database.UserPlaylist) error {
		if !owns(userID, pl) {
			return ErrNotFound
		}
		query, sort, limit := pl.Query, pl.SortJSON, pl.Limit
		if err := change(pl); err != nil {
			return err
		}
		pl.Dirty = true
		if pl.Type == database.UserPlaylistTypeSmart && (pl.Query != query || pl.SortJSON != sort || pl.Limit != limit) {
			return s.refresh(ctx, userID, pl)
		}
		return nil
	})
	if errors.Is(err, database.ErrUserPlaylistNotFound) {
		return nil, ErrNotFound
	}
	return pl, err
}

// Snapshot creates a static playlist of the books a smart one holds now.
func (s *Service) Snapshot(ctx context.Context, userID, id string) (*database.UserPlaylist, error) {
	src, err := s.Get(userID, id)
	if err != nil {
		return nil, err
	}
	if src.Type != database.UserPlaylistTypeSmart {
		return nil, badRequest("only smart playlists can be materialized")
	}
	all, err := s.evaluate(ctx, userID, src)
	if err != nil {
		if !errors.Is(err, ErrSearchIndexUnavailable) && IsDefinitionError(err) {
			return nil, badRequest("%s", err)
		}
		return nil, err
	}
	// Nothing downstream cuts a static list, so it is cut here, and says so.
	ids, total := database.CapMembers(all)
	now := time.Now()
	desc := fmt.Sprintf("Materialized from smart playlist %q at %s", src.Name, now.Format(time.RFC3339))
	if total > 0 {
		desc += fmt.Sprintf("; the query matched %d books and the snapshot holds the first %d", total, len(ids))
	}
	snap := &database.UserPlaylist{
		Name:        fmt.Sprintf("%s (snapshot %s)", src.Name, now.Format(time.DateOnly)),
		Description: desc, Type: database.UserPlaylistTypeStatic,
		BookIDs: ids, MaterializedTotal: total, CreatedByUserID: userID, Dirty: true,
	}
	created, err := s.store.CreateUserPlaylist(snap)
	for i := 2; i < 10 && errors.Is(err, database.ErrUserPlaylistNameInUse); i++ {
		snap.Name = fmt.Sprintf("%s (snapshot %s #%d)", src.Name, now.Format(time.DateOnly), i)
		created, err = s.store.CreateUserPlaylist(snap)
	}
	return created, err
}

func checkDefinition(query, sortJSON string) error {
	if strings.TrimSpace(query) == "" {
		return badRequest("smart playlist requires a query")
	}
	if err := ValidateQuery(query); err != nil {
		return badRequest("%s", err)
	}
	if err := ValidateSortJSON(sortJSON); err != nil {
		return badRequest("%s", err)
	}
	return nil
}

// ValidateQuery reports why a smart playlist's query cannot be saved: it does
// not parse, or it gives a per-user term (read_status, progress_pct,
// last_played) a value the evaluator cannot judge.
func ValidateQuery(query string) error {
	ast, err := search.ParseQuery(query)
	if err != nil {
		// A /regex/ holds parentheses and pipes the grammar cannot read
		// (title:/^(the|a) /): say what is wrong, not only that it did not parse.
		if rerr := search.UnparsableRegexQuery(query, err, search.IsRegexField); rerr != nil {
			return fmt.Errorf("invalid query: %w", rerr)
		}
		return fmt.Errorf("invalid query: %w", err)
	}
	if err := search.CheckQueryTerms(ast, time.Now()); err != nil {
		return fmt.Errorf("invalid query: %w", err)
	}
	return nil
}

// UnavailableMessage is what to tell a person whose playlist's stored
// definition the evaluator refuses. A refused term is the sentence they would
// get saving such a query; anything else stays generic, without parser text.
func UnavailableMessage(err error) string {
	if search.IsQueryTermError(err) {
		return "This playlist's query can no longer be evaluated, so it shows no books: " + search.QueryTermReason(err) + ". Edit the query to fix it."
	}
	return "This playlist's query or sort order can no longer be evaluated, so it shows no books. Edit the playlist to fix it."
}
