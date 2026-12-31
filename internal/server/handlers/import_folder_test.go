// file: internal/server/handlers/import_folder_test.go
// guid: da49e394-19a3-4a8e-8fba-173d1f07494c

package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/tasks"
)

type fakeFolderImporter struct {
	resp   *importer.ImportFolderResponse
	err    error
	gotReq *importer.ImportFolderRequest
	calls  int
}

func (f *fakeFolderImporter) ImportFolder(_ context.Context, req *importer.ImportFolderRequest) (*importer.ImportFolderResponse, error) {
	f.calls++
	f.gotReq = req
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

// recordingPublisher records each book.imported payload. The embedded nil
// Publisher panics on any other topic, which this handler never publishes.
type recordingPublisher struct {
	topics.Publisher
	events []topics.BookImportedV1
}

func (p *recordingPublisher) BookImported(_ context.Context, e topics.BookImportedV1) {
	p.events = append(p.events, e)
}

func doImportFolder(t *testing.T, imp *fakeFolderImporter, pub topics.Publisher, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doImportFolderOrganizing(t, imp, pub, nil, "/library", nil, body)
}

// orgEnqueuer records the operations a handler queues.
type orgEnqueuer struct {
	tasks.Client
	defs   []tasks.Kind
	params []json.RawMessage
	opID   string
	err    error
}

func (e *orgEnqueuer) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	e.defs = append(e.defs, kind)
	e.params = append(e.params, req.Params)
	return tasks.RunRef{ID: tasks.RunID(e.opID)}, e.err
}

// doImportFolderOrganizing is doImportFolder with the organize wiring spelled
// out. enq is a typed-nil-safe parameter: pass nil for "no task client".
func doImportFolderOrganizing(t *testing.T, imp *fakeFolderImporter, pub topics.Publisher, enq *orgEnqueuer, rootDir string, autoOrganize func() bool, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doImportFolderAs(t, imp, pub, enq, rootDir, autoOrganize, holdsAll, body)
}

// holdsAll is a caller who holds every permission.
func holdsAll(*gin.Context, auth.Permission) bool { return true }

// holdsOnly is a caller who holds exactly the permissions given.
func holdsOnly(held ...auth.Permission) handlers.PermissionHolds {
	return func(_ *gin.Context, p auth.Permission) bool { return slices.Contains(held, p) }
}

// doImportFolderAs is doImportFolderOrganizing for a caller whose permissions
// are decided by holds.
func doImportFolderAs(t *testing.T, imp *fakeFolderImporter, pub topics.Publisher, enq *orgEnqueuer, rootDir string, autoOrganize func() bool, holds handlers.PermissionHolds, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var start taskstart.Starter
	if enq != nil {
		start = taskstart.New(func() tasks.Client { return enq })
	}
	r.POST("/import/folder", handlers.NewImportFolderHandler(imp, pub, start, rootDir, autoOrganize, holds).ImportFolder)
	req := httptest.NewRequest(http.MethodPost, "/import/folder", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestImportFolderHandler_CreatedBodyAndEvent(t *testing.T) {
	imp := &fakeFolderImporter{resp: &importer.ImportFolderResponse{
		ID: "01JBOOKID0000000000000000", Title: "Year One", FolderPath: "/downloads/Year One", FileCount: 2,
		Files: []importer.ImportFolderFile{{FileName: "01.mp3", TrackNumber: 1}, {FileName: "02.mp3", TrackNumber: 2}},
	}}
	pub := &recordingPublisher{}
	w := doImportFolder(t, imp, pub, `{"folder_path":"/downloads/Year One"}`)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", w.Code, w.Body)
	}
	if imp.gotReq == nil || imp.gotReq.FolderPath != "/downloads/Year One" {
		t.Errorf("importer got %+v", imp.gotReq)
	}
	// The standard success envelope, as POST /import/file answers.
	var env struct {
		Data importer.ImportFolderResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body: %v: %s", err, w.Body)
	}
	got := env.Data
	if got.ID != imp.resp.ID || got.FileCount != 2 || len(got.Files) != 2 || got.Files[0].FileName != "01.mp3" {
		t.Errorf("body = %+v", got)
	}
	if len(pub.events) != 1 {
		t.Fatalf("want one book-imported event, got %d", len(pub.events))
	}
	if want := (topics.BookImportedV1{BookID: imp.resp.ID, Source: "import-folder", FilePath: imp.resp.FolderPath}); pub.events[0] != want {
		t.Errorf("event = %+v, want %+v", pub.events[0], want)
	}
}

func TestImportFolderHandler_MissingFolderPathIs400AndNeverCallsTheImporter(t *testing.T) {
	imp := &fakeFolderImporter{}
	for _, body := range []string{`{}`, `{"folder_path":""}`, `not json`} {
		if w := doImportFolder(t, imp, nil, body); w.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want 400", body, w.Code)
		}
	}
	if imp.calls != 0 {
		t.Errorf("importer called %d times for an invalid request", imp.calls)
	}
}

// Each refusal has its own status, and a refusal publishes no event.
func TestImportFolderHandler_ErrorStatuses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"outside the allowed directories", roots.ErrPathNotAllowed, http.StatusForbidden},
		{"no such folder", fmt.Errorf("folder not found or inaccessible: %w", fs.ErrNotExist), http.StatusNotFound},
		{"not a directory", importer.ErrFolderNotDirectory, http.StatusBadRequest},
		{"no audio", importer.ErrFolderNoAudio, http.StatusBadRequest},
		{"audio in sub-folders", fmt.Errorf("%w: Bonus/01.mp3", importer.ErrFolderNestedAudio), http.StatusBadRequest},
		{"too many files", importer.ErrFolderTooManyFiles, http.StatusBadRequest},
		{"unreadable audio", &importer.FolderUnreadableError{Files: []string{"02.mp3"}, Count: 1}, http.StatusBadRequest},
		{"still downloading", &importer.FolderHeldError{Reason: scanner.FolderHoldPartialDownload, Paths: []string{"/downloads/x"}, Count: 1}, http.StatusConflict},
		{"audio link that does not resolve", fmt.Errorf("%w: 02.mp3", importer.ErrFolderBadLink), http.StatusBadRequest},
		{"link out of the allowed directories", fmt.Errorf("%w: 02.mp3 is a link that resolves outside the allowed directories", roots.ErrPathNotAllowed), http.StatusForbidden},
		{"already imported", &importer.FolderAlreadyImportedError{
			Owners: []importer.FolderOwner{{BookID: "01JOWNER", State: "live"}}, Files: 3}, http.StatusConflict},
		{"book_file lookup not ready", fmt.Errorf("lookup: %w", database.ErrOwnershipLookupIncomplete), http.StatusServiceUnavailable},
		{"book_file hash lookup not ready", fmt.Errorf("lookup: %w", database.ErrBookFilesWithHashUnavailable), http.StatusServiceUnavailable},
		{"incomplete", &importer.FolderImportIncompleteError{BookID: "01JBOOK", Want: 14, Written: 9}, http.StatusInternalServerError},
		{"anything else", errors.New("disk on fire"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := &recordingPublisher{}
			w := doImportFolder(t, &fakeFolderImporter{err: tc.err}, pub, `{"folder_path":"/downloads/x"}`)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.want, w.Body)
			}
			if len(pub.events) != 0 {
				t.Errorf("a refusal published %d event(s)", len(pub.events))
			}
		})
	}
}

// The 409 names the owners and the 500 names the half-made book, so a caller can
// act without reading the log.
func TestImportFolderHandler_ConflictAndIncompleteBodiesCarryTheIDs(t *testing.T) {
	w := doImportFolder(t, &fakeFolderImporter{err: &importer.FolderAlreadyImportedError{
		Owners: []importer.FolderOwner{{BookID: "01JOWNER", State: "soft_deleted"}}, Files: 3}}, nil, `{"folder_path":"/d"}`)
	var body struct {
		Owners []importer.FolderOwner `json:"owners"`
		Files  int                    `json:"files_already_imported"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Owners) != 1 ||
		body.Owners[0].BookID != "01JOWNER" || body.Owners[0].State != "soft_deleted" || body.Files != 3 {
		t.Errorf("409 body = %s (%v)", w.Body, err)
	}

	w = doImportFolder(t, &fakeFolderImporter{err: &importer.FolderImportIncompleteError{BookID: "01JBOOK", Want: 14, Written: 9}}, nil, `{"folder_path":"/d"}`)
	var inc struct {
		BookID string `json:"book_id"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &inc); err != nil || inc.BookID != "01JBOOK" || inc.Code != "IMPORT_INCOMPLETE" {
		t.Errorf("500 body = %s (%v)", w.Body, err)
	}
}

// A book that was created but whose rows could not be read back is named in the
// 500, like a short one: the caller must look at that book, not retry blind.
func TestImportFolderHandler_ReadBackFailureCarriesTheBookID(t *testing.T) {
	err := &importer.FolderImportIncompleteError{BookID: "01JBOOK", Want: 14, Err: errors.New("store gone")}
	w := doImportFolder(t, &fakeFolderImporter{err: err}, nil, `{"folder_path":"/d"}`)
	var body struct {
		BookID string `json:"book_id"`
		Code   string `json:"code"`
	}
	if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		body.BookID != "01JBOOK" || body.Code != "IMPORT_INCOMPLETE" {
		t.Errorf("got %d %s, want 500 IMPORT_INCOMPLETE with book_id 01JBOOK", w.Code, w.Body)
	}
}

// The held-folder 409 carries its own code and the held paths, so a caller can
// tell "still downloading, retry" from "already in the library".
func TestImportFolderHandler_HeldBodyCarriesCodeAndPaths(t *testing.T) {
	w := doImportFolder(t, &fakeFolderImporter{err: &importer.FolderHeldError{
		Reason: scanner.FolderHoldRecentlyWritten, Paths: []string{"/downloads/x/01.mp3"}, Count: 2}}, nil, `{"folder_path":"/d"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var body struct {
		Code   string   `json:"code"`
		Reason string   `json:"reason"`
		Paths  []string `json:"paths"`
		Held   int      `json:"held"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Code != "FOLDER_HELD" ||
		body.Reason != "recently_written" || len(body.Paths) != 1 || body.Held != 2 {
		t.Errorf("409 body = %s (%v)", w.Body, err)
	}
}

func organizeResp() *importer.ImportFolderResponse {
	return &importer.ImportFolderResponse{ID: "01JBOOKID0000000000000000", Title: "Year One", FolderPath: "/library/Year One",
		FileCount: 1, Files: []importer.ImportFolderFile{{FileName: "01.mp3", TrackNumber: 1}}, AuthorResolved: true}
}

type organizeBody struct {
	Data struct {
		OperationID string `json:"organize_operation_id"`
		Skipped     string `json:"organize_skipped"`
	} `json:"data"`
}

// The organize flag is the import/file tri-state: omitted follows auto_organize,
// an explicit value wins in either direction.
func TestImportFolderHandler_OrganizeFlagIsTriState(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		autoOrganize bool
		wantEnqueue  bool
		wantSkipped  bool // only confirmed books are organized automatically
	}{
		{"omitted, auto on", `{"folder_path":"/d"}`, true, false, true},
		{"omitted, auto off", `{"folder_path":"/d"}`, false, false, false},
		{"null, auto on", `{"folder_path":"/d","organize":null}`, true, false, true},
		{"explicit false beats auto on", `{"folder_path":"/d","organize":false}`, true, false, false},
		{"explicit true beats auto off", `{"folder_path":"/d","organize":true}`, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enq := &orgEnqueuer{opID: "op-1"}
			w := doImportFolderOrganizing(t, &fakeFolderImporter{resp: organizeResp()}, nil, enq, "/library",
				func() bool { return tc.autoOrganize }, tc.body)
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d: %s", w.Code, w.Body)
			}
			var got organizeBody
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if tc.wantEnqueue {
				if len(enq.defs) != 1 || enq.defs[0] != "books.library.organize" || got.Data.OperationID != "op-1" {
					t.Errorf("enqueued %v, body %s", enq.defs, w.Body)
				}
			} else if len(enq.defs) != 0 || got.Data.OperationID != "" || (got.Data.Skipped != "") != tc.wantSkipped {
				t.Errorf("organize ran when it should not have: %v, body %s", enq.defs, w.Body)
			}
		})
	}
}

// An organize that cannot be queued is reported, never advertised.
func TestImportFolderHandler_OrganizeSkippedIsReported(t *testing.T) {
	auto := func() bool { return false }
	body := `{"folder_path":"/d","organize":true}`

	t.Run("no author", func(t *testing.T) {
		resp := organizeResp()
		resp.AuthorResolved = false
		enq := &orgEnqueuer{opID: "op-1"}
		w := doImportFolderOrganizing(t, &fakeFolderImporter{resp: resp}, nil, enq, "/library", auto, body)
		var got organizeBody
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if len(enq.defs) != 0 || got.Data.Skipped == "" || got.Data.OperationID != "" {
			t.Errorf("enqueued %v, body %s", enq.defs, w.Body)
		}
	})
	t.Run("no task client", func(t *testing.T) {
		w := doImportFolderOrganizing(t, &fakeFolderImporter{resp: organizeResp()}, nil, nil, "/library", auto, body)
		var got organizeBody
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusCreated || got.Data.Skipped != "enqueue failed" {
			t.Errorf("status %d, body %s", w.Code, w.Body)
		}
	})
	t.Run("no root dir", func(t *testing.T) {
		enq := &orgEnqueuer{opID: "op-1"}
		w := doImportFolderOrganizing(t, &fakeFolderImporter{resp: organizeResp()}, nil, enq, "", auto, body)
		var got organizeBody
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if len(enq.defs) != 0 || got.Data.Skipped != "root_dir is not configured" {
			t.Errorf("enqueued %v, body %s", enq.defs, w.Body)
		}
	})
	t.Run("enqueue fails", func(t *testing.T) {
		enq := &orgEnqueuer{err: errors.New("registry closed")}
		w := doImportFolderOrganizing(t, &fakeFolderImporter{resp: organizeResp()}, nil, enq, "/library", auto, body)
		var got organizeBody
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != http.StatusCreated || got.Data.Skipped != "enqueue failed" || got.Data.OperationID != "" {
			t.Errorf("status %d, body %s", w.Code, w.Body)
		}
	})
}

// The route requires scan.trigger. An explicit organize:true also needs
// library.organize: a caller without it still gets the import (201), nothing is
// queued, and organize_skipped says why.
func TestImportFolderHandler_ExplicitOrganizeNeedsTheOrganizePermission(t *testing.T) {
	const denied = "permission denied: library.organize"
	run := func(t *testing.T, holds handlers.PermissionHolds, auto bool, body string) (*orgEnqueuer, organizeBody, int) {
		t.Helper()
		enq := &orgEnqueuer{opID: "op-1"}
		w := doImportFolderAs(t, &fakeFolderImporter{resp: organizeResp()}, nil, enq, "/library",
			func() bool { return auto }, holds, body)
		var got organizeBody
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("body: %v: %s", err, w.Body)
		}
		return enq, got, w.Code
	}

	t.Run("without the permission, explicit true is skipped", func(t *testing.T) {
		for _, auto := range []bool{false, true} {
			enq, got, code := run(t, holdsOnly(auth.PermScanTrigger), auto, `{"folder_path":"/d","organize":true}`)
			if code != http.StatusCreated {
				t.Fatalf("auto=%v: status = %d, want 201: the import stands", auto, code)
			}
			if len(enq.defs) != 0 || got.Data.OperationID != "" || got.Data.Skipped != denied {
				t.Errorf("auto=%v: enqueued %v, op %q, skipped %q; want nothing queued and %q",
					auto, enq.defs, got.Data.OperationID, got.Data.Skipped, denied)
			}
		}
	})
	t.Run("with the permission, explicit true organizes", func(t *testing.T) {
		enq, got, code := run(t, holdsOnly(auth.PermScanTrigger, auth.PermLibraryOrganize), false, `{"folder_path":"/d","organize":true}`)
		if code != http.StatusCreated || len(enq.defs) != 1 || enq.defs[0] != "books.library.organize" ||
			got.Data.OperationID != "op-1" || got.Data.Skipped != "" {
			t.Errorf("status %d, enqueued %v, body %+v", code, enq.defs, got.Data)
		}
	})
	t.Run("a handler wired with no permission check never organizes on request", func(t *testing.T) {
		enq, got, _ := run(t, nil, false, `{"folder_path":"/d","organize":true}`)
		if len(enq.defs) != 0 || got.Data.Skipped != denied {
			t.Errorf("enqueued %v, skipped %q", enq.defs, got.Data.Skipped)
		}
	})
	t.Run("an explicit false needs nothing and reports nothing", func(t *testing.T) {
		enq, got, _ := run(t, holdsOnly(auth.PermScanTrigger), true, `{"folder_path":"/d","organize":false}`)
		if len(enq.defs) != 0 || got.Data.Skipped != "" || got.Data.OperationID != "" {
			t.Errorf("enqueued %v, body %+v", enq.defs, got.Data)
		}
	})
	t.Run("omitted flag follows auto_organize, which is the library's policy", func(t *testing.T) {
		enq, got, _ := run(t, holdsOnly(auth.PermScanTrigger), true, `{"folder_path":"/d"}`)
		if len(enq.defs) != 0 || got.Data.OperationID != "" || !strings.Contains(got.Data.Skipped, "needs metadata first") {
			t.Errorf("enqueued %v, body %+v", enq.defs, got.Data)
		}
	})
}
