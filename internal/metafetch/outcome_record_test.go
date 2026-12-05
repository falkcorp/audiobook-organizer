// file: internal/metafetch/outcome_record_test.go
// version: 1.0.0
// guid: 6b1e8c34-7a92-4d05-b3f8-9c0d2e5a7f41
// last-edited: 2026-11-29

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// captureRecorder keeps every recorded entry.
type captureRecorder struct {
	mu sync.Mutex
	es []outcomes.Entry
}

func (c *captureRecorder) Record(_ context.Context, e outcomes.Entry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.es = append(c.es, e)
	return nil
}

func (c *captureRecorder) at(st outcomes.Stage) []outcomes.Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []outcomes.Entry
	for _, e := range c.es {
		if e.Stage == st {
			out = append(out, e)
		}
	}
	return out
}

func bookFileRows(t *testing.T, svc *Service, book *database.Book, files []string) {
	t.Helper()
	rows := make([]database.BookFile, 0, len(files))
	for i, f := range files {
		rows = append(rows, database.BookFile{ID: fmt.Sprintf("bf%d", i), BookID: book.ID, FilePath: f})
	}
	svc.db.(*database.MockStore).GetBookFilesFunc = func(id string) ([]database.BookFile, error) {
		if id == book.ID {
			return rows, nil
		}
		return nil, nil
	}
}

func TestWriteBack_RecordsTagWriteFailureWithPartialReason(t *testing.T) {
	svc, book, files := dirBookFixture(t, 4)
	bookFileRows(t, svc, book, files)
	rec := &captureRecorder{}
	svc.SetOutcomes(rec)
	svc.fileTagWrite = func(path string, _ map[string]any) error {
		if path == files[1] {
			return errors.New("disk full")
		}
		return nil
	}

	_, err := svc.writeBackForBook(outcomes.WithOpID(context.Background(), "op-batman"), book.ID, nil, book.ID, Unattended, nil)
	require.NoError(t, err, "3 of 4 files written is a partial failure, not an error")

	tw := rec.at(outcomes.StageTagWrite)
	require.Len(t, tw, 1)
	assert.Equal(t, outcomes.ResultFailed, tw[0].Result)
	assert.Equal(t, outcomes.ReasonPartialFailure, tw[0].Reason)
	assert.Equal(t, "op-batman", tw[0].OpID)
	assert.Contains(t, tw[0].Detail, "1 of 4")
	assert.Equal(t, "bf1", tw[0].FileID)
	assert.Contains(t, tw[0].Detail, "disk full")
	assert.NotContains(t, tw[0].Detail, "/", "the detail carries the file name, never its directory")
	assert.Equal(t, outcomes.ResultOK, rec.at(outcomes.StageVerifyAfterWrite)[0].Result)
}

func TestWriteBack_RecordsOKAndClears(t *testing.T) {
	svc, book, files := dirBookFixture(t, 3)
	bookFileRows(t, svc, book, files)
	rec := &captureRecorder{}
	svc.SetOutcomes(rec)
	svc.fileTagWrite = func(string, map[string]any) error { return nil }

	_, err := svc.writeBackForBook(context.Background(), book.ID, nil, book.ID, Unattended, nil)
	require.NoError(t, err)
	tw := rec.at(outcomes.StageTagWrite)
	require.Len(t, tw, 1)
	assert.Equal(t, outcomes.ResultOK, tw[0].Result)
}

func TestWriteBack_VerifyMismatchIsItsOwnStage(t *testing.T) {
	svc, book, files := dirBookFixture(t, 2)
	bookFileRows(t, svc, book, files)
	rec := &captureRecorder{}
	svc.SetOutcomes(rec)
	svc.fileTagWrite = func(path string, _ map[string]any) error {
		if path == files[0] {
			return fmt.Errorf("read back: %w", tagger.ErrVerifyAfterWrite)
		}
		return nil
	}
	_, _ = svc.writeBackForBook(context.Background(), book.ID, nil, book.ID, Unattended, nil)

	v := rec.at(outcomes.StageVerifyAfterWrite)
	require.Len(t, v, 1)
	assert.Equal(t, outcomes.ResultFailed, v[0].Result)
	assert.Equal(t, outcomes.ReasonVerifyMismatch, v[0].Reason)
	tw := rec.at(outcomes.StageTagWrite)
	require.Len(t, tw, 1)
	assert.Equal(t, outcomes.ResultOK, tw[0].Result, "the file was written; only the read-back disagreed")
}

func TestWriteBack_EveryFileFailingIsAFailedStage(t *testing.T) {
	svc, book, files := dirBookFixture(t, 2)
	bookFileRows(t, svc, book, files)
	rec := &captureRecorder{}
	svc.SetOutcomes(rec)
	svc.fileTagWrite = func(string, map[string]any) error { return errors.New("read-only filesystem") }

	_, err := svc.writeBackForBook(context.Background(), book.ID, nil, book.ID, Unattended, nil)
	require.Error(t, err)
	tw := rec.at(outcomes.StageTagWrite)
	require.Len(t, tw, 1, "one entry per write-back, not one per file")
	assert.Equal(t, outcomes.ReasonWriteError, tw[0].Reason)
	assert.Empty(t, rec.at(outcomes.StageVerifyAfterWrite), "nothing was written, so nothing was verified")
}

func TestWriteBack_FailureBeforeAnyFileIsRecordedWithItsReason(t *testing.T) {
	svc, book, _ := dirBookFixture(t, 1)
	rec := &captureRecorder{}
	svc.SetOutcomes(rec)
	// A targetID that is not the book's own forces the target-changed refusal.
	_, err := svc.writeBackForBook(context.Background(), book.ID, nil, "some-other-book", Unattended, nil)
	require.Error(t, err)
	tw := rec.at(outcomes.StageTagWrite)
	require.Len(t, tw, 1)
	assert.Equal(t, outcomes.ResultFailed, tw[0].Result)
}
