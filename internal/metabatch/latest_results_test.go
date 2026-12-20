// file: internal/metabatch/latest_results_test.go
// guid: 3a8f61c2-7d4e-4b90-a5e3-1c9b0f2d6e78

package metabatch_test

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
)

// fetchRun is one core candidate-fetch run of the fake client.
type fetchRun struct {
	view tasks.RunView
	rows []tasks.Row // in row-ID order
}

// coreRuns fakes the parts of the books module's tasks client that the
// latest-result readers use: Runs, RunRecords and, when indexed is set,
// SubjectRows over the same rows.
type coreRuns struct {
	runs     []fetchRun // oldest first
	complete bool       // the store's subject index is complete
}

func (c *coreRuns) Runs(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	return func(yield func(tasks.RunView, error) bool) {
		for i := len(c.runs) - 1; i >= 0; i-- { // newest first, as core lists them
			if q.After != "" {
				return // one page holds them all
			}
			if !yield(c.runs[i].view, nil) {
				return
			}
		}
	}
}

func (c *coreRuns) run(id tasks.RunID) *fetchRun {
	for i := range c.runs {
		if c.runs[i].view.ID == id {
			return &c.runs[i]
		}
	}
	return nil
}

func (c *coreRuns) Rows(_ context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(yield func(tasks.Row, error) bool) {
		if r := c.run(id); r != nil {
			for _, row := range r.rows {
				if !yield(row, nil) {
					return
				}
			}
		}
	}
}

func (c *coreRuns) Row(context.Context, tasks.RunID, string) (tasks.Row, bool, error) {
	return tasks.Row{}, false, nil
}

func (c *coreRuns) Checkpoint(context.Context, tasks.RunID, string) ([]byte, bool, error) {
	return nil, false, nil
}

// indexedRuns adds SubjectRows: the newest row of each book (Latest), books
// in descending ID order, as core's index yields them.
type indexedRuns struct{ *coreRuns }

func (c indexedRuns) RowsBySubject(_ context.Context, q tasks.SubjectRowQuery) iter.Seq2[tasks.RunRow, error] {
	return func(yield func(tasks.RunRow, error) bool) {
		if !c.complete {
			yield(tasks.RunRow{}, tasks.ErrSubjectIndexIncomplete)
			return
		}
		if !q.Latest || q.Subject != runrecords.BookSubject("") {
			yield(tasks.RunRow{}, fmt.Errorf("unexpected query %+v", q))
			return
		}
		latest := map[string]tasks.RunRow{}
		for _, r := range c.runs { // oldest first, so the newest run wins
			if !slices.Contains(q.Kinds, r.view.Kind) {
				continue
			}
			for _, row := range r.rows {
				latest[row.Subjects[0].ID] = tasks.RunRow{Run: r.view.ID, Kind: r.view.Kind, Created: r.view.Created, Row: row}
			}
		}
		books := make([]string, 0, len(latest))
		for b := range latest {
			books = append(books, b)
		}
		slices.Sort(books)
		slices.Reverse(books)
		for _, b := range books {
			if !yield(latest[b], nil) {
				return
			}
		}
	}
}

// resultStore is the books store slice: no pre-cutover runs, review
// decisions by run.
type resultStore struct {
	database.MockStore
	decisions map[string]map[string]database.ReviewDecision
}

func (s *resultStore) ListOperationsV2Since(time.Time, int) ([]database.OperationV2Row, error) {
	return nil, nil
}

func (s *resultStore) GetOperationResults(string) ([]database.OperationResult, error) {
	return nil, nil
}

func (s *resultStore) ReviewDecisions(runID string) (map[string]database.ReviewDecision, error) {
	return s.decisions[runID], nil
}

// fixture builds runs fetch runs over books books: run i fetches every book
// whose number is a multiple of i+1, so later runs cover fewer books and
// every book's newest result is in a different run. One run of another kind
// writes book rows too, and must not count.
func fixture(t testing.TB, runs, books int) *coreRuns {
	t.Helper()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := &coreRuns{}
	for i := range runs {
		id := tasks.RunID(fmt.Sprintf("01FETCH%04d", i))
		created := base.Add(time.Duration(i) * time.Hour)
		kind := tasks.Kind("books." + metabatch.CandidateFetchDefID)
		if i == runs-1 {
			kind = "books.maintenance.other" // newest, but not a fetch
		}
		r := fetchRun{view: tasks.RunView{ID: id, Kind: kind, State: tasks.StateSucceeded, Created: created, Finished: created.Add(time.Minute)}}
		for b := 0; b < books; b += i + 1 {
			book := fmt.Sprintf("book-%05d", b)
			status := []string{"matched", "no_match", "skipped"}[(b+i)%3]
			v := database.OperationResult{
				OperationID: string(id), BookID: book, Status: status,
				ResultJSON: `{"status":"` + status + `"}`, CreatedAt: created.Add(time.Duration(b) * time.Millisecond),
			}
			data, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			r.rows = append(r.rows, tasks.Row{ID: book, Subjects: []entity.Ref{runrecords.BookSubject(book)}, Class: status, Data: data})
		}
		slices.SortFunc(r.rows, func(a, b tasks.Row) int { return strings.Compare(a.ID, b.ID) })
		c.runs = append(c.runs, r)
	}
	return c
}

// The index answer is the scan answer: same newest result per book, same
// review decisions, and the other kind's newer rows ignored.
func TestLatestFetchResults_IndexMatchesScan(t *testing.T) {
	c := fixture(t, 6, 300)
	c.complete = true
	store := &resultStore{decisions: map[string]map[string]database.ReviewDecision{
		"01FETCH0004": {"book-00000": {Status: "rejected"}, "book-00005": {Status: "applied"}},
	}}
	scanned := metabatch.LatestFetchResults(t.Context(), store, c)
	indexed := metabatch.LatestFetchResults(t.Context(), store, indexedRuns{c})
	if len(scanned) != 300 {
		t.Fatalf("scan found %d books, want 300", len(scanned))
	}
	if !reflect.DeepEqual(indexed, scanned) {
		for b, want := range scanned {
			if got := indexed[b]; !reflect.DeepEqual(got, want) {
				t.Fatalf("book %s: index %+v, scan %+v", b, got, want)
			}
		}
		t.Fatalf("index found %d books, scan %d", len(indexed), len(scanned))
	}
	if got := indexed["book-00000"]; got.Status != "rejected" || got.OperationID != "01FETCH0004" {
		t.Errorf("book-00000 = %+v, want run 4's row with the rejected decision", got)
	}
	if got := indexed["book-00001"]; got.OperationID != "01FETCH0000" {
		t.Errorf("book-00001 came from %s, want the only fetch that covered it", got.OperationID)
	}
}

// An incomplete index falls back to the scan instead of answering from part
// of the history.
func TestLatestFetchResults_IncompleteIndexScans(t *testing.T) {
	c := fixture(t, 3, 20)
	store := &resultStore{}
	want := metabatch.LatestFetchResults(t.Context(), store, c)
	if got := metabatch.LatestFetchResults(t.Context(), store, indexedRuns{c}); !reflect.DeepEqual(got, want) || len(got) != 20 {
		t.Errorf("with an incomplete index: %d books, want the scan's %d", len(got), len(want))
	}
}

// BenchmarkLatestFetchResults: 10,000 books over 20 fetch runs, the scan and
// the index paths. The index fake does in memory what core does on disk, so
// the number that matters is core's BenchmarkRowsBySubjectLatest; this one
// measures the books side's per-row work on each path.
func BenchmarkLatestFetchResults(b *testing.B) {
	c := fixture(b, 20, 10000)
	c.complete = true
	store := &resultStore{}
	for _, bc := range []struct {
		name   string
		client metabatch.RunLister
	}{{"scan", c}, {"index", indexedRuns{c}}} {
		b.Run(bc.name, func(b *testing.B) {
			for b.Loop() {
				if n := len(metabatch.LatestFetchResults(b.Context(), store, bc.client)); n != 10000 {
					b.Fatalf("%d books", n)
				}
			}
		})
	}
}
