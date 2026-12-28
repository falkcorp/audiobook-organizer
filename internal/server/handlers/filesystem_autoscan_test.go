// file: internal/server/handlers/filesystem_autoscan_test.go
// guid: 7e3b1a58-64c0-4d29-9f17-2b8d5c0a4e63

package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
)

// ---------------------------------------------------------------------------
// Fakes. Hand-rolled rather than mockery-generated: the point of these tests is
// what the handler RETURNS, and a strict mock adds expectation bookkeeping
// without making that any clearer.
// ---------------------------------------------------------------------------

type autoscanStore struct{ handlers.FilesystemStore }

// autoscanEnqueuer is a task client that records the last start.
type autoscanEnqueuer struct {
	tasks.Client
	returnID  string
	returnErr error
	gotDefID  tasks.Kind
	gotParams json.RawMessage
	calls     int
}

func (e *autoscanEnqueuer) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	e.calls++
	e.gotDefID = kind
	e.gotParams = req.Params
	return tasks.RunRef{ID: tasks.RunID(e.returnID)}, e.returnErr
}

// starter starts jobs on e; a nil e is a server whose task client is not up.
func (e *autoscanEnqueuer) starter() taskstart.Starter {
	if e == nil {
		return taskstart.Starter{}
	}
	return taskstart.New(func() tasks.Client { return e })
}

func addImportPath(t *testing.T, enq *autoscanEnqueuer) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	// The folder is added as books' import root (R19), through the installed
	// roots service.
	roots.InstallForTest(t)
	h := handlers.NewFilesystemHandler(
		autoscanStore{}, nil, enq.starter(), nil, "/library", func() bool { return false }, nil,
		func(*gin.Context) config.Actor { return roots.TestActor },
	)
	body, _ := json.Marshal(map[string]any{"path": t.TempDir(), "name": "New"})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/import-paths", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	h.AddImportPath(c)
	return w
}

// ---------------------------------------------------------------------------

// scan_operation_id is the id of the scan the handler started: the client polls
// it to refresh the folder's book count.
func TestAddImportPath_ReturnsTheEnqueuedOpID(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "01JENQUEUED000000000SCAN"}
	w := addImportPath(t, enq)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if enq.calls != 1 {
		t.Fatalf("expected exactly 1 enqueue, got %d", enq.calls)
	}
	if enq.gotDefID != "books.library.folder-auto-scan" {
		t.Errorf("wrong def enqueued: %q", enq.gotDefID)
	}
	if !strings.Contains(w.Body.String(), enq.returnID) {
		t.Fatalf("scan_operation_id must be the id the start returned (%s), got %s",
			enq.returnID, w.Body.String())
	}
}

// The params must not carry a legacy_op_id. This struct is a cross-package
// mirror of server.folderAutoScanOpParams coupled only by JSON tags, so the
// compiler cannot catch the field coming back — only a marshalled check can.
func TestAddImportPath_ParamsCarryNoLegacyOpID(t *testing.T) {
	enq := &autoscanEnqueuer{returnID: "op-1"}
	addImportPath(t, enq)

	raw, err := json.Marshal(enq.gotParams)
	if err != nil {
		t.Fatalf("params must marshal: %v", err)
	}
	if bytes.Contains(raw, []byte("legacy_op_id")) {
		t.Fatalf("params must not carry legacy_op_id, got %s", raw)
	}
	if !bytes.Contains(raw, []byte("folder_path")) {
		t.Fatalf("params lost folder_path: %s", raw)
	}
}

// A failed start still answers 201 rather than 500: the folder WAS created and
// the caller must hear about it. No scan runs, so no scan_operation_id is
// advertised, whether core refused the start or the task client is not up.
func TestAddImportPath_StartFailureStillReturnsTheFolder(t *testing.T) {
	for name, enq := range map[string]*autoscanEnqueuer{
		"refused":        {returnErr: context.DeadlineExceeded},
		"no task client": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := addImportPath(t, enq)
			if w.Code != http.StatusCreated {
				t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "scan_operation_id") {
				t.Fatalf("must not advertise a scan id for a scan that did not start: %s", w.Body.String())
			}
		})
	}
}

func TestListImportPathsIncludesSkippedDirtyFolders(t *testing.T) {
	roots.InstallForTest(t)
	h := handlers.NewFilesystemHandler(autoscanStore{}, nil, taskstart.Starter{}, nil, "/library", nil, nil, nil)
	h.SkippedDirtyFolders = func() int64 { return 42 }
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/import-paths", nil)
	h.ListImportPaths(c)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"skipped_dirty_folders":42`) {
		t.Fatal(w.Body.String())
	}
}
