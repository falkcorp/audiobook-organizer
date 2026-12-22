// file: internal/server/handlers/feedback.go
// guid: 5cb74e6a-5ebb-46f1-91df-1a342970e87e

package handlers

import (
	"net/http"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/feedback"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// FeedbackSender is what FeedbackHandler needs of feedback.Sender.
type FeedbackSender interface {
	Wake()
	Status() (feedback.Status, error)
}

// FeedbackHandler serves the feedback form.
type FeedbackHandler struct {
	store   database.FeedbackStore
	sender  FeedbackSender
	version string
}

// NewFeedbackHandler returns the handler over store and sender; version is the
// app version a report names.
func NewFeedbackHandler(store database.FeedbackStore, sender FeedbackSender, version string) *FeedbackHandler {
	return &FeedbackHandler{store: store, sender: sender, version: version}
}

// SendFeedbackRequest is the body of POST /api/v1/feedback.
type SendFeedbackRequest struct {
	// ClientID names the draft, so a repeated send is stored once.
	ClientID string `json:"client_id"`
	Kind     string `json:"kind"`
	Message  string `json:"message"`
	// Page is the app page the form was opened on (path and query).
	Page string `json:"page"`
}

// Send handles POST /api/v1/feedback. It answers once the report is stored on
// this server; filing it with GitHub happens after, and a failure there is the
// owner's to see (Status), not the person's to retry.
func (h *FeedbackHandler) Send(c *gin.Context) {
	var req SendFeedbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}
	in := feedback.Input{
		ClientID: req.ClientID, Kind: req.Kind, Message: req.Message, Page: req.Page,
		Username: "(not signed in)", UserAgent: c.Request.UserAgent(), AppVersion: h.version,
	}
	if u, ok := servermiddleware.CurrentUser(c); ok && u != nil {
		in.UserID, in.Username = u.ID, u.Username
	}
	now := time.Now()
	rec, err := feedback.NewReport(in, now)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	// A row that does not decode must not stop a new report.
	all, _ := h.store.ListFeedback()
	recent := 0
	for _, r := range all {
		if r.UserID == rec.UserID && r.ID != rec.ID && now.Sub(r.CreatedAt) < time.Hour {
			recent++
		}
	}
	if recent >= feedback.MaxPerHour {
		httputil.RespondWithError(c, http.StatusTooManyRequests, "you have sent a lot of feedback in the last hour; try again later", "FEEDBACK_LIMIT")
		return
	}
	if _, err := h.store.CreateFeedback(rec); err != nil {
		httputil.RespondWithInternalError(c, "could not save your feedback")
		return
	}
	h.sender.Wake()
	httputil.RespondWithCreated(c, gin.H{"id": rec.ID})
}

// Status handles GET /api/v1/feedback/status (the owner): how many reports
// wait on the server and why. It never carries the token or a report's text.
func (h *FeedbackHandler) Status(c *gin.Context) {
	st, err := h.sender.Status()
	if err != nil {
		httputil.RespondWithInternalError(c, "could not read the stored feedback")
		return
	}
	httputil.RespondWithOK(c, st)
}
