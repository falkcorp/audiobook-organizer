// file: internal/server/handlers/playlists.go
// guid: a7b8c9d0-e1f2-3456-abcd-456789012345

package handlers

import (
	"errors"
	"net/http"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/playlist"
	"github.com/gin-gonic/gin"
)

// -----------------------------------------------------------------------
// Request types (Phase 1 — kept from initial migration)
// -----------------------------------------------------------------------

// PlaylistCreateReq is the payload for POST /api/v1/playlists.
type PlaylistCreateReq struct {
	Name        string   `json:"name" binding:"required"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type" binding:"required"` // static|smart
	BookIDs     []string `json:"book_ids,omitempty"`
	Query       string   `json:"query,omitempty"`
	SortJSON    string   `json:"sort_json,omitempty"`
	Limit       int      `json:"limit,omitempty"`
}

// PlaylistUpdateReq mirrors PlaylistCreateReq but all fields are
// optional — only set ones are applied.
type PlaylistUpdateReq struct {
	Name        *string   `json:"name,omitempty"`
	Description *string   `json:"description,omitempty"`
	BookIDs     *[]string `json:"book_ids,omitempty"`
	Query       *string   `json:"query,omitempty"`
	SortJSON    *string   `json:"sort_json,omitempty"`
	Limit       *int      `json:"limit,omitempty"`
}

// PlaylistBooksAddReq is the payload for POST /api/v1/playlists/:id/books.
type PlaylistBooksAddReq struct {
	BookIDs []string `json:"book_ids" binding:"required"`
}

// PlaylistReorderReq is the payload for PUT /api/v1/playlists/:id/books/order.
type PlaylistReorderReq struct {
	BookIDs []string `json:"book_ids" binding:"required"`
}

// -----------------------------------------------------------------------
// Narrow interface
// -----------------------------------------------------------------------

// PlaylistStore is five direct calls plus two for the evaluator, measured by emptying the interface and reading the
// compiler's enumeration. It was 52 methods of database.* embeds.
type PlaylistStore interface {
	GetUserPlaylist(id string) (*database.UserPlaylist, error)
	ListUserPlaylistsForUser(userID, playlistType string, limit, offset int) ([]database.UserPlaylist, int, error)
	CreateUserPlaylist(pl *database.UserPlaylist) (*database.UserPlaylist, error)
	UpdateUserPlaylist(pl *database.UserPlaylist) error
	DeleteUserPlaylist(id string) error

	// Carried so this value satisfies playlist.EvaluateSmartPlaylist.
	GetBookByID(id string) (*database.Book, error)
	GetUserBookState(userID, bookID string) (*database.UserBookState, error)
}

// -----------------------------------------------------------------------
// Handler struct
// -----------------------------------------------------------------------

// PlaylistHandler handles all /playlists routes.
type PlaylistHandler struct {
	store PlaylistStore
	svc   *playlist.Service
}

// NewPlaylistHandler constructs a PlaylistHandler. indexFn is called at request
// time, so the handler works when the search index is opened after construction
// (in Start()). It may be nil-returning: smart-playlist evaluation then answers 503.
func NewPlaylistHandler(store PlaylistStore, indexFn func() *searchindex.Searcher) *PlaylistHandler {
	return &PlaylistHandler{store: store, svc: playlist.NewService(store, indexFn)}
}

// playlistLog carries this file's diagnostics through the log-injection barrier.
var playlistLog = logger.New("handlers.playlists")

// -----------------------------------------------------------------------
// HTTP handlers
// -----------------------------------------------------------------------

// CreatePlaylist — POST /api/v1/playlists
func (h *PlaylistHandler) CreatePlaylist(c *gin.Context) {
	var req PlaylistCreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	created, err := h.svc.Create(c.Request.Context(), CallingUserID(c), &database.UserPlaylist{
		Name: req.Name, Description: req.Description, Type: req.Type, BookIDs: req.BookIDs,
		Query: req.Query, SortJSON: req.SortJSON, Limit: req.Limit,
	})
	if err != nil {
		respondPlaylistError(c, "failed to create playlist", err)
		return
	}
	httputil.RespondWithCreated(c, created)
}

// ListPlaylists — GET /api/v1/playlists?type=static|smart&limit=N&offset=M
func (h *PlaylistHandler) ListPlaylists(c *gin.Context) {
	plType := c.Query("type")
	if plType != "" &&
		plType != database.UserPlaylistTypeStatic &&
		plType != database.UserPlaylistTypeSmart {
		httputil.RespondWithBadRequest(c, "type must be static, smart, or empty")
		return
	}
	p := httputil.ParsePaginationParams(c)
	// Scope to the calling user — a user must not see another user's playlists.
	lists, total, err := h.svc.List(CallingUserID(c), plType, p.Limit, p.Offset)
	if err != nil {
		httputil.InternalError(c, "failed to list playlists", err)
		return
	}
	httputil.RespondWithList(c, lists, total, p.Limit, p.Offset)
}

// GetPlaylist — GET /api/v1/playlists/:id
// The playlist and its books; a smart one is evaluated now (Service.Members).
func (h *PlaylistHandler) GetPlaylist(c *gin.Context) {
	pl, err := h.svc.Get(CallingUserID(c), c.Param("id"))
	if err != nil {
		respondPlaylistError(c, "failed to load playlist", err)
		return
	}
	m, err := h.svc.Members(c.Request.Context(), CallingUserID(c), pl)
	if err != nil {
		respondPlaylistError(c, "this playlist's books could not be worked out; see the server log", err)
		return
	}
	resp := gin.H{"playlist": pl, "book_ids": m.IDs}
	if m.Total > 0 {
		resp["book_ids_total"] = m.Total
	}
	if m.Unavailable != "" {
		resp["members_unavailable"], resp["members_unavailable_message"] = true, m.Unavailable
	}
	httputil.RespondWithOK(c, resp)
}

// UpdatePlaylist — PUT /api/v1/playlists/:id
func (h *PlaylistHandler) UpdatePlaylist(c *gin.Context) {
	var req PlaylistUpdateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	h.respondChanged(c, "failed to update playlist")(h.svc.Update(c.Request.Context(), CallingUserID(c), c.Param("id"), playlist.Change{
		Name: req.Name, Description: req.Description, Query: req.Query, SortJSON: req.SortJSON, Limit: req.Limit, BookIDs: req.BookIDs,
	}))
}

// DeletePlaylist — DELETE /api/v1/playlists/:id
func (h *PlaylistHandler) DeletePlaylist(c *gin.Context) {
	id := c.Param("id")
	// Read first: only the owner may delete it.
	if _, err := h.svc.Get(CallingUserID(c), id); err != nil {
		respondPlaylistError(c, "failed to load playlist", err)
		return
	}
	if err := h.store.DeleteUserPlaylist(id); err != nil {
		httputil.InternalError(c, "failed to delete playlist", err)
		return
	}
	httputil.RespondWithOK(c, gin.H{"deleted": id})
}

// AddBooksToPlaylist — POST /api/v1/playlists/:id/books
// Appends book IDs to a static playlist, de-duplicating against
// existing entries. Refused on smart playlists.
func (h *PlaylistHandler) AddBooksToPlaylist(c *gin.Context) {
	var req PlaylistBooksAddReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	h.respondChanged(c, "failed to add books")(h.svc.Add(c.Request.Context(), CallingUserID(c), c.Param("id"), req.BookIDs))
}

// RemoveBookFromPlaylist — DELETE /api/v1/playlists/:id/books/:bookID
func (h *PlaylistHandler) RemoveBookFromPlaylist(c *gin.Context) {
	h.respondChanged(c, "failed to remove book")(h.svc.Remove(c.Request.Context(), CallingUserID(c), c.Param("id"), c.Param("bookID")))
}

// ReorderPlaylist — POST /api/v1/playlists/:id/reorder
// Replaces book order. Rejects if the payload changes the set of
// books (use add/remove endpoints for that).
func (h *PlaylistHandler) ReorderPlaylist(c *gin.Context) {
	var req PlaylistReorderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	h.respondChanged(c, "failed to reorder")(h.svc.Reorder(c.Request.Context(), CallingUserID(c), c.Param("id"), req.BookIDs))
}

func (h *PlaylistHandler) respondChanged(c *gin.Context, failMsg string) func(*database.UserPlaylist, error) {
	return func(pl *database.UserPlaylist, err error) {
		if err != nil {
			respondPlaylistError(c, failMsg, err)
			return
		}
		httputil.RespondWithOK(c, pl)
	}
}

// respondPlaylistError answers what a playlist.Service call refused or failed at.
func respondPlaylistError(c *gin.Context, failMsg string, err error) {
	if abortIfClientGone(c, err, "playlists") {
		return // a client that went away is not a bad query
	}
	if r, ok := errors.AsType[*playlist.RequestError](err); ok {
		httputil.RespondWithBadRequest(c, r.Msg)
		return
	}
	if r, ok := errors.AsType[*playlist.ConflictError](err); ok {
		httputil.RespondWithConflict(c, r.Msg)
		return
	}
	switch {
	case errors.Is(err, playlist.ErrNotFound):
		httputil.RespondWithNotFound(c, "playlist", c.Param("id"))
	case errors.Is(err, database.ErrUserPlaylistNameInUse), errors.Is(err, database.ErrUserPlaylistVersionConflict):
		httputil.RespondWithConflict(c, err.Error())
	case errors.Is(err, playlist.ErrSearchIndexUnavailable):
		// Passing: the index is still loading after a start.
		httputil.RespondWithError(c, http.StatusServiceUnavailable, err.Error(), "SERVICE_UNAVAILABLE")
	default:
		// evalCause withholds the viewer's and the book's ids.
		playlistLog.Error("playlists: %s: %s: %s", c.Param("id"), failMsg, evalCause(err))
		httputil.RespondWithInternalError(c, failMsg)
	}
}

// MaterializePlaylist — POST /api/v1/playlists/:id/materialize
// Evaluates a smart playlist and creates a new static playlist
// from the snapshot. The source smart playlist is left unchanged.
func (h *PlaylistHandler) MaterializePlaylist(c *gin.Context) {
	created, err := h.svc.Snapshot(c.Request.Context(), CallingUserID(c), c.Param("id"))
	if err != nil {
		respondPlaylistError(c, "this playlist's books could not be worked out; see the server log", err)
		return
	}
	httputil.RespondWithCreated(c, created)
}
