// file: internal/server/wire_feedback_routes.go
// guid: 64bf468c-0c27-4cd4-9405-17797d87bb80

package server

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/feedback"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/gin-gonic/gin"
)

// wireFeedbackRoutes registers the feedback form's routes and builds the
// sender startCacheWarmers runs. Everyone who can open the library can send;
// only the owner sees whether reports are waiting.
func (s *Server) wireFeedbackRoutes(protected *gin.RouterGroup) {
	store, ok := database.AsCapability[database.FeedbackStore](s.storeForWiring())
	if !ok {
		return
	}
	s.feedbackSender = feedback.NewSender(feedback.Config{
		Store: store,
		Target: func(ctx context.Context) (feedback.Target, error) {
			if s.feedbackTarget == nil {
				return feedback.Target{}, nil
			}
			return s.feedbackTarget(ctx)
		},
	})
	h := handlers.NewFeedbackHandler(store, s.feedbackSender, appVersion)
	protected.POST("/feedback", s.perm(auth.PermLibraryView), h.Send)
	protected.GET("/feedback/status", s.perm(auth.PermUsersManage), h.Status)
}
