// file: internal/books/store/pebble_store_candidate_results.go
// version: 0.1.0
// guid: 7e3a9d52-4b16-4c80-a2f7-0d95c8e1b364
// last-edited: 2026-11-28

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// CandidateResultPrefix is the key family of the per-book results of a
// candidate-fetch run: metadata_candidate_result:<runID>:<bookID>. The value is
// HEAD's OperationResult JSON, the bytes CreateOperationResult stores under
// op_result:<runID>:<bookID>, so the migration carries a row verbatim and every
// HEAD reader's decoder reads it unchanged. It is a books-owned family: after
// the tasks flip op_result: is a retired claim that refuses writes, and a run's
// candidates cannot ride the run's own record (one row per book, thousands per
// run, rewritten as each is reviewed).
const CandidateResultPrefix = "metadata_candidate_result:"

// ErrCandidateRowUndecodable is wrapped (errors.Is) by the error
// GetCandidateResults returns when a stored row does not decode. HEAD's reader
// skipped such a row; this one fails closed, and the sentinel lets each reader
// choose its own answer (block, or report and carry on) without matching error
// text.
var ErrCandidateRowUndecodable = errors.New("candidate result row does not decode")

func candidateResultKey(runID, bookID string) []byte {
	return []byte(CandidateResultPrefix + runID + ":" + bookID)
}

// candidateResultRunPrefix is the prefix of one run's rows. The trailing ':' is
// what keeps run "a" from reading run "ab", and why a run ID may not hold one.
func candidateResultRunPrefix(runID string) []byte {
	return []byte(CandidateResultPrefix + runID + ":")
}

// PutCandidateResult stores one candidate result under its run and book,
// replacing an earlier row for the pair. Like CreateOperationResult it restamps
// CreatedAt with the write time on every call, mutating the argument: the
// readers that pick a book's latest result across runs order by it, so a
// rewrite (a reject, an unreject, an apply marking its row) moves the row to
// "now" exactly as at HEAD. The write is synced.
func (p *PebbleStore) PutCandidateResult(result *OperationResult) error {
	switch {
	case result == nil:
		return errors.New("candidate result: nil row")
	case result.OperationID == "" || result.BookID == "":
		return fmt.Errorf("candidate result: run id %q and book id %q must both be set", result.OperationID, result.BookID)
	case strings.Contains(result.OperationID, ":"):
		return fmt.Errorf("candidate result: run id %q holds ':', which would let its rows read as another run's", result.OperationID)
	}
	result.CreatedAt = time.Now()
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return p.db.Set(candidateResultKey(result.OperationID, result.BookID), data, pebble.Sync)
}

// GetCandidateResults returns every candidate result of one run, in key order
// (by book ID), the order GetOperationResults gives op_result: rows. A row that
// does not decode fails the read, naming its key: HEAD's reader skipped such a
// row, and a skipped candidate is one the review list and the apply never see
// and nothing reports (ruling 4b: an undecodable row blocks).
func (p *PebbleStore) GetCandidateResults(runID string) ([]OperationResult, error) {
	if runID == "" || strings.Contains(runID, ":") {
		return nil, fmt.Errorf("candidate results: run id %q is empty or holds ':'", runID)
	}
	prefix := candidateResultRunPrefix(runID)
	upperBound := make([]byte, len(prefix))
	copy(upperBound, prefix)
	upperBound[len(upperBound)-1]++
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upperBound})
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var results []OperationResult
	for iter.First(); iter.Valid(); iter.Next() {
		var r OperationResult
		if err := json.Unmarshal(iter.Value(), &r); err != nil {
			return nil, fmt.Errorf("candidate results of run %q: row %q: %w: %v", runID, iter.Key(), ErrCandidateRowUndecodable, err)
		}
		results = append(results, r)
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	return results, nil
}
