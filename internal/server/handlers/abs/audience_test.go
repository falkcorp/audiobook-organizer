// file: internal/server/handlers/abs/audience_test.go
// guid: 54e2b100-886e-4eed-b12d-f111355ecdeb

package abs_test

import (
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	abshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/abs"
)

// fakePrefs is the per-user preference keyspace the handler reads explicit
// opt-ins from.
type fakePrefs struct {
	mu   sync.Mutex
	rows map[string]string
}

func (p *fakePrefs) GetUserPreferenceForUser(userID, key string) (*database.UserPreferenceKV, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.rows[userID+"\x00"+key]
	if !ok {
		return nil, nil
	}
	return &database.UserPreferenceKV{UserID: userID, Key: key, Value: v}, nil
}

func (p *fakePrefs) SetUserPreferenceForUser(userID, key, value string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rows == nil {
		p.rows = map[string]string{}
	}
	p.rows[userID+"\x00"+key] = value
	return nil
}

// grantOwner gives a seeded user users.manage, which makes them the owner for
// audience purposes: they see every book.
func grantOwner(t *testing.T, h *harness, userID string) {
	t.Helper()
	h.store.roles["owners"] = &database.Role{
		ID: "owners", Name: "owners",
		Permissions: []auth.Permission{auth.PermLibraryView, auth.PermUsersManage},
	}
	u := h.store.users[userID]
	if u == nil {
		t.Fatalf("user %s was not seeded", userID)
	}
	u.Roles = append(u.Roles, "owners")
}

// audienceFixture is one library with a plain, an explicit and a hidden book,
// and three signed-in people: the owner, a user the owner allowed and who opted into explicit
// content, and a user who did not.
type audienceFixture struct {
	h                       *harness
	lib                     *fakeLibrary
	owner, adult, child     string
	plain, explicit, hidden string // sync ids
}

func newAudienceFixture(t *testing.T) *audienceFixture {
	t.Helper()
	lib := newFakeLibrary()
	seed := &oracleSeed{lib: lib, root: t.TempDir()}
	prefs := &fakePrefs{}
	h := newHarness(t, "jwt", nil, withLibrary(seed), withUserData(fixtureUserData()),
		func(o *abshandler.Options) { o.Prefs = prefs })
	f := &audienceFixture{h: h, lib: lib}

	add := func(id, title string, mut func(b *database.Book)) string {
		now := time.UnixMilli(1785370000000)
		primary, state, dur := true, "organized", 600
		b := &database.Book{ID: id, Title: title, IsPrimaryVersion: &primary, LibraryState: &state,
			CreatedAt: &now, UpdatedAt: &now, Duration: &dur}
		if mut != nil {
			mut(b)
		}
		lib.addBook(b, nil, nil)
		sid, err := lib.MintOrGetSyncID(id)
		if err != nil {
			t.Fatal(err)
		}
		return sid
	}
	yes := true
	f.plain = add("01PLAIN000000000000000000P", "Needle Plain", nil)
	f.explicit = add("01EXPLICIT0000000000000000", "Needle Explicit", func(b *database.Book) { b.Explicit = &yes })
	// Hidden AND explicit: opting into explicit content must still not show it.
	f.hidden = add("01HIDDEN000000000000000000", "Needle Hidden", func(b *database.Book) {
		b.HiddenFromOthers = true
		b.Explicit = &yes
		genre := "Secret Genre"
		b.Genre = &genre
	})

	h.seedUser(t, "owner", "owner", "", "pw-pw-pw-pw")
	grantOwner(t, h, "owner")
	h.seedUser(t, "adult", "adult", "", "pw-pw-pw-pw")
	// Explicit books need the owner's allow first (2026-12-21); the user's own
	// switch only turns them on once allowed.
	if err := audience.SetExplicitAllowed(prefs, "adult", true); err != nil {
		t.Fatal(err)
	}
	if err := audience.SetShowsExplicit(prefs, "adult", true); err != nil {
		t.Fatal(err)
	}
	h.seedUser(t, "child", "child", "", "pw-pw-pw-pw")
	f.owner = str(t, userObj(t, h.login(t, "owner", "pw-pw-pw-pw")), "accessToken")
	f.adult = str(t, userObj(t, h.login(t, "adult", "pw-pw-pw-pw")), "accessToken")
	f.child = str(t, userObj(t, h.login(t, "child", "pw-pw-pw-pw")), "accessToken")
	return f
}

func (f *audienceFixture) get(t *testing.T, tok, path string) (int, map[string]any) {
	t.Helper()
	code, body := f.h.doAny(t, request{method: http.MethodGet, path: path, headers: bearer(tok)})
	if code != http.StatusOK {
		return code, nil
	}
	return code, obj(t, body)
}

func (f *audienceFixture) itemIDs(t *testing.T, tok string) []string {
	t.Helper()
	_, body := f.get(t, tok, "/api/libraries/"+f.h.libraryID()+"/items?limit=50")
	out := []string{}
	for _, r := range body["results"].([]any) {
		id, _ := obj(t, r)["id"].(string)
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (f *audienceFixture) searchIDs(t *testing.T, tok string) []string {
	t.Helper()
	_, body := f.get(t, tok, "/api/libraries/"+f.h.libraryID()+"/search?q=needle")
	out := []string{}
	raw, _ := body["book"].([]any)
	for _, r := range raw {
		id, _ := obj(t, obj(t, r)["libraryItem"])["id"].(string)
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func sorted(ids ...string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// The owner's rule (2026-12-16): only the owner sees hidden books; everyone
// else sees explicit books only after opting in, and opting in never shows a
// hidden book.
func TestAudience_ItemsListAndSearchShowEachViewerTheirBooks(t *testing.T) {
	f := newAudienceFixture(t)
	for _, tc := range []struct {
		name string
		tok  string
		want []string
	}{
		{"owner sees everything", f.owner, sorted(f.plain, f.explicit, f.hidden)},
		{"opted-in user sees explicit but not hidden", f.adult, sorted(f.plain, f.explicit)},
		{"default user sees neither", f.child, sorted(f.plain)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.itemIDs(t, tc.tok); !slices.Equal(got, tc.want) {
				t.Fatalf("/items = %v, want %v", got, tc.want)
			}
			if got := f.searchIDs(t, tc.tok); !slices.Equal(got, tc.want) {
				t.Fatalf("/search = %v, want %v", got, tc.want)
			}
		})
	}
}

// A book the viewer may not see answers 404 on every item route, exactly as an
// id that names nothing does.
func TestAudience_ItemRoutesAnswer404ForBooksTheViewerMayNotSee(t *testing.T) {
	f := newAudienceFixture(t)
	for _, tc := range []struct {
		tok  string
		id   string
		want int
	}{
		{f.child, f.hidden, http.StatusNotFound},
		{f.child, f.explicit, http.StatusNotFound},
		{f.child, f.plain, http.StatusOK},
		{f.adult, f.hidden, http.StatusNotFound},
		{f.adult, f.explicit, http.StatusOK},
		{f.owner, f.hidden, http.StatusOK},
	} {
		if code, _ := f.get(t, tc.tok, "/api/items/"+tc.id); code != tc.want {
			t.Errorf("GET /api/items/%s = %d, want %d", tc.id, code, tc.want)
		}
		code, _ := f.h.doAny(t, request{method: http.MethodPost, path: "/api/items/" + tc.id + "/play",
			headers: bearer(tc.tok), body: map[string]any{}})
		if tc.want == http.StatusNotFound && code != http.StatusNotFound {
			t.Errorf("POST /api/items/%s/play = %d, want 404", tc.id, code)
		}
	}
}

// The shared caches are per audience: a build for the owner is never served to
// anyone else, whichever request warms it first.
func TestAudience_CachesNeverLeakTheOwnersViewAcrossAudiences(t *testing.T) {
	f := newAudienceFixture(t)
	// The owner warms every cache first.
	f.itemIDs(t, f.owner)
	f.searchIDs(t, f.owner)
	f.get(t, f.owner, "/api/libraries/"+f.h.libraryID()+"/filterdata")
	if got := f.searchIDs(t, f.child); !slices.Equal(got, []string{f.plain}) {
		t.Fatalf("the default user's search after the owner's = %v, want only %s", got, f.plain)
	}
	if got := f.itemIDs(t, f.child); !slices.Equal(got, []string{f.plain}) {
		t.Fatalf("the default user's /items after the owner's = %v, want only %s", got, f.plain)
	}
}

// /filterdata's genre list is counted over the viewer's own books: a genre that
// only a hidden book carries is not offered to anyone but the owner.
func TestAudience_FilterDataGenresAreTheViewersOwn(t *testing.T) {
	f := newAudienceFixture(t)
	genres := func(tok string) []any {
		_, body := f.get(t, tok, "/api/libraries/"+f.h.libraryID()+"/filterdata")
		g, _ := body["genres"].([]any)
		return g
	}
	if g := genres(f.owner); !slices.Contains(g, any("Secret Genre")) {
		t.Fatalf("owner's genres = %v, want the hidden book's genre", g)
	}
	for name, tok := range map[string]string{"adult": f.adult, "child": f.child} {
		if g := genres(tok); slices.Contains(g, any("Secret Genre")) {
			t.Fatalf("%s's genres = %v: a genre only a hidden book carries leaked", name, g)
		}
	}
}
