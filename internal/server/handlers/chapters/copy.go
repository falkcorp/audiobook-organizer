// file: internal/server/handlers/chapters/copy.go
// guid: b98af30f-ec57-4b91-a521-e2c2efeaf15d

package chaptershandler

import (
	"context"
	"net/http"
	"os"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptercopy"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/gin-gonic/gin"
)

// CopyStore is what the copy route reads and writes: the two books' file rows
// and the target's chapter set. Its only write is the chapters keyspace.
type CopyStore interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// ChapterSets reads and writes one book's chapter set: a capability of the
// Pebble store, resolved from the CopyStore value.
type ChapterSets interface {
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
	SaveChaptersForBook(bookID string, chapters []database.Chapter) error
}

// retiredFiles reads a book's rows including retired ones: a source a merge
// folded away keeps only retired rows. A capability of the Pebble store.
type retiredFiles interface {
	GetBookFilesIncludingRetired(bookID string) ([]database.BookFile, error)
}

// CopyHandler serves POST /api/v1/audiobooks/:id/chapters/copy-from.
type CopyHandler struct {
	store   CopyStore
	sets    ChapterSets // nil when the store has no chapter keyspace: CopyFrom answers 503
	tools   chaptercopy.Tools
	compare func(ctx context.Context, t chaptercopy.Tools, target, source string) (chaptercopy.Verdict, error)
}

// NewCopy builds the copy route over store, with ffprobe and ffmpeg from PATH.
func NewCopy(store CopyStore) *CopyHandler {
	h := &CopyHandler{store: store, compare: chaptercopy.Compare}
	if store != nil {
		h.sets, _ = database.AsCapability[ChapterSets](store)
	}
	return h
}

type copyRequest struct {
	// SourceBookID names the copy that has the chapters: usually the one a
	// duplicate merge folded away, whose retired rows keep its file path for
	// undo. The source is always a book the library knows, never a path from
	// the request, so the route can only read files the library already holds.
	SourceBookID string `json:"source_book_id"`
	// Apply writes; without it the route only reports the verdict.
	Apply bool `json:"apply"`
}

type copyResponse struct {
	BookID     string              `json:"book_id"`
	TargetPath string              `json:"target_path"`
	SourcePath string              `json:"source_path"`
	Verdict    chaptercopy.Verdict `json:"verdict"`
	Chapters   int                 `json:"chapters"`
	Applied    bool                `json:"applied"`
}

// CopyFrom copies the chapter markers of another copy of the same recording
// onto a single-file book that has none (owner rule 2026-12-20: same length,
// same first 90 seconds; chaptercopy measures both). Dry run unless apply is
// true. A book that already has a stored chapter set from a provider, the
// detector or its own markers is refused: this fills a gap, it does not
// replace a set.
func (h *CopyHandler) CopyFrom(c *gin.Context) {
	if h.sets == nil {
		httputil.RespondWithError(c, http.StatusServiceUnavailable, "this store has no chapter sets", "CHAPTER_COPY_UNAVAILABLE")
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	var req copyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithError(c, http.StatusBadRequest, "body must be JSON: "+err.Error(), "CHAPTER_COPY_BODY")
		return
	}
	if strings.TrimSpace(req.SourceBookID) == "" {
		httputil.RespondWithError(c, http.StatusBadRequest, "source_book_id is required", "CHAPTER_COPY_SOURCE")
		return
	}
	target, ok := h.onePresentFile(c, id, false)
	if !ok {
		return
	}
	source, ok := h.onePresentFile(c, strings.TrimSpace(req.SourceBookID), true)
	if !ok {
		return
	}
	stored, err := h.sets.GetChaptersForBook(id)
	if err != nil {
		httputil.InternalError(c, "could not read the book's stored chapters; nothing was written", err)
		return
	}
	if len(stored) >= chaptercopy.MinChapters && database.ChapterSetSource(stored) != chaptersource.Synthesized {
		httputil.RespondWithError(c, http.StatusConflict, "the book already has a stored chapter set ("+database.ChapterSetSource(stored)+"); nothing was written", "CHAPTER_COPY_HAS_CHAPTERS")
		return
	}
	v, err := h.compare(c.Request.Context(), h.tools, target, source)
	if err != nil {
		httputil.InternalError(c, "could not measure the two files; nothing was written", err)
		return
	}
	resp := copyResponse{BookID: id, TargetPath: target, SourcePath: source, Verdict: v, Chapters: len(v.Chapters)}
	if !v.Match || !req.Apply {
		c.JSON(http.StatusOK, resp)
		return
	}
	set := make([]database.Chapter, len(v.Chapters))
	for i, ch := range v.Chapters {
		set[i] = database.Chapter{ID: ch.ID, StartSec: ch.StartSec, EndSec: min(ch.EndSec, v.TargetSec), Title: ch.Title, Source: chaptersource.Copied}
	}
	if err := h.sets.SaveChaptersForBook(id, set); err != nil {
		httputil.InternalError(c, "could not save the chapters", err)
		return
	}
	resp.Applied = true
	c.JSON(http.StatusOK, resp)
}

// onePresentFile is the path of the book's one file on disk. A book with no
// file or several is refused (a chapter list is per container). retiredOK lets
// the source be a book a merge folded away, whose rows are retired.
func (h *CopyHandler) onePresentFile(c *gin.Context, id string, retiredOK bool) (string, bool) {
	b, err := h.store.GetBookByID(id)
	if err != nil || b == nil {
		httputil.RespondWithError(c, http.StatusNotFound, "no book "+id, "CHAPTER_COPY_NO_BOOK")
		return "", false
	}
	var files []database.BookFile
	if r, ok := database.AsCapability[retiredFiles](h.store); ok && retiredOK {
		files, err = r.GetBookFilesIncludingRetired(id)
	} else {
		files, err = h.store.GetBookFiles(id)
	}
	if err != nil {
		httputil.InternalError(c, "could not read the book's files", err)
		return "", false
	}
	var paths []string
	for _, f := range files {
		if f.Retired && !retiredOK {
			continue
		}
		if st, err := os.Stat(f.FilePath); err == nil && st.Mode().IsRegular() {
			paths = append(paths, f.FilePath)
		}
	}
	if len(paths) != 1 {
		httputil.RespondWithError(c, http.StatusBadRequest, "book "+id+" must have exactly one file on disk to copy chapters to or from", "CHAPTER_COPY_NOT_ONE_FILE")
		return "", false
	}
	return paths[0], true
}
