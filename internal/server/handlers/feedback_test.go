// file: internal/server/handlers/feedback_test.go
// guid: 8e548a2c-91b3-4e84-a456-022f13ac2152

package handlers_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/feedback"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

type fakeFeedbackSender struct{ wakes int }

func (f *fakeFeedbackSender) Wake() { f.wakes++ }
func (f *fakeFeedbackSender) Status() (feedback.Status, error) {
	return feedback.Status{Waiting: 2, LastError: "GitHub answered 401"}, nil
}

func TestFeedback_StoredBeforeItAnswers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	sender := &fakeFeedbackSender{}
	h := handlers.NewFeedbackHandler(store, sender, "v9")
	r := gin.New()
	r.POST("/feedback", h.Send)
	r.GET("/feedback/status", h.Status)

	body := map[string]any{"client_id": "d1", "kind": "problem", "message": "it broke", "page": "/books/library"}
	for range 2 {
		code, _ := doJSON(t, r, http.MethodPost, "/feedback", body)
		require.Equal(t, http.StatusCreated, code)
	}
	all, err := store.ListFeedback()
	require.NoError(t, err)
	require.Len(t, all, 1, "a repeated send is one report")
	assert.Equal(t, "it broke", all[0].Message)
	assert.Equal(t, "v9", all[0].AppVersion)
	assert.Equal(t, 2, sender.wakes)

	code, _ := doJSON(t, r, http.MethodPost, "/feedback", map[string]any{"client_id": "d1", "kind": "problem", "message": " "})
	assert.Equal(t, http.StatusBadRequest, code)

	for i := 1; i < feedback.MaxPerHour; i++ {
		body["message"] = fmt.Sprint("again ", i)
		code, _ = doJSON(t, r, http.MethodPost, "/feedback", body)
		require.Equal(t, http.StatusCreated, code)
	}
	body["message"] = "one too many"
	code, _ = doJSON(t, r, http.MethodPost, "/feedback", body)
	assert.Equal(t, http.StatusTooManyRequests, code)

	code, out := doJSON(t, r, http.MethodGet, "/feedback/status", nil)
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, 2, out["waiting"])
}
