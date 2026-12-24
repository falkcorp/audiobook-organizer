// file: internal/server/library_pending.go
// guid: 823137d9-f1bc-4a21-b93e-04d3ab63be27

package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
)

func (s *Server) listPendingFolders(c *gin.Context) {
	db, ok := s.storeForWiring().(database.ScanPendingStore)
	if !ok {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	limit, err := strconv.Atoi(c.DefaultQuery("limit", "50"))
	state := c.Query("state")
	if err != nil || limit < 1 || limit > 200 || (state != "" && state != "pending" && state != "processing" && state != "failed") {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	ctx := c.Request.Context()
	rows, err := db.ListScanPending(ctx, state, c.Query("after"), limit+1)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	hidden, ok := s.namesHiddenFrom(c)
	if !ok {
		return
	}
	n, files, err := db.CountScanPending(ctx)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	items := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		title, author := scanner.PendingFolderGuess(r.Folder, r.Root)
		if hidden.Mentions(r.Folder, title, r.LastError) {
			continue
		}
		items = append(items, gin.H{"id": r.ID, "folder": r.Folder, "title": title, "author": author, "file_count": r.FileCount, "total_bytes": r.TotalBytes, "first_seen": r.FirstSeen, "state": r.State, "last_error": r.LastError, "attempts": r.Attempts})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": n, "total_files": files, "next": next})
}

func (s *Server) retryPendingFolder(c *gin.Context) {
	db, ok := s.storeForWiring().(database.ScanPendingStore)
	if !ok || s.taskClient == nil || s.taskClient() == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	ctx, id := c.Request.Context(), c.Param("id")
	if err := database.RetryPendingFolder(ctx, db, id); err != nil {
		if errors.Is(err, database.ErrScanPendingBusy) {
			c.AbortWithStatus(http.StatusConflict)
			return
		}
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	raw, err := json.Marshal(processParams{IDs: []string{id}, MaxFolders: 1})
	if err == nil {
		_, err = s.taskClient().Start(ctx, scanProcessKind, tasks.StartRequest{Params: raw})
	}
	if err != nil {
		// The reset is durable. The normal timer can recover a missed enqueue.
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Folder reset. Waiting for the next scheduled scan."})
		return
	}
	c.Status(http.StatusAccepted)
}
