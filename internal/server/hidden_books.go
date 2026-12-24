// file: internal/server/hidden_books.go
// guid: 06034063-0ec0-43bd-b0e1-2396687a3aeb

package server

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

// hiddenBookNames names the books ctx's caller may not see, for the reads that
// describe books in text or in a payload of no fixed shape.
func (s *Server) hiddenBookNames(ctx context.Context) (*audiobooks.HiddenNames, error) {
	return audiobooks.HiddenNamesFrom(ctx, s.storeForWiring())
}

// namesHiddenFrom is hiddenBookNames for c's caller. When it cannot be read it
// answers 500 and reports false: the owner's view is never served instead.
func (s *Server) namesHiddenFrom(c *gin.Context) (*audiobooks.HiddenNames, bool) {
	n, err := s.hiddenBookNames(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return nil, false
	}
	return n, true
}

// booksHiddenFrom is the ids of the books c's caller may not see, nil for the
// owner. On false the 500 is written.
func (s *Server) booksHiddenFrom(c *gin.Context) (audiobooks.HiddenSet, bool) {
	hidden, err := audiobooks.HiddenFrom(c.Request.Context(), s.storeForWiring())
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return nil, false
	}
	return hidden, true
}

// audienceChanged drops every cached answer to who may see which book, on the
// web API and on the Audiobookshelf surface.
func (s *Server) audienceChanged() {
	audiobooks.ForgetHidden()
	audience.ForgetShares()
	if s.absHandler != nil {
		s.absHandler.AudienceChanged()
	}
}
