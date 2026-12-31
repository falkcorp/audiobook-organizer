// file: internal/server/audio_sample.go
// guid: d4e5f6a7-b8c9-0d1e-2f3a-4b5c6d7e8f9a

package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audio"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/gin-gonic/gin"
)

// audioSampleTimeout bounds one clip's ffmpeg run. It was a bare 120 until
// 2026-12-30, which is 120 nanoseconds, so no clip ever played.
const audioSampleTimeout = 2 * time.Minute

// handleAudioSample streams a short MP3 clip from an audiobook file.
//
// GET /api/v1/audiobooks/:id/sample?start=0&duration=30
//
//   - start    — offset in seconds (default 0, clamped to [0, book duration])
//   - duration — clip length in seconds (default 30, capped at 60)
//
// Delegates to internal/audio.ExtractSample for the actual ffmpeg logic.
func (s *Server) handleAudioSample(c *gin.Context) {
	book, err := s.Ops().GetBookByID(c.Param("id"))
	if err != nil || book == nil {
		httputil.RespondWithNotFound(c, "book", "")
		return
	}
	if book.FilePath == "" {
		httputil.RespondWithError(c, http.StatusUnprocessableEntity, "book has no file path", "UNPROCESSABLE_ENTITY")
		return
	}

	rows, err := s.Ops().GetBookFiles(book.ID)
	if err != nil {
		httputil.InternalError(c, "failed to read the book's files", err)
		return
	}

	start := httputil.ParseQueryInt(c, "start", 0)
	dur := httputil.ParseQueryInt(c, "duration", audio.SampleDefault)

	req := &audio.SampleRequest{
		FilePath: metafetch.RecordedFile(book, rows),
		Start:    start,
		Duration: dur,
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), audioSampleTimeout)
	defer cancel()

	// The headers go out with the first audio, so a clip that cannot be made is
	// an error response rather than an empty 200.
	err = audio.ExtractSample(ctx, req, func(buf []byte) (int, error) {
		if !c.Writer.Written() {
			c.Header("Content-Type", "audio/mpeg")
			c.Header("Cache-Control", "no-store")
			c.Status(http.StatusOK)
		}
		n, err := c.Writer.Write(buf)
		c.Writer.Flush()
		return n, err
	})
	if err == nil {
		return
	}
	err = fmt.Errorf("audio sample extraction: %w", err)
	if c.Writer.Written() {
		_ = c.Error(err) // too late for an error response
		return
	}
	httputil.InternalError(c, "failed to extract the audio sample", err)
}
