// file: internal/server/server_more_test.go
// guid: 18a6b0a3-7e78-4e0f-8b8e-0e4c1dbde6de

//go:build !windows

package server

import (
	"bytes"
	json "encoding/json/v2"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func copyFixtureToDir(t *testing.T, name, dir string) string {
	t.Helper()

	fixturePath := filepath.Join("..", "..", "testdata", "fixtures", name)
	if _, err := os.Stat(fixturePath); err != nil {
		t.Skipf("fixture missing: %v", err)
	}

	dstPath := filepath.Join(dir, name)
	src, err := os.Open(fixturePath)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer src.Close()

	dst, err := os.Create(dstPath)
	if err != nil {
		t.Fatalf("create fixture copy: %v", err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}

	return dstPath
}

func waitForOperationStatus(t *testing.T, id string, timeout time.Duration) *database.Operation {
	t.Helper()
	if id == "" {
		t.Fatal("waitForOperationStatus: empty op id (handler likely returned the v2 envelope this helper used to ignore)")
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// v2 path first — ops enqueued via opRegistry.EnqueueOp land in
		// operation_v2 (and never in the legacy ops table). Fall back
		// to the legacy ops table for endpoints that still use v1 storage.
		if row, err := database.GetGlobalStore().GetOperationV2(id); err == nil && row != nil {
			switch row.Status {
			case "completed", "failed", "canceled":
				return &database.Operation{ID: row.ID, Status: row.Status}
			}
		}
		if op, err := database.GetGlobalStore().GetOperationByID(id); err == nil && op != nil {
			switch op.Status {
			case "completed", "failed", "canceled":
				return op
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("timeout waiting for operation %s", id)
	return nil
}

func waitForQueueIdle(t *testing.T, _ *Server, _ time.Duration) {
	t.Helper()
	// v2 registry manages its own worker pool; this helper is a no-op now
	// that the v1 OperationQueue has been removed.
}

func TestUpdateConfigEndpoint(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	put := func(set map[string]any) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]any{"set": set})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/config", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.router.ServeHTTP(w, req)
		return w
	}

	// An anonymous caller holds no admin role, so the path keys (root_dir,
	// playlist_dir) are refused and, the request being all or nothing, so is
	// everything beside them. There is no auth-off exemption any more.
	w := put(map[string]any{"root_dir": "/tmp/library", "playlist_dir": "/tmp/playlists", "log_level": "debug"})
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.NotEqual(t, "debug", config.Snapshot().LogLevel)

	w = put(map[string]any{
		"openai_api_key":    "secret-key",
		"enable_ai_parsing": true,
		"concurrent_scans":  2,
		"log_level":         "debug",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "secret-key", "a secret is never echoed")
	assert.Equal(t, "secret-key", config.Snapshot().OpenAIAPIKey)

	// database_type is not a key any more: nothing reads it (was a refusal).
	w = put(map[string]any{"database_type": "pebble"})
	require.Equal(t, http.StatusBadRequest, w.Code)
}

// TestUpdateConfig_FirstRunWithNoUsers pins what a fresh install gets from
// PUT /api/v1/config before any account exists (the first-run wizard's state):
// no user and setup not complete is the first-run window, and the route hands the
// Facade an Actor that holds config.FirstRunPerm (and no admin role) exactly
// then. That is all this test pins, over the route tests' stub. What the
// Facade does with it is decided by the real Engine over core's store, and
// asserted there: appconfig's TestFirstRun_* (who may write which key) and
// internal/books' TestFirstRun_*OverTheRealCoreStore (the wizard's save commits;
// anything else is refused; the window shuts at setup_complete).
func TestUpdateConfig_FirstRunWithNoUsers(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	stub, ok := config.Current().(*serverConfigFacade)
	require.True(t, ok, "the fixture installs the stub")

	put := func() config.Actor {
		body, err := json.Marshal(map[string]any{"set": map[string]any{"scan_on_startup": true}})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/config", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		stub.mu.Lock()
		defer stub.mu.Unlock()
		require.NotEmpty(t, stub.actors)
		return stub.actors[len(stub.actors)-1]
	}
	users, err := database.GetGlobalStore().ListUsers()
	require.NoError(t, err)
	require.Empty(t, users, "the fixture must be a fresh install")

	c := config.Snapshot()
	c.SetupComplete = false
	config.Project(c)
	a := put()
	require.NotNil(t, a.Can)
	assert.True(t, a.Can(config.FirstRunPerm), "no user and setup not complete: the window is open")
	assert.False(t, a.Can("core:admin"), "the window is not the admin role")
	assert.False(t, a.Interactive)

	c.SetupComplete = true
	config.Project(c)
	assert.False(t, put().Can(config.FirstRunPerm), "setup_complete shuts the window")

	c.SetupComplete = false
	config.Project(c)
	require.True(t, server.configFirstRun())
	_, err = database.GetGlobalStore().CreateUser("bruce", "bruce@wayne.example", "bcrypt", "hash", []string{"admin"}, "active")
	require.NoError(t, err)
	assert.False(t, server.configFirstRun(), "a user exists: the window is shut")
}

func TestImportMetadataEndpoint(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/metadata/import", strings.NewReader("{"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)

	badPayload := `{"data":{"books":"invalid"}}`
	req = httptest.NewRequest(http.MethodPost, "/api/v1/metadata/import", strings.NewReader(badPayload))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusPartialContent, w.Code)

	goodPayload := map[string]any{
		"data": map[string]any{
			"books": []map[string]any{
				{
					"title":     "Imported Book",
					"file_path": "/tmp/imported.m4b",
					"duration":  123,
				},
			},
		},
	}
	body, err := json.Marshal(goodPayload)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/metadata/import", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestSearchAndFetchMetadata(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	mux := http.NewServeMux()
	mux.HandleFunc("/search.json", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"numFound": 1,
			"start":    0,
			"docs": []map[string]any{
				{
					"title":              "Test Book",
					"author_name":        []string{"Test Author"},
					"first_publish_year": 2020,
					"isbn":               []string{"1234567890"},
					"publisher":          []string{"Test Publisher"},
					"language":           []string{"eng"},
				},
			},
		}
		_ = json.MarshalWrite(w, resp)
	})
	openLibrary := httptest.NewServer(mux)
	defer openLibrary.Close()
	// Open Library answers the search; the fetch-metadata below applies the
	// Audible match, since an Open Library one is review-only and never
	// applied by the auto-fetch (owner decision 2026-10-06).
	audible := testutil.MockAudibleServer(t, audibleAnswersTitle(testutil.AudibleTestProduct{
		ASIN: "B0TESTSRF1", Title: "Test Book", Authors: []string{"Test Author"},
		Publisher: "Test Publisher", Language: "eng", ReleaseDate: "2020-01-01",
	}, "Test Book"))
	origSources := metadata.Sources()
	config.SetForTest(func(c *config.Config) {
		metadata.SetSourcesForTest([]config.MetadataSource{
			{ID: "openlibrary", Name: "Open Library", Enabled: true, Priority: 1, BaseURL: openLibrary.URL},
			{ID: "audible", Name: "Audible", Enabled: true, Priority: 2, BaseURL: audible.URL},
		})
	})
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { metadata.SetSourcesForTest(origSources) }) })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/metadata/search", nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/metadata/search?title=Test", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	book, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Test Book",
		FilePath: "/tmp/test-book.m4b",
	})
	require.NoError(t, err)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/audiobooks/"+book.ID+"/fetch-metadata", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestImportFileEndpoint(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	tempDir := t.TempDir()
	filePath := copyFixtureToDir(t, "test_sample.m4b", tempDir)
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".m4b"} })
	// Allow the temp dir through the import path allow-list gate by registering
	// it on the store (parallel-safe; avoids global config mutation).
	if _, err := database.GetGlobalStore().CreateImportPath(tempDir, "test-allow"); err != nil {
		t.Fatalf("allow import path: %v", err)
	}

	payload := map[string]any{
		"file_path": filePath,
		"organize":  true,
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/import/file", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	if opID, ok := resp["operation_id"].(string); ok && opID != "" {
		waitForOperationStatus(t, opID, 5*time.Second)
	}
}

func TestAddImportPathAutoScan(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	importDir := t.TempDir()
	copyFixtureToDir(t, "test_sample.m4b", importDir)
	config.SetForTest(func(c *config.Config) {
		c.SupportedExtensions = []string{".m4b"}
		c.ConcurrentScans = 1
	})

	payload := map[string]any{
		"path":    importDir,
		"name":    "Test Import",
		"enabled": true,
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/import-paths", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)

	var resp struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	if opID, ok := resp.Data["scan_operation_id"].(string); ok && opID != "" {
		waitForOperationStatus(t, opID, 10*time.Second)
	}

	disabledPayload := map[string]any{
		"path":    filepath.Join(importDir, "secondary"),
		"name":    "Disabled Import",
		"enabled": false,
	}
	body, err = json.Marshal(disabledPayload)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/import-paths", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)
}

func TestAddImportPathFallbackScan(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	importDir := t.TempDir()
	copyFixtureToDir(t, "test_sample.m4b", importDir)
	config.SetForTest(func(c *config.Config) {
		c.SupportedExtensions = []string{".m4b"}
		c.AutoOrganize = true
		libroot.SetDirForTest("")
	})

	payload := map[string]any{
		"path":    importDir,
		"name":    "Fallback Import",
		"enabled": true,
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/import-paths", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)
}

// TestServerStartGracefulShutdown tests Server.Start's graceful shutdown behavior.
// WARNING: This test sends SIGTERM to the entire test binary process (not a subprocess).
// Do not add t.Parallel() to this test OR to any other test in package server.
// See the warning comment on the syscall.Kill call below for the full rationale.
//
// DO NOT WRAP THIS TEST IN A testing/synctest BUBBLE. The 6s sleep and the 60s
// budget below look like the ideal synctest target -- they are not, and the
// failure mode is a HANG, not a compile error. Two independent mechanisms were
// measured against go1.26.0 on 2026-08-30, each fatal on its own:
//
//  1. A BUBBLE CANNOT SUBSCRIBE TO A SIGNAL AT ALL. Start (server_lifecycle.go:457)
//     does `quit := make(chan os.Signal, 1); signal.Notify(quit, ...)`. That
//     channel is created inside the bubble, but os/signal's delivery goroutine
//     lives outside it, and synctest's documented isolation rule is that
//     "operating on a bubbled channel, timer, or ticker from outside the bubble
//     panics". This is a design property, not a toolchain quirk -- it was
//     measured fatal on BOTH toolchains, with go1.27 naming the cause outright:
//     go1.26.0: panic: deadlock: all goroutines in bubble are blocked
//     (raised at the signal.Notify call, before any SIGTERM is sent)
//     go1.27.0: fatal error: select on synctest channel from outside bubble
//     A bubble does not sandbox a process-wide signal; it cannot even
//     subscribe to one.
//
//  2. A REAL LISTENER FREEZES THE FAKE CLOCK. Start reaches
//     httpServer.ListenAndServe (server_lifecycle.go:1106), leaving an accept
//     goroutine parked in netpoll. Per testing/synctest's own rules, "blocking on
//     I/O, such as reading from a network socket" is NOT durably blocking, so the
//     bubble never becomes idle, fake time never advances, and time.Sleep never
//     returns. Measured stack: `goroutine [sleep (durable), synctest bubble 1]`
//     alongside `goroutine [IO wait, synctest bubble 1]`, test killed by timeout.
//
// Converting only the shutdown-path waits does not help either: those waits are
// exactly what mechanism 2 freezes. Leave this test on the real clock.
//
// The t.Parallel() prohibition is therefore UNCHANGED by synctest -- see (1),
// a bubble cannot contain a process-wide signal. Lifting it needs a different
// mechanism (re-exec the test binary as a subprocess behind an env guard so the
// SIGTERM is contained, or drive the shutdown path directly instead of through a
// real signal), which is filed as follow-up work, not done here.
func TestServerStartGracefulShutdown(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	config.SetForTest(func(c *config.Config) {
		c.PurgeSoftDeletedAfterDays = 1
		c.PurgeSoftDeletedDeleteFiles = false
	})

	_, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Heartbeat Book",
		FilePath: "/tmp/heartbeat.m4b",
	})
	require.NoError(t, err)
	_, err = database.GetGlobalStore().CreateImportPath(t.TempDir(), "Heartbeat Import")
	require.NoError(t, err)

	done := make(chan error, 1)
	cfg := ServerConfig{
		Host:         "127.0.0.1",
		Port:         "0",
		ReadTimeout:  1 * time.Second,
		WriteTimeout: 1 * time.Second,
		IdleTimeout:  1 * time.Second,
	}
	go func() {
		done <- server.Start(cfg)
	}()

	// Wait for Start to reach its signal wait instead of sleeping a fixed 6s
	// (TASK-205): the channel closes only after every subsystem is up, so the
	// SIGTERM below always exercises a fully-started server, and a Start that
	// fails early is reported instead of being raced.
	select {
	case <-server.shutdownArmed:
	case err := <-done:
		t.Fatalf("server Start returned before arming shutdown: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("timeout waiting for the server to arm its signal handler")
	}
	// WARNING: This sends SIGTERM to the ENTIRE test binary process, not a subprocess.
	// If ANY test in package server (this file or any sibling _test.go) is ever marked
	// with t.Parallel(), it will receive this process-wide SIGTERM mid-run as an
	// unexpected event. Its outcome will then depend on what it happens to be doing
	// when the signal lands, making the test suite non-deterministic and fragile.
	// Do not add t.Parallel() to any test in the server package while this test exists.
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)

	// The budget must exceed the shutdown path's OWN designed waits, or the test
	// fails on a contended runner while the server is behaving correctly.
	//
	// It did: this was 5s, and the ops-registry step alone is granted 10s
	// (server_lifecycle.go:580), with a hardcoded 2s goroutine drain inside it
	// (operations/registry/registry.go:1042) that the CI log showed firing TWICE
	// — 4s of deliberate waiting inside a 5s allowance, before the HTTP shutdown,
	// the bgCtx drain and four store closes. Observed failing in CI on PR #2334
	// (job 94188839037) with "Server exited" already logged: the server had shut
	// down, the test just wasn't waiting long enough to see it.
	//
	// 60s is not a magic number to make red go green — a genuinely hung shutdown
	// still fails here, and would still fail at 5s. It only removes the case where
	// a correct shutdown loses a race with the assertion.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server Start returned error: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("timeout waiting for server shutdown")
	}
}

func TestWorkEndpointErrors(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/works", strings.NewReader(`{"title":""}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)

	req = httptest.NewRequest(http.MethodPut, "/api/v1/works/missing", strings.NewReader(`{"title":""}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/works/missing", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNotFound, w.Code)

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/works/missing", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusNotFound, w.Code)
}

// TestRetiredLegacyOperationRoutesAreGone asserts that the legacy operation
// routes stay retired.
//
// This replaces TestGetOperationLogsEndpoint, which asserted 200 from
// GET /operations/:id/logs. That route was retired in the same change that
// removed GET /operations and /operations/:id/status — see the RETIRED note in
// wire_operations_routes.go — and the test was left behind asserting a route
// that no longer existed. It had been failing on main ever since, unnoticed,
// because the full Go suite is not a blocking check.
//
// Asserting the absence is what stops that from recurring in the other
// direction: re-adding one of these paths now fails here instead of quietly
// resurrecting a reader of the legacy `operations` table, which never
// transitions rows out of `pending`.
func TestRetiredLegacyOperationRoutesAreGone(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	retired := []struct {
		method, path, replacedBy string
	}{
		{http.MethodGet, "/api/v1/operations", "GET /operations/timeline"},
		{http.MethodGet, "/api/v1/operations/op-1/status", "GET /operations/v2/:id"},
		{http.MethodGet, "/api/v1/operations/op-1/logs?tail=1", "GET /operations/v2/:id?limit="},
		{http.MethodDelete, "/api/v1/operations/op-1", "DELETE /operations/v2/:id"},
		// Deleted from the dead v1 keyspace by status and answered 200 with the
		// count (SV-01); the v2 delete is per-row.
		{http.MethodDelete, "/api/v1/operations/history?status=completed", "DELETE /operations/v2/:id/record"},
	}

	for _, rt := range retired {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			req := httptest.NewRequest(rt.method, rt.path, nil)
			w := httptest.NewRecorder()
			server.router.ServeHTTP(w, req)
			require.Equal(t, http.StatusNotFound, w.Code,
				"%s %s is retired; use %s", rt.method, rt.path, rt.replacedBy)
		})
	}
}

func TestGetAudiobookAndDashboard(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	tempDir := t.TempDir()
	filePath := copyFixtureToDir(t, "test_sample.m4b", tempDir)

	author, err := database.GetGlobalStore().CreateAuthor("Author Name")
	require.NoError(t, err)
	series, err := database.GetGlobalStore().CreateSeries("Series Name", &author.ID)
	require.NoError(t, err)

	size := int64(50 * 1024 * 1024)
	book, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Dashboard Book",
		FilePath: filePath,
		FileSize: &size,
		AuthorID: &author.ID,
		SeriesID: &series.ID,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/audiobooks/"+book.ID, nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	size2 := int64(600 * 1024 * 1024)
	_, err = database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Dashboard Book 2",
		FilePath: filepath.Join(tempDir, "book2.mp3"),
		FileSize: &size2,
	})
	require.NoError(t, err)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/dashboard", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestExportMetadataEndpoint(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	_, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Exported Book",
		FilePath: "/tmp/export.m4b",
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/metadata/export", nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestParseAudiobookWithAIEndpoint(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	config.SetForTest(func(c *config.Config) {
		c.EnableAIParsing = false
		c.OpenAIAPIKey = ""
	})

	book, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "AI Book",
		FilePath: "/tmp/ai.m4b",
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/audiobooks/"+book.ID+"/parse-with-ai", nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestParseAudiobookAIPayloadSplitsAuthors(t *testing.T) {
	// Verify that the payload shape built by parseAudiobookWithAI (author_name with "&")
	// is properly split into multiple book_authors by the update service.
	server, cleanup := setupTestServer(t)
	defer cleanup()

	book, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Multi Author Book",
		FilePath: "/tmp/multi.m4b",
	})
	require.NoError(t, err)

	// This is the same payload shape that parseAudiobookWithAI now builds
	payload := map[string]any{
		"title":       "Parsed Title",
		"author_name": "Author A & Author B",
		"narrator":    "Narrator X & Narrator Y",
		"series_name": "Test Series",
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/audiobooks/"+book.ID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// Verify book_authors junction table has 2 entries
	bookAuthors, err := database.GetGlobalStore().GetBookAuthors(book.ID)
	require.NoError(t, err)
	require.Len(t, bookAuthors, 2, "expected 2 book_authors after splitting on &")

	// Verify first author
	author1, err := database.GetGlobalStore().GetAuthorByID(bookAuthors[0].AuthorID)
	require.NoError(t, err)
	require.Equal(t, "Author A", author1.Name)
	require.Equal(t, "author", bookAuthors[0].Role)

	// Verify second author
	author2, err := database.GetGlobalStore().GetAuthorByID(bookAuthors[1].AuthorID)
	require.NoError(t, err)
	require.Equal(t, "Author B", author2.Name)
	require.Equal(t, "co-author", bookAuthors[1].Role)

	// Verify book_narrators junction table has 2 entries
	bookNarrators, err := database.GetGlobalStore().GetBookNarrators(book.ID)
	require.NoError(t, err)
	require.Len(t, bookNarrators, 2, "expected 2 book_narrators after splitting on &")

	narr1, err := database.GetGlobalStore().GetNarratorByID(bookNarrators[0].NarratorID)
	require.NoError(t, err)
	require.Equal(t, "Narrator X", narr1.Name)

	narr2, err := database.GetGlobalStore().GetNarratorByID(bookNarrators[1].NarratorID)
	require.NoError(t, err)
	require.Equal(t, "Narrator Y", narr2.Name)
}

func TestUpdateDeleteBatchAudiobook(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "book.m4b")
	require.NoError(t, os.WriteFile(filePath, []byte("audio"), 0o644))
	hash := "hash-1"
	book, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Old Title",
		FilePath: filePath,
		FileHash: &hash,
	})
	require.NoError(t, err)

	updatePayload := map[string]any{
		"title":                  "New Title",
		"author_name":            "Author Name",
		"series_name":            "Series Name",
		"narrator":               "Narrator Name",
		"publisher":              "Publisher",
		"language":               "en",
		"audiobook_release_year": 2020,
		"isbn13":                 "1234567890123",
	}
	body, err := json.Marshal(updatePayload)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/audiobooks/"+book.ID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	batchPayload := map[string]any{
		"ids": []string{book.ID},
		"updates": map[string]any{
			"title":           "Batch Title",
			"series_sequence": 1,
		},
	}
	body, err = json.Marshal(batchPayload)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/audiobooks/batch", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/audiobooks/"+book.ID+"?soft_delete=true&block_hash=true", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	filePath2 := filepath.Join(tempDir, "book2.m4b")
	require.NoError(t, os.WriteFile(filePath2, []byte("audio"), 0o644))
	hash2 := "hash-2"
	book2, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Hard Delete",
		FilePath: filePath2,
		FileHash: &hash2,
	})
	require.NoError(t, err)

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/audiobooks/"+book2.ID+"?block_hash=true", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestStartScanOperation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	rootDir := t.TempDir()
	importDir := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetDirForTest(rootDir)
		c.SupportedExtensions = []string{".m4b"}
		c.ConcurrentScans = 1
		c.AutoOrganize = false
	})

	copyFixtureToDir(t, "test_sample.m4b", rootDir)
	copyFixtureToDir(t, "test_sample.m4b", importDir)

	_, err := database.GetGlobalStore().CreateImportPath(importDir, "Import")
	require.NoError(t, err)

	body, err := json.Marshal(map[string]any{
		"def_id": "library.scan",
		"params": map[string]any{"force_update": true},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/operations/v2", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusAccepted, w.Code)

	// startScan returns {"op_id": "...", "id": "..."} (no `data` envelope).
	// Read the flat field; the old `Data database.Operation` shape was a
	// vestige of an earlier handler version and produced an empty ID,
	// which is why this test was on the SERVER-THIN-8 baseline list.
	var resp struct {
		OpID string `json:"op_id"`
		ID   string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	opID := resp.OpID
	if opID == "" {
		opID = resp.ID
	}
	waitForOperationStatus(t, opID, 10*time.Second)
}

func TestStartOrganizeOperation(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	rootDir := t.TempDir()
	sourceDir := t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetDirForTest(rootDir)
		c.OrganizationStrategy = "copy"
		c.FolderNamingPattern = "{title}"
		c.FileNamingPattern = "{title}"
		c.SupportedExtensions = []string{".m4b"}
		c.ConcurrentScans = 1
	})

	filePath := copyFixtureToDir(t, "test_sample.m4b", sourceDir)
	_, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:    "Organize Me",
		FilePath: filePath,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/operations/v2",
		strings.NewReader(`{"def_id":"library.organize","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusAccepted, w.Code)

	var resp struct {
		OpID string `json:"op_id"`
		ID   string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	opID := resp.OpID
	if opID == "" {
		opID = resp.ID
	}
	waitForOperationStatus(t, opID, 10*time.Second)
	waitForQueueIdle(t, server, 10*time.Second)
}

func TestListActiveOperations(t *testing.T) {
	// UOS-14: /operations/active is removed (410 Gone); use /operations/timeline.
	server, cleanup := setupTestServer(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/operations/active", nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusGone, w.Code)
}

func TestRunAutoPurgeSoftDeleted(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	config.SetForTest(func(c *config.Config) {
		c.PurgeSoftDeletedAfterDays = 1
		c.PurgeSoftDeletedDeleteFiles = true
	})

	// The purge deletes only inside the library root (purgePathInsideRoot,
	// 2026-10-06), so the file lives under RootDir.
	filePath := filepath.Join(libroot.Dir(), "old.m4b")
	require.NoError(t, os.WriteFile(filePath, []byte("audio"), 0o644))
	marked := true
	deletedAt := time.Now().AddDate(0, 0, -2)
	book, err := database.GetGlobalStore().CreateBook(&database.Book{
		Title:               "Old Book",
		FilePath:            filePath,
		MarkedForDeletion:   &marked,
		MarkedForDeletionAt: &deletedAt,
	})
	require.NoError(t, err)

	server.runAutoPurgeSoftDeleted(t.Context(), "")

	if got, err := database.GetGlobalStore().GetBookByID(book.ID); err == nil && got != nil {
		t.Fatal("expected book to be purged")
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("expected file to be removed, got %v", err)
	}
}
