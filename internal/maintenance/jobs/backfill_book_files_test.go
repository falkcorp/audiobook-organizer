// file: internal/maintenance/jobs/backfill_book_files_test.go
// guid: 73490888-1dfc-4aa9-93a9-5d730a8d4f79

package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackfillBookFilesReportsDryRunCandidatesForDirectoryAndFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "one.mp3"), []byte("audio"), 0o600))
	single := filepath.Join(t.TempDir(), "single.m4b")
	require.NoError(t, os.WriteFile(single, []byte("audio"), 0o600))

	books := []database.BookCore{{ID: "directory", FilePath: dir}, {ID: "single", FilePath: single}}
	var summary json.RawMessage
	ctx := captureBookFilesResult(t, &summary)
	store := &database.MockStore{
		GetAllBooksCoreFunc:      func(int, int) ([]database.BookCore, error) { return books, nil },
		GetBookByIDFunc:          func(id string) (*database.Book, error) { return bookCoreByID(books, id), nil },
		CreateBookFileFunc:       func(*database.BookFile) error { t.Fatal("dry run must not write"); return nil },
		BatchCreateBookFilesFunc: func([]*database.BookFile) error { t.Fatal("dry run must not write"); return nil },
	}

	job, err := maintenance.Get("backfill-book-files")
	require.NoError(t, err)
	require.NoError(t, job.Run(maintenance.WithOperationID(ctx, "dry-run"), store, &noopReporter{}, true))

	require.NotNil(t, summary)
	var result struct {
		DryRun         bool `json:"dry_run"`
		CandidateFiles int  `json:"candidate_files"`
		Created        int  `json:"created"`
		Errors         int  `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(summary, &result))
	assert.True(t, result.DryRun)
	assert.Equal(t, 2, result.CandidateFiles)
	assert.Zero(t, result.Created)
	assert.Zero(t, result.Errors)
}

func TestBackfillBookFilesBatchesEveryMissingRowForAnEligibleBook(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.mp3")
	second := filepath.Join(dir, "second.m4b")
	require.NoError(t, os.WriteFile(first, []byte("audio"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("audio"), 0o600))
	books := []database.BookCore{{ID: "directory", FilePath: dir}}

	var batches [][]*database.BookFile
	var summary json.RawMessage
	ctx := captureBookFilesResult(t, &summary)
	store := &database.MockStore{
		GetAllBooksCoreFunc: func(int, int) ([]database.BookCore, error) { return books, nil },
		GetBookByIDFunc:     func(id string) (*database.Book, error) { return bookCoreByID(books, id), nil },
		CreateBookFileFunc: func(*database.BookFile) error {
			t.Fatal("eligible books must use BatchCreateBookFiles")
			return nil
		},
		BatchCreateBookFilesFunc: func(rows []*database.BookFile) error {
			batches = append(batches, rows)
			return nil
		},
	}
	job, _ := maintenance.Get("backfill-book-files")
	require.NoError(t, job.Run(maintenance.WithOperationID(ctx, "apply"), store, &noopReporter{}, false))
	require.Len(t, batches, 1)
	require.Len(t, batches[0], 2)
	assert.ElementsMatch(t, []string{first, second}, []string{batches[0][0].FilePath, batches[0][1].FilePath})

	var result struct {
		CandidateFiles int `json:"candidate_files"`
		Created        int `json:"created"`
		Errors         int `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(summary, &result))
	assert.Equal(t, 2, result.CandidateFiles)
	assert.Equal(t, 2, result.Created)
	assert.Zero(t, result.Errors)
}

func TestBackfillBookFilesSkipsBooksWithExistingRows(t *testing.T) {
	single := filepath.Join(t.TempDir(), "single.m4b")
	require.NoError(t, os.WriteFile(single, []byte("audio"), 0o600))
	books := []database.BookCore{{ID: "existing", FilePath: single}}
	var summary json.RawMessage
	ctx := captureBookFilesResult(t, &summary)
	store := &database.MockStore{
		GetAllBooksCoreFunc: func(int, int) ([]database.BookCore, error) { return books, nil },
		GetBookByIDFunc:     func(id string) (*database.Book, error) { return bookCoreByID(books, id), nil },
		GetBookFilesFunc:    func(string) ([]database.BookFile, error) { return []database.BookFile{{ID: "already-there"}}, nil },
		BatchCreateBookFilesFunc: func([]*database.BookFile) error {
			t.Fatal("books with any existing rows must be skipped")
			return nil
		},
	}
	job, _ := maintenance.Get("backfill-book-files")
	require.NoError(t, job.Run(maintenance.WithOperationID(ctx, "skip"), store, &noopReporter{}, false))

	var result struct {
		CandidateFiles int `json:"candidate_files"`
		Created        int `json:"created"`
		Errors         int `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(summary, &result))
	assert.Zero(t, result.CandidateFiles)
	assert.Zero(t, result.Created)
	assert.Zero(t, result.Errors)
}

func TestBackfillBookFilesCountsEveryRowInAFailedBatch(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "first.mp3"), []byte("audio"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "second.m4b"), []byte("audio"), 0o600))
	books := []database.BookCore{{ID: "directory", FilePath: dir}}
	var summary json.RawMessage
	ctx := captureBookFilesResult(t, &summary)
	store := &database.MockStore{
		GetAllBooksCoreFunc:      func(int, int) ([]database.BookCore, error) { return books, nil },
		GetBookByIDFunc:          func(id string) (*database.Book, error) { return bookCoreByID(books, id), nil },
		BatchCreateBookFilesFunc: func([]*database.BookFile) error { return errors.New("write failed") },
	}
	job, _ := maintenance.Get("backfill-book-files")
	require.Error(t, job.Run(maintenance.WithOperationID(ctx, "failure"), store, &noopReporter{}, false))

	var result struct {
		CandidateFiles int `json:"candidate_files"`
		Created        int `json:"created"`
		Errors         int `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(summary, &result))
	assert.Equal(t, 2, result.CandidateFiles)
	assert.Zero(t, result.Created)
	assert.Equal(t, 2, result.Errors)
}

func captureBookFilesResult(t *testing.T, dst *json.RawMessage) context.Context {
	return maintenance.WithResultSetter(t.Context(), func(v any) error {
		data, err := json.Marshal(v)
		*dst = data
		return err
	})
}

// bookCoreByID serves the job's re-read under the book lock from the test's book list.
func bookCoreByID(books []database.BookCore, id string) *database.Book {
	for _, b := range books {
		if b.ID == id {
			return &database.Book{ID: b.ID, FilePath: b.FilePath, Duration: b.Duration}
		}
	}
	return nil
}
