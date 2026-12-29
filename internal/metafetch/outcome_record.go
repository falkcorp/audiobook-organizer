// file: internal/metafetch/outcome_record.go
// guid: 8d3a6f52-0b19-4c7e-9e45-1a2f7c8b3d60

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// tagWriteTally collects the per-file results of one write-back. Files are
// written by several workers at once (runFileWrites), so every method locks.
type tagWriteTally struct {
	mu                         sync.Mutex
	written, failed, verifyBad int
	firstWriteErr, firstVerify string
	fileID                     string
	// firstErr is the first failure of either kind, "<file>: <cause>".
	firstErr error
	// report also gets every failure as it happens (WithWriteFailures); nil
	// reports nowhere.
	report func(error)
}

type writeFailuresKey struct{}

// WithWriteFailures returns a ctx under which every failed tag write of a file
// is also handed to report, its cause intact: a write-back answers nil once any
// of a book's files was written, and its error does not carry the cause. report
// is called from several workers at once.
func WithWriteFailures(ctx context.Context, report func(error)) context.Context {
	return context.WithValue(ctx, writeFailuresKey{}, report)
}

// WriteFailures is the report func of WithWriteFailures, or nil.
func WriteFailures(ctx context.Context) func(error) {
	report, _ := ctx.Value(writeFailuresKey{}).(func(error))
	return report
}

// ok counts a file whose tags were written.
func (t *tagWriteTally) ok() {
	t.mu.Lock()
	t.written++
	t.mu.Unlock()
}

// fail counts a failed file write. A verify-after-write failure is the file
// written but the read-back disagreeing, so it is its own stage's failure.
func (t *tagWriteTally) fail(path, fileID string, err error) {
	if t.report != nil {
		t.report(err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	msg := fmt.Sprintf("%s: %v", filepath.Base(path), err)
	if t.firstErr == nil {
		t.firstErr = fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if errors.Is(err, tagger.ErrVerifyAfterWrite) {
		t.verifyBad++
		if t.firstVerify == "" {
			t.firstVerify = msg
		}
		return
	}
	t.failed++
	if t.firstWriteErr == "" {
		t.firstWriteErr, t.fileID = msg, fileID
	}
}

// explain is err, or an error naming the first file when some files failed:
// the write-back itself returns nil once any file was written.
func (t *tagWriteTally) explain(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.firstErr == nil {
		return err
	}
	failed := t.failed + t.verifyBad
	return fmt.Errorf("%d of %d file(s) failed; first: %w", failed, failed+t.written, t.firstErr)
}

// recordTagWrite turns one write-back's tally (and its return error, which also
// carries failures that happened before any file was written) into ledger
// entries: tag_write, and verify_after_write when a file was read back.
//
// A run that wrote nothing and failed nothing (tags already matched, or every
// file protected) records nothing: it neither proves the earlier failure fixed
// nor is one.
func (mfs *Service) recordTagWrite(ctx context.Context, bookID string, t *tagWriteTally, err error) {
	t.mu.Lock()
	written, failed, verifyBad := t.written, t.failed, t.verifyBad
	writeMsg, verifyMsg, fileID := t.firstWriteErr, t.firstVerify, t.fileID
	t.mu.Unlock()

	switch {
	case err != nil && failed == 0 && verifyBad == 0:
		// Failed before writing a file (no copy, retired book, lock).
		mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageTagWrite, Result: outcomes.ResultFailed,
			Reason: tagWriteReasonFor(err), Detail: err.Error()})
	case failed > 0:
		reason := outcomes.ReasonWriteError
		if written > 0 {
			reason = outcomes.ReasonPartialFailure
		}
		mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageTagWrite, Result: outcomes.ResultFailed,
			Reason: reason, Detail: fmt.Sprintf("%d of %d file(s) failed; first: %s", failed, failed+written+verifyBad, writeMsg), FileID: fileID})
	case written > 0 || verifyBad > 0:
		mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageTagWrite, Result: outcomes.ResultOK})
	}
	switch {
	case verifyBad > 0:
		mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageVerifyAfterWrite, Result: outcomes.ResultFailed,
			Reason: outcomes.ReasonVerifyMismatch, Detail: fmt.Sprintf("%d file(s) did not read back as written; first: %s", verifyBad, verifyMsg)})
	case written > 0:
		mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageVerifyAfterWrite, Result: outcomes.ResultOK})
	}
}

// tagWriteReasonFor classifies a failure that happened before any file write.
func tagWriteReasonFor(err error) outcomes.Reason {
	switch {
	case errors.Is(err, ErrBookRetired):
		return outcomes.ReasonBookRetired
	case errors.Is(err, errLibraryCopyRetired), errors.Is(err, errFileTargetChanged):
		return outcomes.ReasonNoLibraryCopy
	default:
		return outcomes.ReasonWriteError
	}
}

// recordRenameOutcome records the apply rename: a failure with its reason (an
// unresolved collision is the blocked reason, anything else a rename error), or
// a success when files moved.
func (mfs *Service) recordRenameOutcome(ctx context.Context, bookID string, err error) {
	if err == nil {
		mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageRename, Result: outcomes.ResultOK})
		return
	}
	reason := outcomes.ReasonRenameError
	var cerr *organizer.CollisionError
	if errors.As(err, &cerr) {
		reason = outcomes.ReasonRenameBlocks
	}
	mfs.recordOutcome(ctx, outcomes.Entry{BookID: bookID, Stage: outcomes.StageRename, Result: outcomes.ResultFailed,
		Reason: reason, Detail: err.Error()})
}
