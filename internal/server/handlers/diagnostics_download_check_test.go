// file: internal/server/handlers/diagnostics_download_check_test.go
// guid: 8e3b7c24-1d56-4f90-a2b8-6c0d4e9f1a73

package handlers_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// sequencedOpStore answers GetOperationV2 with rows in order (the last one
// repeats) and counts the reads, so a test can tell which read a handler used
// and how many it made. database.Store is embedded, nil: any other method panics,
// which is the point of a store that is only asked for the operation row. The
// one exception is GetBookByID, the first read an apply of suggestions makes
// once its checks pass: it fails with an error, so a handler that wrongly lets a
// request through answers with an error status the test can assert on instead of
// crashing the test binary inside the merge service.
type sequencedOpStore struct {
	database.Store
	rows  []*database.OperationV2Row
	reads int
}

func (s *sequencedOpStore) GetOperationV2(string) (*database.OperationV2Row, error) {
	i := min(s.reads, len(s.rows)-1)
	s.reads++
	return s.rows[i], nil
}

func (s *sequencedOpStore) GetBookByID(string) (*database.Book, error) {
	return nil, errors.New("not wired: the request got past the checks it should have stopped at")
}

// POST /diagnostics/apply-suggestions answers only for a completed diagnostics AI
// run, as GET /diagnostics/ai-results/:id does: another operation's id (a Repairs
// run whose result happens to hold a "suggestions" key) is a 404 and nothing in
// it is read or applied, and a run that has not completed has no suggestions
// to apply yet.
func TestApplySuggestions_OnlyACompletedAIRunAnswers(t *testing.T) {
	const result = `{"suggestions":[{"id":"s1","action":"merge_versions","book_ids":["b1","b2"],"primary_id":"b1"}]}`
	apply := func(op *database.OperationV2Row) (code int, body string) {
		// A handler that wrongly lets the request through reaches dependencies
		// this test does not wire; report that as a wrong answer, not a panic.
		defer func() {
			if recover() != nil {
				code, body = -1, "panicked past the checks"
			}
		}()
		h := handlers.NewDiagnosticsHandler(&sequencedOpStore{rows: []*database.OperationV2Row{op}}, nil, nil, nil, taskstart.Starter{})
		c, w := newDiagCtx(http.MethodPost, "/diagnostics/apply-suggestions",
			`{"operation_id":"`+op.ID+`","approved_suggestion_ids":["s1"]}`, nil)
		h.ApplySuggestions(c)
		return w.Code, w.Body.String()
	}
	rd := result

	code, body := apply(&database.OperationV2Row{ID: "op-repairs", DefID: "repairs.apply", Status: "completed", ResultData: &rd})
	assert.Equal(t, http.StatusNotFound, code, "a Repairs run is not an analysis")
	assert.NotContains(t, body, "suggestion")

	code, body = apply(&database.OperationV2Row{ID: "op-scan", DefID: "library.scan", Status: "completed", ResultData: &rd})
	assert.Equal(t, http.StatusNotFound, code, "nor is any other operation")
	assert.NotContains(t, body, "suggestion")

	for _, status := range []string{"queued", "running", "failed", "canceled"} {
		code, _ = apply(&database.OperationV2Row{ID: "op-ai", DefID: handlers.DiagnosticsAIDefID, Status: status, ResultData: &rd})
		assert.Equal(t, http.StatusConflict, code, "a %s analysis has no suggestions to apply", status)
	}
}
