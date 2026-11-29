// file: internal/server/handlers/import_folder_test.go
// version: 1.0.0
// guid: da49e394-19a3-4a8e-8fba-173d1f07494c
// last-edited: 2026-11-29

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
	"testing"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/plugin"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

type fakeFolderImporter struct {
	resp   *importer.ImportFolderResponse
	err    error
	gotReq *importer.ImportFolderRequest
	calls  int
}

func (f *fakeFolderImporter) ImportFolder(req *importer.ImportFolderRequest) (*importer.ImportFolderResponse, error) {
	f.calls++
	f.gotReq = req
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

type recordingPublisher struct{ events []plugin.Event }

func (p *recordingPublisher) Publish(_ context.Context, e plugin.Event) {
	p.events = append(p.events, e)
}

func doImportFolder(t *testing.T, imp *fakeFolderImporter, pub handlers.EventPublisher, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/import/folder", handlers.NewImportFolderHandler(imp, pub).ImportFolder)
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
		{"outside the allowed directories", fileops.ErrPathNotAllowed, http.StatusForbidden},
		{"no such folder", fmt.Errorf("folder not found or inaccessible: %w", fs.ErrNotExist), http.StatusNotFound},
		{"not a directory", importer.ErrFolderNotDirectory, http.StatusBadRequest},
		{"no audio", importer.ErrFolderNoAudio, http.StatusBadRequest},
		{"audio in sub-folders", fmt.Errorf("%w: Bonus/01.mp3", importer.ErrFolderNestedAudio), http.StatusBadRequest},
		{"too many files", importer.ErrFolderTooManyFiles, http.StatusBadRequest},
		{"audio link that does not resolve", fmt.Errorf("%w: 02.mp3", importer.ErrFolderBadLink), http.StatusBadRequest},
		{"link out of the allowed directories", fmt.Errorf("%w: 02.mp3 is a link that resolves outside the allowed directories", fileops.ErrPathNotAllowed), http.StatusForbidden},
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
