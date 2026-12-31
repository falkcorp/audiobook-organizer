// file: internal/server/mcp/access.go
// guid: c132b34a-7935-4357-bb0b-9cc8c5376f63

package mcp

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

// PrefAccess is the per-user preference holding a person's switches: a JSON
// object of group to true or false. Only the /me/ai-access route writes it (the
// generic preference routes serve another, shared keyspace), and that route
// refuses keys and AI apps, so nothing an app holds can widen what it may do.
const PrefAccess = "ai.access"

// AccessStore keeps each person's switches.
type AccessStore interface {
	GetUserPreferenceForUser(userID, key string) (*database.UserPreferenceKV, error)
	SetUserPreferenceForUser(userID, key, value string) error
}

// groupsFor returns the groups on for a caller. Whatever cannot be read leaves
// every group off; whoami belongs to none, so it still answers.
func (h *Handler) groupsFor(c Caller) map[Group]bool {
	if !c.SignedIn {
		return map[Group]bool{GroupRead: true}
	}
	on, err := h.access(c.UserID)
	if err != nil {
		mcpLog.Error("a person's AI switches could not be read; every tool is off for them: %v", err)
	}
	return on
}

func (h *Handler) access(userID string) (map[Group]bool, error) {
	kv, err := h.deps.Store.GetUserPreferenceForUser(userID, PrefAccess)
	if err != nil {
		return map[Group]bool{}, err
	}
	on := maps.Clone(defaultOn)
	if kv == nil || kv.Value == "" {
		return on, nil
	}
	var chosen map[Group]bool
	if err := json.Unmarshal([]byte(kv.Value), &chosen); err != nil {
		return map[Group]bool{}, err
	}
	maps.Copy(on, chosen)
	return on, nil
}

type accessGroup struct {
	ID Group `json:"id"`
	On bool  `json:"on"`
}

type accessDTO struct {
	// Enabled is whether the server lets AI apps connect at all.
	Enabled bool   `json:"enabled"`
	Path    string `json:"path"`
	// Groups are the ones with a tool the caller's permissions allow.
	Groups []accessGroup `json:"groups"`
	// Unreadable means the stored choice is damaged: everything is off until
	// it is saved again.
	Unreadable bool `json:"unreadable,omitempty"`
	// BehindSignIn means this request came through Cloudflare Access: an app
	// with only a key cannot connect at the address the person is using. The
	// header decides what the page says and nothing else, so it is not verified.
	BehindSignIn bool `json:"behind_sign_in,omitempty"`
}

func (h *Handler) accessDTO(r *http.Request, c Caller) accessDTO {
	on, err := h.access(c.UserID)
	out := accessDTO{Enabled: h.enabled(), Path: "/api/v1/mcp", Groups: []accessGroup{}, Unreadable: err != nil,
		BehindSignIn: r.Header.Get(cfaccess.CFAccessHeader) != ""}
	for _, g := range Groups {
		probe := &Call{Caller: c, on: map[Group]bool{g: true}}
		if slices.ContainsFunc(registry(), func(t Tool) bool { return t.Group == g && probe.lacks(t) == "" }) {
			out.Groups = append(out.Groups, accessGroup{ID: g, On: on[g]})
		}
	}
	return out
}

// GetAccess handles GET /api/v1/me/ai-access: the caller's own switches.
func (h *Handler) GetAccess(c *gin.Context) {
	caller := h.deps.Caller(c)
	if !caller.SignedIn {
		httputil.RespondWithUnauthorized(c, "authentication required")
		return
	}
	httputil.RespondWithOK(c, h.accessDTO(c.Request, caller))
}

// PutAccess handles PUT /api/v1/me/ai-access. Groups the body leaves out keep
// their setting. The next tool call follows the new choice.
func (h *Handler) PutAccess(c *gin.Context) {
	caller := h.deps.Caller(c)
	if !caller.SignedIn {
		httputil.RespondWithUnauthorized(c, "authentication required")
		return
	}
	var body struct {
		Groups map[Group]bool `json:"groups"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.Groups) == 0 {
		httputil.RespondWithBadRequest(c, `request body must be {"groups": {"<group>": true|false}}`)
		return
	}
	for g := range body.Groups {
		if !slices.Contains(Groups, g) {
			httputil.RespondWithBadRequest(c, "unknown group: "+string(g))
			return
		}
	}
	h.accessMu.Lock()
	defer h.accessMu.Unlock()
	// A damaged choice starts again from everything off.
	on, err := h.access(caller.UserID)
	if err != nil {
		mcpLog.Warn("replacing AI switches that could not be read: %v", err)
		for _, g := range Groups {
			on[g] = false
		}
	}
	maps.Copy(on, body.Groups)
	value, err := json.Marshal(on)
	if err == nil {
		err = h.deps.Store.SetUserPreferenceForUser(caller.UserID, PrefAccess, string(value))
	}
	if err != nil {
		httputil.InternalError(c, "could not save the AI switches", err)
		return
	}
	httputil.RespondWithOK(c, h.accessDTO(c.Request, caller))
}

const listedEdits = 20

// GetEdits handles GET /api/v1/me/ai-edits: the latest book edits AI apps made
// for the caller, of the books the caller may still see.
func (h *Handler) GetEdits(c *gin.Context) {
	caller := h.deps.Caller(c)
	if !caller.SignedIn {
		httputil.RespondWithUnauthorized(c, "authentication required")
		return
	}
	edits, err := h.deps.Editor.Edits(c.Request.Context(), caller.UserID, listedEdits)
	if err != nil {
		httputil.InternalError(c, "could not read the AI edits", err)
		return
	}
	call := &Call{Ctx: c.Request.Context(), Caller: caller, Deps: h.deps}
	seen := []Edit{}
	for _, e := range edits {
		b, err := call.book(bookRef{ID: e.BookID})
		if _, ok := errors.AsType[*refusal](err); ok {
			continue
		}
		if err != nil {
			httputil.InternalError(c, "could not read the AI edits", err)
			return
		}
		e.Title = b.Title
		seen = append(seen, e)
	}
	httputil.RespondWithOK(c, gin.H{"edits": seen})
}
