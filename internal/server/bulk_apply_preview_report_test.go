// file: internal/server/bulk_apply_preview_report_test.go
// guid: 407bca84-9cdc-489d-9874-3315969ba288

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestBulkApplyPreviewReport(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.CreateBook(&database.Book{ID: "hidden", Title: "h", FilePath: "/lib/h", HiddenFromOthers: true})
	require.NoError(t, err)

	client := &viewClient{views: []tasks.RunView{
		{ID: "dry", Kind: "books.metadata.bulk-apply-preview", State: tasks.StateSucceeded},
	}, denied: map[tasks.RunID]bool{"private": true}, rows: map[tasks.RunID][]tasks.Row{}}
	put := func(id, status, result string) {
		data, err := json.Marshal(database.OperationResult{OperationID: "dry", BookID: id, Status: status, ResultJSON: result})
		require.NoError(t, err)
		client.rows["dry"] = append(client.rows["dry"], tasks.Row{ID: id, Class: status, Data: data})
	}
	putRow := func(row bulkApplyPreviewRow) {
		b, err := json.Marshal(row)
		require.NoError(t, err)
		put(row.BookID, row.Verdict, string(b))
	}
	put(previewIndexRowID, "index", `{"unreadable_books":2}`)
	putRow(bulkApplyPreviewRow{BookID: "a", Verdict: previewVerdictApply})
	putRow(bulkApplyPreviewRow{BookID: "b", Verdict: previewVerdictBlocked, Reason: "identity_stale", Refusals: []string{"identity_stale"}})
	putRow(bulkApplyPreviewRow{BookID: "c", Verdict: previewVerdictBlocked, Reason: "identity_stale", Refusals: []string{"identity_stale", "runtime_mismatch"}})
	putRow(bulkApplyPreviewRow{BookID: "d", Verdict: previewVerdictSkipped, Reason: applySkipAlreadyApplied})
	putRow(bulkApplyPreviewRow{BookID: "hidden", Verdict: previewVerdictBlocked, Reason: "identity_stale", Refusals: []string{"identity_stale"}})
	put("bad", previewVerdictBlocked, "not json")

	s := flipServerWithClient(client, nil)
	s.store = store
	get := func(t *testing.T, id, query string, owner bool) (int, bulkApplyPreviewReport, []string) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: id}}
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/operations/"+id+"/results?"+query, nil)
		if owner {
			c.Request = asOwner(c.Request)
		}
		s.handleGetOperationResults(c)
		var body struct {
			Data bulkApplyPreviewReport `json:"data"`
		}
		if w.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		}
		var ids []string
		for _, raw := range body.Data.Results {
			var row bulkApplyPreviewRow
			require.NoError(t, json.Unmarshal(raw, &row))
			ids = append(ids, row.BookID)
		}
		return w.Code, body.Data, ids
	}

	code, rep, ids := get(t, "dry", "", true)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, []string{"a", "b", "c", "d", "hidden"}, ids)
	require.Equal(t, 5, rep.Total)
	require.Equal(t, map[string]int{"apply": 1, "blocked": 3, "skipped": 1}, rep.ByVerdict)
	require.Equal(t, map[string]int{"identity_stale": 3, applySkipAlreadyApplied: 1}, rep.ByReason)
	require.Equal(t, map[string]int{"identity_stale": 2}, rep.OnlyRefusal)
	require.Equal(t, 1, rep.UnreadableRows)
	require.Equal(t, 2, rep.SiblingIndexUnreadable)
	require.Equal(t, "dry", rep.Operation.ID)

	_, rep, ids = get(t, "dry", "reason=identity_stale&limit=1&offset=1", true)
	require.Equal(t, []string{"c"}, ids)
	require.Equal(t, 3, rep.Total)
	require.Equal(t, 1, rep.ByVerdict["apply"], "the counts ignore the filter")

	_, _, ids = get(t, "dry", "only_refusal=identity_stale", true)
	require.Equal(t, []string{"b", "hidden"}, ids)
	_, _, ids = get(t, "dry", "verdict=skipped", true)
	require.Equal(t, []string{"d"}, ids)

	_, rep, ids = get(t, "dry", "verdict=blocked", false)
	require.Equal(t, []string{"b", "c"}, ids, "a hidden book is left out for everyone but the owner")
	require.Equal(t, 2, rep.ByVerdict["blocked"])

	for _, id := range []string{"private", "missing"} {
		code, _, _ = get(t, id, "", true)
		require.Equal(t, http.StatusNotFound, code, id)
	}
}
