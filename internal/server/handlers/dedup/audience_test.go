// file: internal/server/handlers/dedup/audience_test.go
// guid: f01cf74c-ac30-4699-bf85-d0eab90c11cc

package deduphandler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
)

// TestDedup_LeavesOutHiddenBooks: a pair with a book the caller may not see is
// in no list, count or export of theirs, and acting on it by id (candidate ids
// are sequential) answers 404 and writes nothing.
func TestDedup_LeavesOutHiddenBooks(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.WaitForWarmup()
	sr, err := store.CreateSeries("Series", nil)
	require.NoError(t, err)
	for _, b := range []database.Book{{ID: "b1"}, {ID: "b2"}, {ID: "b3-secret", HiddenFromOthers: true}} {
		b.Title, b.FilePath, b.SeriesID = b.ID, "/lib/"+b.ID, &sr.ID
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
	}
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	es := database.NewEmbeddingStore(database.NewGatedDB(db))
	pair := func(a, b string) int64 {
		id, _, err := es.UpsertCandidateNew(database.DedupCandidate{EntityType: "book", EntityAID: a, EntityBID: b, Layer: "exact", Status: "pending"})
		require.NoError(t, err)
		require.NoError(t, es.UpsertLabeledExample(database.LabeledExample{CandidateID: id, EntityAID: a, EntityBID: b, Label: "not_dup", LabelSource: "rule", Band: "HIGH"}))
		return id
	}
	pair("b1", "b2")
	secret := pair("b1", "b3-secret")
	h := deduphandler.New(store, store, es, taskstart.Starter{}, nil, nil, nil, func(string) {})

	call := func(a audience.Audience, fn gin.HandlerFunc, id int64, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		c.Request = asAudience(httptest.NewRequest(method, "/x?include_books=true&format=json", strings.NewReader(body)), a)
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}}
		fn(c)
		return w
	}
	data := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		if d, ok := out["data"].(map[string]any); ok {
			return d
		}
		return out
	}

	for name, tc := range map[string]struct {
		fn    gin.HandlerFunc
		body  string
		count string
	}{
		"list":         {h.ListDedupCandidates, "", "total"},
		"export":       {h.ExportDedupCandidates, "", "count"},
		"bulk count":   {h.BulkCountDedupCandidates, "{}", "matched"},
		"labels":       {h.ListDedupLabels, "", "total"},
		"suspicious":   {h.ListSuspiciousDedupLabels, "", "total"},
		"label counts": {h.GetDedupLabelStats, "", "total"},
	} {
		require.EqualValues(t, 2, data(call(audience.Everything, tc.fn, 0, tc.body))[tc.count], name)
		w := call(audience.Clean, tc.fn, 0, tc.body)
		require.EqualValues(t, 1, data(w)[tc.count], name)
		require.NotContains(t, w.Body.String(), "secret", name)
	}
	stats := data(call(audience.Clean, h.GetDedupStats, 0, ""))["stats"].([]any)
	require.Len(t, stats, 1)
	require.EqualValues(t, 1, stats[0].(map[string]any)["count"])
	bySeries := data(call(audience.Clean, h.ListDedupCandidateSeries, 0, ""))["series"].([]any)
	require.EqualValues(t, 1, bySeries[0].(map[string]any)["candidate_count"])
	require.NotContains(t, call(audience.Clean, h.ExportLabeledExamples, 0, "").Body.String(), "secret")

	ids := `{"candidate_ids":[` + strconv.FormatInt(secret, 10) + `]}`
	for name, tc := range map[string]struct {
		fn   gin.HandlerFunc
		body string
	}{
		"breakdown":      {h.GetDedupCandidateBreakdown, ""},
		"link":           {h.LinkDedupCandidate, "{}"},
		"reject":         {h.RejectDedupCandidate, "{}"},
		"reopen":         {h.ReopenDedupCandidates, ids},
		"revert":         {h.RevertBulkRejectDedupCandidates, ids},
		"label override": {h.OverrideDedupLabel, `{"label":"unsure"}`},
		"reject cluster": {h.RejectDedupCluster, `{"book_ids":["b1","b3-secret"]}`},
		"remove":         {h.RemoveFromDedupCluster, `{"cluster_book_ids":["b1","b2"],"remove_book_id":"b3-secret"}`},
	} {
		w := call(audience.Clean, tc.fn, secret, tc.body)
		require.Equal(t, http.StatusNotFound, w.Code, "%s: %s", name, w.Body.String())
	}
	cand, err := es.GetCandidateByID(secret)
	require.NoError(t, err)
	require.Equal(t, "pending", cand.Status)
	manual := call(audience.Clean, h.EnqueueManualDedupCandidates, 0, `{"pairs":[{"book_a":"b2","book_b":"b3-secret"}]}`)
	require.Contains(t, manual.Body.String(), "book_not_found")
	require.Equal(t, http.StatusOK, call(audience.Everything, h.GetDedupCandidateBreakdown, secret, "").Code)
}
