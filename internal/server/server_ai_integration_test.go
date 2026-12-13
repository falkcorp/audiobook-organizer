// file: internal/server/server_ai_integration_test.go
// guid: 6d5c4b3a-2918-1706-f5e4-d3c2b1a09f8e

package server

import (
	"bytes"
	json "encoding/json/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall/aicalltest"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAIEndpoints_WithStubbedOpenAI drives the AI routes end to end over books'
// AI layer on a real core router whose one OpenAI-compatible instance points at
// a stub server (the kernel's Deps.AI after the F7-09 flip).
func TestAIEndpoints_WithStubbedOpenAI(t *testing.T) {
	// Stub OpenAI: the model list (the instance's health probe) and Chat
	// Completions.
	openAI := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o-mini","object":"model"}]}`))
			return
		}
		// Accept any path that ends with /chat/completions.
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		resp := map[string]any{
			"id":      "chatcmpl-test",
			"object":  "chat.completion",
			"created": 1,
			"model":   "gpt-4o-mini",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": `{"title":"The Hobbit","author":"J.R.R. Tolkien","series":"Middle Earth","series_number":1,"narrator":"Rob Inglis","publisher":"Random House","year":1937,"confidence":"high"}`,
					},
					"finish_reason": "stop",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, resp)
	}))
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	openAI.Listener = listener
	openAI.Start()
	t.Cleanup(openAI.Close)

	h := aicalltest.New(t, aicall.Options{}, aicalltest.TextEndpoint("stub", openAI.URL+"/v1", "gpt-4o-mini"))
	server, cleanup := setupTestServer(t, WithAI(AIServices{Layer: h.Layer, Router: h.Router, Registry: h.Registry}))
	defer cleanup()

	// 1) POST /ai/parse-filename should succeed.
	parseBody := bytes.NewBufferString(`{"filename":"The Hobbit - J.R.R. Tolkien"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai/parse-filename", parseBody)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	// Response is wrapped in {"data": ...}
	var parseResp struct {
		Data struct {
			Metadata map[string]any `json:"metadata"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &parseResp))

	// 2) POST /ai/test-connection probes the ai instances (a body api_key is
	// ignored, R12) and succeeds on the healthy stub.
	connBody := bytes.NewBufferString(`{"api_key":"test-key"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/ai/test-connection", connBody)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	// Response is wrapped in {"data": ...}
	var connResp struct {
		Data struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &connResp))
	require.True(t, connResp.Data.Success)

	// 3) POST /audiobooks/:id/parse-with-ai should update a book.
	filePath := filepath.Join(t.TempDir(), "The Hobbit - J.R.R. Tolkien.m4b")
	require.NoError(t, os.WriteFile(filePath, []byte("audio"), 0o644))
	book, err := database.GetGlobalStore().CreateBook(&database.Book{Title: "Old", FilePath: filePath, Format: "m4b"})
	require.NoError(t, err)

	req = httptest.NewRequest(http.MethodPost, "/api/v1/audiobooks/"+book.ID+"/parse-with-ai", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	// Response is wrapped in {"data": ...}
	var parseABResp struct {
		Data struct {
			Message    string         `json:"message"`
			Book       map[string]any `json:"book"`
			Confidence string         `json:"confidence"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &parseABResp))

	updated, err := database.GetGlobalStore().GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, "The Hobbit", updated.Title)
	require.NotNil(t, updated.AuthorID)
}
