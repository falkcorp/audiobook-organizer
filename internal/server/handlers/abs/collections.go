// file: internal/server/handlers/abs/collections.go
// guid: 6b3d81f0-4a27-4e95-8c16-0d75be2439af

package abs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// ── Collections ─────────────────────────────────────────────────────────────
//
// 🔴 WHAT WAS BROKEN, MEASURED. The app's Collections tab listed nothing and its
// create sheet failed silently. Both halves were unimplemented, in different ways:
//
//	GET  /api/libraries/:libraryId/collections → h.EmptyPage, a stub that returns
//	                                             a valid, permanently empty Page<T>
//	POST /api/collections                      → no route at all
//
// Production journal, 2026-08-16 15:45:10-15:45:12, five attempts in two seconds
// from a single client (the user pressing Create repeatedly):
//
//	WARN http request method=POST path=/api/collections status=404
//	     message="endpoint not found" clientIP=…
//
// The list stub is the more dangerous of the two, and it is the same defect class
// as the series bug fixed in #2496: an empty 200 is indistinguishable from "you
// have no collections". Nothing errors, nothing logs, and the feature reads as
// working-but-unused for as long as it ships.
//
// ✅ THE NAMESPACE WAS ALREADY RESERVED, so this file adds no collision-table
// entry. "/api/collections" is in absUnimplementedNamespaces
// (wire_abs_routes.go:193), which absReservedPath() matches by prefix, so these
// paths already skip the /api/* → /api/v1/* compatibility redirect. That matters
// more for collections than it did for playlists: a 301 on a POST drops the body
// on many HTTP clients, so an unreserved create route would have "succeeded" with
// an empty payload. Verified there is no /api/v1/collections twin to redirect to
// — this namespace has exactly one implementation, the one below.
//
// 🔴 COLLECTIONS ARE SERVER-WIDE. DO NOT COPY THE PLAYLIST OWNERSHIP CHECK.
// playlists.go 404s when CreatedByUserID != the caller, and that is correct there:
// a playlist belongs to a person. A collection belongs to the server — every user
// sees every collection, by explicit product decision. CreatedByUserID survives
// only as the DTO's `userId` attribution field and is NEVER an access decision.
// Reintroducing an ownership filter here would hide most collections from most
// users while looking like a security improvement.
//
// WRITES ARE GATED, READS ARE NOT. Any authenticated user may list and open
// collections; creating, editing and deleting requires PermCollectionsManage.
// The admin role is seeded from All() and SeedRoles recomputes existing roles on
// every boot (internal/auth/seed.go), so admins acquire this permission on the
// next restart with no backfill — which is why a single permission gate satisfies
// "admins, plus anyone granted the collections permission" without an
// admin-OR-permission special case.

// 🔴 A DYNAMIC COLLECTION WITH A PER-USER RULE IS EVALUATED FOR THE VIEWER (owner
// decision 2026-10-25). A query that uses read_status, progress_pct or last_played
// answers "for whom?", and the answer is the signed-in user: two readers of the same
// collection see different books, and nobody can learn another user's listening
// state from its members. Such a collection stores no member list (the stored
// MaterializedBookIDs is empty by construction and is never served here even if a
// pre-change row still holds one), so this surface asks the injected
// CollectionViewerMembers for the caller's own members. With none injected, or no
// resolvable viewer, or an evaluation that cannot run (index closed), the
// collection shows no books: it fails closed, never to the creator's list.
// Collections without a per-user rule keep serving their stored list, as before.
//
// "Per-user rule" includes a query that does not parse (search.QueryMayUsePerUserField):
// "cannot tell" is never "serve the stored list".
//
// lastUpdate of such a collection is the time of the request, not UpdatedAt: its
// members change on every position heartbeat and whenever the library gains a
// matching book, none of which touches the row, so a stored timestamp would tell a
// client that caches by lastUpdate that a stale list is current. A client therefore
// refetches it each time, which is the price of a list that depends on who is
// asking and on state that moves; it is also what a viewer who just finished a book
// needs to see the collection change.

// CollectionViewerMembers evaluates the per-viewer dynamic collections in cols for
// viewerID: collection id to ordered book ids. A collection absent from the map is
// not per-viewer; one present with an empty list shows nothing. Implemented by the
// native collection handler so the two surfaces share one definition. ctx is the
// request's; the error is only ever its cancellation, in which case the answer is
// partial and the caller drops the page.
type CollectionViewerMembers func(ctx context.Context, cols []database.Collection, viewerID string) (ViewerMembers, error)

// ViewerMembers is what CollectionViewerMembers answers: the members, and which of
// the per-viewer collections could not be worked out at all.
type ViewerMembers struct {
	// Sets maps a per-viewer collection id to the caller's ordered book ids. A
	// collection absent from it is not per-viewer.
	Sets map[string][]string
	// Unavailable holds the ids of per-viewer collections whose members could not be
	// worked out (the search index is closed or rebuilding, the query is refused, the
	// caller's state could not be read). Their Sets entry is empty, and that emptiness
	// means "unknown". The list routes still show them with no books, because a page
	// of collections cannot fail for one of its rows; the detail route answers 503
	// rather than serve an empty collection as the truth.
	Unavailable map[string]struct{}
}

// CollectionStore is the narrow slice of the store this surface needs.
//
// Optional, exactly like PlaylistStore: with a nil store the list route keeps
// answering the empty page it answered before (a valid Page<T>) rather than
// 500-ing, and the write routes report the feature as unavailable.
type CollectionStore interface {
	ListCollections(collectionType string, limit, offset int) ([]database.Collection, int, error)
	GetCollection(id string) (*database.Collection, error)
	CreateCollection(col *database.Collection) (*database.Collection, error)
	UpdateCollection(col *database.Collection) error
	DeleteCollection(id string) error
	// The membership routes (single add/remove, batch add/remove) write through
	// the store's locked operations, never read-modify-write of col.BookIDs, so
	// two racing writers cannot lose one another's change.
	database.CollectionMembershipStore
}

// absCollectionPageSize bounds one page of collections. Like playlists, the
// client has no paging UI for this list, so it is a safety bound rather than a
// pagination scheme.
const absCollectionPageSize = 500

// ── GET /api/libraries/:libraryId/collections ───────────────────────────────

// LibraryCollections handles the collection list, replacing the EmptyPage stub.
func (h *Handler) LibraryCollections(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	if h.collections == nil {
		respondJSON(c, http.StatusOK, pageResponse{Results: []any{}})
		return
	}

	// "" = both static and dynamic. A dynamic collection is a first-class
	// collection to this surface; see collectionBookIDs.
	cols, _, err := h.collections.ListCollections("", absCollectionPageSize, 0)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not list collections")
		return
	}

	// One batched expansion for the whole page rather than one per collection —
	// membership is user-controlled and can reach library scale, which is the
	// loop shape CLAUDE.md's concurrency section exists to prevent.
	byCollection := h.collectionsPageBooks(c, cols)
	if byCollection.gone {
		c.AbortWithStatus(statusClientClosedRequest)
		return
	}

	results := make([]any, 0, len(cols))
	for i := range cols {
		results = append(results, h.collectionDTO(&cols[i], byCollection))
	}
	// Total is what was RETURNED. A total larger than results would tell the
	// client there are pages it has no parameter to fetch.
	respondJSON(c, http.StatusOK, pageResponse{Results: results, Total: len(results)})
}

// ── GET /api/collections/:id ────────────────────────────────────────────────

// CollectionDetail handles opening one collection.
//
// This route exists for the same reason PlaylistDetail does: the list and the
// detail are separate paths, and shipping only the list is what made every
// playlist open empty on 2026-08-13.
func (h *Handler) CollectionDetail(c *gin.Context) {
	col, ok := h.lookupCollection(c)
	if !ok {
		return
	}
	page := h.collectionsPageBooks(c, []database.Collection{*col})
	if page.gone {
		c.AbortWithStatus(statusClientClosedRequest)
		return
	}
	// A read of one collection whose members could not be worked out is an error,
	// not an empty collection: the list routes have to show such a row with no books
	// (one row cannot fail a page), but a client that asked for this one collection
	// can be told to try again, and does not cache an empty list as the answer.
	if _, failed := page.unavailable[col.ID]; failed {
		respondError(c, http.StatusServiceUnavailable,
			"this collection's members could not be worked out right now; try again shortly")
		return
	}
	respondJSON(c, http.StatusOK, h.collectionDTO(col, page))
}

// ── POST /api/collections ───────────────────────────────────────────────────

// absCollectionCreateReq is the ABS create payload.
//
// `books` carries libraryItemIds (sync ids), NOT our internal book ULIDs — every
// client-visible id on this surface comes from the sync_item keyspace. They are
// translated back on the way in; see resolveSyncIDs.
type absCollectionCreateReq struct {
	LibraryID   string   `json:"libraryId"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Books       []string `json:"books"`
}

// CreateCollection handles POST /api/collections — the request that 404'd.
func (h *Handler) CreateCollection(c *gin.Context) {
	if !h.canManageCollections(c) {
		return
	}

	var req absCollectionCreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid collection payload")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		respondError(c, http.StatusBadRequest, "collection name is required")
		return
	}

	u, _ := servermiddleware.CurrentUser(c)
	createdBy := ""
	if u != nil {
		createdBy = u.ID
	}

	// ABS has no notion of a dynamic collection, so anything created through this
	// surface is static. Dynamic collections are created on the native API, and
	// this surface renders them as ordinary collections of their materialized
	// members — the client never needs to know the difference.
	bookIDs, rerr := h.resolveSyncIDs(req.Books)
	if rerr != nil {
		respondResolveError(c)
		return
	}
	col := &database.Collection{
		Name:            name,
		Description:     strings.TrimSpace(req.Description),
		Type:            database.CollectionTypeStatic,
		BookIDs:         bookIDs,
		CreatedByUserID: createdBy,
	}

	created, err := h.collections.CreateCollection(col)
	if err != nil {
		// A duplicate name is the user's mistake, not the server's; reporting it
		// as 500 would send the app's generic "something went wrong" for a
		// condition the user can fix by typing a different name.
		if errors.Is(err, database.ErrCollectionNameInUse) {
			respondError(c, http.StatusConflict, err.Error())
			return
		}
		respondError(c, http.StatusInternalServerError, "could not create collection")
		return
	}

	h.respondCollection(c, created)
}

// ── PATCH /api/collections/:id ──────────────────────────────────────────────

// absCollectionUpdateReq uses pointers so an absent field is distinguishable
// from a cleared one: `{"description":""}` clears the description, whereas
// omitting the key leaves it alone. A value-typed struct would silently blank
// every field the client did not send.
type absCollectionUpdateReq struct {
	Name        *string   `json:"name,omitempty"`
	Description *string   `json:"description,omitempty"`
	Books       *[]string `json:"books,omitempty"`
}

// UpdateCollection handles PATCH /api/collections/:id.
func (h *Handler) UpdateCollection(c *gin.Context) {
	if !h.canManageCollections(c) {
		return
	}
	col, ok := h.lookupCollection(c)
	if !ok {
		return
	}

	var req absCollectionUpdateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid collection payload")
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			respondError(c, http.StatusBadRequest, "collection name cannot be empty")
			return
		}
		col.Name = name
	}
	if req.Description != nil {
		col.Description = strings.TrimSpace(*req.Description)
	}
	if req.Books != nil {
		// Editing membership through this surface only makes sense for a static
		// collection: a dynamic collection's membership is the query's answer,
		// and accepting a book list would produce a set the next evaluation
		// silently discards — a write that appears to work and does not persist.
		if col.Type == database.CollectionTypeDynamic {
			respondError(c, http.StatusConflict,
				"this is a dynamic collection; its members come from its query")
			return
		}
		ids, rerr := h.resolveSyncIDs(*req.Books)
		if rerr != nil {
			respondResolveError(c)
			return
		}
		// Omitting a stored member is refused (409), never silently kept or
		// blindly removed; see database.MemberListOmitted.
		visible, verr := h.visibleMembers(c.Request.Context(), h.audienceOf(c), col.BookIDs)
		if verr != nil {
			respondError(c, http.StatusServiceUnavailable, "could not read collection members; nothing was changed, retry")
			return
		}
		if omitted := database.MemberListOmitted(visible, ids, nil); len(omitted) > 0 {
			respondError(c, http.StatusConflict,
				"books omits books currently in this collection (it may have changed since you loaded it); reload and retry, and use batch/remove or DELETE /api/collections/:id/book/:bookId to remove books")
			return
		}
		col.BookIDs = database.MergeMemberListNoLoss(col.BookIDs, ids)
	}

	// col was read from the store and still carries whatever list the row held. For
	// a per-viewer collection the store itself drops that list on write
	// (database.SetCollectionPerViewerClassifier), so this edit of the name or
	// description cannot write a creator's list back with a fresh Version.
	if err := h.collections.UpdateCollection(col); err != nil {
		if errors.Is(err, database.ErrCollectionVersionConflict) || errors.Is(err, database.ErrCollectionNameInUse) {
			respondError(c, http.StatusConflict, err.Error())
			return
		}
		respondError(c, http.StatusInternalServerError, "could not update collection")
		return
	}

	h.respondCollection(c, col)
}

// ── DELETE /api/collections/:id ─────────────────────────────────────────────

// DeleteCollection handles DELETE /api/collections/:id.
func (h *Handler) DeleteCollection(c *gin.Context) {
	if !h.canManageCollections(c) {
		return
	}
	col, ok := h.lookupCollection(c)
	if !ok {
		return
	}
	if err := h.collections.DeleteCollection(col.ID); err != nil {
		respondError(c, http.StatusInternalServerError, "could not delete collection")
		return
	}
	respondJSON(c, http.StatusOK, gin.H{"id": col.ID})
}

// ── POST /api/collections/:id/book, DELETE /api/collections/:id/book/:bookId ─

// absCollectionBookReq is the single-book add payload.
type absCollectionBookReq struct {
	ID string `json:"id"`
}

// AddBookToCollection handles POST /api/collections/:id/book.
func (h *Handler) AddBookToCollection(c *gin.Context) {
	if !h.canManageCollections(c) {
		return
	}
	col, ok := h.lookupCollection(c)
	if !ok {
		return
	}
	if col.Type == database.CollectionTypeDynamic {
		respondError(c, http.StatusConflict,
			"this is a dynamic collection; its members come from its query")
		return
	}

	var req absCollectionBookReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "invalid payload")
		return
	}
	ids, rerr := h.resolveSyncIDs([]string{req.ID})
	if rerr != nil {
		respondResolveError(c)
		return
	}
	if len(ids) == 0 {
		respondError(c, http.StatusNotFound, "book not found")
		return
	}
	// Adding a book already present is a no-op rather than an error or a
	// duplicate entry: the client's own list is the user's mental model, and a
	// collection holding the same book twice has no meaning. The store skips ids
	// already present and does not bump Version when nothing changed.
	updated, err := h.collections.AddBooksToCollection(col.ID, ids[:1])
	if err != nil {
		h.respondMembershipError(c, err)
		return
	}
	h.respondCollection(c, updated)
}

// RemoveBookFromCollection handles DELETE /api/collections/:id/book/:bookId.
func (h *Handler) RemoveBookFromCollection(c *gin.Context) {
	if !h.canManageCollections(c) {
		return
	}
	col, ok := h.lookupCollection(c)
	if !ok {
		return
	}
	if col.Type == database.CollectionTypeDynamic {
		respondError(c, http.StatusConflict,
			"this is a dynamic collection; its members come from its query")
		return
	}

	target, rerr := h.resolveSyncIDs([]string{strings.TrimSpace(c.Param("bookId"))})
	if rerr != nil {
		respondResolveError(c)
		return
	}
	if len(target) == 0 {
		// The sync id does not resolve. The collection cannot contain it, so the
		// requested end state already holds; report the collection unchanged
		// rather than an error the user cannot act on.
		h.respondCollection(c, col)
		return
	}

	// withoutMembers, not a plain id compare: the client holds the SURVIVOR's
	// id for a member that is stored as a merge loser (the list renders the
	// survivor in its place), and removing it must remove the stored loser.
	// It runs inside the store's lock against the CURRENT membership, so a
	// member added by a racing request is neither dropped nor resurrected.
	updated, err := h.collections.UpdateCollectionBooks(col.ID, func(current []string) ([]string, error) {
		return h.withoutMembers(current, target), nil
	})
	if err != nil {
		h.respondMembershipError(c, err)
		return
	}
	h.respondCollection(c, updated)
}

// ── POST /api/collections/:id/batch/add, /batch/remove ──────────────────────
//
// 🔴 BOTH 301'd INTO /api/v1 ON PRODUCTION until 2026-09-19 (item-6 decode
// matrix). The client re-issues a redirected POST as a GET, so a multi-select
// "add to collection" silently did nothing. Payload is ABS's
// {"books":[libraryItemId…]}; the answer is the full collection, the same body
// the single-book routes return.

// absCollectionBatchReq is the batch add/remove payload.
type absCollectionBatchReq struct {
	Books []string `json:"books"`
}

// BatchAddToCollection handles POST /api/collections/:id/batch/add.
func (h *Handler) BatchAddToCollection(c *gin.Context) {
	h.batchEditCollection(c, func(current, ids []string) []string {
		for _, id := range ids {
			if !slices.Contains(current, id) {
				current = append(current, id)
			}
		}
		return current
	})
}

// BatchRemoveFromCollection handles POST /api/collections/:id/batch/remove.
func (h *Handler) BatchRemoveFromCollection(c *gin.Context) {
	h.batchEditCollection(c, func(current, ids []string) []string {
		return h.withoutMembers(current, ids)
	})
}

// batchEditCollection is the shared body of the two batch routes: gate, resolve,
// reject dynamic collections, apply, and persist in ONE locked store call — so
// the whole batch lands or none of it does, applied to the membership that is
// stored at that moment rather than to a copy read earlier in the request.
func (h *Handler) batchEditCollection(c *gin.Context, apply func(current, ids []string) []string) {
	if !h.canManageCollections(c) {
		return
	}
	col, ok := h.lookupCollection(c)
	if !ok {
		return
	}
	if col.Type == database.CollectionTypeDynamic {
		respondError(c, http.StatusConflict,
			"this is a dynamic collection; its members come from its query")
		return
	}
	var req absCollectionBatchReq
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Books) == 0 {
		respondError(c, http.StatusBadRequest, "books are required")
		return
	}
	ids, rerr := h.resolveSyncIDs(req.Books)
	if rerr != nil {
		respondResolveError(c)
		return
	}
	updated, err := h.collections.UpdateCollectionBooks(col.ID, func(current []string) ([]string, error) {
		return apply(current, ids), nil
	})
	if err != nil {
		h.respondMembershipError(c, err)
		return
	}
	h.respondCollection(c, updated)
}

// respondMembershipError maps a locked membership operation's error onto the
// statuses this surface already used: a dynamic collection answers the same 409
// text as the up-front check, a collection deleted mid-request is a 404, and
// anything else is a 500. There is no version-conflict branch because the store
// no longer raises one for membership: it re-reads the row inside the lock.
func (h *Handler) respondMembershipError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, database.ErrCollectionNotStatic):
		respondError(c, http.StatusConflict,
			"this is a dynamic collection; its members come from its query")
	case errors.Is(err, database.ErrCollectionNotFound):
		respondError(c, http.StatusNotFound, "collection not found")
	default:
		respondError(c, http.StatusInternalServerError, "could not update collection")
	}
}

// ── shared plumbing ─────────────────────────────────────────────────────────

// canManageCollections enforces the write gate, writing the response itself and
// reporting whether the caller may proceed.
//
// It answers 403 rather than 404 on purpose, unlike the playlist ownership
// check: collection ids are not secret here (every user can list every
// collection), so there is nothing for a 404 to conceal, and 403 tells the user
// the true reason their Create button failed.
func (h *Handler) canManageCollections(c *gin.Context) bool {
	if h.collections == nil {
		respondError(c, http.StatusServiceUnavailable, "collections are not available")
		return false
	}
	u, found := servermiddleware.CurrentUser(c)
	if !found || u == nil {
		respondError(c, http.StatusUnauthorized, "authentication required")
		return false
	}
	return h.holds(c, auth.PermCollectionsManage)
}

// holds reports whether the caller holds p, writing the 403 itself when not.
func (h *Handler) holds(c *gin.Context, p auth.Permission) bool {
	// ABSRequireAuth's Bind() loads the caller's effective permissions into the
	// request context (narrowed by API-key scope), so auth.Can is meaningful on
	// this surface — it is not a no-op the way a bare c.Get would be.
	//
	// Under core identity (F4-08 B7) the atom's table entry is judged through
	// the principal stage 12 bound instead.
	held, bridged := authbridge.Held(c.Request.Context(), string(p))
	if !bridged {
		held = auth.Can(c.Request.Context(), p)
	}
	if !held {
		respondError(c, http.StatusForbidden, "permission denied: "+string(p))
		return false
	}
	return true
}

// lookupCollection resolves :id, writing the error response itself.
func (h *Handler) lookupCollection(c *gin.Context) (*database.Collection, bool) {
	if h.collections == nil {
		// 404 rather than an empty object: {} is not a valid collection shape and
		// throws in the Dart client (§6.6).
		respondError(c, http.StatusNotFound, "collection not found")
		return nil, false
	}
	if _, found := servermiddleware.CurrentUser(c); !found {
		respondError(c, http.StatusUnauthorized, "authentication required")
		return nil, false
	}
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		respondError(c, http.StatusNotFound, "collection not found")
		return nil, false
	}
	col, err := h.collections.GetCollection(id)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not read collection")
		return nil, false
	}
	if col == nil {
		respondError(c, http.StatusNotFound, "collection not found")
		return nil, false
	}
	// NO OWNERSHIP CHECK. See the file header: collections are server-wide.
	return col, true
}

// collectionBookIDs returns the ids whose books this collection currently shows
// to the caller. viewerSets is ViewerMembers' answer for the page.
//
// A dynamic collection's membership is its LAST EVALUATION, not its query —
// exactly as playlistDTO treats smart playlists. Evaluating the query here would
// make a read path depend on the Bleve index being open, and an unevaluated
// dynamic collection would then fail the whole library tab instead of rendering
// as empty. The exception is a per-viewer collection (a per-user rule): it has no
// stored list to serve, and the caller's own members come from viewerSets, empty
// when there are none.
func collectionBookIDs(col *database.Collection, viewerSets map[string][]string) []string {
	if col.Type != database.CollectionTypeDynamic {
		return col.BookIDs
	}
	if search.QueryMayUsePerUserField(col.Query) {
		return viewerSets[col.ID]
	}
	return col.MaterializedBookIDs
}

// collectionIsPerViewer reports whether who is asking decides col's members (see
// collectionBookIDs).
func collectionIsPerViewer(col *database.Collection) bool {
	return col.Type == database.CollectionTypeDynamic && search.QueryMayUsePerUserField(col.Query)
}

// callerID is the signed-in user's id, or "" when there is none. It is the viewer
// a per-viewer collection is evaluated for: an empty one matches nothing.
func callerID(c *gin.Context) string {
	if u, found := servermiddleware.CurrentUser(c); found && u != nil {
		return u.ID
	}
	return ""
}

// collectionsPageBooks expands every collection on the page in ONE batched load.
//
// Modelled on seriesPageBooks rather than playlistItems: playlistItems calls
// loadItemView per book, which is an N+1 over a list whose length the user
// controls. Collection membership is explicitly allowed to reach library scale,
// so the per-item form is not acceptable here.
//
// Each entry is a full ABS LibraryItem. That is the #2496 lesson: a typed client
// decodes books as [LibraryItem] as a unit, so ONE undecodable entry discards the
// entire response — which is how 23 of 50 series with real books rendered as
// "No Series Found". A book that fails to resolve is dropped rather than emitted
// as a partial object.
func (h *Handler) collectionsPageBooks(
	c *gin.Context,
	cols []database.Collection,
) collectionPage {
	ctx := c.Request.Context()
	out := collectionPage{books: make(map[string][]any, len(cols))}
	if len(cols) == 0 {
		return out
	}
	// The caller's own members for every per-viewer collection on the page, in one
	// bounded pass. Nil (nothing injected) leaves them empty: fail closed.
	var viewerSets map[string][]string
	if h.collectionViewerMembers != nil {
		viewer, err := h.collectionViewerMembers(ctx, cols, callerID(c))
		if err != nil {
			out.gone = true
			return out // the client went away mid-evaluation; nobody reads this page
		}
		viewerSets, out.unavailable = viewer.Sets, viewer.Unavailable
	}

	var ids []string
	seen := make(map[string]struct{})
	members := make([][]string, len(cols))
	for i := range cols {
		// Merge losers are shown as their survivor (canonicalMembers), so a
		// member merged away stays visible and removable instead of vanishing.
		listed := collectionBookIDs(&cols[i], viewerSets)
		if cols[i].Type == database.CollectionTypeDynamic {
			// A dynamic collection can match the whole library; expanding every
			// member into a full library item is paid per member. The cut is the
			// same one the native API and the stored row use, and the real count
			// is reported (collectionDTO). A static collection is the user's own
			// list and is served whole.
			var total int
			if listed, total = database.CapMembers(listed); total == 0 {
				total = cols[i].MaterializedTotal // a stored list that was cut when it was saved
			}
			if total > 0 {
				if out.total == nil {
					out.total = make(map[string]int)
				}
				out.total[cols[i].ID] = total
			}
		}
		members[i] = h.canonicalMembers(listed)
		for _, id := range members[i] {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out
	}

	views, err := h.memberViews(ctx, h.audienceOf(c), ids)
	if err != nil {
		out.gone = ctx.Err() != nil
		return out
	}
	byID := make(map[string]libraryItemDTO, len(views))
	for id := range views {
		v := views[id]
		byID[id] = h.minifiedItem(&v)
	}

	for i := range cols {
		member := members[i]
		items := make([]any, 0, len(member))
		for _, id := range member {
			dto, ok := byID[id]
			if !ok {
				continue // deleted book, or one whose sync id could not be minted
			}
			items = append(items, dto)
		}
		out.books[cols[i].ID] = items
	}
	return out
}

// collectionPage is the expansion of the collections on one page: the served
// books of each, and for a dynamic collection that has more members than are
// served (see database.MaxMaterializedMembers), how many it has.
type collectionPage struct {
	books map[string][]any
	total map[string]int
	// gone is set when the request's context ended during the expansion: the page
	// is empty because the client went away, not because the collections are.
	gone bool
	// unavailable is the per-viewer collections whose members could not be worked
	// out (ViewerMembers.Unavailable). Nil when none, or when no evaluator is injected.
	unavailable map[string]struct{}
}

// statusClientClosedRequest is nginx's 499: the client went away before the
// response was written. It is what the native handlers answer too.
const statusClientClosedRequest = 499

// respondCollection answers with one collection and its served members, or 499
// when the client went away while they were being worked out.
func (h *Handler) respondCollection(c *gin.Context, col *database.Collection) {
	page := h.collectionsPageBooks(c, []database.Collection{*col})
	if page.gone {
		c.AbortWithStatus(statusClientClosedRequest)
		return
	}
	respondJSON(c, http.StatusOK, h.collectionDTO(col, page))
}

// memberViews builds the item views for canonical member ids, keyed by book id.
// A member that is absent from the result is one the client is NOT shown:
// a deleted book, a merge loser, or one whose view cannot be built.
//
// 🔴 THIS IS THE SINGLE DEFINITION OF "WHAT THE CLIENT SEES" for membership
// lists. Both renders (collectionsPageBooks, playlistItems) and the
// omitted-member check on whole-list updates (visibleMembers) go through it,
// so the check can never demand a member the client was never shown — which
// is how a playlist holding a deleted book answered 409 to every reorder,
// forever, with no way for the app to remove the hidden member (review of
// #3470 at 0690ce2d6).
//
// One unbuildable book must not hide the rest: if the batched build fails, it
// falls back to building each book on its own and drops only the failures.
//
// A member aud may not see (internal/audience) is absent too, so it is never
// rendered, and a whole-list update by that viewer keeps it rather than
// demanding or deleting it: it rides through the no-loss merge like any other
// hidden member.
func (h *Handler) memberViews(ctx context.Context, aud audience.Audience, ids []string) (map[string]itemView, error) {
	out := make(map[string]itemView, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	all, err := h.library.GetBooksByIDs(ids)
	if err != nil {
		return nil, err
	}
	books := all[:0:0]
	for i := range all {
		if aud.Allows(&all[i]) {
			books = append(books, all[i])
		}
	}
	views, err := h.loadItemViews(ctx, books)
	if err != nil {
		for i := range books {
			if v, verr := h.loadItemView(ctx, &books[i]); verr == nil && v != nil {
				out[v.Book.ID] = *v
			}
		}
		return out, nil
	}
	for i := range views {
		out[views[i].Book.ID] = views[i]
	}
	return out, nil
}

// visibleMembers returns the stored list's members exactly as the render shows
// them: canonical (survivor) ids, in order, deduplicated, restricted to members
// memberViews can build. Hidden members are not in it; a whole-list update is
// checked against THIS set and hidden members ride through the no-loss merge.
func (h *Handler) visibleMembers(ctx context.Context, aud audience.Audience, stored []string) ([]string, error) {
	canon := h.canonicalMembers(stored)
	views, err := h.memberViews(ctx, aud, canon)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(canon))
	for _, id := range canon {
		if _, ok := views[id]; ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// canonicalBookID returns the book a client sees for a stored member id: the
// merge SURVIVOR when bookID lost a merge (its sync id now redirects), else
// bookID itself.
//
// Membership lists (collections, playlists) store book ids and are not rewritten
// when a merge happens, so a member can be a loser. Rendering the loser would
// hand the client a redirecting id (the B6 bug); dropping it made the book
// vanish from the list with no way to see or remove it. Substituting the
// survivor keeps it visible under an id that resolves to itself.
func (h *Handler) canonicalBookID(bookID string) string {
	if h.identity == nil {
		return bookID
	}
	// READ-ONLY lookup: this runs on every render and every retry, and a book
	// with no sync id cannot be a merge loser (a loser keeps its id).
	syncID, found, err := h.identity.GetSyncIDForBook(bookID)
	if err != nil || !found {
		return bookID
	}
	item, err := h.identity.ResolveSyncItem(syncID)
	if err != nil || item == nil || item.SyncID == syncID || item.CurrentBookID == "" {
		return bookID
	}
	return item.CurrentBookID
}

// canonicalMembers maps every member to canonicalBookID, keeping order and
// collapsing duplicates (a loser and its survivor both listed show once).
func (h *Handler) canonicalMembers(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		cid := h.canonicalBookID(id)
		if _, dup := seen[cid]; dup {
			continue
		}
		seen[cid] = struct{}{}
		out = append(out, cid)
	}
	return out
}

// withoutMembers returns stored minus every member whose stored id OR
// canonical (survivor) id is in drop, preserving order. The client can only
// name the survivor for a merged-away member, so matching on the stored id
// alone would leave the loser in place while reporting it removed.
func (h *Handler) withoutMembers(stored, drop []string) []string {
	dropSet := make(map[string]struct{}, len(drop))
	for _, id := range drop {
		dropSet[id] = struct{}{}
	}
	out := make([]string, 0, len(stored))
	for _, id := range stored {
		if _, hit := dropSet[id]; hit {
			continue
		}
		if _, hit := dropSet[h.canonicalBookID(id)]; hit {
			continue
		}
		out = append(out, id)
	}
	return out
}

// resolveSyncIDs translates client-supplied libraryItemIds into internal book
// ids, dropping any that do not resolve.
//
// 🔴 THIS TRANSLATION IS NOT OPTIONAL. Every id the client holds is a 36-char
// sync_item UUID; our books are 26-char ULIDs. Storing the client's ids directly
// would produce a collection whose members never match any book — it would
// create successfully, return 200, and then render permanently empty. That is
// the same "succeeds and shows nothing" failure this file exists to remove, so
// it would be a particularly cruel way to reintroduce it.
//
// Duplicates are collapsed: a collection holding the same book twice has no
// meaning, and the client's own UI treats membership as a set.
//
// A sync id that does not exist is dropped (the client named nothing we have).
// A LOOKUP ERROR is returned, never treated as "does not exist": dropping an id
// on a transient read failure would permanently delete that member from the
// list being written (review of #3470).
func (h *Handler) resolveSyncIDs(syncIDs []string) ([]string, error) {
	out := make([]string, 0, len(syncIDs))
	if h.identity == nil {
		return out, nil
	}
	seen := make(map[string]struct{}, len(syncIDs))
	for _, raw := range syncIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		bookID, err := h.bookIDForSyncID(id)
		if err != nil {
			return nil, err
		}
		if bookID == "" {
			continue
		}
		if _, dup := seen[bookID]; dup {
			continue
		}
		seen[bookID] = struct{}{}
		out = append(out, bookID)
	}
	return out, nil
}

// errResolveSyncID wraps a sync-keyspace read failure during id translation.
var errResolveSyncID = errors.New("could not resolve library item ids")

// bookIDForSyncID resolves one sync id to a book id through the one item
// resolver (item_ref.go lookupItemRef), which follows merge redirects. ("", nil)
// means the id names no book, including a stale id whose redirect chain is
// broken (permanent: the ABS playlist/collection bodies have no per-id error
// field, so it is skipped like an unknown id); an error means we could not
// tell, and callers must fail rather than guess.
//
// No alias use is recorded here: playlists and collections render the
// surviving item, so the client never files anything under the alias it sent.
func (h *Handler) bookIDForSyncID(syncID string) (string, error) {
	ref, err := h.lookupItemRef("", syncID, false)
	if errors.Is(err, errItemNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", errResolveSyncID, syncID, err)
	}
	return ref.BookID, nil
}

// respondResolveError answers a failed id translation: 503, retryable, and
// nothing written.
func respondResolveError(c *gin.Context) {
	respondError(c, http.StatusServiceUnavailable, "could not resolve library items; nothing was changed, retry")
}

// collectionDTO maps one Collection onto the upstream ABS collection shape.
//
// 🔴 books IS THE SERVED LIST AND THE COUNT IS ITS LENGTH. Reporting
// len(col.BookIDs) while serving fewer books is the self-inconsistency measured
// on the series route: 9 of 50 series on page 0 reported numBooks >= 1 while
// carrying books: [], because members are dropped after the count would be
// taken. A row that reports a count it cannot list forces the client to guess
// which half to believe.
func (h *Handler) collectionDTO(col *database.Collection, page collectionPage) gin.H {
	books := page.books[col.ID]
	if books == nil {
		books = []any{}
	}

	var description any
	if col.Description != "" {
		description = col.Description
	}

	// A per-viewer collection's members move with the viewer's state and the
	// library, neither of which touches the row, so its lastUpdate is now: see
	// the file header.
	lastUpdate := col.UpdatedAt
	if collectionIsPerViewer(col) {
		lastUpdate = time.Now()
	}

	dto := gin.H{
		"id":        col.ID,
		"libraryId": h.libraryID(),
		// Attribution only — never an access decision. See the file header.
		"userId":        col.CreatedByUserID,
		"name":          col.Name,
		"description":   description,
		"cover":         nil,
		"coverFullPath": nil,
		"books":         books,
		"numBooks":      len(books),
		"lastUpdate":    msEpoch(lastUpdate),
		"createdAt":     msEpoch(col.CreatedAt),
	}
	// numBooks stays the served count (see above). A dynamic collection that
	// matches more books than are served says how many it has under a key the
	// upstream shape does not use, which a decoder ignores and a person can read.
	if total := page.total[col.ID]; total > len(books) {
		dto["totalBooks"] = total
	}
	return dto
}
