// file: internal/server/handlers/abs/audience_change_test.go
// guid: 759fe9af-8307-44da-8e7e-76dc05778d54

package abs_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const changedID = "01CHANGED00000000000000000"

// newChangedFixture is the audience fixture plus "Needle Zebra", a book anyone
// may see with an author, a narrator, a series, a genre and one playable file
// of its own.
func newChangedFixture(t *testing.T) (*audienceFixture, string) {
	t.Helper()
	f := newAudienceFixture(t)
	path := filepath.Join(t.TempDir(), "zebra.m4b")
	if err := os.WriteFile(path, make([]byte, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	primary, state, dur, genre, series := true, "organized", 600, "Zebra Genre", 77
	f.lib.series[series] = &database.Series{ID: series, Name: "Zebra Series"}
	f.lib.addBook(&database.Book{ID: changedID, Title: "Needle Zebra", IsPrimaryVersion: &primary, LibraryState: &state,
		Duration: &dur, Genre: &genre, SeriesID: &series, FilePath: path},
		[]database.BookFile{{ID: "01CHANGEDFILE0000000000000", BookID: changedID, FilePath: path, Format: "m4b", Duration: new(600000)}}, nil)
	f.lib.addAuthor(900, "Zebra Author", changedID)
	f.lib.attachNarrators(changedID, "Zebra Reader")
	sid, err := f.lib.MintOrGetSyncID(changedID)
	if err != nil {
		t.Fatal(err)
	}
	return f, sid
}

func (f *audienceFixture) hideChanged() {
	f.lib.mu.Lock()
	defer f.lib.mu.Unlock()
	b := *f.lib.books[changedID]
	b.HiddenFromOthers = true
	f.lib.books[changedID] = &b
}

// A hide shows at once: no list another user's client warmed keeps naming the
// book until its cache expires.
func TestAudienceChanged_DropsEveryCachedViewOfOtherUsers(t *testing.T) {
	f, sid := newChangedFixture(t)
	lib := "/api/libraries/" + f.h.libraryID()
	says := func(tok string) map[string]bool {
		out := map[string]bool{}
		for _, path := range []string{"/items?limit=50", "/items?limit=50&collapseseries=1", "/authors", "/authors?limit=50&page=0", "/narrators",
			"/series?limit=50&page=0", "/filterdata", "/search?q=needle", "/search?q=zebra", "/personalized",
			"/items?limit=50&filter=genres.WmVicmEgR2VucmU="} {
			code, body := f.h.doAny(t, request{method: http.MethodGet, path: lib + path, headers: bearer(tok)})
			if code != http.StatusOK {
				t.Fatalf("%s = %d", path, code)
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			out[path] = strings.Contains(string(raw), "Zebra") || strings.Contains(string(raw), sid)
		}
		return out
	}
	for path, named := range says(f.child) {
		if !named {
			t.Errorf("before the hide %s does not name the book, so it proves nothing", path)
		}
	}
	owner := says(f.owner)
	total := func(tok string) any {
		_, body := f.get(t, tok, lib+"/items?limit=1")
		return body["total"]
	}
	before := total(f.child).(float64)

	f.hideChanged()
	f.h.handler.AudienceChanged()

	for path, named := range says(f.child) {
		if named {
			t.Errorf("%s still names the book after the hide", path)
		}
	}
	if got := total(f.child).(float64); got != before-1 {
		t.Errorf("the item total after the hide = %v, want %v", got, before-1)
	}
	for path, named := range says(f.owner) {
		if named != owner[path] {
			t.Errorf("the owner's %s changed with the hide", path)
		}
	}
}

// The track route is public: it has only the session to go by. A session opened
// before the hide must not stream the book for the rest of its 24 hours.
func TestPublicSessionTrack_StopsWhenTheBookIsHiddenFromItsListener(t *testing.T) {
	f, sid := newChangedFixture(t)
	open := func(tok string) string {
		return "/public/session/" + startSession(t, f.h, sid, tok)["id"].(string) + "/track/1"
	}
	track := func(path string) int {
		w, _ := f.h.do(t, request{method: http.MethodGet, path: path})
		return w.Code
	}
	child, owner := open(f.child), open(f.owner)
	if got := track(child); got != http.StatusOK {
		t.Fatalf("before the hide the track = %d", got)
	}
	f.hideChanged()
	if got := track(child); got != http.StatusNotFound {
		t.Errorf("after the hide the listener's track = %d, want 404", got)
	}
	if got := track(owner); got != http.StatusOK {
		t.Errorf("after the hide the owner's track = %d, want 200", got)
	}
}

// Not knowing whether the listener may still hear the book is a retry, not an
// answer.
func TestPublicSessionTrack_FailsClosedWhenTheBookCannotBeRead(t *testing.T) {
	f, sid := newChangedFixture(t)
	path := "/public/session/" + startSession(t, f.h, sid, f.child)["id"].(string) + "/track/1"
	f.lib.setBookErr(http.ErrHandlerTimeout)
	w, _ := f.h.do(t, request{method: http.MethodGet, path: path})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the track while the book row cannot be read = %d, want 503", w.Code)
	}
	f.lib.setBookErr(nil)
	if w, _ = f.h.do(t, request{method: http.MethodGet, path: path}); w.Code != http.StatusOK {
		t.Fatalf("the track after the read works again = %d, want 200", w.Code)
	}
}
