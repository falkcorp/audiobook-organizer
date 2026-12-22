// file: internal/server/handlers/metadata/file_move_permission_test.go
// guid: 52b8e0c6-1f74-4a93-8d2b-9c06a73e41d5

package metadatahandler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/mock"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
)

// holdsOnly answers like a caller whose role holds exactly perms.
func holdsOnly(perms ...auth.Permission) metadatahandler.PermissionHolds {
	return func(_ *gin.Context, p auth.Permission) bool {
		for _, q := range perms {
			if q == p {
				return true
			}
		}
		return false
	}
}

// editorOfTags is a caller who may write tags (the routes' own permission) and
// nothing else; organizerHolder additionally holds library.organize.
var (
	editorOfTags    = holdsOnly(auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermScanTrigger)
	organizerHolder = holdsOnly(auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermScanTrigger, auth.PermLibraryOrganize)
)

func withAutoRename(t *testing.T, on bool) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = on })
}

// captureEnqueue records the params the handler hands EnqueueOp for defID.
func captureEnqueue(d testDeps, defID string) *any {
	var got any
	d.reg.EXPECT().EnqueueOp(mock.Anything, defID, mock.Anything).
		RunAndReturn(func(_ context.Context, _ string, params any, _ ...opsregistry.EnqueueOption) (string, error) {
			got = params
			return "op-1", nil
		})
	return &got
}

func paramsOf(t *testing.T, p any) map[string]any {
	t.Helper()
	// The bulk op is enqueued with its params already marshalled; the others as a struct.
	var raw []byte
	switch v := p.(type) {
	case []byte:
		raw = v
	case json.RawMessage:
		raw = v
	default:
		var err error
		if raw, err = json.Marshal(p); err != nil {
			t.Fatal(err)
		}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// ── POST /audiobooks/batch-write-back ────────────────────────────────────────

// organize and rename each move files; a caller without library.organize is
// refused and nothing is queued (the strict registry mock has no EnqueueOp
// expectation, so reaching it fails the test).
func TestBatchWriteBack_MovingFilesNeedsOrganize(t *testing.T) {
	for _, body := range []map[string]any{
		{"book_ids": []string{"b1", "b2"}, "organize": true},
		{"book_ids": []string{"b1", "b2"}, "rename": true},
	} {
		h, _ := newHandler(t)
		h.SetPermissionHolds(editorOfTags)
		w := doReq(h.BatchWriteBackAudiobooks, http.MethodPost, "/audiobooks/batch-write-back", body, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%v: want 403, got %d: %s", body, w.Code, w.Body.String())
		}
	}
}

// A handler the server did not wire holds nothing.
func TestBatchWriteBack_UnwiredHandlerNeverMovesFiles(t *testing.T) {
	h, _ := newHandler(t)
	w := doReq(h.BatchWriteBackAudiobooks, http.MethodPost, "/audiobooks/batch-write-back",
		map[string]any{"book_ids": []string{"b1"}, "organize": true}, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestBatchWriteBack_OrganizerMayMoveFiles(t *testing.T) {
	for _, key := range []string{"organize", "rename"} {
		h, d := newHandler(t)
		h.SetPermissionHolds(organizerHolder)
		got := captureEnqueue(d, "metadata.batch-save")
		w := doReq(h.BatchWriteBackAudiobooks, http.MethodPost, "/audiobooks/batch-write-back",
			map[string]any{"book_ids": []string{"b1"}, key: true}, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: want 200, got %d: %s", key, w.Code, w.Body.String())
		}
		if m := paramsOf(t, *got); m["organize"] != true {
			t.Fatalf("%s: the queued run must carry organize: %v", key, m)
		}
	}
}

// The holder of edit_metadata alone still gets its tag writes, with no move.
func TestBatchWriteBack_EditorOfTagsGetsTagWritesWithoutMoves(t *testing.T) {
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	got := captureEnqueue(d, "metadata.batch-save")
	w := doReq(h.BatchWriteBackAudiobooks, http.MethodPost, "/audiobooks/batch-write-back",
		map[string]any{"book_ids": []string{"b1"}, "organize": false, "rename": false, "force": true}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if m := paramsOf(t, *got); m["organize"] != false {
		t.Fatalf("a tag-only save must not carry organize: %v", m)
	}
}

// ── POST /audiobooks/bulk-write-back ─────────────────────────────────────────

func bulkBooks(d testDeps) {
	d.store.EXPECT().GetAllBooksCore(0, 0).Return([]database.BookCore{
		{ID: "b1", FilePath: "/x/a.m4b", LibraryState: new("organized")},
	}, nil)
}

func TestBulkWriteBack_RenameNeedsOrganize(t *testing.T) {
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	bulkBooks(d)
	w := doReq(h.HandleBulkWriteBack, http.MethodPost, "/audiobooks/bulk-write-back", map[string]any{"rename": true}, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestBulkWriteBack_OrganizerMayRename(t *testing.T) {
	h, d := newHandler(t)
	h.SetPermissionHolds(organizerHolder)
	bulkBooks(d)
	got := captureEnqueue(d, "library.bulk-write-back")
	w := doReq(h.HandleBulkWriteBack, http.MethodPost, "/audiobooks/bulk-write-back", map[string]any{"rename": true}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
	}
	if m := paramsOf(t, *got); m["rename"] != true {
		t.Fatalf("the queued run must carry rename: %v", m)
	}
}

func TestBulkWriteBack_EditorOfTagsGetsTagWritesWithoutMoves(t *testing.T) {
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	bulkBooks(d)
	got := captureEnqueue(d, "library.bulk-write-back")
	w := doReq(h.HandleBulkWriteBack, http.MethodPost, "/audiobooks/bulk-write-back", map[string]any{}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
	}
	if m := paramsOf(t, *got); m["rename"] != false {
		t.Fatalf("a tag-only write-back must not carry rename: %v", m)
	}
}

// A preview moves nothing, so it is not refused.
func TestBulkWriteBack_RenamePreviewIsNotRefused(t *testing.T) {
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	bulkBooks(d)
	w := doReq(h.HandleBulkWriteBack, http.MethodPost, "/audiobooks/bulk-write-back",
		map[string]any{"rename": true, "dry_run": true}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
}

// ── POST /audiobooks/:id/write-back ──────────────────────────────────────────

// A request that asks for the rename is refused whole: no tag is written and
// nothing moves (the strict mocks have no expectations, and the book is not
// even looked up).
func TestWriteBack_ExplicitRenameNeedsOrganize(t *testing.T) {
	for _, auto := range []bool{false, true} {
		withAutoRename(t, auto)
		h, _ := newHandler(t)
		h.SetPermissionHolds(editorOfTags)
		w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back", renameBody, idParam("b1"))
		if w.Code != http.StatusForbidden {
			t.Fatalf("auto=%v: want 403, got %d: %s", auto, w.Code, w.Body.String())
		}
	}
}

// auto_rename_on_apply is the library's policy, not the caller's request: the
// caller gets its tag write, no rename, and is told so.
func TestWriteBack_AutoRenameSettingIsSkippedForEditorOfTags(t *testing.T) {
	withAutoRename(t, true)
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", Title: "Year One"}, nil)
	// No RenameOnlyPreflight / RunApplyPipelineRenameOnly expectation: reaching either fails.
	d.mfs.EXPECT().WriteBackMetadataForBook("b1", metafetch.Interactive).Return(2, nil)

	w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back", nil, idParam("b1"))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Data["renamed"] != false || env.Data["rename_skipped"] != true ||
		env.Data["rename_skipped_reason"] != "permission denied: library.organize" || env.Data["written_count"] != float64(2) {
		t.Fatalf("want tags written, renamed false, rename_skipped true with the reason: %v", env.Data)
	}
}

// With the setting off there is no rename to skip, so nothing is reported.
func TestWriteBack_NoRenameNoSkipNotice(t *testing.T) {
	withAutoRename(t, false)
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", Title: "Year One"}, nil)
	d.mfs.EXPECT().WriteBackMetadataForBook("b1", metafetch.Interactive).Return(1, nil)
	w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back", nil, idParam("b1"))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if _, has := env.Data["rename_skipped"]; has {
		t.Fatalf("no rename was due, so none was skipped: %v", env.Data)
	}
}

// The organizer still gets the auto-rename.
func TestWriteBack_AutoRenameStillRunsForOrganizer(t *testing.T) {
	withAutoRename(t, true)
	h, d := newHandler(t)
	h.SetPermissionHolds(organizerHolder)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", Title: "Year One"}, nil)
	d.mfs.EXPECT().RenameOnlyPreflight("b1").Return(nil)
	d.mfs.EXPECT().RunApplyPipelineRenameOnly(mock.Anything, "b1", mock.Anything, metafetch.Interactive).Return(nil)
	d.mfs.EXPECT().WriteBackMetadataForBook("b1", metafetch.Interactive).Return(1, nil)
	w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back", nil, idParam("b1"))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
}

// rename:false asks for tags alone: the setting must not turn it into a rename,
// and a rename nobody wanted is not reported as skipped.
func TestWriteBack_ExplicitNoRenameBeatsTheSetting(t *testing.T) {
	withAutoRename(t, true)
	h, d := newHandler(t)
	h.SetPermissionHolds(organizerHolder)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1", Title: "Year One"}, nil)
	// No RenameOnlyPreflight / RunApplyPipelineRenameOnly expectation: reaching either fails.
	d.mfs.EXPECT().WriteBackMetadataForBook("b1", metafetch.Interactive).Return(1, nil)
	w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back",
		map[string]any{"rename": false}, idParam("b1"))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if _, has := env.Data["rename_skipped"]; has || env.Data["renamed"] != false {
		t.Fatalf("want tags only and no skip notice: %v", env.Data)
	}
}

// A request the scan holds is queued with the rename decision made NOW and
// replayed later with no principal; the policy-only rename must not be queued
// for a caller who could not have asked for it.
func TestWriteBack_ScanHeldRequestQueuesTheDecidedRename(t *testing.T) {
	defer metadatahandler.SetRequestBookLockWaitForTest(30 * time.Millisecond)()
	for _, tc := range []struct {
		name       string
		holds      metadatahandler.PermissionHolds
		wantRename bool
	}{
		{"editor of tags: auto-rename dropped", editorOfTags, false},
		{"organizer: auto-rename kept", organizerHolder, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withAutoRename(t, true)
			h, d := newHandler(t)
			h.SetPermissionHolds(tc.holds)
			q := &fakeEnqueuer{}
			h.SetQueuedApplyEnqueuer(q)
			d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil).Maybe()
			scan, err := scanlock.Books.LockSet(context.Background(), []string{"b1"})
			if err != nil {
				t.Fatal(err)
			}
			defer scan.Release()

			w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back", nil, idParam("b1"))
			if w.Code != http.StatusAccepted {
				t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
			}
			if len(q.calls) != 1 || q.calls[0].Rename == nil || *q.calls[0].Rename != tc.wantRename {
				t.Fatalf("queued %+v, want one write-back with Rename=%v", q.calls, tc.wantRename)
			}
		})
	}
}

// An explicit rename from a caller without the permission is refused before it
// can be queued behind the scan.
func TestWriteBack_ScanHeldExplicitRenameIsRefusedNotQueued(t *testing.T) {
	defer metadatahandler.SetRequestBookLockWaitForTest(30 * time.Millisecond)()
	h, _ := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	q := &fakeEnqueuer{}
	h.SetQueuedApplyEnqueuer(q)
	scan, err := scanlock.Books.LockSet(context.Background(), []string{"b1"})
	if err != nil {
		t.Fatal(err)
	}
	defer scan.Release()
	w := doReq(h.WriteBackAudiobookMetadata, http.MethodPost, "/audiobooks/b1/write-back", renameBody, idParam("b1"))
	if w.Code != http.StatusForbidden || len(q.calls) != 0 {
		t.Fatalf("want 403 and nothing queued, got %d with %d queued: %s", w.Code, len(q.calls), w.Body.String())
	}
}

// ── POST /audiobooks/{id}/apply-metadata ─────────────────────────────────────

// The apply's file work renames the files when auto_rename_on_apply says so,
// which is the library's policy, not something a caller who can only edit
// metadata asked for. The route decides ONCE whether this caller may rename and
// hands that to the file job (SubmitWithRename), which records it for a replay.
func TestApplyMetadata_RenameDecisionReachesTheFileJob(t *testing.T) {
	for _, tc := range []struct {
		name      string
		holds     metadatahandler.PermissionHolds
		wantMay   bool
		wantSkip  bool
		preflight bool
	}{
		{"editor of tags: no rename", editorOfTags, false, true, false},
		{"organizer: renames", organizerHolder, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withAutoRename(t, true)
			h, d := newHandler(t)
			h.SetPermissionHolds(tc.holds)
			d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
			// A strict mock: a preflight for a rename that will not run fails the test.
			if tc.preflight {
				d.mfs.EXPECT().RenamePreflight("b1", mock.Anything, mock.Anything).Return(nil)
			}
			d.mfs.EXPECT().ApplyMetadataCandidate("b1", mock.Anything, mock.Anything).
				Return(&metafetch.FetchMetadataResponse{Message: "applied", Book: &database.Book{ID: "b1"}}, nil)
			var gotMay *bool
			d.pool.EXPECT().SubmitWithRename("b1", metafetch.Interactive, mock.Anything, mock.Anything).
				RunAndReturn(func(_ string, _ metafetch.FetchIntent, may bool, _ func()) bool {
					gotMay = &may
					return true
				})

			w := doReq(h.ApplyAudiobookMetadata, http.MethodPost, "/audiobooks/b1/apply-metadata",
				applyBody(metafetch.MetadataCandidate{Title: "Year One"}, ""), idParam("b1"))
			if w.Code != http.StatusOK {
				t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
			}
			if gotMay == nil || *gotMay != tc.wantMay {
				t.Fatalf("the file job was told may-rename = %v, want %v", gotMay, tc.wantMay)
			}
			var env struct {
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			_, skipped := env.Data["rename_skipped"]
			if skipped != tc.wantSkip {
				t.Fatalf("rename_skipped present = %v, want %v: %v", skipped, tc.wantSkip, env.Data)
			}
			if tc.wantSkip && env.Data["rename_skipped_reason"] != "permission denied: library.organize" {
				t.Fatalf("want the reason named: %v", env.Data)
			}
		})
	}
}

// With the policy off there is no rename to withhold, so nothing is reported.
func TestApplyMetadata_NoPolicyNoSkipNotice(t *testing.T) {
	withAutoRename(t, false)
	h, d := newHandler(t)
	h.SetPermissionHolds(editorOfTags)
	d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
	d.mfs.EXPECT().ApplyMetadataCandidate("b1", mock.Anything, mock.Anything).
		Return(&metafetch.FetchMetadataResponse{Message: "applied", Book: &database.Book{ID: "b1"}}, nil)
	d.pool.EXPECT().SubmitWithRename("b1", metafetch.Interactive, false, mock.Anything).Return(true)
	w := doReq(h.ApplyAudiobookMetadata, http.MethodPost, "/audiobooks/b1/apply-metadata",
		applyBody(metafetch.MetadataCandidate{Title: "Year One"}, ""), idParam("b1"))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if _, has := env.Data["rename_skipped"]; has {
		t.Fatalf("no rename was due, so none was skipped: %v", env.Data)
	}
}

// An apply handed to the queued op (the dialog's background flag, or a book the
// scan holds) is replayed later with no principal: the decision made now is what
// it carries, for both the handoff paths.
func TestApplyMetadata_QueuedApplyRecordsTheDecidedRename(t *testing.T) {
	defer metadatahandler.SetRequestBookLockWaitForTest(30 * time.Millisecond)()
	for _, tc := range []struct {
		name       string
		holds      metadatahandler.PermissionHolds
		background bool
		wantRename bool
	}{
		{"background, editor of tags", editorOfTags, true, false},
		{"background, organizer", organizerHolder, true, true},
		{"scan-held, editor of tags", editorOfTags, false, false},
		{"scan-held, organizer", organizerHolder, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withAutoRename(t, true)
			h, d := newHandler(t)
			h.SetPermissionHolds(tc.holds)
			q := &fakeEnqueuer{}
			h.SetQueuedApplyEnqueuer(q)
			d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil).Maybe()
			d.mfs.EXPECT().ApplyEditMark("b1").Return(int64(7), nil).Maybe()
			body := applyBody(metafetch.MetadataCandidate{Title: "Year One"}, "")
			if tc.background {
				body["background"] = true
			} else {
				scan, err := scanlock.Books.LockSet(context.Background(), []string{"b1"})
				if err != nil {
					t.Fatal(err)
				}
				defer scan.Release()
			}
			w := doReq(h.ApplyAudiobookMetadata, http.MethodPost, "/audiobooks/b1/apply-metadata", body, idParam("b1"))
			if w.Code != http.StatusAccepted {
				t.Fatalf("want 202, got %d: %s", w.Code, w.Body.String())
			}
			if len(q.calls) != 1 || q.calls[0].Rename == nil || *q.calls[0].Rename != tc.wantRename {
				t.Fatalf("queued %+v, want one apply with Rename=%v", q.calls, tc.wantRename)
			}
		})
	}
}

// The queued run applies the decision it was queued with: an apply queued with
// Rename=false takes no rename preflight and hands its file job may-rename=false
// even though the library's policy renames; one queued with Rename=true runs the
// preflight and hands it true; one queued with no decision (a record from before
// the field, or a system caller) follows the policy alone, which may rename.
func TestRunQueuedApply_CandidateHonorsTheQueuedRenameDecision(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name      string
		rename    *bool
		wantMay   bool
		preflight bool
	}{
		{"queued without permission", &no, false, false},
		{"queued with permission", &yes, true, true},
		{"queued with no decision", nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withAutoRename(t, true)
			h, d := newHandler(t)
			d.mfs.EXPECT().ApplyEditsSince("b1", int64(42), "apply-queued-own").Return(metafetch.QueuedApplyEdits{}, nil)
			d.store.EXPECT().GetBookByID("b1").Return(&database.Book{ID: "b1"}, nil)
			if tc.preflight {
				d.mfs.EXPECT().RenamePreflight("b1", mock.Anything, mock.Anything).Return(nil)
			}
			d.mfs.EXPECT().ApplyMetadataCandidateWithOptions("b1", mock.Anything, mock.Anything,
				metafetch.ApplyOptions{BatchID: "apply-queued-own", AllowRetired: true}).Return(&metafetch.FetchMetadataResponse{}, nil)
			var gotMay *bool
			d.pool.EXPECT().SubmitWithRename("b1", metafetch.Interactive, mock.Anything, mock.Anything).
				RunAndReturn(func(_ string, _ metafetch.FetchIntent, may bool, _ func()) bool {
					gotMay = &may
					return true
				})
			q := queuedCandidate()
			q.Rename = tc.rename
			if err := h.RunQueuedApply(context.Background(), q, nil); err != nil {
				t.Fatalf("RunQueuedApply: %v", err)
			}
			if gotMay == nil || *gotMay != tc.wantMay {
				t.Fatalf("the file job was told may-rename = %v, want %v", gotMay, tc.wantMay)
			}
		})
	}
}
