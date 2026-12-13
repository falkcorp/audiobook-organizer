// file: internal/books/cutover_search_index_test.go
// guid: 16e92c6c-9d6a-4b48-8214-76da79f213a0

package books

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	"github.com/falkcorp/mediacore/storage/index"
)

// TestBooksIndexRebuiltAtCutover is the flip half of the spec test (05-search;
// scope C §4, I1). The native half (searchindex/cutover_test.go) runs books'
// index on coretest's engine; this one boots the R0 corpus through the real
// composition (app.New, then Run, with M6 registered) and shows, on that boot:
//
//  1. books' index is opened by the kernel's engine at
//     <db parent>/index/books/books.bleve, not anywhere coretest would put it;
//  2. before Run starts the queued rebuild the index is Rebuilding and search
//     is served degraded: books' service answers every recorded query from the
//     store scan (HEAD's substring fallback), with no error, and never as an
//     empty library;
//  3. once the rebuild has run, every recorded query answers the book set R0
//     answered through books' service path (GetAudiobooksPage: Translate,
//     the per-user pass, Dispose, the filter layer), not through raw
//     index.Query, so the "^The " regular expression is checked too;
//  4. HEAD's library.bleve is left byte for byte as R0 wrote it (R3 deletes it,
//     not the boot).
func TestBooksIndexRebuiltAtCutover(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the composition on the R2 corpus (extraction-gates r2-cutover-suite)")
	}
	c := r0Corpus(t)
	oracle := searchindextest.LoadOracle(t, filepath.Join(c.answers, "search.json"))
	require.NotEmpty(t, oracle.Queries, "the search oracle records no query")

	work := copyCorpus(t, c)
	headIndex := filepath.Join(work, "db", "library.bleve")
	before := bleveTreeHash(t, headIndex)
	edit, opt := cutoverBootConfig(t, work)

	// search answers a recorded query through books' service, the one the
	// /api/v1/audiobooks handler calls, over the booted store and the server's
	// searcher, with the handler's filters for the recorded request
	// (sort_by=title, sort_order=asc, quarantined books hidden).
	search := func(t *testing.T, c *composed, text string) ([]string, error) {
		t.Helper()
		svc := audiobooks.NewAudiobookService(c.store)
		svc.SetSearchIndex(c.srv.SearchIndex())
		books, _, _, err := svc.GetAudiobooksPage(t.Context(), 100, 0, text, nil, nil,
			audiobooks.ListFilters{SortBy: "title", SortOrder: "asc", ExcludeQuarantined: true})
		ids := make([]string, 0, len(books))
		for _, b := range books {
			ids = append(ids, b.ID)
		}
		slices.Sort(ids)
		return ids, err
	}

	r := runComposedIn(t, filepath.Join(work, "state"), edit, nil, opt, func(c *composed) {
		sr := c.srv.SearchIndex()
		require.NotNil(t, sr, "the books module handed the server no index")
		// 2. Degraded meanwhile: nothing has run the queued rebuild yet.
		require.Equal(t, index.Rebuilding, sr.State(), "a fresh index of the new engine must be rebuilding before Run")
		require.False(t, sr.Searchable(), "a rebuilding index must not answer searches")
		for _, q := range oracle.Queries {
			got, err := search(t, c, q.Text)
			require.NoErrorf(t, err, "search=%q while the index rebuilds", q.Text)
			if q.Text == "" {
				require.Equalf(t, q.Want, got, "the degraded empty search must list the whole library")
			}
			// HEAD's fallback is a substring scan: it reads "^The " as the
			// literal text, never as a regular expression, so it answers that
			// one empty, exactly as HEAD did while library.bleve rebuilt. Every
			// plain-text query must find what R0 found.
			if len(q.Want) > 0 && !strings.HasPrefix(q.Text, "^") {
				require.NotEmptyf(t, got, "search=%q answered empty while the index rebuilds; R0 answered %v", q.Text, q.Want)
			}
		}
	})

	// 1. The kernel's index directory, beside the database.
	path := filepath.Join(work, "db", "index", "books", "books.bleve")
	_, err := os.Stat(path)
	require.NoErrorf(t, err, "books' index is not at <db parent>/index/books/books.bleve")

	// The rebuild the engine queued runs under Run. R0's writer left the
	// executor paused (the corpus' pause marker, carried by the tasks
	// cutover), and a paused executor dispatches nothing, the rebuild
	// included: the operator's unpause, through core's route as the corpus
	// admin, is what lets it run.
	require.Contains(t, r.newLog.String(), "full-text index rebuild queued", "the kernel did not log queueing the rebuild")
	r2OperatorUnpause(t, r)
	sr := r.srv.SearchIndex()
	deadline := time.Now().Add(30 * time.Second)
	for sr.State() != index.Ready {
		require.NotEqual(t, index.Degraded, sr.State(), "books' index went degraded during the rebuild")
		require.Truef(t, time.Now().Before(deadline), "books' index is still %v after 30s; the boot's index log:\n%s", sr.State(), indexLogLines(r.newLog.String()))
		time.Sleep(20 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	n, err := sr.Count(ctx)
	require.NoError(t, err)
	live, err := r.store.CountAllBooks()
	require.NoError(t, err)
	require.EqualValues(t, live, n, "the rebuilt index does not hold one document per live book")

	// 3. R0's answers through the service path.
	for _, q := range oracle.Queries {
		t.Run("search="+q.Text, func(t *testing.T) {
			got, err := search(t, r.composed, q.Text)
			require.NoError(t, err)
			require.Truef(t, slices.Equal(q.Want, got), "got %v, R0 answered %v", got, q.Want)
		})
	}
	// The native half's translator reads the same text; a query it cannot
	// translate would have been answered above by the fallback, not the index.
	for _, q := range oracle.Queries {
		if strings.HasPrefix(q.Text, "^") {
			continue // a regular expression: the filter layer's
		}
		_, err := searchindex.Translate(q.Text, time.Now())
		require.NoErrorf(t, err, "search=%q does not translate to the core index", q.Text)
	}

	require.NoError(t, r.stop())
	// 4. HEAD's index, as R0 left it.
	require.Equal(t, before, bleveTreeHash(t, headIndex), "the boot changed library.bleve")
}

// r2FixturePassword is the corpus admin's password
// (scripts/r2corpus/write_r0_corpus.py FIXTURE_PASSWORD).
const r2FixturePassword = "fixture-password-wayne-manor-1939"

// r2OperatorUnpause signs in as the corpus admin and unpauses the executor
// through core's task route (core:tasks.manage), as an operator would.
func r2OperatorUnpause(t *testing.T, r *runningApp) {
	t.Helper()
	login := post(t, r.app.Handler(), "/api/core/v1/auth/login", map[string]string{"username": "admin", "password": r2FixturePassword}, false)
	require.Equal(t, http.StatusOK, login.Code, "sign in as the corpus admin: %s", login.Body.String())
	req := httptest.NewRequest(http.MethodPost, "/api/core/v1/tasks/unpause", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	for _, ck := range login.Result().Cookies() {
		req.AddCookie(ck)
	}
	w := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "unpause: %s", w.Body.String())
}

// bleveTreeHash digests HEAD's index on disk: every file under dir (names and
// bytes) and the two sibling markers HEAD kept beside it.
func bleveTreeHash(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	add := func(path string) {
		f, err := os.Open(path)
		require.NoError(t, err)
		defer f.Close()
		_, _ = io.WriteString(h, path+"\x00")
		_, err = io.Copy(h, f)
		require.NoError(t, err)
	}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		add(p)
		return nil
	}))
	for _, sib := range []string{dir + ".mapping", dir + ".rebuilding"} {
		if _, err := os.Stat(sib); err == nil {
			add(sib)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// indexLogLines is the boot log's lines about indexes and tasks, for a failure
// message.
func indexLogLines(log string) string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "index") || strings.Contains(l, "rebuild") || strings.Contains(l, "task") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
