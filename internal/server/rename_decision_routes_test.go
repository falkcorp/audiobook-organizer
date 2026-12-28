// file: internal/server/rename_decision_routes_test.go
// guid: a47e19c3-5b82-4d06-9e31-c80f26d7b954

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/mediacore/tasks"
)

// asCaller runs one batch-apply-candidates request as a caller holding exactly
// perms. Auth is on and the store has users, so the permission check is the real
// one (auth.Can on the request's permission set), not the first-run bypass.
func asCaller(t *testing.T, f *preflightFixture, pool *FileIOPool, body string, perms ...auth.Permission) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := f.store
	store.CountUsersFunc = func() (int, error) { return 2, nil }
	config.SetForTest(func(c *config.Config) { c.EnableAuth = true })
	s := &Server{store: store, metadataFetchService: metafetch.NewService(store), fileIOPool: pool}
	serveResults(s, f.results)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/metadata/batch-apply-candidates", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), perms))
	s.handleBatchApplyCandidates(c)
	return w
}

const batchApplyOneBody = `{"operation_id":"op","book_ids":["b1"],"dry_run":false}`

// The route decides once whether the caller may rename. A caller who can only
// edit metadata gets the apply and no rename: the rename preflight (which would
// refuse this fixture's malformed naming pattern) is not consulted for a rename
// that will not run, and the response says the rename was skipped and why. A
// caller who holds library.organize is refused by the preflight as ever.
func TestBatchApplyCandidates_RenameIsDecidedByTheCallersPermission(t *testing.T) {
	t.Run("editor of tags: applied, rename skipped", func(t *testing.T) {
		store := &database.MockStore{}
		f := newPreflightFixture(t, store, "{title} - {track:x}")
		f.countWrites()
		w := asCaller(t, f, stoppedPool(), batchApplyOneBody, auth.PermLibraryView, auth.PermLibraryEditMetadata)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		body := w.Body.String()
		require.Contains(t, body, `"applied":1`, body)
		require.NotContains(t, body, metafetch.ApplyRefusedReasonFileWorkWouldFail, body)
		require.Contains(t, body, `"rename_skipped":true`, body)
		require.Contains(t, body, "permission denied: library.organize", body)
	})
	t.Run("organizer: the rename preflight still refuses", func(t *testing.T) {
		store := failOnWriteStore(t)
		f := newPreflightFixture(t, store, "{title} - {track:x}")
		w := asCaller(t, f, stoppedPool(), batchApplyOneBody,
			auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermLibraryOrganize)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		body := w.Body.String()
		require.Contains(t, body, `"blocked_count":1`, body)
		require.Contains(t, body, metafetch.ApplyRefusedReasonFileWorkWouldFail, body)
		require.NotContains(t, body, "rename_skipped", body)
	})
}

// A book the scan holds past the bound is queued and applied later with no
// caller: the queued op carries the decision made now, for a caller who may not
// rename and for one who may.
func TestBatchApplyCandidates_QueuedBookCarriesTheDecidedRename(t *testing.T) {
	for _, tc := range []struct {
		name       string
		perms      []auth.Permission
		wantRename bool
	}{
		{"editor of tags", []auth.Permission{auth.PermLibraryEditMetadata}, false},
		{"organizer", []auth.Permission{auth.PermLibraryEditMetadata, auth.PermLibraryOrganize}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withBulkApplyCapServer(t, 100)
			old := batchBookLockWait
			batchBookLockWait = 30 * time.Millisecond
			defer func() { batchBookLockWait = old }()
			orig := config.Snapshot()
			t.Cleanup(func() { config.ReplaceForTest(orig) })

			store := dbmocks.NewMockStore(t)
			store.EXPECT().CountUsers().Return(2, nil)
			client := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
			s := &Server{store: store, taskClient: func() tasks.Client { return resultRunClient{Client: client, rec: &resultLog{}} }}
			scan, err := scanlock.Books.LockSet(context.Background(), []string{"b1"})
			require.NoError(t, err)
			defer scan.Release()

			config.SetForTest(func(c *config.Config) { c.EnableAuth = true })
			gin.SetMode(gin.TestMode)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/metadata/batch-apply-candidates", strings.NewReader(batchApplyOneBody))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), tc.perms))
			s.handleBatchApplyCandidates(c)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var resp struct {
				Data struct {
					QueuedOperationIDs []string `json:"queued_operation_ids"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Len(t, resp.Data.QueuedOperationIDs, 1, w.Body.String())
			starts := client.Starts()
			require.Len(t, starts, 1)
			require.Equal(t, tasks.Kind("books.metadata.apply-when-scanned"), starts[0].Kind)
			var params struct {
				Kind   string `json:"kind"`
				Rename *bool  `json:"rename"`
			}
			require.NoError(t, json.Unmarshal(starts[0].Req.Params, &params))
			assert.Equal(t, "op-result-candidate", params.Kind)
			require.NotNil(t, params.Rename, "the queued apply must carry the decision: %s", starts[0].Req.Params)
			assert.Equal(t, tc.wantRename, *params.Rename)
		})
	}
}

// The file job the batch handler submits records the request's decision with
// the job, so the replay after a restart renames for the same caller only.
func TestSubmitOpResultFileWork_PersistsTheRenameDecision(t *testing.T) {
	prev := finishApplyFileWork
	finishApplyFileWork = func(*metafetch.Service, context.Context, string, string, bool, bool, metafetch.FetchIntent, func() error) error {
		return nil
	}
	t.Cleanup(func() { finishApplyFileWork = prev })

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want *bool
	}{
		{"withheld", metafetch.WithRename(context.Background(), false), new(false)},
		{"allowed", metafetch.WithRename(context.Background(), true), new(true)},
		{"no decision", context.Background(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := &kvRecorder{}
			pool := NewFileIOPool(1)
			pool.SetStore(kv)
			release := make(chan struct{})
			require.True(t, pool.SubmitTyped("block", "hold", metafetch.Unattended, func() { <-release }))
			t.Cleanup(func() { close(release); pool.Stop() })

			s := &Server{fileIOPool: pool, metadataFetchService: &metafetch.Service{}}
			s.submitOpResultFileWork(tc.ctx, "b1", "")

			var job FileIOJob
			require.NoError(t, json.Unmarshal(kv.get(pebbleKey("b1", "apply_metadata")), &job))
			if tc.want == nil {
				assert.Nil(t, job.Rename)
				return
			}
			require.NotNil(t, job.Rename)
			assert.Equal(t, *tc.want, *job.Rename)
		})
	}
}

// ── metadata.batch-apply-cached ──────────────────────────────────────────────

// The op's own params carry the decision the route made, and the core hands it
// to the file work on the context; a run whose params carry none is a system run.
func TestBatchApplyCore_RenameParamReachesTheContext(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rename      *bool
		wantDecided bool
		wantAllowed bool
	}{
		{"withheld", new(false), true, false},
		{"allowed", new(true), true, true},
		{"none", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := errors.New("stop after the stand-down")
			var seen context.Context
			env := batchApplyEnv{
				StandDown: func(ctx context.Context, _ string) (t7Hold, error) {
					seen = ctx
					return t7Hold{}, stop
				},
			}
			err := batchApplyCore(context.Background(), batchApplyOpParams{Rename: tc.rename}, env)
			require.ErrorIs(t, err, stop)
			allowed, decided := metafetch.RenameDecision(seen)
			assert.Equal(t, tc.wantDecided, decided)
			assert.Equal(t, tc.wantAllowed, allowed)
		})
	}
}

// Two queued runs merge into one only when they carry the same decision: a
// merge across decisions would let one caller's books ride the other's.
func TestMergeBatchApplyQueuedParams_KeepsRenameDecisionsApart(t *testing.T) {
	withBulkApplyCapServer(t, 100)
	marshal := func(rename *bool, ids ...string) json.RawMessage {
		raw, err := json.Marshal(batchApplyOpParams{BookIDs: ids, Rename: rename})
		require.NoError(t, err)
		return raw
	}
	yes, no := true, false

	_, merged, err := mergeBatchApplyQueuedParams(marshal(&no, "a"), marshal(&yes, "b"))
	require.NoError(t, err)
	assert.False(t, merged, "withheld and allowed runs must stay separate")
	_, merged, err = mergeBatchApplyQueuedParams(marshal(&no, "a"), marshal(nil, "b"))
	require.NoError(t, err)
	assert.False(t, merged, "a decided run and an undecided one must stay separate")

	raw, merged, err := mergeBatchApplyQueuedParams(marshal(&no, "a"), marshal(&no, "b"))
	require.NoError(t, err)
	require.True(t, merged)
	var out batchApplyOpParams
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.ElementsMatch(t, []string{"a", "b"}, out.BookIDs)
	require.NotNil(t, out.Rename, "the merged run keeps the decision")
	assert.False(t, *out.Rename)
}

// ── a stored rename decision, end to end ────────────────────────────────────

// The metadata routes write the caller's decision into the params of an apply
// start. These tests take params as the routes write them for a caller without
// library.organize, decode them as the op does, and follow them to where the file
// work is decided, with auto_rename_on_apply ON: nothing may rename. The same
// params for a caller who may organize leave the setting to decide.

func policyRenamesFor(t *testing.T) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = true })
	require.True(t, metafetch.AutoRenamePolicy())
}

func TestStampedCachedApplyStart_RunDoesNotRenameForACallerWhoMayNot(t *testing.T) {
	policyRenamesFor(t)
	for _, tc := range []struct {
		name        string
		mayOrganize bool
		wantRename  bool
	}{
		{"edit-only caller", false, false},
		{"organizer", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamped := fmt.Appendf(nil, `{"book_ids":["b1"],"rename":%t}`, tc.mayOrganize)
			var params batchApplyOpParams
			require.NoError(t, json.Unmarshal(stamped, &params))
			require.NotNil(t, params.Rename, "the run carries the caller's decision")

			stop := errors.New("stop after the stand-down")
			var seen context.Context
			env := batchApplyEnv{
				StandDown: func(ctx context.Context, _ string) (t7Hold, error) {
					seen = ctx
					return t7Hold{}, stop
				},
			}
			require.ErrorIs(t, batchApplyCore(context.Background(), params, env), stop)
			assert.Equal(t, tc.wantRename, metafetch.RenameFor(seen),
				"RenameFor on the run's context with the setting on")
		})
	}
}

func TestStampedQueuedApplyStart_RunDoesNotRenameForACallerWhoMayNot(t *testing.T) {
	policyRenamesFor(t)
	prev := finishApplyFileWork
	finishApplyFileWork = func(*metafetch.Service, context.Context, string, string, bool, bool, metafetch.FetchIntent, func() error) error {
		return nil
	}
	t.Cleanup(func() { finishApplyFileWork = prev })

	for _, kind := range []string{metadatahandler.QueuedApplyCandidate, metadatahandler.QueuedOpResultCandidate} {
		for _, tc := range []struct {
			name        string
			mayOrganize bool
			wantRename  bool
		}{
			{"edit-only caller", false, false},
			{"organizer", true, true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				stamped := fmt.Appendf(nil, `{"kind":%q,"book_id":"b1","operation_id":"op1","rename":%t}`, kind, tc.mayOrganize)
				var params metadatahandler.QueuedApply
				require.NoError(t, json.Unmarshal(stamped, &params))
				require.NotNil(t, params.Rename, "the run carries the caller's decision")

				// the context the queued run applies with
				ctx := metadatahandler.QueuedRenameContext(context.Background(), params)
				assert.Equal(t, tc.wantRename, metafetch.RenameFor(ctx))

				// and the file work it hands to the pool records the same decision
				kv := &kvRecorder{}
				pool := NewFileIOPool(1)
				pool.SetStore(kv)
				release := make(chan struct{})
				require.True(t, pool.SubmitTyped("block", "hold", metafetch.Unattended, func() { <-release }))
				t.Cleanup(func() { close(release); pool.Stop() })
				s := &Server{fileIOPool: pool, metadataFetchService: &metafetch.Service{}}
				s.submitOpResultFileWork(ctx, "b1", "")
				var job FileIOJob
				require.NoError(t, json.Unmarshal(kv.get(pebbleKey("b1", "apply_metadata")), &job))
				require.NotNil(t, job.Rename)
				assert.Equal(t, tc.mayOrganize, *job.Rename)
			})
		}
	}
}
