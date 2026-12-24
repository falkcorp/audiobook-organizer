// file: internal/server/operation_text_redact.go
// guid: 7c2d9e41-0b86-4a35-9f13-e8a5b6d1c704

package server

import (
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// opTextFor returns op as the caller may read it: a copy whose Message and
// ErrorMessage are replaced by activity.WithheldUserText when they name another
// user and the caller does not hold users.manage (opaccess.Reader.UserText).
// Text that names a hidden book is blank, and the result says nothing of one
// (hidden, nil for the owner).
// It is for the handlers that serve a stored operation in the v1 shape
// (reconcile, the candidate-fetch results): the row's free text can name a
// user, and these routes serve it to every caller who may read the run. A copy,
// because op may be shared with the store's own value. nil stays nil.
func (s *Server) opTextFor(c *gin.Context, op *database.Operation, hidden *audiobooks.HiddenNames) *database.Operation {
	if op == nil {
		return nil
	}
	userText := s.repairsOpAccess().For(c).UserText
	cp := *op
	cp.Message = userText(op.Message)
	if hidden.Mentions(op.Message) {
		cp.Message = ""
	}
	if op.ErrorMessage != nil {
		msg := userText(*op.ErrorMessage)
		if hidden.Mentions(*op.ErrorMessage) {
			msg = ""
		}
		cp.ErrorMessage = &msg
	}
	if op.ResultData != nil {
		cp.ResultData = new(string(hidden.RedactJSON([]byte(*op.ResultData))))
	}
	return &cp
}
