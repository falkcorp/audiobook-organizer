// file: internal/server/batch_apply_one_test.go
// guid: 9d2b71fa-30c8-4e57-a614-8b5e0c7f2d93
//
// Regression tests for applying ONE book's cached metadata candidate.
//
// These moved here from internal/server/handlers/metadata_cache_test.go when
// the batch apply became a background op. They pin the same three defects the
// handler tests pinned, against the same code — the logic was EXTRACTED rather
// than reimplemented, so these still cover the path production runs. Testing
// the handler instead would now only prove that an op was enqueued.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// finishCall is one FinishApplyFileWork invocation.
type finishCall struct {
	id        string
	cover     string
	fileIO    bool
	writeTags bool
	intent    metafetch.FetchIntent
}

// fakeApplySvc records which of the file-side calls were made.
type fakeApplySvc struct {
	candidates []json.RawMessage
	// fetchedForASIN is the cache row's FetchedForASIN.
	fetchedForASIN string
	// staleRow is the cache row's Stale flag (the book's search identity
	// changed after the fetch).
	staleRow      bool
	queryMatches  map[string]bool
	getErr        error
	applyErr      error
	finishErr     error
	pendingCover  string
	skippedLocked []string
	appliedIDs    []string
	finishCalls   []finishCall
	// checkpoints is the stand-down checkpoint each FinishApplyFileWork got.
	checkpoints []func() error
	// ctxs is the context each FinishApplyFileWork got (the backup opt-out).
	ctxs []context.Context
	// identityErr is what ValidateCachedIdentityForBook reports.
	identityErr error
	// preflightErr is what RenamePreflight reports; preflightIDs records calls.
	preflightErr error
	preflightIDs []string
	// preflightOpts records the options each preflight got.
	preflightOpts []metafetch.ApplyOptions
	// applyOpts records the options each apply got, parallel to appliedIDs.
	applyOpts []metafetch.ApplyOptions
	// previewOpts records the options each dry-run preview got.
	previewOpts []metafetch.ApplyOptions
	// historyErr is returned WITH the response: the write stood, its history
	// did not land (metafetch.ErrApplyHistoryIncomplete).
	historyErr error
}

func (f *fakeApplySvc) RenamePreflightWithOptions(id string, _ metafetch.MetadataCandidate, _ []string, opts metafetch.ApplyOptions) error {
	f.preflightIDs = append(f.preflightIDs, id)
	f.preflightOpts = append(f.preflightOpts, opts)
	return f.preflightErr
}

// The 2026-09-13 shape: the rename after the apply is known to fail. The apply
// must be refused before the database is written, with its own reason, and no
// file work may run.
func TestApplyCachedCandidate_RenamePreflightRefusesBeforeAnyWrite(t *testing.T) {
	blocked := errors.New("compute target paths failed: two files of one book plan the same target path")
	svc := &fakeApplySvc{candidates: oneCandidate(t), preflightErr: blocked}
	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)

	if out.Applied || out.Reason != applySkipFileWorkWouldFail || !errors.Is(out.Err, blocked) {
		t.Fatalf("outcome = %+v, want refused with %q", out, applySkipFileWorkWouldFail)
	}
	if len(svc.appliedIDs) != 0 {
		t.Errorf("ApplyMetadataCandidate ran for %v; the database must not be written", svc.appliedIDs)
	}
	if len(svc.finishCalls) != 0 {
		t.Errorf("file work ran %d times after a refused preflight", len(svc.finishCalls))
	}
}

// Without write-back there is no rename, so the preflight is not consulted and
// cannot block a database-only apply.
func TestApplyCachedCandidate_NoWriteBackSkipsRenamePreflight(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t), preflightErr: errors.New("would fail")}
	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", false, nil)
	if !out.Applied {
		t.Fatalf("outcome = %+v, want applied", out)
	}
	if len(svc.preflightIDs) != 0 {
		t.Errorf("preflight consulted without write-back: %v", svc.preflightIDs)
	}
}

// The dry run reports the same refusal the apply makes.
func TestPreviewBulkApplyRow_BlockingRenameIsNotApply(t *testing.T) {
	cand := metafetch.MetadataCandidate{Title: "A Title", Score: 0.95}
	plan := cachedApplyPlan{Book: &database.Book{ID: "b", Title: "A Title"}, Candidate: &cand}
	svc := blockingPreview{&fakeApplySvc{}}
	row := previewBulkApplyRow(svc, "b", plan, true, false)
	if row.Verdict != previewVerdictBlocked || row.Reason != applySkipFileWorkWouldFail {
		t.Fatalf("verdict %q reason %q, want blocked/%s", row.Verdict, row.Reason, applySkipFileWorkWouldFail)
	}
	if row = previewBulkApplyRow(svc, "b", plan, false, false); row.Verdict != previewVerdictApply {
		t.Fatalf("without write-back there is no rename to block: verdict %q", row.Verdict)
	}
}

type blockingPreview struct{ *fakeApplySvc }

func (blockingPreview) PreviewMetadataCandidateWithOptions(string, metafetch.MetadataCandidate, bool, metafetch.ApplyOptions) (*metafetch.ApplyPreview, error) {
	return &metafetch.ApplyPreview{Rename: metafetch.RenamePreview{Blocking: "compute target paths failed"}}, nil
}

// A passing preflight changes nothing: the apply and its file work run as before.
func TestApplyCachedCandidate_PassingPreflightApplies(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t)}
	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)
	if !out.Applied || len(svc.preflightIDs) != 1 || len(svc.appliedIDs) != 1 || len(svc.finishCalls) != 1 {
		t.Fatalf("outcome %+v preflight %v applied %v finish %d", out, svc.preflightIDs, svc.appliedIDs, len(svc.finishCalls))
	}
	// A batch apply is fill-only (owner decision A3#3), and the preflight must
	// plan the same fill-only write or it checks a different rename target.
	if !svc.applyOpts[0].FillOnly {
		t.Errorf("batch apply sent opts without FillOnly: %+v", svc.applyOpts[0])
	}
	if !svc.preflightOpts[0].FillOnly {
		t.Errorf("batch rename preflight planned without FillOnly: %+v", svc.preflightOpts[0])
	}
}

func (f *fakeApplySvc) ValidateCachedIdentityForBook(*metafetch.MetadataCandidateCache, *database.Book, []string) error {
	return f.identityErr
}

// CachedQueryMatchesIdentity answers from queryMatches: the stand-in queries
// the fake's cache row counts as fetched for (nil: none).
func (f *fakeApplySvc) CachedQueryMatchesIdentity(_ *metafetch.MetadataCandidateCache, _ *database.Book, _ []string, query string) bool {
	return f.queryMatches[query]
}

// fakeBooks returns a numberless book for any id, so the fixtures' numberless
// 0.95 candidate passes the certainty gate and these tests keep pinning the
// apply sequel. The gate's refusals are pinned in batch_apply_gate_test.go.
type fakeBooks map[string]*database.Book

// GetAllImportPaths: no import roots, so the resolver lists folders as usual.
func (f fakeBooks) GetAllImportPaths() ([]roots.ImportRoot, error) { return nil, nil }

// GetRaw: an empty authority keyspace, so no title is a known person's name.
func (f fakeBooks) GetRaw(string) ([]byte, error) { return nil, nil }

// ScanPrefix: no owner rejections (rejectingBooks adds some).
func (f fakeBooks) ScanPrefix(string) ([]database.KVPair, error) { return nil, nil }

// GetSetting: no setting stored, so every runtime switch reads its default.
func (f fakeBooks) GetSetting(string) (*database.Setting, error) { return nil, nil }

func (f fakeBooks) GetBookIDsByISBNASIN(_, _, asin string) ([]string, error) {
	var ids []string
	for id, b := range f {
		if b != nil && b.ASIN != nil && *b.ASIN == asin {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (f fakeBooks) GetBooksByMetadataSourceHash(hash string) ([]database.Book, error) {
	var out []database.Book
	for _, b := range f {
		if b != nil && b.MetadataSourceHash != nil && *b.MetadataSourceHash == hash {
			out = append(out, *b)
		}
	}
	return out, nil
}

func (f fakeBooks) GetBookByID(id string) (*database.Book, error) {
	if b, ok := f[id]; ok {
		return b, nil
	}
	dur := 36000
	return &database.Book{ID: id, Title: "A Title", FilePath: "/lib/An Author/A Title/A Title.m4b", Duration: &dur}, nil
}

func (f *fakeApplySvc) GetCachedCandidates(bookID string) (*metafetch.MetadataCandidateCache, bool, error) {
	if f.getErr != nil {
		return nil, false, f.getErr
	}
	if len(f.candidates) == 0 {
		return nil, false, nil
	}
	return &metafetch.MetadataCandidateCache{Candidates: f.candidates, FetchedForASIN: f.fetchedForASIN, Stale: f.staleRow, StaleQuestionFP: "fp-synthetic"}, true, nil
}

func (f *fakeApplySvc) ApplyMetadataCandidateWithOptions(id string, _ metafetch.MetadataCandidate, _ []string, opts metafetch.ApplyOptions) (*metafetch.FetchMetadataResponse, error) {
	if f.applyErr != nil {
		return nil, f.applyErr
	}
	f.appliedIDs = append(f.appliedIDs, id)
	f.applyOpts = append(f.applyOpts, opts)
	return &metafetch.FetchMetadataResponse{SkippedLockedFields: f.skippedLocked, PendingCoverURL: f.pendingCover}, f.historyErr
}

// An owner-reviewed apply whose change history did not land: the write
// stands, so the book is applied and its file work still runs (the database
// and the files must agree), but the outcome is flagged so the op counts it.
func TestApplyCachedCandidate_HistoryIncompleteIsAppliedAndFlagged(t *testing.T) {
	books, cand := ownerReviewFixture()
	svc := &fakeApplySvc{
		candidates: candidateJSON(t, cand),
		historyErr: errors.Join(errors.New("change history not recorded: disk full"), metafetch.ErrApplyHistoryIncomplete),
	}
	out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if !out.Applied || !out.OwnerReviewed || !out.HistoryFailed || !errors.Is(out.Err, metafetch.ErrApplyHistoryIncomplete) {
		t.Fatalf("outcome %+v, want applied, owner-reviewed, history failed", out)
	}
	if len(svc.finishCalls) != 1 {
		t.Fatalf("the rest of the apply must still run: finish=%v", svc.finishCalls)
	}

	// Any other apply error is still a failed apply.
	svc = &fakeApplySvc{candidates: candidateJSON(t, cand), applyErr: errors.New("boom")}
	out = applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", false, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
	if out.Applied || out.HistoryFailed || out.Reason != applySkipApplyFailed {
		t.Fatalf("plain apply error: outcome %+v, want %s", out, applySkipApplyFailed)
	}
}

// When an owner-reviewed apply's history write fails AND the file work after
// it fails too, both must reach the outcome. The write-back error used to
// overwrite the history error in out.Err, so the op log said only "write-back
// failed" and the owner lost the one signal that the override has no record.
func TestApplyCachedCandidate_HistoryAndWriteBackFailuresBothSurface(t *testing.T) {
	for _, writeBack := range []bool{false, true} {
		books, cand := ownerReviewFixture()
		svc := &fakeApplySvc{
			candidates: candidateJSON(t, cand),
			historyErr: errors.Join(errors.New("change history not recorded: disk full"), metafetch.ErrApplyHistoryIncomplete),
			finishErr:  errors.New("rename files: cross-device link"),
		}
		out := applyCachedCandidateForBookTimed(context.Background(), svc, books, "b1", writeBack, nil, metafetch.NewApplyPhaseTimings(), nil, rowPin(cand), "")
		if !out.Applied || !out.HistoryFailed || !out.WriteBackFailed {
			t.Fatalf("writeBack=%v: outcome %+v, want applied with history AND write-back flagged", writeBack, out)
		}
		if !errors.Is(out.Err, metafetch.ErrApplyHistoryIncomplete) {
			t.Errorf("writeBack=%v: Err = %v, lost ErrApplyHistoryIncomplete", writeBack, out.Err)
		}
		if out.Err == nil || !strings.Contains(out.Err.Error(), "cross-device link") {
			t.Errorf("writeBack=%v: Err = %v, lost the write-back error", writeBack, out.Err)
		}
		if !errors.Is(out.HistoryErr, metafetch.ErrApplyHistoryIncomplete) || strings.Contains(errText(out.HistoryErr), "cross-device") {
			t.Errorf("writeBack=%v: HistoryErr = %v, want only the history error", writeBack, out.HistoryErr)
		}
		if !strings.Contains(errText(out.WriteBackErr), "cross-device link") || errors.Is(out.WriteBackErr, metafetch.ErrApplyHistoryIncomplete) {
			t.Errorf("writeBack=%v: WriteBackErr = %v, want only the write-back error", writeBack, out.WriteBackErr)
		}
	}
}

func (f *fakeApplySvc) FinishApplyFileWork(ctx context.Context, id, pendingCoverURL string, fileIO, writeTags bool, intent metafetch.FetchIntent, checkpoint func() error) error {
	f.ctxs = append(f.ctxs, ctx)
	f.finishCalls = append(f.finishCalls, finishCall{id: id, cover: pendingCoverURL, fileIO: fileIO, writeTags: writeTags, intent: intent})
	f.checkpoints = append(f.checkpoints, checkpoint)
	return f.finishErr
}

func (f *fakeApplySvc) FinishApplyFileWorkTimed(ctx context.Context, id, pendingCoverURL string, fileIO, writeTags bool, intent metafetch.FetchIntent, checkpoint func() error, _ *metafetch.ApplyPhaseTimings) error {
	return f.FinishApplyFileWork(ctx, id, pendingCoverURL, fileIO, writeTags, intent, checkpoint)
}

// The metadata.batch-apply-cached op holds a scan stand-down, and its check
// must reach the file-side sequel, which re-runs it before each file-writing
// step. This path used to pass nil, so a scan that resumed mid-sequel ran
// alongside the rename and the tag write. Both branches forward it: the
// write-back one and the cover-only one.
func TestApplyCachedCandidate_ForwardsStandDownCheckpoint(t *testing.T) {
	lost := errors.New("scan stand-down lost")
	for _, writeBack := range []bool{true, false} {
		svc := &fakeApplySvc{candidates: oneCandidate(t)}
		applyCachedCandidateForBook(svc, fakeBooks{}, "b1", writeBack, func() error { return lost })
		if len(svc.checkpoints) != 1 || svc.checkpoints[0] == nil {
			t.Fatalf("writeBack=%v: the file work got no stand-down checkpoint (%d calls)", writeBack, len(svc.checkpoints))
		}
		if err := svc.checkpoints[0](); !errors.Is(err, lost) {
			t.Errorf("writeBack=%v: forwarded checkpoint returned %v, want the op's own", writeBack, err)
		}
	}
}

func oneCandidate(t *testing.T) []json.RawMessage {
	t.Helper()
	blob, err := json.Marshal(metafetch.MetadataCandidate{Title: "A Title", Author: "An Author", Score: 0.95, DurationSec: 36000})
	if err != nil {
		t.Fatalf("marshal candidate: %v", err)
	}
	return []json.RawMessage{blob}
}

// TestApplyCachedCandidate_WritesFilesForAppliedBook is the regression test for
// the original defect: metadata landed in the database, but no audio file was
// ever written and nothing logged a
// failure. It looked like success.
func TestApplyCachedCandidate_WritesFilesForAppliedBook(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t)}

	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)

	if !out.Applied || out.WriteBackFailed {
		t.Fatalf("expected clean apply, got %+v", out)
	}
	// Exactly ONE file-side sequel, asking for file I/O and tags. The core
	// itself guarantees the tags are written once (TestFinishApplyFileWork_*
	// in internal/metafetch); this path used to call ApplyMetadataFileIO and
	// then WriteBackMetadataForBook, which tagged twice.
	want := []finishCall{{id: "b1", fileIO: true, writeTags: true, intent: metafetch.Unattended}}
	if !reflect.DeepEqual(svc.finishCalls, want) {
		t.Errorf("file work = %+v, want %+v", svc.finishCalls, want)
	}
}

// TestApplyCachedCandidate_WriteBackFalseSuppressesFileIO pins the opt-out:
// write_back=false must change the database and touch NO file.
func TestApplyCachedCandidate_WriteBackFalseSuppressesFileIO(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t)}

	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", false, nil)

	if !out.Applied {
		t.Fatalf("expected applied, got %+v", out)
	}
	// The only file-side call allowed is the cover download: no file I/O,
	// no tags.
	want := []finishCall{{id: "b1", fileIO: false, writeTags: false, intent: metafetch.Unattended}}
	if !reflect.DeepEqual(svc.finishCalls, want) {
		t.Errorf("file work ran despite write_back=false: %+v, want %+v", svc.finishCalls, want)
	}
}

// TestApplyCachedCandidate_ReportsSkipReasons covers the second defect: a book
// with nothing cached must report WHY rather than being silently counted as
// applied.
func TestApplyCachedCandidate_ReportsSkipReasons(t *testing.T) {
	tests := []struct {
		name       string
		svc        *fakeApplySvc
		wantReason string
	}{
		{"no cached candidates", &fakeApplySvc{}, applySkipNoCachedCandidates},
		{"cache read failed", &fakeApplySvc{getErr: errors.New("boom")}, applySkipNoCachedCandidates},
		{"undecodable candidate", &fakeApplySvc{candidates: []json.RawMessage{[]byte("{not json")}}, applySkipDecodeFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := applyCachedCandidateForBook(tt.svc, fakeBooks{}, "b1", true, nil)
			if out.Applied {
				t.Fatalf("expected not applied, got %+v", out)
			}
			if out.Reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", out.Reason, tt.wantReason)
			}
			if len(tt.svc.finishCalls) != 0 {
				t.Errorf("file work ran for a skipped book: %+v", tt.svc.finishCalls)
			}
		})
	}
}

// TestApplyCachedCandidate_ApplyFailureIsNotReportedAsApplied guards the
// distinction the response vocabulary depends on.
func TestApplyCachedCandidate_ApplyFailureIsNotReportedAsApplied(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t), applyErr: errors.New("apply exploded")}

	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)

	if out.Applied {
		t.Fatalf("apply failed but was reported applied: %+v", out)
	}
	if out.Reason != applySkipApplyFailed {
		t.Errorf("reason = %q, want %q", out.Reason, applySkipApplyFailed)
	}
	if len(svc.finishCalls) != 0 {
		t.Errorf("wrote files for a book whose apply failed: %+v", svc.finishCalls)
	}
}

// TestApplyCachedCandidate_WriteBackFailureStaysApplied is the reporting check.
// The database change is real and durable even when writing the audio files
// fails, so the book must NOT be reported as unapplied — that would send
// someone re-applying work that already succeeded.
func TestApplyCachedCandidate_WriteBackFailureStaysApplied(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t), finishErr: errors.New("disk full")}

	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)

	if !out.Applied {
		t.Fatalf("write-back failure must not unset Applied: %+v", out)
	}
	if !out.WriteBackFailed {
		t.Errorf("WriteBackFailed not set despite a write-back error")
	}
}

// TestApplyCachedCandidate_FileIOFailureIsReported is the regression this whole
// change exists for. ApplyMetadataFileIO — which is where the RENAME happens —
// used to return nothing, so a failed rename was unreachable to this function
// and the outcome said Applied:true with WriteBackFailed:false. The API reported
// a clean apply while the files had never moved.
//
// Applied must stay true (the database row really was written) and
// WriteBackFailed must now be set, so the batch op counts and logs it.
func TestApplyCachedCandidate_FileIOFailureIsReported(t *testing.T) {
	svc := &fakeApplySvc{candidates: oneCandidate(t), finishErr: errors.New("rename files: cross-device link")}

	out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)

	if !out.Applied {
		t.Fatalf("a file-I/O failure must not unset Applied: %+v", out)
	}
	if !out.WriteBackFailed {
		t.Fatalf("WriteBackFailed not set despite ApplyMetadataFileIO failing: %+v", out)
	}
	if out.Err == nil || !strings.Contains(out.Err.Error(), "cross-device link") {
		t.Errorf("Err = %v, want the file-I/O error surfaced", out.Err)
	}
}

// The "tags still written after a rename failure" and "rename error wins over
// the tag error" guarantees moved with the logic into the shared core: see
// TestFinishApplyFileWork_RenameFailureStillWritesTags in internal/metafetch.

// TestApplyCachedCandidate_DownloadsPendingCover is the regression test for the
// batch path never fetching the new cover. ApplyMetadataCandidate keeps serving
// the previous cover until the image is on disk, and only the single-book
// handler ever downloaded it, so a batch-applied book kept its old cover
// forever. The cover must reach the core with and without write-back.
func TestApplyCachedCandidate_DownloadsPendingCover(t *testing.T) {
	const cover = "https://covers.example.test/new.jpg"
	for _, writeBack := range []bool{true, false} {
		svc := &fakeApplySvc{candidates: oneCandidate(t), pendingCover: cover}
		_ = applyCachedCandidateForBook(svc, fakeBooks{}, "b1", writeBack, nil)
		if len(svc.finishCalls) != 1 || svc.finishCalls[0].cover != cover {
			t.Errorf("writeBack=%v: file work = %+v, want one call carrying the pending cover %q",
				writeBack, svc.finishCalls, cover)
		}
	}
}

// The path lock moved into the shared core (metafetch.FinishApplyFileWork),
// which resolves the library copy before choosing the key and re-locks on the
// post-rename path for the tags: see
// TestFileWork_AutoFetchAndManualApplySerializeOnLibraryCopyPath.

// TestApplyCachedCandidate_ReportsSkippedLockedFields pins that the lock keys
// the apply refused to overwrite reach the outcome on EVERY applied return --
// the plain one, and the write-back-failure ones that used to be built from
// scratch and would have dropped the list. The op summary counts these; an
// outcome that lost them would read "applied" over a silently kept title.
func TestApplyCachedCandidate_ReportsSkippedLockedFields(t *testing.T) {
	locked := []string{database.FieldKeyTitle, database.FieldKeyAuthorName}

	t.Run("no write-back", func(t *testing.T) {
		svc := &fakeApplySvc{candidates: oneCandidate(t), skippedLocked: locked}
		out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", false, nil)
		if !out.Applied {
			t.Fatalf("expected Applied: %+v", out)
		}
		if !reflect.DeepEqual(out.SkippedLocked, locked) {
			t.Errorf("SkippedLocked = %v, want %v", out.SkippedLocked, locked)
		}
	})

	t.Run("write-back succeeds", func(t *testing.T) {
		svc := &fakeApplySvc{candidates: oneCandidate(t), skippedLocked: locked}
		out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)
		if !out.Applied || out.WriteBackFailed {
			t.Fatalf("expected a clean apply: %+v", out)
		}
		if !reflect.DeepEqual(out.SkippedLocked, locked) {
			t.Errorf("SkippedLocked = %v, want %v", out.SkippedLocked, locked)
		}
	})

	t.Run("write-back fails", func(t *testing.T) {
		svc := &fakeApplySvc{candidates: oneCandidate(t), skippedLocked: locked, finishErr: errors.New("disk full")}
		out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", true, nil)
		if !out.Applied || !out.WriteBackFailed {
			t.Fatalf("expected applied with write-back failure: %+v", out)
		}
		if !reflect.DeepEqual(out.SkippedLocked, locked) {
			t.Errorf("a write-back failure dropped the skipped locks: %v, want %v", out.SkippedLocked, locked)
		}
	})

	t.Run("nothing locked", func(t *testing.T) {
		svc := &fakeApplySvc{candidates: oneCandidate(t)}
		out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", false, nil)
		if len(out.SkippedLocked) != 0 {
			t.Errorf("SkippedLocked = %v, want none", out.SkippedLocked)
		}
	})
}

type collisionService struct{ *fakeApplySvc }

func (s collisionService) RenamePreflightTargets(string, metafetch.MetadataCandidate, []string, metafetch.ApplyOptions) ([]string, error) {
	return []string{"/same"}, nil
}
func TestBatchApplyCollision(t *testing.T) {
	svc := collisionService{&fakeApplySvc{candidates: oneCandidate(t)}}
	batch := &batchWrites{targets: map[string]string{}}
	apply := func(id string) applyOutcome {
		return applyCachedCandidateForBookPhased(context.Background(), svc, fakeBooks{}, id, true, nil, metafetch.NewApplyPhaseTimings(), nil, nil, "", batch)
	}
	if first := apply("b1"); !first.Applied {
		t.Fatal(first)
	}
	if second := apply("b2"); second.Reason != applySkipFileWorkWouldFail || len(svc.appliedIDs) != 1 {
		t.Fatal(second, svc.appliedIDs)
	}
}

// Legacy single-book tests exercise the inline file path.
func applyCachedCandidateForBookTimed(
	ctx context.Context,
	svc cachedApplyService,
	books bookReader,
	id string,
	writeBack bool,
	checkpoint func() error,
	pt *metafetch.ApplyPhaseTimings,
	claims *applygate.ClaimIndex,
	pin *metafetch.CandidatePin,
	mode string,
) applyOutcome {
	return applyCachedCandidateForBookPhased(ctx, svc, books, id, writeBack, checkpoint, pt, claims, pin, mode, nil)
}

// A cover that could not be downloaded is reported as a cover failure, not as
// a failed write-back; a file failure beside it is still one.
func TestApplyCachedCandidate_CoverFailureIsNotAWriteBackFailure(t *testing.T) {
	dead := fmt.Errorf("download cover: %w", metadata.ErrCoverNotFound)
	for _, writeBack := range []bool{false, true} {
		for _, fileErr := range []error{nil, errors.New("rename files: cross-device link")} {
			svc := &fakeApplySvc{candidates: oneCandidate(t), finishErr: &metafetch.CoverDownloadError{Cover: dead, FileWork: fileErr}}
			out := applyCachedCandidateForBook(svc, fakeBooks{}, "b1", writeBack, nil)
			if !out.Applied || !errors.Is(out.CoverErr, metadata.ErrCoverNotFound) {
				t.Fatalf("writeBack=%v: outcome %+v, want applied with the cover error", writeBack, out)
			}
			if out.WriteBackFailed != (fileErr != nil) || out.WriteBackErr != fileErr {
				t.Errorf("writeBack=%v fileErr=%v: WriteBackFailed=%v WriteBackErr=%v", writeBack, fileErr, out.WriteBackFailed, out.WriteBackErr)
			}
		}
	}
}
