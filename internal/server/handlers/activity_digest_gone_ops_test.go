// file: internal/server/handlers/activity_digest_gone_ops_test.go
// guid: 6f2d0c4e-8b1a-4f53-9d7e-2c5a1b8e40f7

package handlers

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// countingRows is runRows that counts reads per id.
type countingRows struct {
	runRows
	mu    sync.Mutex
	reads map[string]int
}

func (c *countingRows) Visible(ctx context.Context, id string) error {
	c.mu.Lock()
	c.reads[id]++
	c.mu.Unlock()
	return c.runRows.Visible(ctx, id)
}

func (c *countingRows) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[id]
}

// An operation a digest names whose record was pruned is read once, not on every
// load: the digest list loaded every pruned operation of every day from all of
// its stores per request and timed out on prod (2026-12-20). A live row naming
// an unknown operation is still read each time, since its record may be written
// after the row.
func TestActivity_DigestOperationWithNoRecordIsReadOnce(t *testing.T) {
	const gone = "op-pruned-long-ago"
	dd := versionOneDetails()
	dd.Items = append(dd.Items, database.DigestItem{Type: "system", OperationID: gone, Summary: "GONE-ITEM"})
	dd.OpAggregates[gone] = &database.DigestOpAggregate{DigestAggregate: *aggAgg(1, map[string]int{"system": 1}, map[string]int{"misc": 1})}
	live := database.ActivityEntry{Tier: "change", Type: "system", OperationID: "op-not-yet-written", Summary: "LIVE-ROW"}

	gin.SetMode(gin.TestMode)
	rows := &countingRows{runRows: runRows{
		aggScanOp:  {kind: "books.library.scan"},
		aggPlainOp: {kind: "books.repairs.apply", fixer: "plain.fixer"},
	}, reads: map[string]int{}}
	h := NewActivityHandler(&fakeActivityLog{entries: []database.ActivityEntry{digestRow(t, dd), live}},
		WithActivityRepairsAccess(testRepairsAccess()), WithActivityCoreRuns(rows),
	)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), strings.Split(c.GetHeader("X-Perms"), ",")))
		c.Next()
	})
	r.GET("/activity", h.ListActivity)
	r.GET("/activity/operation/:id", h.ListOperationActivity)

	for i := 0; i < 3; i++ {
		w := userDataDo(r, http.MethodGet, "/activity", adminUsers, "")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "GONE-ITEM", "an operation with no record is still judged by its own type and tags")
	}
	assert.Equal(t, 1, rows.count(gone), "a digest's pruned operation is read once across requests")
	assert.Equal(t, 3, rows.count("op-not-yet-written"), "a live row's unknown operation is read on every request")

	// The remembered absence answers digest lookups only: a per-operation route
	// still reads the stores before it decides who may see the operation.
	w := userDataDo(r, http.MethodGet, "/activity/operation/"+gone, adminUsers, "")
	require.NotEqual(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Equal(t, 2, rows.count(gone), "a per-operation lookup does not trust a digest's remembered absence")
}
