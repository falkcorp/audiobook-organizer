// file: internal/server/handlers/audience.go
// guid: 4fda39a1-c929-46e3-9fdc-20b2d3a57f68

package handlers

import (
	"net/http"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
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
	// changed runs after a write that may have changed who sees a book. Nil
	// means nothing is cached.
	changed func()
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

// OnChange sets what runs once SetBookAudience has written, before it answers:
// the server drops every cached answer to who sees which book, so a book just
// hidden is gone from the next request of everyone else.
func (h *AudienceHandler) OnChange(changed func()) *AudienceHandler {
	h.changed = changed
	return h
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
	// ShareWith adds user ids to each book's share list (Book.SharedWith):
	// those users see the book even though it is hidden or explicit.
	ShareWith []string `json:"share_with"`
	// UnshareWith removes user ids from each book's share list. A user in
	// both lists is refused.
	UnshareWith []string `json:"unshare_with"`
}

// bookAudienceDTO is one book's audience state as the web UI shows it.
type bookAudienceDTO struct {
	ID               string   `json:"id"`
	HiddenFromOthers bool     `json:"hidden_from_others"`
	Explicit         *bool    `json:"explicit"`
	ExplicitSetBy    string   `json:"explicit_set_by,omitempty"`
	SharedWith       []string `json:"shared_with"`
}

// SetBookAudience handles POST /api/v1/audiobooks/audience: the owner hides or
// un-hides books, marks them explicit or not, or shares them with chosen
// users, in one call for a selection.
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
	share, ok := cleanUserIDs(req.ShareWith)
	if !ok {
		httputil.RespondWithBadRequest(c, "too many user ids in share_with")
		return
	}
	unshare, ok := cleanUserIDs(req.UnshareWith)
	if !ok {
		httputil.RespondWithBadRequest(c, "too many user ids in unshare_with")
		return
	}
	for _, id := range share {
		if slices.Contains(unshare, id) {
			httputil.RespondWithBadRequest(c, "a user cannot be in both share_with and unshare_with")
			return
		}
	}
	if req.HiddenFromOthers == nil && req.Explicit == nil && !req.ResetExplicit && len(share) == 0 && len(unshare) == 0 {
		httputil.RespondWithBadRequest(c, "nothing to change: set hidden_from_others, explicit, reset_explicit, share_with or unshare_with")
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

	updated, missing, failed, err := h.writeAudience(ids, &req, share, unshare)
	if h.changed != nil {
		// Also when a write failed: the ones before it landed, and the failed
		// one may have.
		h.changed()
	}
	if err != nil {
		// Books already written stay written; the response says which.
		httputil.RespondWithErrorFields(c, http.StatusInternalServerError,
			"could not update book "+failed, "audience_write_failed",
			map[string]any{"updated": updated, "not_found": missing})
		return
	}
	if missing == nil {
		missing = []string{}
	}
	httputil.RespondWithOK(c, gin.H{"updated": updated, "not_found": missing})
}

// writeAudience applies req to each book in turn and stops at the first write
// that fails, naming the book.
func (h *AudienceHandler) writeAudience(ids []string, req *SetBookAudienceRequest, share, unshare []string) (updated []bookAudienceDTO, missing []string, failed string, err error) {
	if len(share) > 0 || len(unshare) > 0 {
		// The next request resolves its viewer from the new shares, not a
		// share index up to 30 s old.
		defer audience.ForgetShares()
	}
	updated = make([]bookAudienceDTO, 0, len(ids))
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
			b.SharedWith = applyShares(b.SharedWith, share, unshare)
			return nil
		})
		if err != nil {
			return updated, missing, id, err
		}
		// (nil, nil) is the modifier's answer for a missing book.
		if book == nil {
			missing = append(missing, id)
			continue
		}
		updated = append(updated, bookAudienceDTO{
			ID: book.ID, HiddenFromOthers: book.HiddenFromOthers,
			Explicit: book.Explicit, ExplicitSetBy: book.ExplicitSetBy,
			SharedWith: nonNil(book.SharedWith),
		})
	}
	return updated, missing, "", nil
}

// shareUsersMax bounds one request's share_with or unshare_with: a household
// library has a handful of users.
const shareUsersMax = 100

// cleanUserIDs trims, drops blanks and de-duplicates ids; false when there
// are more than shareUsersMax.
func cleanUserIDs(ids []string) ([]string, bool) {
	if len(ids) > shareUsersMax {
		return nil, false
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, true
}

// applyShares is cur with add appended (each once) and remove taken out,
// sorted so the stored list does not churn with request order. An empty
// result is nil, which the book's JSON omits.
func applyShares(cur, add, remove []string) []string {
	if len(add) == 0 && len(remove) == 0 {
		return cur
	}
	out := make([]string, 0, len(cur)+len(add))
	for _, id := range append(slices.Clone(cur), add...) {
		if id != "" && !slices.Contains(remove, id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// contentPreferencesDTO is the signed-in user's own content settings.
type contentPreferencesDTO struct {
	// ShowExplicit is the user's own switch (unset reads as on). It only
	// shows explicit books once ExplicitAllowed.
	ShowExplicit bool `json:"show_explicit"`
	// ExplicitAllowed is whether the owner let this user see explicit books
	// (owner's rule, 2026-12-21). Without it the UI greys the switch out.
	ExplicitAllowed bool `json:"explicit_allowed"`
	// SeesEverything is true for the owner, who sees every book (hidden and
	// explicit) whatever show_explicit says; the UI greys the switch out.
	SeesEverything bool `json:"sees_everything"`
}

func (h *AudienceHandler) contentPreferences(c *gin.Context, userID string) (contentPreferencesDTO, error) {
	on, err := audience.ShowsExplicitOrUnset(h.store, userID)
	if err != nil {
		return contentPreferencesDTO{}, err
	}
	allowed, err := audience.ExplicitAllowed(h.store, userID)
	if err != nil {
		return contentPreferencesDTO{}, err
	}
	return contentPreferencesDTO{ShowExplicit: on, ExplicitAllowed: allowed, SeesEverything: SeesEverything(c)}, nil
}

// GetContentPreferences handles GET /api/v1/content-preferences.
func (h *AudienceHandler) GetContentPreferences(c *gin.Context) {
	u, ok := servermiddleware.CurrentUser(c)
	if !ok || u == nil {
		httputil.RespondWithUnauthorized(c, "authentication required")
		return
	}
	dto, err := h.contentPreferences(c, u.ID)
	if err != nil {
		httputil.RespondWithInternalError(c, "could not read content preferences")
		return
	}
	httputil.RespondWithOK(c, dto)
}

// PutContentPreferences handles PUT /api/v1/content-preferences: a user the
// owner allowed explicit content turns it on or off for themselves. Turning
// it off is always allowed; turning it on without the owner's allow is
// refused (403). It never reveals a book the owner hid (internal/audience).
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
	if *req.ShowExplicit && !SeesEverything(c) {
		allowed, err := audience.ExplicitAllowed(h.store, u.ID)
		if err != nil {
			httputil.RespondWithInternalError(c, "could not read content preferences")
			return
		}
		if !allowed {
			httputil.RespondWithForbidden(c, "the library owner has not allowed explicit content for this account")
			return
		}
	}
	if err := audience.SetShowsExplicit(h.store, u.ID, *req.ShowExplicit); err != nil {
		httputil.RespondWithInternalError(c, "could not save content preferences")
		return
	}
	dto, err := h.contentPreferences(c, u.ID)
	if err != nil {
		httputil.RespondWithInternalError(c, "could not read content preferences")
		return
	}
	httputil.RespondWithOK(c, dto)
}

// explicitAllowedMax bounds one GET /content-permissions?user_ids= list.
const explicitAllowedMax = 500

// GetContentPermissions handles GET /api/v1/content-permissions?user_ids=a,b:
// the owner reads which users may see explicit books. users.manage only.
func (h *AudienceHandler) GetContentPermissions(c *gin.Context) {
	var ids []string
	for _, id := range strings.Split(c.Query("user_ids"), ",") {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) > explicitAllowedMax {
		httputil.RespondWithBadRequest(c, "too many user_ids")
		return
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed, err := audience.ExplicitAllowed(h.store, id)
		if err != nil {
			httputil.RespondWithInternalError(c, "could not read content permissions")
			return
		}
		out[id] = allowed
	}
	httputil.RespondWithOK(c, gin.H{"explicit_allowed": out})
}

// PutContentPermissions handles PUT /api/v1/content-permissions/:user_id
// {"explicit_allowed": bool}: the owner allows or stops a user seeing
// explicit books. users.manage only; a user can never allow themselves.
func (h *AudienceHandler) PutContentPermissions(c *gin.Context) {
	userID := strings.TrimSpace(c.Param("user_id"))
	if userID == "" {
		httputil.RespondWithBadRequest(c, "user_id is required")
		return
	}
	var req struct {
		ExplicitAllowed *bool `json:"explicit_allowed"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.ExplicitAllowed == nil {
		httputil.RespondWithBadRequest(c, "request body must be {\"explicit_allowed\": true|false}")
		return
	}
	if err := audience.SetExplicitAllowed(h.store, userID, *req.ExplicitAllowed); err != nil {
		httputil.RespondWithInternalError(c, "could not save content permissions")
		return
	}
	httputil.RespondWithOK(c, gin.H{"user_id": userID, "explicit_allowed": *req.ExplicitAllowed})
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
	held, bridged := authbridge.HeldOrAuthOff(ctx, string(auth.PermUsersManage))
	if !bridged {
		held = auth.Can(ctx, auth.PermUsersManage)
	}
	return held
}
