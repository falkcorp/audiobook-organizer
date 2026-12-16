// file: internal/server/handlers/audience.go
// guid: 4fda39a1-c929-46e3-9fdc-20b2d3a57f68

package handlers

import (
	"net/http"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/server/legacyauth"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// audienceBatchMax bounds one POST /audiobooks/audience. The Library page's
// selection is a page of books; a bigger set is a script, which can loop.
const audienceBatchMax = 1000

// AudienceStore is what AudienceHandler writes through: the field-scoped book
// modifier and the per-user preference keyspace.
type AudienceStore interface {
	database.BookModifierPreservingUpdatedAt
	audience.PrefReader
	audience.PrefWriter
}

// AudienceHandler serves the owner's book-audience controls (hide a book from
// everyone else, mark it explicit) and each user's own explicit-content
// opt-in. See internal/audience for who then sees what.
type AudienceHandler struct {
	store AudienceStore
}

// NewAudienceHandler returns nil when the store lacks either capability, and
// the routes are then not mounted.
func NewAudienceHandler(store any) *AudienceHandler {
	s, ok := database.AsCapability[AudienceStore](store)
	if !ok {
		return nil
	}
	return &AudienceHandler{store: s}
}

// SetBookAudienceRequest is the body of POST /api/v1/audiobooks/audience.
// Each field is optional and only a field that is present is changed.
type SetBookAudienceRequest struct {
	BookIDs          []string `json:"book_ids"`
	HiddenFromOthers *bool    `json:"hidden_from_others"`
	// Explicit sets the owner's explicit flag, which a later metadata fetch
	// leaves alone.
	Explicit *bool `json:"explicit"`
	// ResetExplicit hands the explicit flag back to the metadata provider:
	// it clears the owner's choice and the value, so the next fetch fills it.
	ResetExplicit bool `json:"reset_explicit"`
}

// bookAudienceDTO is one book's audience state as the web UI shows it.
type bookAudienceDTO struct {
	ID               string `json:"id"`
	HiddenFromOthers bool   `json:"hidden_from_others"`
	Explicit         *bool  `json:"explicit"`
	ExplicitSetBy    string `json:"explicit_set_by,omitempty"`
}

// SetBookAudience handles POST /api/v1/audiobooks/audience: the owner hides or
// un-hides books, or marks them explicit or not, in one call for a selection.
//
// The route requires users.manage (the owner, internal/audience): the set of
// books another person can see is theirs to decide, not an editor's.
//
// Written with ModifyBookPreservingUpdatedAt: neither flag reaches an audio
// file's tags, so stamping UpdatedAt would make the next batch save rewrite
// identical tags into every file of every book touched.
func (h *AudienceHandler) SetBookAudience(c *gin.Context) {
	var req SetBookAudienceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}
	if req.HiddenFromOthers == nil && req.Explicit == nil && !req.ResetExplicit {
		httputil.RespondWithBadRequest(c, "nothing to change: set hidden_from_others, explicit or reset_explicit")
		return
	}
	if req.Explicit != nil && req.ResetExplicit {
		httputil.RespondWithBadRequest(c, "explicit and reset_explicit cannot be combined")
		return
	}
	ids := make([]string, 0, len(req.BookIDs))
	seen := make(map[string]struct{}, len(req.BookIDs))
	for _, id := range req.BookIDs {
		id = strings.TrimSpace(id)
		if _, dup := seen[id]; id == "" || dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		httputil.RespondWithBadRequest(c, "book_ids is empty")
		return
	}
	if len(ids) > audienceBatchMax {
		httputil.RespondWithBadRequest(c, "too many book_ids in one request")
		return
	}

	updated := make([]bookAudienceDTO, 0, len(ids))
	var missing []string
	for _, id := range ids {
		book, err := h.store.ModifyBookPreservingUpdatedAt(id, func(b *database.Book) error {
			if req.HiddenFromOthers != nil {
				b.HiddenFromOthers = *req.HiddenFromOthers
			}
			switch {
			case req.Explicit != nil:
				v := *req.Explicit
				b.Explicit, b.ExplicitSetBy = &v, database.ExplicitSetByOwner
			case req.ResetExplicit:
				b.Explicit, b.ExplicitSetBy = nil, ""
			}
			return nil
		})
		// (nil, nil) is the modifier's answer for a missing book.
		if err == nil && book == nil {
			missing = append(missing, id)
			continue
		}
		if err != nil {
			// Books already written stay written; the response says which.
			httputil.RespondWithErrorFields(c, http.StatusInternalServerError,
				"could not update book "+id, "audience_write_failed",
				map[string]any{"updated": updated, "not_found": missing})
			return
		}
		updated = append(updated, bookAudienceDTO{
			ID: book.ID, HiddenFromOthers: book.HiddenFromOthers,
			Explicit: book.Explicit, ExplicitSetBy: book.ExplicitSetBy,
		})
	}
	if missing == nil {
		missing = []string{}
	}
	httputil.RespondWithOK(c, gin.H{"updated": updated, "not_found": missing})
}

// contentPreferencesDTO is the signed-in user's own content settings.
type contentPreferencesDTO struct {
	ShowExplicit bool `json:"show_explicit"`
	// SeesEverything is true for the owner, who sees every book (hidden and
	// explicit) whatever show_explicit says; the UI greys the switch out.
	SeesEverything bool `json:"sees_everything"`
}

// GetContentPreferences handles GET /api/v1/me/content-preferences.
func (h *AudienceHandler) GetContentPreferences(c *gin.Context) {
	u, ok := servermiddleware.CurrentUser(c)
	if !ok || u == nil {
		httputil.RespondWithUnauthorized(c, "authentication required")
		return
	}
	on, err := audience.ShowsExplicit(h.store, u.ID)
	if err != nil {
		httputil.RespondWithInternalError(c, "could not read content preferences")
		return
	}
	httputil.RespondWithOK(c, contentPreferencesDTO{ShowExplicit: on, SeesEverything: SeesEverything(c)})
}

// PutContentPreferences handles PUT /api/v1/me/content-preferences: each user
// turns explicit content on or off for themselves. It never reveals a book the
// owner hid (internal/audience).
func (h *AudienceHandler) PutContentPreferences(c *gin.Context) {
	u, ok := servermiddleware.CurrentUser(c)
	if !ok || u == nil {
		httputil.RespondWithUnauthorized(c, "authentication required")
		return
	}
	var req struct {
		ShowExplicit *bool `json:"show_explicit"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.ShowExplicit == nil {
		httputil.RespondWithBadRequest(c, "request body must be {\"show_explicit\": true|false}")
		return
	}
	if err := audience.SetShowsExplicit(h.store, u.ID, *req.ShowExplicit); err != nil {
		httputil.RespondWithInternalError(c, "could not save content preferences")
		return
	}
	httputil.RespondWithOK(c, contentPreferencesDTO{ShowExplicit: *req.ShowExplicit, SeesEverything: SeesEverything(c)})
}

// SeesEverything reports whether the caller is the owner for audience
// purposes: holds users.manage, judged as s.perm judges a route (the core
// identity bridge first, else the request's effective permissions, and every
// caller while auth is off).
func SeesEverything(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	ctx := c.Request.Context()
	// The web API's audience middleware already placed the caller, with the
	// same gate the routes use (auth off and first run included); agree with it.
	if audience.HasResolver(ctx) {
		return audience.FromContext(ctx) == audience.Everything
	}
	held, bridged := legacyauth.HeldOrAuthOff(ctx, string(auth.PermUsersManage))
	if !bridged {
		held = auth.Can(ctx, auth.PermUsersManage)
	}
	return held
}

// AudienceOf resolves the caller's audience for the web API's book reads, the
// same rule the Audiobookshelf surface applies (abs.Handler.audienceOf).
// Errors reading the preference resolve to audience.Clean.
func AudienceOf(c *gin.Context, prefs audience.PrefReader) audience.Audience {
	if c != nil && c.Request != nil && audience.HasResolver(c.Request.Context()) {
		return audience.FromContext(c.Request.Context())
	}
	if SeesEverything(c) {
		return audience.Everything
	}
	u, ok := servermiddleware.CurrentUser(c)
	if !ok || u == nil {
		return audience.Clean
	}
	on, err := audience.ShowsExplicit(prefs, u.ID)
	if err != nil {
		return audience.Clean
	}
	return audience.For(false, on)
}
