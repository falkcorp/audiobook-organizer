// file: internal/server/handlers/filesystem_import_organize_test.go
// guid: 2a6f8c14-9b30-4e75-8d21-c73f0a5e6b19

package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// ---------------------------------------------------------------------------
// Fakes. autoscanEnqueuer (filesystem_autoscan_test.go) is reused as-is — it
// already records defID and params, which is exactly what these tests assert
// on. Only the importer half is new.
// ---------------------------------------------------------------------------

type fakeFileImporter struct {
	resp   *importer.ImportFileResponse
	err    error
	gotReq *importer.ImportFileRequest
	calls  int
}

func (f *fakeFileImporter) ImportFile(req *importer.ImportFileRequest) (*importer.ImportFileResponse, error) {
	f.calls++
	f.gotReq = req
	if f.err != nil {
		return nil, f.err
	}
	return f.resp, nil
}

// autoOff and autoOn are the auto_organize setting as a handler reads it.
var (
	autoOff = func() bool { return false }
	autoOn  = func() bool { return true }
)

// importedBookID is deliberately NOT a substring of importedFilePath, and vice
// versa. If the handler ever enqueues the path where the id belongs, a
// Contains-style assertion must not accidentally pass.
const (
	importedBookID   = "01JBOOKID0000000000000000"
	importedFilePath = "/downloads/incoming/some-audiobook.m4b"
)

// doImportFile drives POST /import/file through the handler.
//
// rootDir and enq are the two things every case here varies; everything else is
// held constant so a failure points at the wiring rather than the fixture.
func doImportFile(t *testing.T, organize bool, rootDir string, enq *autoscanEnqueuer) (*httptest.ResponseRecorder, *fakeFileImporter) {
	t.Helper()
	// AuthorResolved: true is the HAPPY path, and must be stated explicitly.
	// Its zero value is false, which now declines the organize -- so a fixture
	// that forgot this field would make every organize test below assert the
	// refusal path while appearing to test the success path.
	return doImportFileAs(t, organize, rootDir, enq, true)
}

// doImportFileAs is doImportFile with authorResolved under the test's control.
func doImportFileAs(t *testing.T, organize bool, rootDir string, enq *autoscanEnqueuer, authorResolved bool) (*httptest.ResponseRecorder, *fakeFileImporter) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	imp := &fakeFileImporter{resp: &importer.ImportFileResponse{
		ID:             importedBookID,
		Title:          "Some Audiobook",
		FilePath:       importedFilePath,
		AuthorResolved: authorResolved,
	}}
	h := handlers.NewFilesystemHandler(
		nil, imp, enq.starter(), nil, rootDir, autoOff, holdsAll, nil,
	)
	body, _ := json.Marshal(map[string]any{"file_path": importedFilePath, "organize": organize})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/import/file", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ImportFile(c)
	return w, imp
}

// ---------------------------------------------------------------------------

// THE REGRESSION. `organize` was decoded into ImportFileRequest and read by
// NOTHING — not this handler, not importer.ImportFile — while the UI checkbox
// defaulted to ON. Ticking it produced a 201 and no organize, with no warning
// anywhere in the response or the logs.
func TestImportFile_OrganizeTrueEnqueuesLibraryOrganize(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "01JORGANIZEOP00000000000"}
	w, imp := doImportFile(t, true, "/library", enq)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("expected exactly 1 import, got %d", imp.calls)
	}
	if imp.gotReq.Organize == nil || !*imp.gotReq.Organize {
		t.Fatalf("the decoded request lost Organize=true before reaching the handler logic")
	}
	if enq.calls != 1 {
		t.Fatalf("expected exactly 1 enqueue, got %d", enq.calls)
	}
	if enq.gotDefID != "books.library.organize" {
		t.Errorf("wrong def enqueued: %q", enq.gotDefID)
	}
}

// The op must carry the BOOK ID, not the file path.
//
// This is the assertion that earns its keep. OrganizeOneBook os.Renames the
// file under RootDir, so a FilePath captured before the run is stale after it —
// and a call-count assertion passes identically whether the handler plumbs
// result.ID or req.FilePath. Assert the params CONTENT.
func TestImportFile_OrganizeParamsCarryTheBookIDNotThePath(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	doImportFile(t, true, "/library", enq)

	raw, err := json.Marshal(enq.gotParams)
	if err != nil {
		t.Fatalf("params must marshal: %v", err)
	}
	if !bytes.Contains(raw, []byte(importedBookID)) {
		t.Fatalf("params must carry the created book id %q, got %s", importedBookID, raw)
	}
	if bytes.Contains(raw, []byte(importedFilePath)) {
		t.Fatalf("params must NOT carry a file path — it is stale the moment organize renames: %s", raw)
	}
	if !bytes.Contains(raw, []byte("book_ids")) {
		t.Fatalf("params lost book_ids, so library.organize would organize the WHOLE LIBRARY: %s", raw)
	}
}

// book_ids empty/absent means "organize everything" to PerformOrganize
// (service.go:254 branches on len(req.BookIDs) > 0). Enqueueing an
// import-triggered organize with no ids would walk the entire library.
func TestImportFile_OrganizeTargetsExactlyOneBook(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	doImportFile(t, true, "/library", enq)

	var decoded struct {
		BookIDs []string `json:"book_ids"`
	}
	raw, _ := json.Marshal(enq.gotParams)
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("params must decode: %v", err)
	}
	if len(decoded.BookIDs) != 1 {
		t.Fatalf("want exactly 1 book id, got %d (%v)", len(decoded.BookIDs), decoded.BookIDs)
	}
	if decoded.BookIDs[0] != importedBookID {
		t.Fatalf("want %q, got %q", importedBookID, decoded.BookIDs[0])
	}
}

// The response must name the op, or a caller cannot distinguish a queued
// organize from a silently dropped one — which is the bug being fixed.
func TestImportFile_ResponseCarriesTheOrganizeOpID(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "01JORGANIZEOP00000000000"}
	w, _ := doImportFile(t, true, "/library", enq)

	var body struct {
		Data struct {
			ID         string `json:"id"`
			OrganizeOp string `json:"organize_operation_id"`
			Skipped    string `json:"organize_skipped"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("response must decode: %v (%s)", err, w.Body.String())
	}
	if body.Data.OrganizeOp != enq.returnID {
		t.Fatalf("organize_operation_id must be the id the start returned (%s), got %q",
			enq.returnID, body.Data.OrganizeOp)
	}
	if body.Data.Skipped != "" {
		t.Fatalf("must not report a skip for an organize that queued: %q", body.Data.Skipped)
	}
	// The import half of the response must survive the added fields.
	if body.Data.ID != importedBookID {
		t.Fatalf("response lost the book id: %s", w.Body.String())
	}
}

// organize:false must enqueue NOTHING. This is the half that was already
// correct, and the half a careless fix breaks by wiring unconditionally.
func TestImportFile_OrganizeFalseEnqueuesNothing(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	w, imp := doImportFile(t, false, "/library", enq)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("the import itself must still happen, got %d calls", imp.calls)
	}
	if enq.calls != 0 {
		t.Fatalf("organize:false must not enqueue anything, got %d enqueues of %q",
			enq.calls, enq.gotDefID)
	}
	if strings.Contains(w.Body.String(), "organize_") {
		t.Fatalf("organize:false must not mention organize at all: %s", w.Body.String())
	}
}

// No root configured: organizer.ensureUnderRoot fails closed on an empty root,
// so nothing would move — but handing back an op id for a run guaranteed to
// fail every book is a lie. Skip, say why, keep the import.
func TestImportFile_NoRootDirSkipsOrganizeButKeepsTheImport(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	w, imp := doImportFile(t, true, "", enq)

	if w.Code != http.StatusCreated {
		t.Fatalf("the import must still succeed, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("expected the import to run, got %d calls", imp.calls)
	}
	if enq.calls != 0 {
		t.Fatalf("must not enqueue an organize with no root configured, got %d", enq.calls)
	}
	if !strings.Contains(w.Body.String(), "organize_skipped") {
		t.Fatalf("a skipped organize must be reported, not inferred from a bare 201: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "organize_operation_id") {
		t.Fatalf("must not advertise an op id for an organize that never queued: %s", w.Body.String())
	}
}

// A nil enqueuer must not panic, and must not silently swallow the request.
// Deliberately NO synchronous fallback here, unlike AddImportPath.
func TestImportFile_NilEnqueuerSkipsOrganizeWithoutPanicking(t *testing.T) {
	w, imp := doImportFile(t, true, "/library", nil)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("expected the import to run, got %d calls", imp.calls)
	}
	if !strings.Contains(w.Body.String(), "organize_skipped") {
		t.Fatalf("a skipped organize must be reported: %s", w.Body.String())
	}
}

// An enqueue failure must not fail the import — the book WAS created, and
// 4xx-ing here would tell the caller to retry an import that already
// succeeded, duplicating the book.
func TestImportFile_EnqueueFailureStillReturnsTheImportedBook(t *testing.T) {
	enq := &autoscanEnqueuer{returnErr: context.DeadlineExceeded}
	w, imp := doImportFile(t, true, "/library", enq)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("expected exactly 1 import, got %d", imp.calls)
	}
	if !strings.Contains(w.Body.String(), importedBookID) {
		t.Fatalf("response must still carry the imported book: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "organize_operation_id") {
		t.Fatalf("must not advertise an id for an op that failed to queue: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "organize_skipped") {
		t.Fatalf("a failed enqueue must be reported: %s", w.Body.String())
	}
}

// A failed import must not enqueue an organize for a book that does not exist.
func TestImportFile_FailedImportEnqueuesNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	enq := &autoscanEnqueuer{returnID: "op-1"}
	imp := &fakeFileImporter{err: context.DeadlineExceeded}
	h := handlers.NewFilesystemHandler(nil, imp, enq.starter(), nil, "/library", autoOff, holdsAll, nil)

	body, _ := json.Marshal(map[string]any{"file_path": importedFilePath, "organize": true})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/import/file", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ImportFile(c)

	if w.Code == http.StatusCreated {
		t.Fatalf("a failed import must not answer 201: %s", w.Body.String())
	}
	if enq.calls != 0 {
		t.Fatalf("must not enqueue an organize for a book that was never created, got %d", enq.calls)
	}
}

// THE SECOND GATE. Closing the book_file gate was not enough: an untagged
// import produces a book with no author, and FilterBooksNeedingOrganization
// defers those (internal/organizer/service.go:715) rather than baking the
// placeholder into the path. Queueing an op guaranteed to hit that gate, and
// handing back an op id for it, is the same lie this PR exists to remove --
// worse than the old bare 201, because it actively asserts an organize.
//
// Found by two independent reviewers; neither the handler tests nor the
// importer tests could see it, because it lives in the gap between them.
func TestImportFile_NoResolvedAuthorDeclinesOrganize(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	w, imp := doImportFileAs(t, true, "/library", enq, false)

	if w.Code != http.StatusCreated {
		t.Fatalf("the import must still succeed, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("expected the import to run, got %d calls", imp.calls)
	}
	if enq.calls != 0 {
		t.Fatalf("must not queue an organize the filter is guaranteed to defer, got %d", enq.calls)
	}
	if strings.Contains(w.Body.String(), "organize_operation_id") {
		t.Fatalf("must not advertise an op id for an organize that will not happen: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "organize_skipped") {
		t.Fatalf("the refusal must be reported: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "author") {
		t.Fatalf("the reason must name the cause so it is actionable: %s", w.Body.String())
	}
}

// A resolved author must NOT block the organize -- the complement, without
// which the test above passes just as well if the handler refused everything.
func TestImportFile_ResolvedAuthorStillOrganizes(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	_, _ = doImportFileAs(t, true, "/library", enq, true)
	if enq.calls != 1 {
		t.Fatalf("a book with a resolved author must still organize, got %d enqueues", enq.calls)
	}
}

// A start that answers no id must not be advertised as a queued organize.
func TestImportFile_EmptyOpIDIsNotAdvertised(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: ""}
	w, _ := doImportFile(t, true, "/library", enq)

	if strings.Contains(w.Body.String(), "organize_operation_id") {
		t.Fatalf("an empty op id must not be advertised: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "organize_skipped") {
		t.Fatalf("must report that no trackable organize was queued: %s", w.Body.String())
	}
}

// ImportFileRequest.TorrentHash is not JSON-bindable. This route runs under a
// weaker permission than the Deluge discover route and does no cross-check
// against Deluge, so a torrent_hash in its body must never reach the importer;
// otherwise any caller could store a hash nobody verified.
func TestImportFile_DropsSuppliedTorrentHash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	imp := &fakeFileImporter{resp: &importer.ImportFileResponse{
		ID: importedBookID, Title: "Some Audiobook", FilePath: importedFilePath, AuthorResolved: true,
	}}
	h := handlers.NewFilesystemHandler(nil, imp, taskstart.Starter{}, nil, "/library", autoOff, holdsAll, nil)
	body, _ := json.Marshal(map[string]any{
		"file_path":    importedFilePath,
		"torrent_hash": "0123456789abcdef0123456789abcdef01234567",
	})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/import/file", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ImportFile(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if imp.calls != 1 {
		t.Fatalf("expected exactly 1 import, got %d", imp.calls)
	}
	// Positive control: the body WAS bound, so an empty hash below means the
	// field was dropped, not that nothing was decoded.
	if imp.gotReq.FilePath != importedFilePath {
		t.Fatalf("control: file_path not bound, got %q", imp.gotReq.FilePath)
	}
	if imp.gotReq.TorrentHash != "" {
		t.Errorf("torrent_hash from the request body reached the importer: %q", imp.gotReq.TorrentHash)
	}
	if strings.Contains(w.Body.String(), "torrent_link") {
		t.Errorf("the import/file response must not carry torrent link fields: %s", w.Body.String())
	}
}

// doImportFileBody drives POST /import/file with a raw JSON body, so a case
// can OMIT the organize key (doImportFileAs always sends it) and can set the
// auto_organize setting the handler reads.
func doImportFileBody(t *testing.T, body string, auto func() bool, enq *autoscanEnqueuer) (*httptest.ResponseRecorder, *fakeFileImporter) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	imp := &fakeFileImporter{resp: &importer.ImportFileResponse{
		ID: importedBookID, Title: "Some Audiobook", FilePath: importedFilePath, AuthorResolved: true,
	}}
	h := handlers.NewFilesystemHandler(nil, imp, enq.starter(), nil, "/library", auto, holdsAll, nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/import/file", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ImportFile(c)
	return w, imp
}

// THE TRI-STATE. An omitted `organize` follows auto_organize; an explicit
// value wins in either direction. Each row kills one mutant of the resolution:
//
//	omitted + auto on            nil read as false
//	omitted + auto off           nil read as true
//	explicit true  + auto off    true ANDed with auto_organize
//	explicit false + auto on     false ORed with auto_organize
//
// null is the same as omitted (encoding/json leaves a *bool nil for it).
func TestImportFile_OrganizeTriState(t *testing.T) {
	const path = `"file_path": "/downloads/incoming/some-audiobook.m4b"`
	cases := []struct {
		name         string
		body         string
		auto         func() bool
		wantOrganize bool
	}{
		{"omitted, auto_organize on", `{` + path + `}`, autoOn, true},
		{"omitted, auto_organize off", `{` + path + `}`, autoOff, false},
		{"null, auto_organize on", `{` + path + `, "organize": null}`, autoOn, true},
		{"null, auto_organize off", `{` + path + `, "organize": null}`, autoOff, false},
		{"explicit true, auto_organize on", `{` + path + `, "organize": true}`, autoOn, true},
		{"explicit true, auto_organize off", `{` + path + `, "organize": true}`, autoOff, true},
		{"explicit false, auto_organize on", `{` + path + `, "organize": false}`, autoOn, false},
		{"explicit false, auto_organize off", `{` + path + `, "organize": false}`, autoOff, false},
		{"omitted, no auto_organize source at all", `{` + path + `}`, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enq := &autoscanEnqueuer{returnID: "op-1"}
			w, imp := doImportFileBody(t, tc.body, tc.auto, enq)
			if w.Code != http.StatusCreated {
				t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
			}
			if imp.calls != 1 {
				t.Fatalf("the import itself must always happen, got %d calls", imp.calls)
			}
			wantEnqueues := 0
			if tc.wantOrganize {
				wantEnqueues = 1
			}
			if enq.calls != wantEnqueues {
				t.Fatalf("want %d library.organize enqueues, got %d (%q): %s", wantEnqueues, enq.calls, enq.gotDefID, w.Body.String())
			}
			if tc.wantOrganize && enq.gotDefID != "books.library.organize" {
				t.Fatalf("enqueued %q, want library.organize", enq.gotDefID)
			}
		})
	}
}

// The setting is read per request. A handler built while auto_organize was off
// must organize an omitted-organize import once it is turned on, with no
// rewiring: this is why the constructor takes a func and not a bool.
func TestImportFile_OmittedOrganizeReadsTheSettingPerRequest(t *testing.T) {
	on := false
	auto := func() bool { return on }
	body := `{"file_path": "/downloads/incoming/some-audiobook.m4b"}`

	enq := &autoscanEnqueuer{returnID: "op-1"}
	doImportFileBody(t, body, auto, enq)
	if enq.calls != 0 {
		t.Fatalf("auto_organize off: want no enqueue, got %d", enq.calls)
	}
	on = true
	doImportFileBody(t, body, auto, enq)
	if enq.calls != 1 {
		t.Fatalf("auto_organize turned on: want 1 enqueue, got %d", enq.calls)
	}
}

// doImportFileJSON is doImportFile with the request body and the
// auto_organize setting under the test's control, for the cases that depend on
// whether `organize` was sent at all.
func doImportFileJSON(t *testing.T, body map[string]any, auto func() bool, enq *autoscanEnqueuer) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	imp := &fakeFileImporter{resp: &importer.ImportFileResponse{
		ID: importedBookID, Title: "Some Audiobook", FilePath: importedFilePath, AuthorResolved: true,
	}}
	h := handlers.NewFilesystemHandler(nil, imp, enq.starter(), nil, "/library", auto, holdsOnly(auth.PermScanTrigger, auth.PermLibraryOrganize), nil)
	raw, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/import/file", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ImportFile(c)
	return w
}

// The organize audio gate follows who decided to organize. An import that did
// not say (organize omitted) was organized because the auto_organize setting
// is on: no one chose the book, so the library.organize op it enqueues asks for
// the gate, and a book the scan-time gate held is not organized and
// version-linked a moment later by this path. An explicit organize:true is a
// person's request for that one book and is not gated.
func TestImportFile_OrganizeAudioGateFollowsWhoDecidedToOrganize(t *testing.T) {
	gate := func(t *testing.T, enq *autoscanEnqueuer) bool {
		t.Helper()
		require.Equal(t, 1, enq.calls)
		raw, err := json.Marshal(enq.gotParams)
		require.NoError(t, err)
		var p struct {
			Require bool `json:"require_readable_audio"`
		}
		require.NoError(t, json.Unmarshal(raw, &p))
		return p.Require
	}
	t.Run("omitted, auto_organize on: gated", func(t *testing.T) {
		enq := &autoscanEnqueuer{returnID: "op-1"}
		w := doImportFileJSON(t, map[string]any{"file_path": importedFilePath}, autoOn, enq)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		require.True(t, gate(t, enq), "an import organized because auto_organize is on must be gated")
	})
	t.Run("explicit true: a person's request, not gated", func(t *testing.T) {
		enq := &autoscanEnqueuer{returnID: "op-1"}
		w := doImportFileJSON(t, map[string]any{"file_path": importedFilePath, "organize": true}, autoOn, enq)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		require.False(t, gate(t, enq))
	})
	t.Run("explicit true with auto_organize off: not gated", func(t *testing.T) {
		enq := &autoscanEnqueuer{returnID: "op-1"}
		doImportFileJSON(t, map[string]any{"file_path": importedFilePath, "organize": true}, autoOff, enq)
		require.False(t, gate(t, enq))
	})
}

// POST /import/file requires scan.trigger, not library.organize, exactly as
// /import/folder does, and the two share one guard (importOrganizer.enqueue):
// an explicit organize:true from a caller without library.organize keeps the
// import, queues nothing and reports why.
func TestImportFile_ExplicitOrganizeNeedsTheOrganizePermission(t *testing.T) {
	run := func(t *testing.T, holds handlers.PermissionHolds, body map[string]any, auto func() bool) (*httptest.ResponseRecorder, *autoscanEnqueuer) {
		t.Helper()
		gin.SetMode(gin.TestMode)
		enq := &autoscanEnqueuer{returnID: "op-1"}
		imp := &fakeFileImporter{resp: &importer.ImportFileResponse{
			ID: importedBookID, Title: "Some Audiobook", FilePath: importedFilePath, AuthorResolved: true,
		}}
		h := handlers.NewFilesystemHandler(nil, imp, enq.starter(), nil, "/library", auto, holds, nil)
		body["file_path"] = importedFilePath
		raw, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/import/file", bytes.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json")
		h.ImportFile(c)
		return w, enq
	}
	scanOnly := holdsOnly(auth.PermScanTrigger)

	t.Run("without the permission, explicit true is skipped", func(t *testing.T) {
		w, enq := run(t, scanOnly, map[string]any{"organize": true}, autoOff)
		if w.Code != http.StatusCreated {
			t.Fatalf("want 201 (the import stands), got %d: %s", w.Code, w.Body.String())
		}
		if enq.calls != 0 {
			t.Fatalf("enqueued %d organize(s) for a caller without library.organize", enq.calls)
		}
		if !strings.Contains(w.Body.String(), `"organize_skipped":"permission denied: library.organize"`) ||
			strings.Contains(w.Body.String(), "organize_operation_id") {
			t.Errorf("body = %s", w.Body.String())
		}
	})
	t.Run("with the permission, explicit true organizes", func(t *testing.T) {
		w, enq := run(t, holdsOnly(auth.PermScanTrigger, auth.PermLibraryOrganize), map[string]any{"organize": true}, autoOff)
		if w.Code != http.StatusCreated || enq.calls != 1 || !strings.Contains(w.Body.String(), `"organize_operation_id":"op-1"`) {
			t.Errorf("status %d, enqueues %d, body %s", w.Code, enq.calls, w.Body.String())
		}
	})
	t.Run("a handler wired with no permission check never organizes on request", func(t *testing.T) {
		w, enq := run(t, nil, map[string]any{"organize": true}, autoOff)
		if enq.calls != 0 || !strings.Contains(w.Body.String(), "permission denied: library.organize") {
			t.Errorf("enqueues %d, body %s", enq.calls, w.Body.String())
		}
	})
	t.Run("omitted flag follows auto_organize, which is the library's policy", func(t *testing.T) {
		w, enq := run(t, scanOnly, map[string]any{}, autoOn)
		if w.Code != http.StatusCreated || enq.calls != 1 {
			t.Errorf("status %d, enqueues %d, body %s", w.Code, enq.calls, w.Body.String())
		}
	})
}
