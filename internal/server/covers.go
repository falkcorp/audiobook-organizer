// file: internal/server/covers.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890
//
// HTTP handlers for cover proxy and local cover serving.
// Business logic extracted to internal/covers.

package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/covers"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/mediacore/library"
	"github.com/gin-gonic/gin"
)

// handleCoverProxy proxies and caches cover images from external URLs.
// GET /api/v1/covers/proxy?url=https://covers.openlibrary.org/...
func (s *Server) handleCoverProxy(c *gin.Context) {
	coverURL := c.Query("url")
	if coverURL == "" {
		httputil.RespondWithBadRequest(c, "url parameter required")
		return
	}

	// Only allow known cover sources
	if !covers.IsAllowedCoverSource(coverURL) {
		httputil.RespondWithBadRequest(c, "URL not from an allowed cover source")
		return
	}

	cacheDirSP, err := library.Join(libroot.Dir(), ".covers")
	if err != nil {
		httputil.RespondWithInternalError(c, "invalid cache directory")
		return
	}
	cacheDir := cacheDirSP.String()
	cachePath, errMsg, refusal := covers.FetchAndCacheCover(coverURL, cacheDir)
	if refusal != nil {
		logCoverSourceRefusal(c.Request.Context(), *refusal)
	}

	if errMsg != "" {
		statusCode := http.StatusInternalServerError
		code := "INTERNAL_ERROR"
		if strings.Contains(errMsg, "source returned") {
			statusCode = http.StatusBadGateway
			code = "UPSTREAM_ERROR"
		} else if strings.Contains(errMsg, "fetch") {
			statusCode = http.StatusBadGateway
			code = "BAD_GATEWAY"
		}
		httputil.RespondWithError(c, statusCode, errMsg, code)
		return
	}

	c.File(cachePath)
}

// logCoverSourceRefusal records a cover host that did not return the image. A
// 404 or 410 is a dead link and logs at info; any other status is a failing or
// refusing host and logs at warn.
func logCoverSourceRefusal(ctx context.Context, r covers.SourceRefusal) {
	log := logger.WarnCtx
	if r.Status == http.StatusNotFound || r.Status == http.StatusGone {
		log = logger.InfoCtx
	}
	log(ctx, "cover proxy: the source did not return the image",
		"host", logger.SanitizeLogValue(r.Host), "status", r.Status)
}

// handleLocalCover serves locally extracted cover art files.
// GET /api/v1/covers/local/:filename
func (s *Server) handleLocalCover(c *gin.Context) {
	filename := c.Param("filename")

	// Prevent path traversal
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") || strings.Contains(filename, "..") {
		httputil.RespondWithBadRequest(c, "invalid filename")
		return
	}

	// Validate cover path with safepath
	coverSP, err := library.Join(libroot.Dir(), "covers", filename)
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid filename")
		return
	}
	coverPath := coverSP.String()

	coverPath, err = covers.FindCoverFile(filepath.Base(coverPath), libroot.Dir())
	if err != nil {
		if os.IsNotExist(err) {
			httputil.RespondWithNotFound(c, "cover", "")
			return
		}
		httputil.RespondWithInternalError(c, "failed to find cover")
		return
	}

	c.File(coverPath)
}
