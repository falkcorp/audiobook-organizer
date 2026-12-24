// file: internal/server/hidden_books_sweep_test.go
// guid: 9a63968c-e689-4222-aa89-b0f50d65c554

package server

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/server/absauth"
)

// hiddenSweep is a server whose library holds one book anyone may see and one
// work the owner hid ("Zebra Diary"), in every state the lists read: live,
// a second version, in the trash, quarantined.
type hiddenSweep struct {
	srv           *Server
	store         *database.PebbleStore
	admin, member string            // tokens; member holds every permission but users.manage
	ids           map[string]string // route parameter value by the path segment before it
}

const (
	sweepOpen    = "sweep-open"
	sweepOpenTwo = "sweep-open-two"
	sweepHidden  = "sweep-hidden"
)

// sweepSays are the words only a hidden book's data holds.
var sweepSays = []string{"Zebra", "zqhidden", "sweep-hidden", "Zed Hiddenauthor", "Hiddenreader", "zed-hidden-tag"}

func newHiddenSweep(t *testing.T) *hiddenSweep {
	t.Helper()
	srv, _, admin := repairsPermServer(t, true, true)
	store, ok := srv.storeForWiring().(*database.PebbleStore)
	require.True(t, ok)
	perms := []string{}
	for _, p := range auth.All() {
		if p != auth.PermUsersManage {
			perms = append(perms, string(p))
		}
	}
	role, err := store.CreateRole(&database.Role{ID: "everything-but-users", Name: "everything-but-users", Permissions: perms})
	require.NoError(t, err)
	u, err := store.CreateUser("member", "member@x.test", "bcrypt", "hash", []string{role.ID}, "active")
	require.NoError(t, err)
	sess, err := store.CreateSession(u.ID, "127.0.0.1", "test", time.Hour, 0)
	require.NoError(t, err)

	openAuthor, err := store.CreateAuthor("Olive Openauthor")
	require.NoError(t, err)
	hiddenAuthor, err := store.CreateAuthor("Zed Hiddenauthor")
	require.NoError(t, err)
	reader, err := store.CreateNarrator("Zed Hiddenreader")
	require.NoError(t, err)
	twin, err := store.CreateNarrator("Zed Q. Hiddenreader") // the same name to the duplicates list
	require.NoError(t, err)
	openReader, err := store.CreateNarrator("Olive Openreader")
	require.NoError(t, err)
	hiddenWork, err := store.CreateWork(&database.Work{Title: "Zebra Diary"})
	require.NoError(t, err)
	mixedWork, err := store.CreateWork(&database.Work{Title: "Open Book"})
	require.NoError(t, err)

	yes, no, now := true, false, time.Now().UTC()
	group, organized := "sweep-group", "organized"
	add := func(b database.Book) {
		b.LibraryState = &organized
		if b.FilePath == "" {
			b.FilePath = "/lib/zqhidden/" + b.ID + ".m4b"
			b.HiddenFromOthers, b.AuthorID, b.Narrator = true, &hiddenAuthor.ID, &reader.Name
			if b.WorkID == nil {
				b.WorkID = &hiddenWork.ID
			}
		}
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: b.FilePath, Format: "m4b"}))
		who := []database.BookNarrator{{BookID: b.ID, NarratorID: reader.ID, Role: "narrator"}, {BookID: b.ID, NarratorID: twin.ID, Role: "narrator"}}
		if !b.HiddenFromOthers {
			who = []database.BookNarrator{{BookID: b.ID, NarratorID: openReader.ID, Role: "narrator"}}
		}
		require.NoError(t, store.SetBookNarrators(b.ID, who))
		tag := "zed-hidden-tag"
		if !b.HiddenFromOthers {
			tag = "open-tag"
		}
		require.NoError(t, store.AddBookTag(b.ID, tag))
		require.NoError(t, store.AddBookTag(b.ID, "shared-tag"))
	}
	add(database.Book{ID: sweepOpen, Title: "Open Book", FilePath: "/lib/open/open.m4b", AuthorID: &openAuthor.ID,
		WorkID: &mixedWork.ID, VersionGroupID: &group, IsPrimaryVersion: &yes})
	add(database.Book{ID: sweepOpenTwo, Title: "Open Trash", FilePath: "/lib/open/trash.m4b", AuthorID: &openAuthor.ID,
		MarkedForDeletion: &yes, MarkedForDeletionAt: &now})
	add(database.Book{ID: sweepHidden, Title: "Zebra Diary"})
	add(database.Book{ID: sweepHidden + "-version", Title: "Zebra Diary II", VersionGroupID: &group, IsPrimaryVersion: &no, WorkID: &mixedWork.ID})
	add(database.Book{ID: sweepHidden + "-trashed", Title: "Zebra Diary III", MarkedForDeletion: &yes, MarkedForDeletionAt: &now})
	add(database.Book{ID: sweepHidden + "-quarantined", Title: "Zebra Diary IV", QuarantinedAt: &now})

	for _, st := range []string{database.BookVersionStatusTrash, database.BookVersionStatusInactivePurged, database.BookVersionStatusSwappingOut} {
		for _, id := range []string{sweepOpen, sweepHidden} {
			_, err := store.CreateBookVersion(&database.BookVersion{BookID: id, Status: st, Format: "m4b", Source: "manual",
				SourceOriginalPath: "/lib/" + map[string]string{sweepOpen: "open", sweepHidden: "zqhidden"}[id] + "/v.m4b", IngestDate: now})
			require.NoError(t, err)
		}
	}

	result := func(def string) {
		body := `{"books":[{"book_id":"` + sweepHidden + `"},{"title":"Zebra Diary"},{"title":"Open Book"}]}`
		id := "op-" + def
		require.NoError(t, store.InsertOperationV2(database.OperationV2Row{ID: id, DefID: def, Plugin: "test", Status: "completed",
			Params: "{}", ResultData: &body, QueuedAt: now, CompletedAt: &now, ProgressMessage: "at Zebra Diary", ErrorMessage: new("cannot read /lib/zqhidden/" + sweepHidden + ".m4b")}))
		require.NoError(t, store.PutItemOutcomesV3(id, []database.ItemOutcome{{Key: sweepOpen, Outcome: "failed", Error: "Open Book is gone"}, {Key: sweepHidden, Outcome: "failed", Error: "Zebra Diary is gone"}}))
		for _, book := range []string{sweepOpen, sweepHidden} {
			rj, err := json.Marshal(map[string]any{"book": map[string]any{"id": book, "title": map[string]string{sweepOpen: "Open Book", sweepHidden: "Zebra Diary"}[book]}, "status": "matched"})
			require.NoError(t, err)
			require.NoError(t, store.CreateOperationResult(&database.OperationResult{OperationID: id, BookID: book, Status: "matched", ResultJSON: string(rj), CreatedAt: now}))
			require.NoError(t, store.CreateOperationChange(&database.OperationChange{ID: id + book, OperationID: id, BookID: book,
				ChangeType: "metadata_update", FieldName: "title", OldValue: "was " + book, NewValue: "now " + book, CreatedAt: now}))
			require.NoError(t, srv.activityService.Record(database.ActivityEntry{Timestamp: now, Tier: "change", Type: "x", Level: "info",
				Source: "x", OperationID: id, BookID: book, Summary: "touched " + book}))
		}
		require.NoError(t, store.AppendOpLogsV2([]database.OpLogV2Row{
			{OperationID: id, Level: "info", Message: "read Open Book", CreatedAt: now},
			{OperationID: id, Level: "info", Message: "read Zebra Diary", CreatedAt: now},
			{OperationID: id, Level: "info", Message: "read one", Attrs: `{"path":"/lib/zqhidden/` + sweepHidden + `.m4b"}`, CreatedAt: now},
		}))
	}
	result("library.scan")
	result("metadata.candidate-fetch")
	result("reconcile.scan")

	for _, j := range []merge.CombineJournal{
		{ID: "01HZZZZZZZZZZZZZZZZZZZZZZ1", SurvivorID: sweepOpen, Absorbed: []merge.CombineAbsorbed{{BookID: sweepOpenTwo}}},
		{ID: "01HZZZZZZZZZZZZZZZZZZZZZZ2", SurvivorID: sweepOpen, Absorbed: []merge.CombineAbsorbed{{BookID: sweepHidden}}},
	} {
		j.Status, j.CreatedAt = merge.CombineJournalApplied, now
		require.NoError(t, merge.WriteCombineJournal(store, &j))
	}
	sibling, err := json.Marshal(merge.SiblingMoveJournal{ID: "01HZZZZZZZZZZZZZZZZZZZZZZ3", SurvivorID: sweepHidden, Losers: []string{sweepOpen}, CreatedAt: now})
	require.NoError(t, err)
	require.NoError(t, store.SetRaw("merge:sibling-journal:01HZZZZZZZZZZZZZZZZZZZZZZ3", sibling))

	for _, title := range []string{"Open Book", "Zebra Diary"} {
		require.NoError(t, store.UpsertScanPending(t.Context(), database.ScanPending{Folder: "/lib/in/" + title, Root: "/lib/in", FileCount: 1}))
	}
	for _, id := range []string{sweepOpen, sweepHidden} {
		_, err := srv.candidateFeedbackStore().Put(database.CandidateFeedback{BookID: id, Label: database.CandidateFeedbackPositive,
			Query: database.CandidateFeedbackQuery{Title: "q", Mode: database.CandidateFeedbackModeBook}, Candidate: database.CandidateFeedbackCandidate{Source: "audible", Title: "c", ASIN: "B0"}}, now)
		require.NoError(t, err)
	}
	srv.fileIOPool = NewFileIOPool(2)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	for _, id := range []string{sweepOpen, sweepHidden} {
		require.True(t, srv.fileIOPool.Submit(id, metafetch.Interactive, func() { <-hold }))
	}

	audiobooks.ForgetHidden()
	return &hiddenSweep{srv: srv, store: store, admin: admin, member: sess.ID, ids: map[string]string{
		"works": hiddenWork.ID, "work": mixedWork.ID, "version-groups": group, "operations": "op-library.scan", "v2": "op-library.scan", "runs": "op-library.scan",
		"authors": fmt.Sprint(openAuthor.ID),
	}}
}

// get answers path for token over a real connection (streams need one), and
// leaves a stream after a moment with what it said so far.
func (f *hiddenSweep) get(t *testing.T, base, token, path string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, ""
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if zr, err := gzip.NewReader(bytes.NewReader(body)); err == nil { // a log download
		body, _ = io.ReadAll(zr)
	}
	return res.StatusCode, string(body)
}

// TestNoReadNamesAHiddenBook asks every GET route of the books API, as a user
// who holds every permission except managing users, and fails for each answer
// that says anything of a hidden book. A new list that forgets the book audience
// fails here without a test of its own.
func TestNoReadNamesAHiddenBook(t *testing.T) {
	f := newHiddenSweep(t)
	web := httptest.NewServer(f.srv.router)
	defer web.Close()
	paths := map[string]string{ // extra spellings of a route: another run, a filter
		"/api/v1/operations/op-metadata.candidate-fetch/results":  "/api/v1/operations/:id/results",
		"/api/v1/system/logs?operation_id=op-library.scan":        "/api/v1/system/logs?operation_id",
		"/api/v1/library/metadata-results?include_unfetched=true": "/api/v1/library/metadata-results?include_unfetched",
	}
	asked, leaks, owners := 0, []string{}, []string{}
	for _, r := range f.srv.router.Routes() {
		if r.Method != http.MethodGet || !(strings.HasPrefix(r.Path, "/api/v1/") || strings.HasPrefix(r.Path, "/api/v3/")) || strings.Contains(r.Path, "*") {
			continue
		}
		segs := strings.Split(r.Path, "/")
		for i, s := range segs {
			if strings.HasPrefix(s, ":") {
				id, ok := f.ids[segs[i-1]]
				if !ok {
					id = sweepOpen
				}
				segs[i] = id
			}
		}
		paths[strings.Join(segs, "/")] = r.Path
	}
	for path, route := range paths {
		asked++
		says := func(token string) []string {
			code, body := f.get(t, web.URL, token, path)
			if code == http.StatusInternalServerError || code == 0 {
				t.Logf("%s answered %d %.120s", path, code, body)
			}
			return slices.DeleteFunc(slices.Clone(sweepSays), func(s string) bool { return !strings.Contains(body, s) })
		}
		if got := says(f.member); len(got) > 0 {
			leaks = append(leaks, fmt.Sprintf("%s: %v", route, got))
		}
		if len(says(f.admin)) > 0 {
			owners = append(owners, route)
		}
	}
	// The rest of a list stays: an answer that names no hidden book because it
	// failed proves nothing.
	for _, path := range []string{"/api/v1/audiobooks/" + sweepOpen + "/versions", "/api/v1/version-groups/sweep-group", "/api/v1/metadata/export",
		"/api/v1/audiobooks/trashed-versions", "/api/v1/audiobooks/purged-versions", "/api/v1/audiobooks/swap-incomplete", "/api/v1/file-ops/pending",
		"/api/v1/library/metadata-results?include_unfetched=true", "/api/v1/metadata/candidate-feedback", "/api/v1/merge/combine-journal", "/api/v1/operations/audit-files",
		"/api/v1/operations/op-library.scan/changes"} {
		code, body := f.get(t, web.URL, f.member, path)
		require.Equal(t, http.StatusOK, code, "%s: %s", path, body)
		require.Contains(t, body, sweepOpen, path)
	}
	for path, want := range map[string]string{
		"/api/v1/audiobooks/soft-deleted": `"total":1`, "/api/v1/audiobooks/quarantined": `"total":0`, "/api/v1/works": `"count":1`,
		"/api/v1/work": `"book_count":1`, "/api/v1/work/stats": `"total_works":1`, "/api/v1/narrators/count": `"count":1`,
		"/api/v1/tags": `{"tag":"shared-tag","count":2}`, "/api/v1/narrators": "Olive Openreader", "/api/v1/library/pending": "/lib/in/Open Book",
		"/api/v1/operations/reconcile/scan/latest": "Open Book", "/api/v1/operations/v2/op-library.scan": "read Open Book",
		"/api/v3/ops/runs/op-library.scan/rows": "Open Book is gone", "/api/v1/merge/sibling-journal": `"count":0`,
	} {
		code, body := f.get(t, web.URL, f.member, path)
		require.Equal(t, http.StatusOK, code, "%s: %s", path, body)
		require.Contains(t, body, want, path)
	}
	code, _ := f.get(t, web.URL, f.member, "/api/v1/works/"+f.ids["works"])
	require.Equal(t, http.StatusNotFound, code, "a work with only hidden books is not found")
	for _, route := range []string{"/api/v1/activity", "/api/v1/tags", "/api/v1/file-ops/pending", "/api/v1/merge/combine-journal", "/api/v1/merge/sibling-journal",
		"/api/v1/library/pending", "/api/v1/metadata/candidate-feedback", "/api/v1/operations/:id/changes", "/api/v1/operations/:id/results", "/api/v1/narrators/duplicates",
		"/api/v1/operations/v2/:id", "/api/v1/operations/v2/:id/logs/download", "/api/v1/operations/timeline", "/api/v1/system/logs?operation_id",
		"/api/v3/ops/runs", "/api/v3/ops/runs/:id", "/api/v3/ops/runs/:id/rows"} {
		require.Contains(t, owners, route, "the seeded hidden data reaches this route, so its silence for others means something")
	}

	slices.Sort(leaks)
	slices.Sort(owners)
	require.Greater(t, asked, 100)
	t.Logf("%d routes asked; the owner reads the hidden book on %d: %v", asked, len(owners), owners)
	require.Empty(t, leaks, "%s", strings.Join(leaks, "\n"))
}

// TestHideTakesEffectOnTheNextRequest hides a book another user's lists have
// already named, through the owner's route, and asks those lists again at once.
func TestHideTakesEffectOnTheNextRequest(t *testing.T) {
	f := newHiddenSweep(t)
	web := httptest.NewServer(f.srv.router)
	defer web.Close()
	yes, organized := true, "organized"
	author, err := f.store.CreateAuthor("Yara Laterhidden")
	require.NoError(t, err)
	reader, err := f.store.CreateNarrator("Yvo Laterhidden")
	require.NoError(t, err)
	_, err = f.store.CreateBook(&database.Book{ID: "later-hidden", Title: "Quokka Laterhidden", FilePath: "/lib/later/quokka.m4b",
		LibraryState: &organized, IsPrimaryVersion: &yes, AuthorID: &author.ID})
	require.NoError(t, err)
	require.NoError(t, f.store.SetBookNarrators("later-hidden", []database.BookNarrator{{BookID: "later-hidden", NarratorID: reader.ID, Role: "narrator"}}))
	require.NoError(t, f.store.AddBookTag("later-hidden", "laterhidden-tag"))
	require.NoError(t, f.srv.activityService.Record(database.ActivityEntry{Timestamp: time.Now(), Tier: "change", Type: "x", Level: "info",
		Source: "x", BookID: "later-hidden", Summary: "moved Quokka Laterhidden"}))

	paths := []string{"/api/v1/audiobooks", "/api/v1/authors", "/api/v1/narrators", "/api/v1/tags", "/api/v1/activity", "/api/v1/metadata/export"}
	says := func(path string) bool {
		code, body := f.get(t, web.URL, f.member, path)
		require.Equal(t, http.StatusOK, code, path)
		return strings.Contains(strings.ToLower(body), "laterhidden") || strings.Contains(body, "later-hidden")
	}
	for _, path := range paths {
		require.True(t, says(path), "%s names the book before the hide", path)
	}

	req, err := http.NewRequest(http.MethodPost, web.URL+"/api/v1/audiobooks/audience",
		strings.NewReader(`{"book_ids":["later-hidden"],"hidden_from_others":true}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+f.admin)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusOK, res.StatusCode)

	for _, path := range paths {
		require.False(t, says(path), "%s still names the book after the hide", path)
	}
}

// TestHideReachesTheAudiobookshelfCaches is the same through the server's own
// Audiobookshelf surface, whose author list is cached for minutes.
func TestHideReachesTheAudiobookshelfCaches(t *testing.T) {
	fx := budgetFixture(t)
	budgetUser(t, fx, "abs-owner", "owner-pw")
	algo, hash, err := absauth.Passwords.Hash("reader-pw")
	require.NoError(t, err)
	_, err = fx.store.CreateUser("abs-reader", "abs-reader@example.test", algo, hash, []string{auth.SeedRoleViewer}, "active")
	require.NoError(t, err)
	yes, organized := true, "organized"
	author, err := fx.store.CreateAuthor("Yara Laterhidden")
	require.NoError(t, err)
	_, err = fx.store.CreateBook(&database.Book{ID: "later-hidden", Title: "Quokka", FilePath: "/lib/later/quokka.m4b",
		LibraryState: &organized, IsPrimaryVersion: &yes, AuthorID: &author.ID})
	require.NoError(t, err)

	fx.srv.absHandler.AudienceChanged() // the startup warm-up cached the empty library
	const peer = "192.0.2.77:4000"
	token := func(name, pw string) string {
		var body struct {
			User struct {
				AccessToken string `json:"accessToken"`
				Token       string `json:"token"`
			} `json:"user"`
		}
		w := budgetPost(fx, "/login", peer, map[string]string{"x-return-tokens": "true"}, map[string]string{"username": name, "password": pw})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		return cmp.Or(body.User.AccessToken, body.User.Token)
	}
	reader := token("abs-reader", "reader-pw")
	libraries := getAs(fx.srv, reader, "/api/libraries")
	var libs struct {
		Libraries []struct {
			ID string `json:"id"`
		} `json:"libraries"`
	}
	require.NoError(t, json.Unmarshal(libraries.Body.Bytes(), &libs), libraries.Body.String())
	require.NotEmpty(t, libs.Libraries)
	authors := "/api/libraries/" + libs.Libraries[0].ID + "/authors"
	require.Contains(t, getAs(fx.srv, reader, authors).Body.String(), "Laterhidden")

	owner, err := fx.store.GetUserByUsername("abs-owner")
	require.NoError(t, err)
	sess, err := fx.store.CreateSession(owner.ID, "192.0.2.77", "test", time.Hour, 0)
	require.NoError(t, err)
	w := budgetPost(fx, "/api/v1/audiobooks/audience", peer, map[string]string{"Authorization": "Bearer " + sess.ID},
		map[string]any{"book_ids": []string{"later-hidden"}, "hidden_from_others": true})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, getAs(fx.srv, reader, authors).Body.String(), "Laterhidden")
}

// TestNoActionReachesAHiddenBookByID: an id the lists leave out does not act
// either (the split-book merge has its own test beside its handler).
func TestNoActionReachesAHiddenBookByID(t *testing.T) {
	f := newHiddenSweep(t)
	card, err := f.store.UpsertReviewItem(database.ReviewItem{Kind: "regroup.multidisc", DedupKey: "zqhidden", FolderRef: "/lib/zqhidden",
		Summary: "s", Payload: `{"folder":"/lib/zqhidden","recommendedAction":"combine","memberBookIDs":["` + sweepHidden + `"]}`})
	require.NoError(t, err)
	audiobooks.ForgetHidden()
	post := func(path, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+f.member)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.srv.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	for _, act := range []string{"approve", "reject", "abandon-apply"} {
		code, body := post("/api/v1/review/items/"+card.ID+"/"+act, "{}")
		require.Equal(t, http.StatusNotFound, code, act+": "+body)
	}
	code, body := post("/api/v1/review/bulk", `{"action":"reject","ids":["`+card.ID+`"]}`)
	require.Less(t, code, http.StatusInternalServerError, body)
	after, err := f.store.GetReviewItem(card.ID)
	require.NoError(t, err)
	require.Equal(t, database.ReviewStatusPending, after.Status)
}
