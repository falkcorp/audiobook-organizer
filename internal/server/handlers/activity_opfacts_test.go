// file: internal/server/handlers/activity_opfacts_test.go
// guid: 80631056-394e-4469-967a-4469c118abe9

package handlers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// kindedCore is core under the tasks flip as the executor answers: a run is
// visible exactly when the caller may view its kind (secretKind needs
// users.manage), and a run the caller may not view is not found.
type kindedCore struct {
	kinds map[string]string
	reads atomic.Int64
}

const (
	batchKind  = "books.metadata.batch-apply-cached"
	secretKind = "books.repairs.apply"
)

func (k *kindedCore) VisibleKind(ctx context.Context, id string) (string, error) {
	kind, ok := k.kinds[id]
	if ok {
		k.reads.Add(1) // ids core has no run for are the fixture's, asked every time
	}
	if !ok || (kind == secretKind && !auth.Can(ctx, auth.PermUsersManage)) {
		return "", tasks.ErrRunNotFound
	}
	return kind, nil
}

func (k *kindedCore) Visible(ctx context.Context, id string) error {
	_, err := k.VisibleKind(ctx, id)
	return err
}

// factsRouter lists n runs of batchKind and one run of secretKind whose row says
// it is Repairs.
func factsRouter(n int) (*gin.Engine, *kindedCore) {
	core := &kindedCore{kinds: map[string]string{"secret": secretKind}}
	r := activityRouterFor(func(log *fakeActivityLog) *ActivityHandler {
		for i := range n {
			id := fmt.Sprintf("core-%03d", i)
			core.kinds[id] = batchKind
			log.entries = append(log.entries, database.ActivityEntry{Summary: plainMarker + " core", Type: batchKind, OperationID: id})
		}
		log.entries = append(log.entries, database.ActivityEntry{
			Summary: marker + " secret", Type: repairs.ApplyOpID, OperationID: "secret", Tags: []string{"def:" + repairs.ApplyOpID},
		})
		return NewActivityHandler(log, WithActivityRepairsAccess(testRepairsAccess()), WithActivityCoreRuns(core))
	})
	return r, core
}

// After the first request the listing reads core once per kind per request, not
// once per run: a page of 12,641 runs was a 28-second request on prod. The
// verdicts are the ones a read of every run gives.
func TestActivityOpFacts_ReadsOncePerKind(t *testing.T) {
	const n = 40
	r, core := factsRouter(n)

	w := activityGet(r, http.MethodGet, "/activity", adminPerms, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/activity = %d %s", w.Code, w.Body.String())
	}
	// First request: nothing is known yet, so every run is read once (a run's
	// kind is in its record).
	if got := core.reads.Load(); got < n {
		t.Fatalf("first request asked core %d times, want each of the %d runs once", got, n)
	}

	core.reads.Store(0)
	for _, perms := range []string{adminPerms, viewerPerms} {
		w = activityGet(r, http.MethodGet, "/activity", perms, "")
		body := w.Body.String()
		if w.Code != http.StatusOK || strings.Count(body, plainMarker+" core") != n {
			t.Fatalf("%s: /activity = %d, want all %d rows: %s", perms, w.Code, n, body)
		}
		if strings.Contains(body, marker+" secret") != (perms == adminPerms) {
			t.Fatalf("%s: the secret run's repairs row shown=%t, want shown only to admin", perms, strings.Contains(body, marker+" secret"))
		}
	}
	// Admin: one batch run (then the kind is known visible) and the secret
	// run. Viewer: one batch run and the secret run, which stays hidden.
	if got := core.reads.Load(); got > 4 {
		t.Fatalf("two later requests asked core %d times for runs it has, want at most once per kind per request", got)
	}
}

// A run core does not show this caller is never remembered as visible: a
// viewer's request after an admin's still hides it.
func TestActivityOpFacts_CoreVisibilityIsPerRequest(t *testing.T) {
	r, _ := factsRouter(2)
	if w := activityGet(r, http.MethodGet, "/activity", adminPerms, ""); !strings.Contains(w.Body.String(), marker+" secret") {
		t.Fatalf("admin does not see the secret run: %s", w.Body.String())
	}
	if w := activityGet(r, http.MethodGet, "/activity", viewerPerms, ""); strings.Contains(w.Body.String(), marker+" secret") {
		t.Fatalf("viewer sees the secret run after an admin's request: %s", w.Body.String())
	}
}

// The sources poll is keyed by caller so the store may cache it; a caller with
// other permissions gets another key, and one with no user gets none.
func TestActivityOpFacts_SourcesCacheKeyFollowsTheCaller(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewActivityHandler(&fakeActivityLog{}, WithActivityRepairsAccess(testRepairsAccess()))
	key := func(user string, perms ...auth.Permission) string {
		c, _ := gin.CreateTestContext(nil)
		req, _ := http.NewRequest(http.MethodGet, "/activity/sources", nil)
		ctx := auth.WithPermissions(req.Context(), perms)
		if user != "" {
			ctx = auth.WithUser(ctx, &database.User{ID: user})
		}
		c.Request = req.WithContext(ctx)
		v, _ := h.visibility(c)
		return v.cacheKey(c)
	}
	if k := key("", auth.PermLibraryView); k != "" {
		t.Fatalf("no user: key %q, want none", k)
	}
	a, b := key("u1", auth.PermLibraryView), key("u1", auth.PermLibraryView, auth.PermUsersManage)
	if a == "" || a == b {
		t.Fatalf("keys for other permissions: %q and %q, want two different keys", a, b)
	}
	if a != key("u1", auth.PermLibraryView) {
		t.Fatalf("same caller, different key")
	}
	if a == key("u2", auth.PermLibraryView) {
		t.Fatalf("two users share a key")
	}
}
