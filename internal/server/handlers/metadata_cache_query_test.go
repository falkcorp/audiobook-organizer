// file: internal/server/handlers/metadata_cache_query_test.go
// guid: 6c1f0e2a-9b47-4d35-8e60-2a7d4c9b1f38

package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	"github.com/falkcorp/audiobook-organizer/internal/metrics/metricstest"
	"github.com/falkcorp/audiobook-organizer/internal/querygrammar"
)

// goldenBookID is a ULID-length synthetic book id.
func goldenBookID(i int) string { return fmt.Sprintf("01J0GOLDEN0000000000000%03d", i) }

// goldenReviewStore seeds a Pebble store with a fixed, fully deterministic
// review set: preset book ids, fixed timestamps far from the TTL boundary
// (2000 = always stale, 2100 = always fresh), every review status, rows with
// no candidate, an undecodable row, a deferred row, multi-file books and a
// series held only by id. Nothing reads the clock, so the responses over it
// are byte-stable and can be pinned by hash.
func goldenReviewStore(t testing.TB) (*database.PebbleStore, *metafetch.Service) {
	t.Helper()
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "golden-db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	statuses := []string{"", "", "no_match", "matched", "audio_confirmed", ""}
	langs := []string{"en", "English", "", "de", "spa"}
	for i := range 24 {
		id := goldenBookID(i)
		title := fmt.Sprintf("Title %06d", i)
		path := fmt.Sprintf("/lib/Author %02d/Title %06d", i%5, i)
		b := &database.Book{ID: id, Title: title, FilePath: path, Format: "m4b"}
		if st := statuses[i%len(statuses)]; st != "" {
			b.MetadataReviewStatus = &st
		}
		if l := langs[i%len(langs)]; l != "" {
			b.Language = &l
		}
		if i%7 == 0 {
			tt := fmt.Sprintf("Spoken Title %d", i)
			b.TranscribedTitle = &tt
		}
		_, err := store.CreateBook(b)
		require.NoError(t, err)
		for f := 0; f < 1+i%3; f++ {
			dur := 3000 + i*10
			if i%5 == 0 && f == 1 {
				dur = 0 // an unprobed chapter: a partial runtime
			}
			require.NoError(t, store.CreateBookFile(&database.BookFile{
				ID:          fmt.Sprintf("gf-%03d-%d", i, f),
				BookID:      id,
				FilePath:    fmt.Sprintf("%s/part%02d.m4b", path, f),
				TrackNumber: f + 1,
				Duration:    database.Secs(dur),
			}))
		}
		fetched := old.Add(time.Duration(i) * time.Hour)
		if i%4 == 1 {
			fetched = future.Add(time.Duration(i) * time.Hour)
		}
		entry := &database.MetadataCandidateCache{BookID: id, FetchedAt: fetched, SearchFingerprint: metafetch.FingerprintPrefix + "golden"}
		switch {
		case i%9 == 8:
			// no candidates; one of them deferred
			if i == 17 {
				entry.FallbackAttempts = map[string]database.FallbackAttempt{
					"Google Books": {Outcome: database.FallbackOutcomeDeferred},
				}
			}
		case i == 13:
			entry.Candidates = []json.RawMessage{json.RawMessage(`"not an object"`)}
		default:
			for k := range 2 {
				raw, merr := json.Marshal(map[string]any{
					"title": fmt.Sprintf("%s cand %d", title, k), "author": fmt.Sprintf("Author %02d", i%5),
					"source":       []string{"Audible", "Google Books", "Open Library"}[(i+k)%3],
					"score":        0.4 + float64(i%6)/10,
					"description":  "A synthetic description.",
					"language":     []string{"English", "German", ""}[i%3],
					"duration_sec": 3000 + i*10 + k*700,
					"asin":         map[bool]string{true: fmt.Sprintf("B0%08d", i/2), false: ""}[i%2 == 0],
					"score_breakdown": map[string]any{"score": 0.5, "steps": []map[string]any{
						{"id": "base", "label": "Base", "op": "base", "operand": 0.5, "running": 0.5},
					}},
					"category_tags": []string{"Category 01"},
				})
				require.NoError(t, merr)
				entry.Candidates = append(entry.Candidates, raw)
			}
		}
		require.NoError(t, store.PutMetadataCache(entry))
	}
	_, err = store.BackfillBookAtPathIndex(t.Context(), nil)
	require.NoError(t, err)
	return store, metafetch.NewService(store)
}

// serveReviewRaw serves one review request and returns the status and body.
func serveReviewRaw(t testing.TB, h *MetadataCacheHandler, query string) (int, []byte, http.Header) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = asOwner(httptest.NewRequest(http.MethodGet, "/api/v1/audiobooks/metadata/cache/review?"+query, nil))
	h.GetCacheReviewResults(c)
	return w.Code, w.Body.Bytes(), w.Header()
}

// reviewGoldenHashes pins the bytes of every listing shape the extraction of
// buildReviewableRows touches, captured on the code BEFORE the extraction
// (task 02-PR17 step 2). Regenerate only for an intended response change:
// REVIEW_GOLDEN_PRINT=1 go test -run TestReviewQuery_ListingsByteIdentical.
// C1 added the summary's failed block (zeros here: no outcome ledger) and its
// outside_view count (0 here: every golden book is in the
// library's default view); stripping that key reproduces the previous hashes.
// 02-PR5b added unreviewable_by_cause.identity_stale (0 here, no retitled
// row) and nothing else: stripping that key reproduces the previous hashes.
// 02-PR4 added the summary's ident_counts block and nothing else: without
// that one assignment the previous hashes pass unchanged.
var reviewGoldenHashes = map[string]string{
	"all=true":                              "ced80d30c01709444573d45b03250bb5c9d5b36b8ab344aabbd7b618032ee9f2",
	"limit=5&offset=3":                      "633f4b53fd7cfdb5f313e850fb1c7a7121600e55e2b0aa89435fa37b47a9d513",
	"all=true&bucket=unreviewable":          "20acda6f6bf746e5d62c65232c2378cb4af4f1cad29e36c7a63bd85329c97973",
	"bucket=unreviewable&limit=2&offset=1":  "ce114f55225a11f331668f3753bc3ea0cc0e2c5e72c6bbf4dda33a60e824a6c6",
	"ids=" + goldenIDList(0, 3, 13, 17, 22): "cfe86af9a40d70727f1719a4f1aa4657cad7887e028b57b4a41ff394273e3d5a",
}

func goldenIDList(is ...int) string {
	s := ""
	for n, i := range is {
		if n > 0 {
			s += ","
		}
		s += goldenBookID(i)
	}
	return s
}

// TestReviewQuery_ListingsByteIdentical: the listing shapes that share the
// extracted derivation are byte-identical to the responses before the
// extraction. (The index-view entries were deleted with the view, 02-PR19.)
func TestReviewQuery_ListingsByteIdentical(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	print := os.Getenv("REVIEW_GOLDEN_PRINT") != ""
	for q, want := range reviewGoldenHashes {
		code, body, _ := serveReviewRaw(t, h, q)
		require.Equal(t, http.StatusOK, code, string(body))
		sum := sha256.Sum256(body)
		got := hex.EncodeToString(sum[:])
		if print {
			t.Logf("%q: %q, // %d bytes", q, got, len(body))
			continue
		}
		require.Equal(t, want, got, "response for %q changed (%d bytes): %s", q, len(body), body)
	}
}

// TestReviewList_ViewIndexIs410: the retired view=index answers 410 Gone with
// a JSON body that names view=page, whatever else the request carries, and the
// request is counted under view="gone" in review_index_request_seconds.
func TestReviewList_ViewIndexIs410(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	reg := metricstest.Registry(t)
	before := reviewRequestCount(t, reg, metrics.ReviewViewGone)
	queries := []string{"view=index", "all=true&view=index", "view=index&ids=" + goldenIDList(1, 4)}
	for _, q := range queries {
		code, body, _ := serveReviewRaw(t, h, q)
		require.Equal(t, http.StatusGone, code, "%s: %s", q, body)
		var got map[string]any
		require.NoError(t, json.Unmarshal(body, &got), "%s: %s", q, body)
		require.Equal(t, "VIEW_INDEX_GONE", got["code"])
		require.Equal(t, "view=page", got["use"])
		require.Contains(t, got["error"], "view=page")
		// The text an old browser tab shows in its error Alert: it must tell
		// the reviewer what to do.
		require.Contains(t, got["error"], "reload the page")
		require.NotContains(t, got, "results", "a 410 must carry no rows")
	}
	require.Equal(t, before+uint64(len(queries)), reviewRequestCount(t, reg, metrics.ReviewViewGone),
		"every view=index request is counted under view=gone")
}

// reviewRequestCount is the sample count of review_index_request_seconds for
// one view label, read from the given gatherer.
func reviewRequestCount(t testing.TB, g prometheus.Gatherer, view string) uint64 {
	t.Helper()
	families, err := g.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != "audiobook_organizer_review_index_request_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "view" && l.GetValue() == view {
					return m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

// TestReviewList_ViewPageUnchanged: view=page is not touched by the 410, and
// neither is a listing with no view.
func TestReviewList_ViewPageUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	for _, q := range []string{"view=page&limit=5", "view=page&ids=all", "all=true", "limit=5&offset=3"} {
		code, body, _ := serveReviewRaw(t, h, q)
		require.Equal(t, http.StatusOK, code, "%s: %s", q, body)
	}
}

// --- the shared fixture ----------------------------------------------------------

type queryCaseFile struct {
	Rows   []queryCaseRow `json:"rows"`
	Facets map[string]any `json:"facets"`
	Cases  []queryCase    `json:"cases"`
}

type queryCaseRow struct {
	Bucket           string  `json:"bucket"`
	Status           string  `json:"status"`
	ReviewStatus     *string `json:"review_status"`
	Stale            bool    `json:"stale"`
	FallbackDeferred bool    `json:"fallback_deferred"`
	Book             struct {
		ID               string  `json:"id"`
		Title            string  `json:"title"`
		Language         *string `json:"language"`
		DurationSeconds  int     `json:"duration_seconds"`
		RuntimeLowerSec  int     `json:"runtime_lower_bound_seconds"`
		TranscribedTitle string  `json:"transcribed_title"`
	} `json:"book"`
	Candidate *metafetch.MetadataCandidate `json:"candidate"`
}

type queryCase struct {
	Name              string            `json:"name"`
	Query             map[string]string `json:"query"`
	WantIDs           []string          `json:"want_ids"`
	WantTotal         int               `json:"want_total"`
	WantRuntimeHidden int               `json:"want_runtime_hidden"`
	ServerOnly        bool              `json:"server_only"`
	Why               string            `json:"why"`
}

func loadQueryCases(t testing.TB) queryCaseFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "review_query_cases.json"))
	require.NoError(t, err)
	var f queryCaseFile
	require.NoError(t, json.Unmarshal(raw, &f))
	return f
}

// staleCutoffBase is a lastChecked far past the TTL (stale) and one far in the
// future (fresh), so no fixture row sits near the boundary.
var (
	queryOldCheck    = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	queryFutureCheck = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
)

// snapshotFromCases builds a snapshot from fixture rows through the real
// snapshot-row path (decodeTally.row decodes the candidate and folds the
// title). The rows keep the fixture's order as the snapshot order (FetchedAt
// descending).
func snapshotFromCases(t testing.TB, rows []queryCaseRow) *reviewSnapshot {
	t.Helper()
	snap := &reviewSnapshot{books: map[string]*database.Book{}, orphanIDs: map[string]struct{}{}}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var dec decodeTally
	for i, fr := range rows {
		b := &database.Book{ID: fr.Book.ID, Title: fr.Book.Title, Language: fr.Book.Language, MetadataReviewStatus: fr.ReviewStatus}
		if fr.Book.TranscribedTitle != "" {
			tt := fr.Book.TranscribedTitle
			b.TranscribedTitle = &tt
		}
		if fr.Status == unreviewableStatusOutsideView {
			// A quarantined book is outside the library's default view.
			q := start
			b.QuarantinedAt = &q
		}
		lr := loadedCacheRow{
			sum:              metafetch.MetadataCacheSummary{BookID: fr.Book.ID, FetchedAt: start.Add(-time.Duration(i) * time.Minute)},
			book:             b,
			lastChecked:      queryFutureCheck,
			searchable:       true,
			fallbackDeferred: fr.FallbackDeferred,
		}
		// A row marked Stale on its summary (a retitle kept it, database.UpdateBook)
		// is the identity-stale case; fr.Stale above is the TTL age instead.
		lr.sum.Stale = fr.Status == unreviewableStatusIdentityStale
		if fr.Stale {
			lr.lastChecked = queryOldCheck
		}
		switch {
		case fr.Book.DurationSeconds > 0:
			lr.files.Runtime = database.BookRuntime{Seconds: fr.Book.DurationSeconds, Source: database.RuntimeSourceFiles, FilesCounted: 1, FilesKnown: 1}
		case fr.Book.RuntimeLowerSec > 0:
			lr.files.Runtime = database.BookRuntime{Seconds: fr.Book.RuntimeLowerSec, Source: database.RuntimeSourceFiles, FilesCounted: 2, FilesKnown: 1}
		default:
			lr.files.Runtime = database.BookRuntime{Source: database.RuntimeSourceNone}
		}
		switch fr.Status {
		case unreviewableStatusNoCandidates, unreviewableStatusResolvedNoCandidates:
		case unreviewableStatusDecodeError:
			lr.candidateCount, lr.first = 1, json.RawMessage(`"not an object"`)
		default:
			raw, err := json.Marshal(fr.Candidate)
			require.NoError(t, err)
			lr.candidateCount, lr.first = 1, raw
		}
		snap.books[fr.Book.ID] = b
		snap.rows = append(snap.rows, dec.row(lr))
	}
	return snap
}

// baseFromSnapshot is the base a request would build: the overlay with no
// changed books (no reads), then the shared derivation.
func baseFromSnapshot(t testing.TB, snap *reviewSnapshot) *reviewQueryBase {
	t.Helper()
	set, err := overlayLiveBooks(snap, nil, nil, changedIDs())
	require.NoError(t, err)
	return newReviewQueryBase(reviewBaseKey{snap: snap}, set, time.Now())
}

func mustReviewQuery(t testing.TB, params map[string]string) *ReviewQuery {
	t.Helper()
	q, err := parseReviewQuery(func(k string) string { return params[k] })
	require.NoError(t, err)
	return q
}

// mustEvaluate runs evaluateReviewQuery with no pattern budget.
func mustEvaluate(t testing.TB, base *reviewQueryBase, q *ReviewQuery) *reviewResultList {
	t.Helper()
	l, err := evaluateReviewQuery(base, q, nil)
	require.NoError(t, err)
	return l
}

func listIDs(l *reviewResultList) []string {
	ids := make([]string, 0, len(l.refs))
	for _, ref := range l.refs {
		row, _ := l.row(ref)
		ids = append(ids, row.sum.BookID)
	}
	return ids
}

// TestReviewQuery_MatchesSharedCases runs every case of the shared fixture
// (testdata/review_query_cases.json) through the server query. The expected
// ids were derived from the lane's TypeScript chain; 02-PR18 runs the same
// file through the lane.
func TestReviewQuery_MatchesSharedCases(t *testing.T) {
	f := loadQueryCases(t)
	require.GreaterOrEqual(t, len(f.Cases), 12)
	snap := snapshotFromCases(t, f.Rows)
	base := baseFromSnapshot(t, snap)

	// The derivation agrees with the fixture's API view of every row: status,
	// stale flag and listing order, per bucket.
	var wantReviewable, wantUnreviewable []string
	for _, fr := range f.Rows {
		if fr.Bucket == reviewBucketReviewable {
			wantReviewable = append(wantReviewable, fr.Book.ID)
		} else {
			wantUnreviewable = append(wantUnreviewable, fr.Book.ID)
		}
	}
	byID := map[string]queryCaseRow{}
	for _, fr := range f.Rows {
		byID[fr.Book.ID] = fr
	}
	var gotReviewable, gotUnreviewable []string
	for _, r := range base.rows.reviewable {
		fr := byID[r.row.sum.BookID]
		require.Equal(t, fr.Status, r.status, r.row.sum.BookID)
		require.Equal(t, fr.Stale, r.stale, r.row.sum.BookID)
		gotReviewable = append(gotReviewable, r.row.sum.BookID)
	}
	for _, u := range base.rows.unreviewable {
		fr := byID[u.row.sum.BookID]
		require.Equal(t, fr.Status, u.status, u.row.sum.BookID)
		require.Equal(t, fr.Stale, u.stale, u.row.sum.BookID)
		gotUnreviewable = append(gotUnreviewable, u.row.sum.BookID)
	}
	require.Equal(t, wantReviewable, gotReviewable)
	require.Equal(t, wantUnreviewable, gotUnreviewable)

	for _, tc := range f.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			q := mustReviewQuery(t, tc.Query)
			l := mustEvaluate(t, base, q)
			got := listIDs(l)
			if got == nil {
				got = []string{}
			}
			require.Equal(t, tc.WantIDs, got, tc.Why)
			require.Equal(t, tc.WantTotal, len(l.refs))
			require.Equal(t, tc.WantRuntimeHidden, l.runtimeHidden)

			// The facets are the unfiltered chip counts, the same for every case.
			facets := reviewFacets(l)
			raw, err := json.Marshal(facets)
			require.NoError(t, err)
			var gotFacets map[string]any
			require.NoError(t, json.Unmarshal(raw, &gotFacets))
			for k, want := range f.Facets {
				require.Equal(t, want, gotFacets[k], "facet %s", k)
			}
			require.EqualValues(t, tc.WantRuntimeHidden, gotFacets["runtime_hidden"])
		})
	}
}

// TestReviewQuery_GrammarCorpus runs the 02-PR3 conformance corpus through
// the q path: each value as the whole Title box, over a one-row snapshot
// whose title is the corpus input.
func TestReviewQuery_GrammarCorpus(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "querygrammar", "testdata", "conformance.json"))
	require.NoError(t, err)
	var corpus []struct {
		Name            string   `json:"name"`
		Pattern         string   `json:"pattern"`
		Quoted          bool     `json:"quoted"`
		Input           string   `json:"input"`
		WantMatch       *bool    `json:"want_match"`
		WantError       bool     `json:"want_error"`
		GoErrorContains string   `json:"go_error_contains"`
		Engines         []string `json:"engines"`
	}
	require.NoError(t, json.Unmarshal(raw, &corpus))
	ran := 0
	for _, c := range corpus {
		if len(c.Engines) > 0 && !slices.Contains(c.Engines, "go") {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			if c.Pattern == "" {
				// An empty Title box is no filter at all (the lane's
				// compileTitleFilter rule), not the grammar's empty-value
				// error, so this row has no q-path equivalent.
				_, err := compileReviewTitleFilter("")
				require.NoError(t, err)
				return
			}
			// The value as the whole box: a quoted value keeps its quotes;
			// an unquoted one is the bare box, which the lane's parser
			// passes through whole (no field token in it).
			box := c.Pattern
			if c.Quoted {
				box = `"` + c.Pattern + `"`
			}
			// The box must reach the grammar as exactly this value.
			_, filters := parseSearchFilters(box)
			require.Empty(t, filters, "corpus value %q reads as a field token", box)
			require.Equal(t, box, strings.TrimSpace(box), "corpus value %q would be trimmed", box)

			q, err := parseReviewQuery(func(k string) string {
				if k == "q" {
					return box
				}
				return ""
			})
			if c.WantError {
				require.Error(t, err)
				require.Contains(t, err.Error(), c.GoErrorContains)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, c.WantMatch)
			title := c.Input
			snap := snapshotFromCases(t, []queryCaseRow{oneTitleRow(title)})
			l := mustEvaluate(t, baseFromSnapshot(t, snap), q)
			require.Equal(t, *c.WantMatch, len(l.refs) == 1, "pattern %q quoted=%v input %q", c.Pattern, c.Quoted, c.Input)
		})
		ran++
	}
	t.Logf("corpus rows run through the q path: %d", ran)
	require.Positive(t, ran)
}

func oneTitleRow(title string) queryCaseRow {
	var r queryCaseRow
	r.Bucket, r.Status = reviewBucketReviewable, reviewStatusMatched
	r.Book.ID, r.Book.Title = "c01", title
	r.Candidate = &metafetch.MetadataCandidate{Source: "Audible", Title: "Work", Author: "Author 01", Score: 0.9}
	return r
}

// TestReviewQuery_ChipPausesOtherFilters: a chip view lists the same rows
// whatever the other switches say, and only the title narrows it.
func TestReviewQuery_ChipPausesOtherFilters(t *testing.T) {
	f := loadQueryCases(t)
	// The shared fixture holds no retitled pending book; add one here so the
	// identity_stale chip has a row to list like every other chip.
	retitled := oneTitleRow("Retitled Pending")
	retitled.Bucket, retitled.Status = reviewBucketUnreviewable, unreviewableStatusIdentityStale
	retitled.Book.ID = "i01"
	outside := oneTitleRow("Quarantined Elsewhere")
	outside.Bucket, outside.Status = reviewBucketUnreviewable, unreviewableStatusOutsideView
	outside.Book.ID = "o01"
	base := baseFromSnapshot(t, snapshotFromCases(t, append(slices.Clone(f.Rows), retitled, outside)))
	failedSet := map[string]struct{}{f.Rows[0].Book.ID: {}, "i01": {}, "o01": {}}
	withFailed := func(q *ReviewQuery) *ReviewQuery { q.failed = failedSet; return q }
	for _, chip := range reviewChips {
		bare := listIDs(mustEvaluate(t, base, withFailed(mustReviewQuery(t, map[string]string{"chip": chip}))))
		loaded := listIDs(mustEvaluate(t, base, withFailed(mustReviewQuery(t, map[string]string{
			"chip": chip, "hide_applied": "true", "hide_rejected": "true", "hide_no_match": "true",
			"hide_runtime": "true", "match_language": "true", "has_transcription": "true",
			"transcription_matched": "true", "hide_multi_book": "true", "min_confidence": "99",
			"source": "audible", "hide_skipped": "true", "skipped": "b01,u01",
		}))))
		require.Equal(t, bare, loaded, chip)
		require.NotEmpty(t, bare, chip)
		if failedChipGroup(chip) != "" {
			// The failed set names an out-of-scope book (o01): it is not listed,
			// so the chip's count (in-scope rows only) equals its list.
			require.ElementsMatch(t, []string{f.Rows[0].Book.ID, "i01"}, bare, chip)
		}
	}
	// The title still narrows a chip.
	narrowed := listIDs(mustEvaluate(t, base, mustReviewQuery(t, map[string]string{"chip": "total", "q": "chapter"})))
	require.Equal(t, []string{"b07", "b08"}, narrowed)
}

// TestReviewQuery_TranscriptionRuntimeFlagged: the filter keeps only rows whose
// candidate the audio intro matched but the book's runtime does not confirm
// (any verdict, judged live), and a withheld match is not a "transcription
// matched" row. A stamp on a row the gate would not check (the book's
// transcription does not match the candidate) flags nothing.
func TestReviewQuery_TranscriptionRuntimeFlagged(t *testing.T) {
	boosted := liveRuntimeRow("t04", 36000, true, nil)
	// Stamped by a search, but the transcription does not match the candidate:
	// the apply gate never runs the runtime check on it.
	stampOnly := liveRuntimeRow("t06", 10800, false, &metafetch.TranscriptionRuntimeCheck{Verdict: metafetch.TranscriptionRuntimeFragment, Detail: "d"})
	stampOnly.Book.TranscribedTitle = "Knightfall"
	rows := []queryCaseRow{
		liveRuntimeRow("t01", 10800, false, nil), // fragment
		liveRuntimeRow("t02", 20000, false, nil), // runtime_mismatch
		liveRuntimeRow("t03", 0, false, nil),     // runtime_unknown
		boosted,
		liveRuntimeRow("t05", 36000, false, nil), // confirmed, never stamped
		stampOnly,
	}
	base := baseFromSnapshot(t, snapshotFromCases(t, rows))
	flagged := listIDs(mustEvaluate(t, base, mustReviewQuery(t, map[string]string{"transcription_runtime_flagged": "true"})))
	require.ElementsMatch(t, []string{"t01", "t02", "t03"}, flagged)
	matched := listIDs(mustEvaluate(t, base, mustReviewQuery(t, map[string]string{"transcription_matched": "true"})))
	require.ElementsMatch(t, []string{"t04", "t05"}, matched, "a withheld match is not a matched one; a live confirmation is")
	for i := range base.rows.reviewable {
		r := &base.rows.reviewable[i]
		if r.row.sum.BookID == "t06" {
			require.Nil(t, r.pageResult(r.row.book, time.Time{}).Candidate.TranscriptionRuntimeCheck,
				"a stamp the gate would not act on is not shown")
		}
	}
}

// --- the ported rules, from the TypeScript cases -----------------------------

func TestReviewQuery_RuntimeRule(t *testing.T) {
	complete := func(sec int) metabatch.BookFileFacts {
		return metabatch.BookFileFacts{Runtime: database.BookRuntime{Seconds: sec, Source: database.RuntimeSourceFiles, FilesCounted: 1, FilesKnown: 1}}
	}
	partial := func(sec int) metabatch.BookFileFacts {
		return metabatch.BookFileFacts{Runtime: database.BookRuntime{Seconds: sec, Source: database.RuntimeSourceFiles, FilesCounted: 2, FilesKnown: 1}}
	}
	// sized is a partial runtime whose files carry sizes: 2 files of 4 MB
	// each, one of them measured at 480 s. The estimate is 960 s and the upper
	// bound max(960*3, 8 MB / 1000 B/s) = 8000 s, as applygate computes it.
	sized := metabatch.BookFileFacts{Runtime: database.BookRuntime{
		Seconds: 480, Source: database.RuntimeSourceFiles, FilesCounted: 2, FilesKnown: 1,
		SizesComplete: true, TotalBytes: 8_000_000, RateBytes: 4_000_000, RateSeconds: 480,
	}}
	cases := []struct {
		name  string
		cand  *metafetch.MetadataCandidate
		facts metabatch.BookFileFacts
		want  bool
	}{
		// The files' size caps a partial runtime from above.
		{"partial upper bound: a candidate beyond it is hidden", &metafetch.MetadataCandidate{DurationSec: 52920}, sized, true},
		{"partial upper bound: a candidate at it is kept", &metafetch.MetadataCandidate{DurationSec: 8000}, sized, false},
		{"partial upper bound: a candidate one second past it is hidden", &metafetch.MetadataCandidate{DurationSec: 8001}, sized, true},
		{"partial upper bound: a candidate between estimate and bound is kept", &metafetch.MetadataCandidate{DurationSec: 3000}, sized, false},
		{"partial without sizes has no upper bound", &metafetch.MetadataCandidate{DurationSec: 52920}, partial(480), false},
		{"a failed read drops the upper bound", &metafetch.MetadataCandidate{DurationSec: 52920}, metabatch.BookFileFacts{Runtime: sized.Runtime, Err: errors.New("read failed")}, false},
		// The runtime switch's rule (Go is its only implementation; the TypeScript
		// twin, rowState.ts runtimeHiddenBySwitch, was deleted).
		{"hides a warned row the 10% rule alone would keep", &metafetch.MetadataCandidate{DurationSec: 36000 - 3180, DurationDeltaSec: 3180}, complete(36000), true},
		{"hides a row over 10% off", &metafetch.MetadataCandidate{DurationSec: 3500}, complete(3000), true},
		{"keeps a row within ten minutes and within 10%", &metafetch.MetadataCandidate{DurationSec: 35700, DurationDeltaSec: 300}, complete(36000), false},
		{"keeps a row whose runtime is unknown", nil, metabatch.BookFileFacts{}, false},
		// The per-row warning threshold (rowState.ts runtimeDiffers), through the switch.
		{"warns strictly above ten minutes (at)", &metafetch.MetadataCandidate{DurationDeltaSec: 600}, metabatch.BookFileFacts{}, false},
		{"warns strictly above ten minutes (over)", &metafetch.MetadataCandidate{DurationDeltaSec: 601}, metabatch.BookFileFacts{}, true},
		{"symmetric delta", &metafetch.MetadataCandidate{DurationDeltaSec: -900}, metabatch.BookFileFacts{}, true},
		// runtimeDiffersFromBook's doc: partial runtimes prove one direction only.
		{"partial lower bound above the candidate by over 10%", &metafetch.MetadataCandidate{DurationSec: 10000}, partial(20000), true},
		{"partial lower bound below the candidate proves nothing", &metafetch.MetadataCandidate{DurationSec: 30000}, partial(20000), false},
		{"exactly 10% is not over", &metafetch.MetadataCandidate{DurationSec: 3300}, complete(3000), false},
		{"a failed file read is an unknown runtime", &metafetch.MetadataCandidate{DurationSec: 100}, metabatch.BookFileFacts{Runtime: database.BookRuntime{Seconds: 9000, Source: database.RuntimeSourceFiles, FilesCounted: 1, FilesKnown: 1}, Err: errors.New("read failed")}, false},
		{"no candidate runtime", &metafetch.MetadataCandidate{}, complete(3000), false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, reviewRuntimeHidden(tc.cand, tc.facts), tc.name)
	}
}

func TestReviewQuery_LanguageRule(t *testing.T) {
	s := func(v string) *string { return &v }
	cases := []struct {
		book *string
		cand string
		hide bool
	}{
		{s("en"), "English", false},
		{s("eng"), "en", false},
		{s("de"), "English", true},
		{nil, "fr", false},     // unknown book language: no-op
		{s("en"), "", false},   // unknown candidate language: no-op
		{s("  "), "de", false}, // blank is unknown
		{s("Klingon"), "klingon", false},
		{s("Mandarin"), "zho", false},
		{s("spa"), "French", true},
	}
	for _, tc := range cases {
		require.Equal(t, tc.hide, reviewLanguageHidden(tc.book, normalizeReviewLanguage(tc.cand)), "%v vs %q", tc.book, tc.cand)
	}
}

func TestReviewQuery_CandidateKeyAndProvider(t *testing.T) {
	require.Equal(t, "asin:B1", reviewCandidateKey(&metafetch.MetadataCandidate{ASIN: "B1", ISBN: "9", Source: "Audible"}))
	require.Equal(t, "isbn:9", reviewCandidateKey(&metafetch.MetadataCandidate{ISBN: "9", Source: "Audible"}))
	require.Equal(t, "Audible:a title:an author", reviewCandidateKey(&metafetch.MetadataCandidate{Source: "Audible", Title: " A Title ", Author: "An Author "}))
	for in, want := range map[string]string{
		"Audible": "audible", "audnexus (audible)": "audible", " Google Books ": "google_books",
		"google": "google_books", "Open Library": "openlibrary", "openlibrary": "openlibrary",
		"Hardcover": "hardcover", "": "",
		// The local catalog's review-only candidates sit under the Audible chip.
		metadata.CatalogSourceName: "audible",
	} {
		require.Equal(t, want, reviewProviderID(in), in)
	}
}

// --- the handler path ----------------------------------------------------------------

type pageResp struct {
	Data struct {
		Results    []metabatch.CandidateResult `json:"results"`
		TotalCount int                         `json:"total_count"`
		Generation string                      `json:"generation"`
		Facets     map[string]any              `json:"facets"`
		IDs        []string                    `json:"ids"`
		Total      int                         `json:"total"`
	} `json:"data"`
}

func servePage(t testing.TB, h *MetadataCacheHandler, query string) (pageResp, http.Header, int) {
	t.Helper()
	code, body, hdr := serveReviewRaw(t, h, "view=page&"+query)
	require.Equal(t, http.StatusOK, code, string(body))
	var r pageResp
	require.NoError(t, json.Unmarshal(body, &r))
	return r, hdr, len(body)
}

// TestReviewQuery_IDsAllAfterPageHitsLRU: a page, the next page and ids=all
// for one filter are one evaluation.
func TestReviewQuery_IDsAllAfterPageHitsLRU(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	p1, _, _ := servePage(t, h, "hide_applied=true&limit=5")
	afterPage := h.reviewQuery.evaluations.Load()
	require.EqualValues(t, 1, afterPage)
	p2, _, _ := servePage(t, h, "hide_applied=true&limit=5&offset=5")
	ids, _, _ := servePage(t, h, "hide_applied=true&ids=all")
	delta := h.reviewQuery.evaluations.Load() - afterPage
	t.Logf("evaluations after the first page: %d; added by page 2 and ids=all: %d", afterPage, delta)
	require.Zero(t, delta)
	require.Equal(t, p1.Data.TotalCount, ids.Data.Total)
	require.Len(t, ids.Data.IDs, ids.Data.Total)
	require.Equal(t, p1.Data.Generation, ids.Data.Generation)
	for i, r := range append(p1.Data.Results, p2.Data.Results...) {
		require.Equal(t, ids.Data.IDs[i], r.Book.ID)
	}
	// A different filter is a new evaluation over the same overlay.
	servePage(t, h, "hide_no_match=true")
	require.EqualValues(t, 2, h.reviewQuery.evaluations.Load())
	require.EqualValues(t, 1, h.reviewQuery.bases.Load())
}

// TestReviewQuery_WriteMissesLRU: a metadata-cache write and a book write
// each move a generation, and each forces a re-evaluation. The generation
// label names the data the list was built from: while the old snapshot is
// still served (stale-while-revalidate) the label stays the old one, and it
// changes, with the rows, once the rebuild lands.
func TestReviewQuery_WriteMissesLRU(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	h.reviewSnap.minInterval = 0 // the write's rebuild starts at once
	const query = "hide_applied=true"

	first, _, _ := servePage(t, h, query)
	firstIDs, _, _ := servePage(t, h, query+"&ids=all")
	require.EqualValues(t, 1, h.reviewQuery.evaluations.Load())
	require.Contains(t, firstIDs.Data.IDs, goldenBookID(0))

	// A cache write: book 0's entry loses its candidates, so it leaves the
	// reviewable list once the snapshot reflects the write.
	require.NoError(t, store.PutMetadataCache(&database.MetadataCandidateCache{BookID: goldenBookID(0), FetchedAt: time.Date(2000, 2, 1, 0, 0, 0, 0, time.UTC)}))
	afterCache, _, _ := servePage(t, h, query+"&ids=all")
	require.EqualValues(t, 2, h.reviewQuery.evaluations.Load(), "the write moved the live generation: the LRU missed")
	rebuilt := fmt.Sprintf("%d.", store.MetadataCacheGeneration())
	deadline := time.Now().Add(10 * time.Second)
	for !strings.HasPrefix(afterCache.Data.Generation, rebuilt) {
		// Still the old snapshot: the old rows, so the old label.
		require.Equal(t, first.Data.Generation, afterCache.Data.Generation)
		require.Contains(t, afterCache.Data.IDs, goldenBookID(0))
		require.True(t, time.Now().Before(deadline), "the snapshot rebuild never landed")
		time.Sleep(10 * time.Millisecond)
		afterCache, _, _ = servePage(t, h, query+"&ids=all")
	}
	require.NotEqual(t, first.Data.Generation, afterCache.Data.Generation)
	require.NotContains(t, afterCache.Data.IDs, goldenBookID(0), "the rebuilt page reflects the write")
	require.Equal(t, len(firstIDs.Data.IDs)-1, afterCache.Data.Total)

	// A book write. A title is an identity field, so the same batch deletes
	// the book's cache row (MetadataCacheGeneration's contract) and a
	// snapshot rebuild would drop the row; rebuilds are held off here so
	// what is asserted is the overlay over the current snapshot.
	h.reviewSnap.mu.Lock()
	h.reviewSnap.minInterval = time.Hour
	h.reviewSnap.mu.Unlock()
	_, err := store.ModifyBook(goldenBookID(1), func(b *database.Book) error {
		b.Title = "Title 000001 Retitled"
		return nil
	})
	require.NoError(t, err)
	before := h.reviewQuery.evaluations.Load()
	sameQuery, _, _ := servePage(t, h, query+"&ids=all")
	require.Equal(t, before+1, h.reviewQuery.evaluations.Load(), "the book write moved the live generation: the LRU missed")
	// The book half of the label is the book generation the overlay read.
	require.NotEqual(t, afterCache.Data.Generation, sameQuery.Data.Generation)
	afterBook, _, _ := servePage(t, h, query+"&q=retitled")
	require.Equal(t, sameQuery.Data.Generation, afterBook.Data.Generation)
	require.True(t, strings.HasPrefix(afterBook.Data.Generation, rebuilt), "no rebuild ran: the cache half is the snapshot's")
	// The overlay's live title is what the filter matched.
	require.Len(t, afterBook.Data.Results, 1)
	require.Equal(t, goldenBookID(1), afterBook.Data.Results[0].Book.ID)
}

// countBuilds wraps the snapshot cache's build with a counter.
func countBuilds(c *reviewSnapshotCache) *atomic.Int64 {
	var n atomic.Int64
	c.mu.Lock()
	orig := c.build
	c.build = func(ctx context.Context, prev *reviewSnapshot) (*reviewSnapshot, error) {
		n.Add(1)
		return orig(ctx, prev)
	}
	c.mu.Unlock()
	return &n
}

// TestReviewQuery_NoBuildFromFilter: once a snapshot exists, filtering over
// an unchanged library starts no build, however many filters run.
func TestReviewQuery_NoBuildFromFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	h.reviewSnap.minInterval = 0 // a rebuild, if anything asked for one, would start at once
	servePage(t, h, "")          // the cold start: the one request that may wait on a build
	builds := countBuilds(h.reviewSnap)
	for _, q := range []string{
		"q=title", "q=/^title/", "hide_runtime=true", "chip=stale", "chip=errors&q=1",
		"hide_multi_book=true", "sort=title", "ids=all", "match_language=true&min_confidence=50", "bucket=unreviewable",
	} {
		servePage(t, h, q)
	}
	time.Sleep(50 * time.Millisecond) // a build would be on a goroutine
	t.Logf("builds started by 10 filters over an unchanged snapshot: %d", builds.Load())
	require.Zero(t, builds.Load())
}

// queryFakeStore serves books from a map and counts how many it was asked for.
type queryFakeStore struct {
	MetadataCacheBookStore
	books map[string]*database.Book
	reads *atomic.Int64
}

func (f queryFakeStore) GetBooksByIDs(ids []string) ([]database.Book, error) {
	f.reads.Add(int64(len(ids)))
	out := make([]database.Book, 0, len(ids))
	for _, id := range ids {
		if b := f.books[id]; b != nil {
			out = append(out, *b)
		}
	}
	return out, nil
}

// ScanPrefix is what a page request reads for the owner's rejections
// (metafetch.LoadAllRejectedCandidates): this fake holds none.
func (f queryFakeStore) ScanPrefix(string) ([]database.KVPair, error) { return nil, nil }

func (f queryFakeStore) GetBookByID(id string) (*database.Book, error) { return f.books[id], nil }

func (f queryFakeStore) GetBookAuthors(string) ([]database.BookAuthor, error) { return nil, nil }

type queryFakeSvc struct{ MetadataCacheFetchService }

// TestReviewQuery_OverlayBoundedAt2000: a query whose overlay finds more than
// overlayRebuildThreshold changed books asks for a rebuild, as the listing
// does, and is served what it has; at the threshold it does not ask.
func TestReviewQuery_OverlayBoundedAt2000(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, changed := range []int{overlayRebuildThreshold, overlayRebuildThreshold + 1} {
		t.Run(strconv.Itoa(changed), func(t *testing.T) {
			rows := make([]queryCaseRow, changed+5)
			ids := make([]string, 0, changed)
			books := map[string]*database.Book{}
			for i := range rows {
				rows[i] = oneTitleRow(fmt.Sprintf("Title %06d", i))
				rows[i].Book.ID = fmt.Sprintf("q%05d", i)
				books[rows[i].Book.ID] = &database.Book{ID: rows[i].Book.ID, Title: rows[i].Book.Title}
				if i < changed {
					ids = append(ids, rows[i].Book.ID)
				}
			}
			snap := snapshotFromCases(t, rows)
			var reads atomic.Int64
			sc := newReviewSnapshotCache(func(context.Context, *reviewSnapshot) (*reviewSnapshot, error) { return snap, nil }, nil)
			sc.minInterval = 0
			h := &MetadataCacheHandler{
				store:             queryFakeStore{books: books, reads: &reads},
				svc:               queryFakeSvc{},
				reviewSnap:        sc,
				booksChangedSince: changedIDs(ids...),
				reviewQuery:       newReviewQueryCache(),
			}
			r, _, _ := servePage(t, h, "limit=3")
			require.Equal(t, len(rows), r.Data.TotalCount)
			require.EqualValues(t, changed, reads.Load(), "the overlay reads the changed books")
			sc.mu.Lock()
			asked := sc.invalGen
			sc.mu.Unlock()
			if changed > overlayRebuildThreshold {
				require.EqualValues(t, 1, asked, "past the threshold the request asks for a rebuild")
			} else {
				require.Zero(t, asked, "at the threshold no rebuild is asked for")
			}
		})
	}
}

// TestReviewQuery_PageCarriesGeneration: every page and ids response names
// the generations it was evaluated at, and is never cached by a client.
func TestReviewQuery_PageCarriesGeneration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	want := fmt.Sprintf("%d.%d", store.MetadataCacheGeneration(), store.LibraryGeneration().Value())
	page, hdr, _ := servePage(t, h, "limit=2")
	require.Equal(t, want, page.Data.Generation)
	require.Equal(t, "no-store", hdr.Get("Cache-Control"))
	require.Len(t, page.Data.Results, 2)
	require.NotNil(t, page.Data.Facets)
	ids, hdr, _ := servePage(t, h, "ids=all")
	require.Equal(t, want, ids.Data.Generation)
	require.Equal(t, "no-store", hdr.Get("Cache-Control"))
	// Page rows are index rows: the evidence fields come from the ids= detail fetch.
	for _, r := range page.Data.Results {
		require.NotNil(t, r.Candidate)
		require.Empty(t, r.Candidate.Description)
		require.Nil(t, r.Candidate.ScoreBreakdown)
		require.NotEmpty(t, r.CandidateHash)
	}
}

// TestReviewQuery_BadFieldIs400: the Title box refuses what the lane refuses,
// with the lane's words.
func TestReviewQuery_BadFieldIs400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	for q, want := range map[string]string{
		"q=author:smith":         "author: only title: filters apply here",
		"q=ident:missing":        "ident: only title: filters apply here",
		"q=-asin:*":              "asin: only title: filters apply here",
		"q=date_added:>-30d":     "date_added: only title: filters apply here",
		"q=modified:2026-01-01":  "modified: only title: filters apply here",
		"q=title:a+extra":        `"extra": mix of title: tokens and bare text — write every part as title:…`,
		"q=title:/a(b/":          "title:/a(b/ — invalid regex",
		"q=/(?=x)/":              "no lookahead",
		"chip=nope":              "chip must be one of",
		"sort=author":            "sort must be",
		"limit=0":                "limit must be",
		"min_confidence=1001":    "min_confidence must be",
		"hide_runtime=maybe":     "hide_runtime must be true or false",
		"ids=" + goldenBookID(1): "ids must be all",
		"bucket=elsewhere":       "bucket must be",
		"pins=true":              "pins is read only with ids=all",
		"q=" + strings.Repeat("a", reviewQueryMaxQBytes+1): "q is 1025 bytes long",
	} {
		code, body, hdr := serveReviewRaw(t, h, "view=page&"+q)
		require.Equal(t, http.StatusBadRequest, code, q)
		var e struct {
			Error string `json:"error"`
			Field string `json:"field"`
		}
		require.NoError(t, json.Unmarshal(body, &e), q)
		require.Contains(t, e.Error, want, q)
		require.Equal(t, "no-store", hdr.Get("Cache-Control"))
		// Only a refusal of the Title pattern names it, so the lane shows any
		// other 400 as a page error rather than under the Title box.
		wantField := ""
		if strings.HasPrefix(q, "q=") {
			wantField = "q"
		}
		require.Equal(t, wantField, e.Field, q)
	}
	// Words the lane reads as free text are not field tokens.
	code, body, _ := serveReviewRaw(t, h, "view=page&q=NOT+foo:bar")
	require.Equal(t, http.StatusOK, code, string(body))
}

// TestReviewQuery_MinConfidenceAcceptsTheLaneLevels: the lane's review levels
// ask for min_confidence 190 (a score is a sum that exceeds 1.0). A cap of 100
// answered every request from a lane on a level with a 400.
func TestReviewQuery_MinConfidenceAcceptsTheLaneLevels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	all, _, _ := servePage(t, h, "limit=500")
	// The threshold applies to matched rows only (score*100 >= threshold), so
	// at each level the list is every row that is not matched plus the matched
	// rows whose score reaches it. The golden scores top out at 0.9, so this
	// test cannot tell 190 from a threshold clamped to 100; the shared cases
	// "min confidence 150 boundary" and "min confidence 190" (scores 1.95 and
	// 1.50, TestReviewQuery_MatchesSharedCases and the lane's parity test) can.
	wantAt := func(threshold float64) []string {
		var out []string
		for _, r := range all.Data.Results {
			if r.Status != "matched" || (r.Candidate != nil && r.Candidate.Score*100 >= threshold) {
				out = append(out, r.Book.ID)
			}
		}
		return out
	}
	for _, v := range []string{"0", "85", "100", "190", "1000"} {
		code, body, _ := serveReviewRaw(t, h, "view=page&limit=500&min_confidence="+v)
		require.Equal(t, http.StatusOK, code, "min_confidence=%s: %s", v, body)
		var page pageResp
		require.NoError(t, json.Unmarshal(body, &page))
		threshold, err := strconv.ParseFloat(v, 64)
		require.NoError(t, err)
		var got []string
		for _, r := range page.Data.Results {
			got = append(got, r.Book.ID)
		}
		require.Equal(t, wantAt(threshold), got, "min_confidence=%s", v)
	}
	require.Less(t, len(wantAt(190)), len(wantAt(85)), "the golden set must tell 85 from 190")
}

// pinsResp is an ids=all&pins=true body.
type pinsResp struct {
	Data struct {
		IDs         []string                          `json:"ids"`
		Pins        map[string]metafetch.CandidatePin `json:"pins"`
		PinsOmitted bool                              `json:"pins_omitted"`
	} `json:"data"`
}

func serveIDsWithPins(t *testing.T, h *MetadataCacheHandler, query string) (pinsResp, map[string]json.RawMessage) {
	t.Helper()
	code, body, _ := serveReviewRaw(t, h, "view=page&ids=all&"+query)
	require.Equal(t, http.StatusOK, code, string(body))
	var r pinsResp
	require.NoError(t, json.Unmarshal(body, &r))
	var raw struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &raw))
	return r, raw.Data
}

// TestReviewQuery_IDsAllPinsAreThePagePins: ids=all&pins=true carries, for
// every listed book with a candidate, the pin a page row of the same
// evaluation would give (its candidate_hash and identity fields), so "select
// all N" applies with the stale-candidate refusal a visible row gets. Books
// with no candidate get no pin, the origin is left to the lane, and a plain
// ids=all is unchanged.
func TestReviewQuery_IDsAllPinsAreThePagePins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	for _, filter := range []string{"", "chip=total", "bucket=unreviewable"} {
		page, _, _ := servePage(t, h, "limit=500&"+filter)
		ids, raw := serveIDsWithPins(t, h, "pins=true&"+filter)
		require.False(t, ids.Data.PinsOmitted, filter)
		require.Len(t, ids.Data.IDs, page.Data.TotalCount, filter)
		withCandidate := 0
		for _, r := range page.Data.Results {
			pin, ok := ids.Data.Pins[r.Book.ID]
			if r.Candidate == nil || r.CandidateHash == "" {
				require.False(t, ok, "%s: %s has no candidate, so no pin", filter, r.Book.ID)
				continue
			}
			withCandidate++
			require.True(t, ok, "%s: %s", filter, r.Book.ID)
			want := metafetch.CandidatePin{ContentHash: r.CandidateHash, Source: r.Candidate.Source,
				Title: r.Candidate.Title, Author: r.Candidate.Author, ASIN: r.Candidate.ASIN,
				ISBN: r.Candidate.ISBN, ISBN10: r.Candidate.ISBN10, ISBN13: r.Candidate.ISBN13}
			require.Equal(t, want, pin, "%s: %s", filter, r.Book.ID)
			require.Empty(t, pin.Origin)
		}
		require.Len(t, ids.Data.Pins, withCandidate, filter)
		require.Contains(t, raw, "pins", filter)
		if filter == "" {
			require.NotZero(t, withCandidate, "the golden set lists rows with candidates")
		}
	}
	_, raw := serveIDsWithPins(t, h, "")
	require.NotContains(t, raw, "pins")
	require.NotContains(t, raw, "pins_omitted")
}

// TestReviewQuery_IDsAllPinsOmittedPastTheApplyCap: a list longer than the
// bulk apply cap could never be applied in one go, so its pins are not sent
// (pins_omitted); the ids still are. pins is not part of the list's key, so
// asking for them costs no second evaluation.
func TestReviewQuery_IDsAllPinsOmittedPastTheApplyCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	prev := config.Get().BulkApplyMaxItems
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = prev }) })

	full, _ := serveIDsWithPins(t, h, "pins=true")
	n := len(full.Data.IDs)
	require.Greater(t, n, 2)
	evaluations := h.reviewQuery.evaluations.Load()

	config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = n - 1 })
	over, raw := serveIDsWithPins(t, h, "pins=true")
	require.True(t, over.Data.PinsOmitted)
	require.NotContains(t, raw, "pins")
	require.Equal(t, full.Data.IDs, over.Data.IDs)

	config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = n })
	at, _ := serveIDsWithPins(t, h, "pins=true")
	require.False(t, at.Data.PinsOmitted)
	require.Equal(t, full.Data.Pins, at.Data.Pins)
	require.Equal(t, evaluations, h.reviewQuery.evaluations.Load(), "pins must not change the list key")
}

// reviewQueryError400 serves q and returns the 400's error text and how long
// the request took.
func reviewQueryError400(t *testing.T, h *MetadataCacheHandler, q string) (string, time.Duration) {
	t.Helper()
	start := time.Now()
	code, body, _ := serveReviewRaw(t, h, "view=page&q="+url.QueryEscape(q))
	took := time.Since(start)
	require.Equal(t, http.StatusBadRequest, code, "%.40s: %s", q, body)
	var e struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &e))
	return e.Error, took
}

// TestReviewQuery_LimitsRefuseQuickly: the three patterns measured at 1.3 s,
// 23.5 s and 2m10s over 40,000 titles before the limits are refused at parse
// time, in milliseconds, with a 400 that says what to change; none of them
// reaches an evaluation.
func TestReviewQuery_LimitsRefuseQuickly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	for _, tc := range []struct{ name, q, want string }{
		{"(.*){1000}", `/(.*){1000}/`, "too complex to run over the library"},
		{"(?:.?){1000}zzz", `/(?:.?){1000}zzz/`, "too complex to run over the library"},
		{"30 KB pattern", "/" + strings.Repeat("(a|b)", 6000) + "/", "q is 30002 bytes long; the limit is 1024"},
		{"300-byte value", strings.Repeat("x", 300), "the limit is 256"},
		{"1033-byte q of short tokens", strings.TrimSpace(strings.Repeat("title:abcd ", 94)), "q is 1033 bytes long; the limit is 1024"},
	} {
		msg, took := reviewQueryError400(t, h, tc.q)
		t.Logf("%s: refused in %s: %s", tc.name, took, msg)
		require.Contains(t, msg, tc.want, tc.name)
		// The guard that no refused pattern is evaluated is the counter below;
		// this bound only tells a parse-time refusal from a scan. 100 ms failed
		// under -race on a loaded CI runner (175 ms for a parse-time refusal),
		// while the patterns it guards against took 1.3 s to 2m10s.
		require.Less(t, took, time.Second, tc.name)
		require.Less(t, len(msg), 400, "a refused value is not echoed in full")
	}
	require.Zero(t, h.reviewQuery.evaluations.Load(), "no refused pattern was evaluated")
	// Just under the q cap, a q of short tokens is still a query.
	code, body, _ := serveReviewRaw(t, h, "view=page&q="+url.QueryEscape(strings.TrimSpace(strings.Repeat("title:abc ", 102))))
	require.Equal(t, http.StatusOK, code, string(body))
}

// longTitleBase is a 40,000-row base whose titles are 85 characters, the
// length the budget's measurements were taken at.
func longTitleBase(t *testing.T) *reviewQueryBase {
	t.Helper()
	snap := syntheticReviewSnapshot(40000, true)
	for i := range snap.rows {
		r := &snap.rows[i]
		title := fmt.Sprintf("%-85s", fmt.Sprintf("The Long Title Of Book Number %06d In A Long Series", i))
		b := snap.books[r.sum.BookID]
		require.NotNil(t, b)
		b.Title, r.title, r.titleFold = title, title, strings.ToLower(title)
	}
	set, err := overlayLiveBooks(snap, nil, nil, changedIDs())
	require.NoError(t, err)
	return newReviewQueryBase(reviewBaseKey{snap: snap}, set, time.Now())
}

// fortySlowTokens is the coordinator's case: 40 negated tokens of an allowed
// but slow pattern (95 instructions of \pL), each one evaluated on every row.
var fortySlowTokens = strings.TrimSpace(strings.Repeat(`-title:/(?:\pL?){45}zzz/ `, 40))

// TestReviewQuery_BudgetIsPerMatch: the budget charges every pattern match,
// so 40 tokens spend it 40 times as fast as one. With a clock that makes
// each match cost exactly 1 ms, a 100 ms budget stops the evaluation after
// exactly 100 matches -- 2 rows and 20 tokens into the third -- whatever the
// row count, and nothing partial is returned.
func TestReviewQuery_BudgetIsPerMatch(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 40,000-row snapshot")
	}
	base := longTitleBase(t)
	q := mustReviewQuery(t, map[string]string{"q": fortySlowTokens})
	require.True(t, q.title.costly())
	var mu sync.Mutex
	clock := time.Unix(0, 0)
	reads := 0
	budget := querygrammar.NewBudgetClock(100*time.Millisecond, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		reads++
		clock = clock.Add(time.Millisecond)
		return clock
	})
	l, err := evaluateReviewQuery(base, q, budget)
	require.Nil(t, l, "a stopped evaluation returns no partial list")
	var slow *querygrammar.TooSlowError
	require.ErrorAs(t, err, &slow)
	require.Equal(t, 200, reads, "100 timed matches (two clock reads each), then no more")
}

// TestReviewQuery_BudgetStopsNearLimit: with the wall clock, the 40-token
// case stops within one match of its budget, where a rows-between-checks
// clock overshot to 1.49 s against 1 s. The bound is loose for -race and a
// loaded machine; TestReviewQuery_BudgetIsPerMatch pins the arithmetic.
func TestReviewQuery_BudgetStopsNearLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 40,000-row snapshot")
	}
	base := longTitleBase(t)
	for _, params := range []map[string]string{
		{"q": fortySlowTokens},
		{"q": `/(?:\pL?){45}zzz/`, "chip": "total"},
		{"q": `/(?:\pL?){45}zzz/`, "chip": "stale"},
	} {
		q := mustReviewQuery(t, params)
		const limit = 100 * time.Millisecond
		budget := querygrammar.NewBudget(limit)
		start := time.Now()
		l, err := evaluateReviewQuery(base, q, budget)
		took := time.Since(start)
		t.Logf("%.40s chip=%s: stopped after %s, pattern time %s (budget %s)", params["q"], params["chip"], took, budget.Spent(), limit)
		require.Nil(t, l)
		var slow *querygrammar.TooSlowError
		require.ErrorAs(t, err, &slow)
		// One match past the limit, normally microseconds; the slack is for
		// a match the scheduler preempted under -race or load.
		// TestReviewQuery_BudgetIsPerMatch pins the arithmetic exactly.
		require.Less(t, budget.Spent(), limit+500*time.Millisecond, "pattern time stops within one match of the budget")
		require.Less(t, took, limit+time.Second, "wall time (loose: -race, load)")
	}
	// Given no budget, the same tokens complete: the refusal was the budget.
	l, err := evaluateReviewQuery(base, mustReviewQuery(t, map[string]string{"q": `/(?:\pL?){45}zzz/`, "chip": "total"}), nil)
	require.NoError(t, err)
	require.Empty(t, l.refs)
}

// TestReviewQuery_BudgetIs400AndNotCached: through the handler, a spent
// budget is a 400 every waiter sees, and it is not stored, so the next
// request evaluates again rather than reading a refusal (or a partial list)
// from the LRU. A query with no regex or glob takes no budget at all.
func TestReviewQuery_BudgetIs400AndNotCached(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	saved := reviewPatternBudget
	reviewPatternBudget = 0 // spent before it starts
	t.Cleanup(func() { reviewPatternBudget = saved })

	for range 2 {
		msg, _ := reviewQueryError400(t, h, "/title/")
		require.Contains(t, msg, "too slow")
		require.Contains(t, msg, "simpler search")
	}
	require.EqualValues(t, 2, h.reviewQuery.evaluations.Load(), "a refusal is never served from the LRU")
	// The budget is the Title pattern's, so the 400 names that field.
	_, body, _ := serveReviewRaw(t, h, "view=page&q="+url.QueryEscape("/title/"))
	var e struct {
		Field string `json:"field"`
	}
	require.NoError(t, json.Unmarshal(body, &e))
	require.Equal(t, "q", e.Field)
	page, _, _ := servePage(t, h, "q=title")
	require.NotZero(t, page.Data.TotalCount, "a substring query is not timed")

	reviewPatternBudget = saved
	page, _, _ = servePage(t, h, "q="+url.QueryEscape("/title/"))
	require.NotZero(t, page.Data.TotalCount)
}

// TestReviewQuery_PatternSlotsFullIs503: with every pattern slot held, a
// regex query waits the slot wait and is a 503 with Retry-After; a substring
// query needs no slot and is served; a freed slot serves the regex.
func TestReviewQuery_PatternSlotsFullIs503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	restore := querygrammar.SetPatternSlotsForTesting(1, 20*time.Millisecond)
	defer restore()
	release, err := querygrammar.AcquirePatternSlot(context.Background())
	require.NoError(t, err)

	code, body, hdr := serveReviewRaw(t, h, "view=page&q="+url.QueryEscape("/title/"))
	require.Equal(t, http.StatusServiceUnavailable, code, string(body))
	require.Equal(t, "2", hdr.Get("Retry-After"))
	require.Contains(t, string(body), "pattern searches")
	code, _, _ = serveReviewRaw(t, h, "view=page&q=title")
	require.Equal(t, http.StatusOK, code, "a substring query takes no slot")

	release()
	code, body, _ = serveReviewRaw(t, h, "view=page&q="+url.QueryEscape("/title/"))
	require.Equal(t, http.StatusOK, code, string(body))
}

// TestReviewQuery_ConcurrentIdenticalRequestsShareOneEvaluation: identical
// requests arriving together run one evaluation (singleflight, then the LRU),
// and different filters in parallel each run their own over one shared base.
func TestReviewQuery_ConcurrentIdenticalRequestsShareOneEvaluation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	servePage(t, h, "chip=total") // the cold start
	before := h.reviewQuery.evaluations.Load()

	var wg sync.WaitGroup
	totals := make([]int, 16)
	for i := range totals {
		wg.Go(func() {
			q := "hide_runtime=true&q=title"
			if i%2 == 1 {
				q = "sort=confidence&ids=all"
			}
			r, _, _ := servePage(t, h, q)
			totals[i] = r.Data.TotalCount + r.Data.Total
		})
	}
	wg.Wait()
	require.EqualValues(t, 2, h.reviewQuery.evaluations.Load()-before)
	require.EqualValues(t, 1, h.reviewQuery.bases.Load())
	for i := 2; i < len(totals); i++ {
		require.Equal(t, totals[i%2], totals[i])
	}
}

// TestReviewQuery_400BodyDoesNotEchoTheValue: the whole 400 body for a long
// bad value repeats at most 64 bytes of it, whether the value is a title:
// token or bare text.
func TestReviewQuery_400BodyDoesNotEchoTheValue(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	unclosed := "/" + strings.Repeat("ab", 101)                        // 203 bytes
	complexRe := "/(?:\\pL?){245}zzz" + strings.Repeat("q", 222) + "/" // 240 bytes
	badParen := "/(" + strings.Repeat("c", 238) + "/"                  // 241 bytes
	for _, v := range []string{unclosed, complexRe, badParen} {
		for _, q := range []string{v, "title:" + v} {
			code, body, _ := serveReviewRaw(t, h, "view=page&q="+url.QueryEscape(q))
			require.Equal(t, http.StatusBadRequest, code, "%.40s: %s", q, body)
			n := longestEcho(string(body), v)
			t.Logf("%d bytes -> body echoes %d: %s", len(q), n, body)
			require.LessOrEqual(t, n, 64, string(body))
		}
	}
}

// longestEcho is the length of the longest run of input that msg repeats.
func longestEcho(msg, input string) int {
	best := 0
	for i := range input {
		for j := i + best + 1; j <= len(input); j++ {
			if !strings.Contains(msg, input[i:j]) {
				break
			}
			best = j - i
		}
	}
	return best
}

// TestCompileReviewTitleFilter_ErrorsDoNotEchoLongInput: the errors for another
// field name and for bare text mixed with title: tokens name at most 64 bytes
// of what the caller typed, however long (q is capped at 1,024 bytes).
func TestCompileReviewTitleFilter_ErrorsDoNotEchoLongInput(t *testing.T) {
	long := strings.Repeat("w", 900)
	for _, q := range []string{long + ":a", "title:a " + long} {
		_, err := compileReviewTitleFilter(q)
		if err == nil {
			t.Fatalf("%.20s...: no error", q)
		}
		if len(err.Error()) > 300 {
			t.Errorf("%.20s...: error is %d bytes", q, len(err.Error()))
		}
	}
}

// TestReviewQuery_IdentityStaleRowMatchesTheListing: the server-side query and
// the listing endpoint run one derivation (buildReviewableRows), so a pending
// book whose row is marked Stale is dropped from the reviewable rows by both,
// counted under the same cause, and a reviewed book with the same mark keeps
// its verdict row in both.
func TestReviewQuery_IdentityStaleRowMatchesTheListing(t *testing.T) {
	pending := oneTitleRow("Retitled Pending")
	pending.Book.ID, pending.Status = "i01", unreviewableStatusIdentityStale
	applied := oneTitleRow("Retitled Applied")
	applied.Book.ID, applied.Status = "i02", reviewStatusApplied
	done := "matched"
	applied.ReviewStatus = &done
	snap := snapshotFromCases(t, []queryCaseRow{pending, applied})
	// The applied row carries the same Stale mark on its summary.
	snap.rows[1].sum.Stale = true
	base := baseFromSnapshot(t, snap)

	require.Equal(t, 1, base.rows.identityStale)
	require.Len(t, base.rows.reviewable, 1, "only the reviewed book stays reviewable")
	require.Equal(t, "i02", base.rows.reviewable[0].row.sum.BookID)
	require.Len(t, base.rows.unreviewable, 1)
	require.Equal(t, unreviewableStatusIdentityStale, base.rows.unreviewable[0].status)

	sum := base.rows.summary(&base.set)
	require.Equal(t, 1, sum["unreviewable"])
	require.Equal(t, 1, sum["unreviewable_by_cause"].(gin.H)["identity_stale"])

	l := mustEvaluate(t, base, mustReviewQuery(t, map[string]string{"chip": "identity_stale"}))
	require.Equal(t, []string{"i01"}, listIDs(l))
}

// TestReviewSearchFields_MatchSearchParser: the server's copy of the search
// parser's field list (reviewSearchFields) equals web/src/utils/searchParser.ts
// SEARCH_FIELDS, both ways. A name only the client knows is read by the
// client as a field filter and by the server as title text, so the two
// disagree on what the Title box holds; that is how ident and asin went
// missing here when the Library learned them.
func TestReviewSearchFields_MatchSearchParser(t *testing.T) {
	path, err := filepath.Abs("../../../web/src/utils/searchParser.ts")
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	// Fatal, never Skip: a moved file must fail here, not silently stop
	// checking (same rule as filter_field_conformance_test.go).
	require.NoErrorf(t, err, "cannot read %s; if the file moved, update this path", path)
	block := regexp.MustCompile(`(?s)export const SEARCH_FIELDS[^=]*=\s*\[(.*?)\]`).FindSubmatch(raw)
	require.NotNil(t, block, "SEARCH_FIELDS array not found in %s", path)
	ui := map[string]struct{}{}
	for _, m := range regexp.MustCompile(`'([a-z0-9_]+)'`).FindAllSubmatch(block[1], -1) {
		ui[string(m[1])] = struct{}{}
	}
	require.NotEmpty(t, ui, "parsed SEARCH_FIELDS but found no names: the regex no longer matches the file")
	for f := range ui {
		require.Truef(t, isReviewSearchField(f), "%s is in SEARCH_FIELDS but not in reviewSearchFields", f)
	}
	for f := range reviewSearchFields {
		_, ok := ui[f]
		require.Truef(t, ok, "%s is in reviewSearchFields but not in SEARCH_FIELDS", f)
	}
}

// TestReviewPage_CarriesTheApplyCap: the page response states the bulk apply
// cap the server enforces (bulk_apply_max_items), so the lane never needs
// GET /config (settings permission) to learn it.
func TestReviewPage_CarriesTheApplyCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	prev := config.Get().BulkApplyMaxItems
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = prev }) })

	for _, tc := range []struct{ configured, want int }{{0, applycap.Effective(0)}, {37, 37}} {
		config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = tc.configured })
		code, body, _ := serveReviewRaw(t, h, "view=page&limit=5")
		require.Equal(t, http.StatusOK, code, string(body))
		var got struct {
			Data struct {
				Cap *int `json:"bulk_apply_max_items"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &got))
		require.NotNil(t, got.Data.Cap, "the page must state the cap: %s", body)
		require.Equal(t, tc.want, *got.Data.Cap, "configured %d", tc.configured)
	}
}

// TestReviewPage_CountsUnderPageAndIDsAll: a view=page request is recorded
// under view="page" whatever it answers (a page, a refusal), and an id list
// under view="ids_all", so the "<3s" target panel sees every page request.
func TestReviewPage_CountsUnderPageAndIDsAll(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	reg := metricstest.Registry(t)
	page, ids := reviewRequestCount(t, reg, metrics.ReviewViewPage), reviewRequestCount(t, reg, metrics.ReviewViewIDsAll)

	for _, q := range []string{"view=page&limit=5", "view=page&limit=5&offset=5", "view=page&limit=0"} {
		serveReviewRaw(t, h, q) // the last is a 400: still a page request
	}
	require.Equal(t, page+3, reviewRequestCount(t, reg, metrics.ReviewViewPage))
	require.Equal(t, ids, reviewRequestCount(t, reg, metrics.ReviewViewIDsAll), "no id list was asked for")

	serveReviewRaw(t, h, "view=page&ids=all")
	require.Equal(t, ids+1, reviewRequestCount(t, reg, metrics.ReviewViewIDsAll))
	require.Equal(t, page+3, reviewRequestCount(t, reg, metrics.ReviewViewPage), "an id list is not a page")
}

// serveSelection posts a selection check: the filter is the query string, the
// ids the body.
func serveSelection(t testing.TB, h *MetadataCacheHandler, query string, ids []string) (int, []byte) {
	t.Helper()
	// The selection check answers 503 while the first snapshot builds (see
	// TestReviewSelectionCheck_ColdSnapshotAnswers503WithRetryAfter), so the
	// handlers under test are warmed first, as the server does at startup.
	// Warmed only while cold, not rebuilt on every call of a test.
	if sc := h.reviewSnap; sc != nil {
		sc.mu.Lock()
		cold := sc.snap == nil
		sc.mu.Unlock()
		if cold {
			require.NoError(t, h.WarmReviewSnapshot(context.Background()))
		}
	}
	raw, err := json.Marshal(map[string]any{"ids": ids})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = asOwner(httptest.NewRequest(http.MethodPost, "/api/v1/audiobooks/metadata/cache/review/selection?"+query, strings.NewReader(string(raw))))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ReviewSelectionCheck(c)
	return w.Code, w.Body.Bytes()
}

type selectionResp struct {
	Data struct {
		Matching    []string `json:"matching"`
		NotMatching []string `json:"not_matching"`
		Unknown     []string `json:"unknown"`
		Generation  string   `json:"generation"`
	} `json:"data"`
}

// TestReviewQuery_BucketAnyIsRefusedOnThePage: bucket=any belongs to the
// selection check; a page or an id list of both buckets is not a request the
// server answers.
func TestReviewQuery_BucketAnyIsRefusedOnThePage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	for _, q := range []string{"view=page&bucket=any", "view=page&ids=all&bucket=any"} {
		code, body, _ := serveReviewRaw(t, h, q)
		require.Equal(t, http.StatusBadRequest, code, string(body))
	}
}

// TestReviewSelectionCheck_ClassifiesTheSelectionAgainstTheFilter: with
// bucket=any the filter is the Title only, over both buckets; a selected book
// the Title lists matches, one of either bucket it does not list is
// not_matching, and an id the review set does not hold is unknown. The
// response is as big as the selection.
func TestReviewSelectionCheck_ClassifiesTheSelectionAgainstTheFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	reviewable, _, _ := servePage(t, h, "ids=all")
	unreviewable, _, _ := servePage(t, h, "ids=all&bucket=unreviewable")
	require.GreaterOrEqual(t, len(reviewable.Data.IDs), 2)
	require.NotEmpty(t, unreviewable.Data.IDs)
	keep, other, unrev := reviewable.Data.IDs[0], reviewable.Data.IDs[1], unreviewable.Data.IDs[0]
	keepTitle := titleOfID(t, h, keep)

	code, body := serveSelection(t, h, "bucket=any&q="+url.QueryEscape(keepTitle), []string{unrev, keep, other, "not-in-the-review-set", keep})
	require.Equal(t, http.StatusOK, code, string(body))
	var got selectionResp
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, []string{keep}, got.Data.Matching)
	require.Equal(t, []string{unrev, other}, got.Data.NotMatching, "both buckets count as known, in the order sent, duplicates once")
	require.Equal(t, []string{"not-in-the-review-set"}, got.Data.Unknown)
	require.NotEmpty(t, got.Data.Generation)
}

// The default bucket is the reviewable one under the page's full filter, and
// an unreviewable book is then outside the universe: unknown, not
// not_matching, which is what lets the lane leave it selected when a chip is
// left.
func TestReviewSelectionCheck_ReviewableBucketUsesTheFullFilterAndLeavesOthersUnknown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	all, _, _ := servePage(t, h, "ids=all")
	unreviewable, _, _ := servePage(t, h, "ids=all&bucket=unreviewable")
	filtered, _, _ := servePage(t, h, "ids=all&hide_no_match=true")
	hidden := ""
	for _, id := range all.Data.IDs {
		if !slices.Contains(filtered.Data.IDs, id) {
			hidden = id
			break
		}
	}
	require.NotEmpty(t, hidden, "the fixture has a no-match row for hide_no_match to hide")
	shown, unrev := filtered.Data.IDs[0], unreviewable.Data.IDs[0]

	code, body := serveSelection(t, h, "hide_no_match=true", []string{shown, hidden, unrev})
	require.Equal(t, http.StatusOK, code, string(body))
	var got selectionResp
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, []string{shown}, got.Data.Matching)
	require.Equal(t, []string{hidden}, got.Data.NotMatching)
	require.Equal(t, []string{unrev}, got.Data.Unknown)
}

// The selection is bounded by the apply cap (a selection above it could not be
// applied, so checking it is never needed), a chip is refused, a bad body is a
// 400, and every request is recorded under view="selection".
func TestReviewSelectionCheck_RefusalsAndMetric(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	reg := metricstest.Registry(t)
	prev := config.Get().BulkApplyMaxItems
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = prev }) })
	config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = 2 })
	before := reviewRequestCount(t, reg, metrics.ReviewViewSelection)

	code, body := serveSelection(t, h, "", []string{"a", "b", "c"})
	require.Equal(t, http.StatusUnprocessableEntity, code, string(body))
	require.Contains(t, string(body), "SELECTION_TOO_LARGE")
	code, body = serveSelection(t, h, "", []string{"a", "b"})
	require.Equal(t, http.StatusOK, code, string(body))
	code, _ = serveSelection(t, h, "chip=matched", []string{"a"})
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = serveSelection(t, h, "bucket=elsewhere", []string{"a"})
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = serveSelection(t, h, "q=title%3A%2Fa%28b%2F", []string{"a"})
	require.Equal(t, http.StatusBadRequest, code, "a Title the server cannot compile is the Title error")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = asOwner(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("{not json")))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ReviewSelectionCheck(c)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, before+6, reviewRequestCount(t, reg, metrics.ReviewViewSelection))
}

func titleOfID(t testing.TB, h *MetadataCacheHandler, id string) string {
	t.Helper()
	code, body, _ := serveReviewRaw(t, h, "view=page&limit=500")
	require.Equal(t, http.StatusOK, code)
	var r pageResp
	require.NoError(t, json.Unmarshal(body, &r))
	for _, row := range r.Data.Results {
		if row.Book.ID == id {
			return row.Book.Title
		}
	}
	t.Fatalf("book %s not on the page", id)
	return ""
}

// TestReviewPage_IDsAllCarriesTheApplyCap: an id list states the cap the way a
// page does, so the lane that selects "all N" holds the server's limit even
// when its last page predates a config change.
func TestReviewPage_IDsAllCarriesTheApplyCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	prev := config.Get().BulkApplyMaxItems
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = prev }) })
	config.SetForTest(func(c *config.Config) { c.BulkApplyMaxItems = 37 })
	_, body, _ := serveReviewRaw(t, h, "view=page&ids=all")
	var got struct {
		Data struct {
			Cap *int `json:"bulk_apply_max_items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	require.NotNil(t, got.Data.Cap, string(body))
	require.Equal(t, 37, *got.Data.Cap)
}

// scanFakeStore counts and can fail the owner-rejection scan.
type scanFakeStore struct {
	MetadataCacheBookStore
	scans int
	err   error
}

func (f *scanFakeStore) ScanPrefix(prefix string) ([]database.KVPair, error) {
	f.scans++
	return nil, f.err
}

// TestReviewPage_RejectionScanOnlyForPagesWithReviewableRows: the one scan of
// the owner's rejections is skipped when the page lists no reviewable row (an
// unreviewable chip, an offset past the end), and a failed scan is reported as
// owner_rejections_unavailable instead of as rows nobody rejected.
func TestReviewPage_RejectionScanOnlyForPagesWithReviewableRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	fake := &scanFakeStore{MetadataCacheBookStore: store}
	h.store = fake
	unavailable := func(query string) bool {
		code, body, _ := serveReviewRaw(t, h, query)
		require.Equal(t, http.StatusOK, code, string(body))
		var got struct {
			Data struct {
				Unavailable bool `json:"owner_rejections_unavailable"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(body, &got))
		return got.Data.Unavailable
	}

	require.False(t, unavailable("view=page&limit=5"))
	require.Equal(t, 1, fake.scans, "a page of reviewable rows reads the rejections once")
	before := fake.scans
	require.False(t, unavailable("view=page&bucket=unreviewable&limit=5"))
	require.False(t, unavailable("view=page&limit=5&offset=100000"))
	require.Equal(t, before, fake.scans, "a page with no reviewable row does not scan")

	fake.err = errors.New("disk")
	require.True(t, unavailable("view=page&limit=5"), "a failed scan says the marks are missing")
	require.False(t, unavailable("view=page&bucket=unreviewable&limit=5"), "nothing to mark, nothing missing")
}

// selectionErrCode is the "code" of an error body (the exact code, not a
// substring of the message: a Contains passes for a body that merely mentions it).
func selectionErrCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out.Code
}

// The selection check never waits on a cold snapshot build: while the first
// build runs it answers 503 + Retry-After at once, and once the build is done
// it answers normally. (The page endpoint still waits, as before.)
func TestReviewSelectionCheck_ColdSnapshotAnswers503WithRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	snap := snapshotFromCases(t, []queryCaseRow{})
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	sc := newReviewSnapshotCache(func(context.Context, *reviewSnapshot) (*reviewSnapshot, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return snap, nil
	}, nil)
	h := &MetadataCacheHandler{store: queryFakeStore{books: map[string]*database.Book{}, reads: new(atomic.Int64)}, svc: queryFakeSvc{}, reviewSnap: sc, reviewQuery: newReviewQueryCache()}

	raw, err := json.Marshal(map[string]any{"ids": []string{"a"}})
	require.NoError(t, err)
	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = asOwner(httptest.NewRequest(http.MethodPost, "/x?bucket=any", strings.NewReader(string(raw))))
		c.Request.Header.Set("Content-Type", "application/json")
		h.ReviewSelectionCheck(c)
		return w
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- post() }()
	select {
	case w := <-done:
		require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
		require.NotEmpty(t, w.Header().Get("Retry-After"))
		require.Equal(t, "REVIEW_SNAPSHOT_BUILDING", selectionErrCode(t, w), w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("the selection check waited on the cold build")
	}
	<-started
	close(release)
	require.Eventually(t, func() bool {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		return sc.snap != nil
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, http.StatusOK, post().Code)
}

// A failed cold build backs off; the selection check must answer that as a
// 503 with the remaining wait (at least 1s) and its own code, not a 500 that
// makes the lane drop the selection.
func TestReviewSelectionCheck_FailedColdBuildAnswers503WithRemainingBackoff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	built := make(chan struct{})
	sc := newReviewSnapshotCache(func(context.Context, *reviewSnapshot) (*reviewSnapshot, error) {
		defer close(built)
		return nil, errors.New("store unavailable")
	}, nil)
	sc.failBackoff = 90 * time.Second
	h := &MetadataCacheHandler{store: queryFakeStore{books: map[string]*database.Book{}, reads: new(atomic.Int64)}, svc: queryFakeSvc{}, reviewSnap: sc, reviewQuery: newReviewQueryCache()}
	raw, err := json.Marshal(map[string]any{"ids": []string{"a"}})
	require.NoError(t, err)
	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = asOwner(httptest.NewRequest(http.MethodPost, "/x?bucket=any", strings.NewReader(string(raw))))
		c.Request.Header.Set("Content-Type", "application/json")
		h.ReviewSelectionCheck(c)
		return w
	}
	post() // starts the build (answers "building" or already the failure)
	<-built
	require.Eventually(t, func() bool {
		sc.mu.Lock()
		defer sc.mu.Unlock()
		return sc.failErr != nil && sc.inflight == nil
	}, 5*time.Second, 5*time.Millisecond)

	w := post()
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, "REVIEW_SNAPSHOT_BACKOFF", selectionErrCode(t, w), w.Body.String())
	wait, err := strconv.Atoi(w.Header().Get("Retry-After"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, wait, 80, "the remaining backoff, not a fixed value")
	require.LessOrEqual(t, wait, 90)
}

func TestChunkDigest_LengthPrefixedAndOrderIndependent(t *testing.T) {
	d := func(ids []string, mode string, wb bool, pins map[string]metafetch.CandidatePin) string {
		return chunkDigest(ids, mode, wb, pins)
	}
	require.Equal(t, d([]string{"a", "b"}, "", true, nil), d([]string{"b", "a"}, "", true, nil))
	require.NotEqual(t, d([]string{"a\x00b"}, "", true, nil), d([]string{"a", "b"}, "", true, nil), "a NUL inside an id cannot fake a split")
	require.NotEqual(t, d([]string{"ab", "c"}, "", true, nil), d([]string{"a", "bc"}, "", true, nil))
	require.NotEqual(t, d([]string{"a"}, "", true, nil), d([]string{"a"}, "replace", true, nil))
	require.NotEqual(t, d([]string{"a"}, "", true, nil), d([]string{"a"}, "", false, nil))
	require.NotEqual(t, d([]string{"a"}, "", true, nil), d([]string{"a"}, "", true, map[string]metafetch.CandidatePin{"a": {Origin: "review_bulk"}}))
}

// liveRuntimeRow is one reviewable fixture row for the live transcription
// runtime verdict: the book's transcribed title matches the candidate's, the
// book's measured runtime is bookSec (0 = unmeasured), and the candidate is the
// 10-hour edition.
func liveRuntimeRow(id string, bookSec int, boosted bool, stamp *metafetch.TranscriptionRuntimeCheck) queryCaseRow {
	var fr queryCaseRow
	fr.Bucket, fr.Status = reviewBucketReviewable, reviewStatusMatched
	fr.Book.ID, fr.Book.Title = id, "Title "+id
	fr.Book.DurationSeconds = bookSec
	fr.Book.TranscribedTitle = "Year One"
	fr.Candidate = &metafetch.MetadataCandidate{
		Source: "Audible", Score: 0.9, Title: "Year One", Author: "Bruce Wayne", ASIN: "B0" + id,
		DurationSec: 36000, TranscriptionBoosted: boosted, TranscriptionRuntimeCheck: stamp,
	}
	return fr
}

// TestReviewQuery_TranscriptionFiltersUseLiveRuntimeVerdict: the review's
// chip, its "transcription runtime flagged" filter and its "transcription
// matched" filter judge a row by the book's files NOW, as the apply gate does,
// not by the stamp the search left on the cached candidate.
func TestReviewQuery_TranscriptionFiltersUseLiveRuntimeVerdict(t *testing.T) {
	rows := []queryCaseRow{
		// An old cached row: no stamp at all, files are a 3h fragment.
		liveRuntimeRow("old-fragment", 10800, false, nil),
		// Stamped boosted by an older search, but the files are a fragment.
		liveRuntimeRow("stale-boost", 10800, true, nil),
		// Stamped as flagged, but the runtime has been measured since and agrees.
		liveRuntimeRow("healed", 36100, false, &metafetch.TranscriptionRuntimeCheck{Verdict: metafetch.TranscriptionRuntimeFragment, Detail: "stale stamp", LocalSec: 10800, CandSec: 36000}),
		// No runtime measured: unverified, not matched.
		liveRuntimeRow("unmeasured", 0, true, nil),
	}
	snap := snapshotFromCases(t, rows)
	base := baseFromSnapshot(t, snap)

	flagged := mustEvaluate(t, base, mustReviewQuery(t, map[string]string{"transcription_runtime_flagged": "true"}))
	require.Equal(t, []string{"old-fragment", "stale-boost", "unmeasured"}, listIDs(flagged))

	matched := mustEvaluate(t, base, mustReviewQuery(t, map[string]string{"transcription_matched": "true"}))
	require.Equal(t, []string{"healed"}, listIDs(matched))

	// The row response carries the live check, so the chip shows it for an
	// old cached row, and a healed row's stale stamp is gone.
	byID := map[string]metabatch.CandidateResult{}
	for i := range base.rows.reviewable {
		r := &base.rows.reviewable[i]
		byID[r.row.sum.BookID] = r.pageResult(r.row.book, time.Time{})
	}
	old := byID["old-fragment"].Candidate
	require.NotNil(t, old.TranscriptionRuntimeCheck)
	require.Equal(t, metafetch.TranscriptionRuntimeFragment, old.TranscriptionRuntimeCheck.Verdict)
	require.False(t, old.TranscriptionBoosted)
	require.False(t, byID["stale-boost"].Candidate.TranscriptionBoosted)
	require.Equal(t, metafetch.TranscriptionRuntimeUnknown, byID["unmeasured"].Candidate.TranscriptionRuntimeCheck.Verdict)
	healed := byID["healed"].Candidate
	require.Nil(t, healed.TranscriptionRuntimeCheck)
	require.False(t, healed.TranscriptionBoosted, "an unstamped healed row is not boosted by the response; the matched filter confirms it live")

	// The shared fixture's flagged row (b05) carries the exact verdict the
	// live gate computes for it.
	f := loadQueryCases(t)
	fixBase := baseFromSnapshot(t, snapshotFromCases(t, f.Rows))
	for i := range fixBase.rows.reviewable {
		r := &fixBase.rows.reviewable[i]
		if r.row.sum.BookID != "b05" {
			continue
		}
		confirms, chk := r.liveRuntimeCheck()
		require.True(t, confirms)
		require.NotNil(t, chk)
		stamp := r.row.cand.TranscriptionRuntimeCheck
		require.Equal(t, stamp.Verdict, chk.Verdict)
		require.Equal(t, stamp.Detail, chk.Detail)
	}
}

// TestReviewQuery_ThresholdsMonotonicWithHideMultiBook pins the owner report of
// 2026-10-29 (nothing at minimum score 150, 40 rows at 200): with
// hide_multi_book on, loosening a threshold (minimum score, hide_runtime,
// has_transcription, transcription_matched) must never remove a row. Groups
// used to be counted after those filters, so loosening one let a second book
// join a group and hid the first. Each pair below shares a candidate and the
// threshold under test separates the two books.
func TestReviewQuery_ThresholdsMonotonicWithHideMultiBook(t *testing.T) {
	mk := func(id string, score float64, asin string, edit func(*queryCaseRow)) queryCaseRow {
		fr := queryCaseRow{Bucket: reviewBucketReviewable, Status: reviewStatusMatched}
		fr.Book.ID, fr.Book.Title = id, "Title "+id
		fr.Candidate = &metafetch.MetadataCandidate{Source: "Audible", Score: score, Title: "Work " + asin, Author: "Bruce Wayne", ASIN: asin}
		if edit != nil {
			edit(&fr)
		}
		return fr
	}
	transcribed := func(fr *queryCaseRow) {
		fr.Book.TranscribedTitle = "Work"
		fr.Candidate.TranscriptionBoosted = true
	}
	rows := []queryCaseRow{
		// score pair: only joker-a reaches 190.
		mk("joker-a", 1.95, "B0JOKER001", nil),
		mk("joker-b", 1.60, "B0JOKER001", nil),
		// runtime pair: riddler-b's runtime differs by far more than the warn limit.
		mk("riddler-a", 1.95, "B0RIDDLE01", nil),
		mk("riddler-b", 1.95, "B0RIDDLE01", func(fr *queryCaseRow) { fr.Candidate.DurationDeltaSec = 100000 }),
		// transcription pair: only scarecrow-a has a transcription that matches.
		mk("scarecrow-a", 1.95, "B0SCARE001", transcribed),
		mk("scarecrow-b", 1.95, "B0SCARE001", nil),
		// singles that every filter above can separate, so the lists are not empty.
		mk("hush", 1.95, "B0HUSH0001", transcribed),
		mk("penguin", 1.60, "B0PENGU001", nil),
	}
	base := baseFromSnapshot(t, snapshotFromCases(t, rows))
	list := func(extra map[string]string) []string {
		params := map[string]string{"hide_multi_book": "true"}
		maps.Copy(params, extra)
		return listIDs(mustEvaluate(t, base, mustReviewQuery(t, params)))
	}
	steps := []struct {
		name         string
		tight, loose map[string]string
	}{
		{"min_confidence 190 -> 150", map[string]string{"min_confidence": "190"}, map[string]string{"min_confidence": "150"}},
		{"min_confidence 150 -> 0", map[string]string{"min_confidence": "150"}, nil},
		{"hide_runtime on -> off", map[string]string{"hide_runtime": "true"}, nil},
		{"has_transcription on -> off", map[string]string{"has_transcription": "true"}, nil},
		{"transcription_matched on -> off", map[string]string{"transcription_matched": "true"}, nil},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			tight, loose := list(st.tight), list(st.loose)
			require.Subset(t, loose, tight, "a looser filter must list a superset")
		})
	}
	// The hidden groups stay hidden at every setting, and the singles show.
	require.Equal(t, []string{"hush"}, list(map[string]string{"min_confidence": "190"}))
	require.ElementsMatch(t, []string{"hush", "penguin"}, list(nil))
}

func TestReviewList_ClientGone(t *testing.T) {
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	for _, q := range []string{"view=page", "view=page&ids=all", "all=true"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		ctx, cancel := context.WithCancel(context.Background())
		c.Request = asOwner(httptest.NewRequestWithContext(ctx, http.MethodGet, "/review?"+q, nil))
		cancel()
		h.GetCacheReviewResults(c)
		require.Equal(t, 499, w.Code)
		require.Empty(t, w.Body.String())
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = asOwner(httptest.NewRequest(http.MethodGet, "/review", nil))
	reviewReadError(c, "snapshot expired", context.DeadlineExceeded)
	require.Equal(t, 500, w.Code)
}

// TestReviewQuery_SeveralBooksLeftOut: a pending book whose files are several
// whole books is not in the list under any filter, is counted in the facet,
// and does not group with (and so hide) the real book sharing its candidate.
func TestReviewQuery_SeveralBooksLeftOut(t *testing.T) {
	shelf := liveRuntimeRow("shelf", 99600, false, nil)
	real := liveRuntimeRow("real", 33700, false, nil)
	real.Candidate.ASIN = shelf.Candidate.ASIN // both matched to book 1
	base := baseFromSnapshot(t, snapshotFromCases(t, []queryCaseRow{shelf, real}))
	for i := range base.rows.reviewable {
		if r := &base.rows.reviewable[i]; r.row.sum.BookID == "shelf" {
			r.row.files.Runtime.SeparateBooks = 3
		}
	}
	for _, params := range []map[string]string{{}, {"hide_multi_book": "true"}} {
		l := mustEvaluate(t, base, mustReviewQuery(t, params))
		require.Equal(t, []string{"real"}, listIDs(l), "params %v", params)
		require.Equal(t, 1, l.severalBooksHidden)
	}
}
