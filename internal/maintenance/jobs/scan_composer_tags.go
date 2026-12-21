// file: internal/maintenance/jobs/scan_composer_tags.go
// guid: d9e5f3c4-6a7b-8c9d-0e1f-2a3b4c5d6e7f

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

func init() { maintenance.Register(&scanComposerTagsJob{}) }

type scanComposerTagsJob struct{}

type sct_params struct {
	DryRun  bool   `json:"dry_run"`
	FixMode string `json:"fix_mode"` // "set_narrator" or "clear"
}

func (j *scanComposerTagsJob) ID() string       { return "scan-composer-tags" }
func (j *scanComposerTagsJob) Name() string     { return "Scan Composer Tags" }
func (j *scanComposerTagsJob) Category() string { return "Scanning" }
func (j *scanComposerTagsJob) Description() string {
	return "Bulk-scans COMPOSER tags on all audio files and optionally fixes them to match the narrator field"
}
func (j *scanComposerTagsJob) DefaultParams() any {
	return &sct_params{DryRun: true, FixMode: "set_narrator"}
}
func (j *scanComposerTagsJob) CanResume() bool { return true }

func (j *scanComposerTagsJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	opID := maintenance.OperationIDFromCtx(ctx)

	// fix_mode arrives on the run's own params blob, via the context. This used to
	// read store.GetOperationParams(opID), whose only writer
	// (operations.SaveParams) has no caller on the maintenance path since the v1
	// op minter was retired (#2784), so fix_mode was pinned to "set_narrator" and
	// an operator asking for "clear" silently got the opposite behaviour.
	// See maintenance.WithRawParams.
	//
	// `dryRun = p.DryRun` is deliberately NOT carried over — same reason as
	// bulk-deluge-import: dryRun is already this function's parameter, decoded by
	// the caller from these same bytes, so the assignment was a second source of
	// truth for the flag whose zero value is destructive. Worse here than there,
	// because it sat inside the `p.FixMode != ""` guard: a body setting fix_mode
	// would have silently reset dry_run while a body omitting it would not, making
	// the destructive flag depend on an unrelated key. The argument is
	// authoritative.
	fixMode := "set_narrator"
	if raw := maintenance.RawParamsFromCtx(ctx); len(raw) > 0 {
		var p sct_params
		if jerr := json.Unmarshal(raw, &p); jerr == nil && p.FixMode != "" {
			fixMode = p.FixMode
		}
	}

	// A tag write records the file's new hashes on its book_file row. It does so
	// through the store this run was handed, not the package-level store
	// internal/metadata has installed since startup (05-tasks conversion rule 3).
	// A store that cannot record them refuses a live run before any file is
	// rewritten: a rewritten file whose row keeps its old hash is read as
	// replaced by the next scan.
	var hashRecorder fileops.BookFileHashRecorder
	if !dryRun {
		rec, ok := store.(fileops.BookFileHashRecorder)
		if !ok {
			return fmt.Errorf("scan-composer-tags: the run's store cannot record file hashes (fileops.BookFileHashRecorder); refusing to rewrite files")
		}
		hashRecorder = rec
	}

	allBooks, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("GetAllBooksCore: %w", err)
	}
	allAuthors, err := store.GetAllAuthors()
	if err != nil {
		return fmt.Errorf("GetAllAuthors: %w", err)
	}
	authorByID := make(map[int]string, len(allAuthors))
	for _, a := range allAuthors {
		authorByID[a.ID] = a.Name
	}
	allFiles, err := store.GetAllBookFilesCore()
	if err != nil {
		return fmt.Errorf("GetAllBookFilesCore: %w", err)
	}
	filesByBook := make(map[string][]database.BookFileCore, len(allFiles))
	for i := range allFiles {
		f := &allFiles[i]
		filesByBook[f.BookID] = append(filesByBook[f.BookID], *f)
	}

	// Skip already-processed files from a prior interrupted run.
	var existingResults []database.OperationResult
	if opID != "" {
		existingResults, err = runrecords.New(runrecords.Client(ctx)).Results(ctx, opID)
		if err != nil {
			return err
		}
	}
	done := make(map[string]bool, len(existingResults))
	for _, r := range existingResults {
		done[r.BookID] = true // BookID stores file path for this op
	}

	// Filename-only test; follows supported_extensions.
	audioExts := config.SupportedExtensionSet()
	var workItems []sct_work
	for i := range allBooks {
		b := &allBooks[i]
		author := ""
		if b.AuthorID != nil {
			author = authorByID[*b.AuthorID]
		}
		narrator := ""
		if b.Narrator != nil {
			narrator = *b.Narrator
		}
		for _, f := range filesByBook[b.ID] {
			if f.FilePath == "" || f.Missing {
				continue
			}
			if !audioExts[strings.ToLower(filepath.Ext(f.FilePath))] {
				continue
			}
			if done[f.FilePath] {
				continue
			}
			workItems = append(workItems, sct_work{
				bookID:    b.ID,
				bookTitle: b.Title,
				filePath:  f.FilePath,
				author:    author,
				narrator:  narrator,
			})
		}
	}

	totalFiles := len(existingResults) + len(workItems)
	alreadyDone := len(existingResults)
	slog.Info("scan-composer-tags files total, already done, to process", "opID", opID, "totalFiles", totalFiles, "alreadyDone", alreadyDone, "workItems_count", len(workItems))

	reporter.SetTotal(totalFiles)
	for range alreadyDone {
		reporter.Increment()
	}

	if len(workItems) == 0 {
		slog.Info("all files already processed")
		return nil
	}

	const workers = 8
	workCh := make(chan sct_work, len(workItems))
	for _, w := range workItems {
		workCh <- w
	}
	close(workCh)

	var completed int64 = int64(alreadyDone)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var saveOnce sync.Once
	var saveErr error
	save := func(row *database.OperationResult) {
		if err := runrecords.Save(ctx, row); err != nil {
			saveOnce.Do(func() { saveErr = err })
		}
	}

	for range workers {
		wg.Go(func() {
			for w := range workCh {
				if ctx.Err() != nil {
					return
				}
				if _, statErr := os.Stat(w.filePath); statErr != nil {
					if opID != "" {
						save(&database.OperationResult{
							OperationID: opID,
							BookID:      w.filePath,
							ResultJSON:  `{"category":"missing"}`,
							Status:      "missing",
						})
					}
					atomic.AddInt64(&completed, 1)
					mu.Lock()
					reporter.Increment()
					mu.Unlock()
					continue
				}

				r, needsWrite := sct_judge(w, w.author, w.narrator, fixMode)
				if !dryRun && needsWrite {
					r = sct_writeLocked(ctx, store, hashRecorder, authorByID, w, fixMode, opID, r)
				}

				if opID != "" {
					resultJSON, _ := json.Marshal(r)
					save(&database.OperationResult{
						OperationID: opID,
						BookID:      w.filePath,
						ResultJSON:  string(resultJSON),
						Status:      r.Category,
					})
				}

				atomic.AddInt64(&completed, 1)
				mu.Lock()
				reporter.Increment()
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	finalCount := atomic.LoadInt64(&completed)
	slog.Info("scan-composer-tags finished / files", "opID", opID, "finalCount", finalCount, "totalFiles", totalFiles)
	slog.Info("scan complete processed / files", "finalCount", finalCount, "totalFiles", totalFiles)
	return saveErr
}

// sct_result describes the COMPOSER field state for one audio file.
type sct_result struct {
	BookID    string `json:"book_id"`
	BookTitle string `json:"book_title"`
	FilePath  string `json:"file_path"`
	Category  string `json:"category"`
	Composer  string `json:"composer_on_disk"`
	Author    string `json:"author,omitempty"`
	Narrator  string `json:"narrator,omitempty"`
	WillWrite string `json:"will_write,omitempty"`
	Applied   bool   `json:"applied,omitempty"`
	// Protected is set when the fix was not written because the guard
	// refused a protected file. Category still says what is wrong with the tag.
	Protected bool `json:"protected,omitempty"`
	// Gone is set when the book that owns the file was deleted (or the file
	// left it) while the fix waited for the book's lock: nothing was written.
	Gone  bool   `json:"gone,omitempty"`
	Error string `json:"error,omitempty"`
}

// sct_judge reads the file's tags and decides its COMPOSER against author and
// narrator. needsWrite is whether a live run would rewrite the tag.
func sct_judge(w sct_work, author, narrator, fixMode string) (r sct_result, needsWrite bool) {
	tags, readErr := metadata.ReadRawTags(w.filePath)
	if readErr != nil {
		return sct_result{
			BookID: w.bookID, BookTitle: w.bookTitle, FilePath: w.filePath,
			Category: "read_error", Error: readErr.Error(),
		}, false
	}
	composer := ""
	if vs, ok := tags["COMPOSER"]; ok && len(vs) > 0 {
		composer = strings.TrimSpace(vs[0])
	}
	category, willWrite := sct_categorize(composer, author, narrator, fixMode)
	return sct_result{
		BookID: w.bookID, BookTitle: w.bookTitle, FilePath: w.filePath,
		Category: category, Composer: composer,
		Author: author, Narrator: narrator, WillWrite: willWrite,
	}, category != "ok" && willWrite != composer
}

// sct_writeLocked rewrites one file's COMPOSER with the book that owns the file
// held (fileops.HoldRewriteOwner, internal/booklock): the scan and every other
// writer of that book wait for this one file, and nothing else waits for the
// run. Under the lock the owner's author and narrator are read again and the
// tag is judged again from a fresh read, so the write is decided on the book
// and the file as they are now. A file whose owner was deleted while this
// waited is skipped (Gone). planned is the result of the unlocked look.
func sct_writeLocked(ctx context.Context, store maintenance.JobStore, rec fileops.BookFileHashRecorder,
	authorByID map[int]string, w sct_work, fixMode, opID string, planned sct_result) sct_result {
	row, release, err := fileops.HoldRewriteOwner(ctx, rec, w.filePath)
	switch {
	case err != nil:
		planned.Error = fmt.Sprintf("lock the file's book: %v", err)
		return planned
	case release == nil:
		planned.Gone = true
		return planned
	}
	defer release()
	author, narrator := w.author, w.narrator
	if row != nil {
		b, err := store.GetBookByID(row.BookID)
		if err != nil {
			planned.Error = fmt.Sprintf("read the file's book again under its lock: %v", err)
			return planned
		}
		if b == nil {
			planned.Gone = true
			return planned
		}
		author, narrator = "", ""
		if b.AuthorID != nil {
			author = authorByID[*b.AuthorID]
			if author == "" {
				if a, aErr := store.GetAuthorByID(*b.AuthorID); aErr == nil && a != nil {
					author = a.Name
				}
			}
		}
		if b.Narrator != nil {
			narrator = *b.Narrator
		}
	}
	r, needsWrite := sct_judge(w, author, narrator, fixMode)
	if !needsWrite {
		return r
	}
	// A library-wide tag fix keeps no .bak-* sibling per file (owner decision
	// D69, as for bulk write-back).
	if writeErr := metadata.WriteSingleTagContextVia(tagger.WithoutBackup(ctx), rec, w.filePath, "COMPOSER", r.WillWrite); errors.Is(writeErr, tagger.ErrProtectedPathWrite) {
		// Keep the category (what is wrong with the tag) and flag that the fix
		// was not written because the file is protected. Overwriting the
		// category lost the finding.
		r.Protected = true
		r.Error = writeErr.Error()
		logger.New("scan-composer-tags").Info("op %s: skipping protected file %s: %v",
			logger.SanitizeLogValue(opID), logger.SanitizeLogValue(w.filePath), writeErr)
	} else if writeErr != nil {
		r.Error = writeErr.Error()
		slog.Warn("scan-composer-tags write failed", "opID", opID, "w", w.filePath, "writeErr", writeErr)
	} else {
		r.Applied = true
		slog.Info("scan-composer-tags COMPOSER", "opID", opID, "composer", r.Composer, "newValue", r.WillWrite, "filePath", w.filePath)
	}
	return r
}

// sct_work is one unit of work dispatched to the parallel reader pool.
type sct_work struct {
	bookID    string
	bookTitle string
	filePath  string
	author    string
	narrator  string
}

// sct_categorize returns the problem category and the value that should
// be written in the given fix_mode ("set_narrator" or "clear").
func sct_categorize(composer, author, narrator, fixMode string) (category, willWrite string) {
	composerLower := strings.ToLower(strings.TrimSpace(composer))
	authorLower := strings.ToLower(strings.TrimSpace(author))
	narratorLower := strings.ToLower(strings.TrimSpace(narrator))

	if fixMode == "set_narrator" {
		willWrite = strings.TrimSpace(narrator)
	} else {
		willWrite = ""
	}

	if strings.TrimSpace(composer) == "" {
		if fixMode == "set_narrator" && strings.TrimSpace(narrator) != "" {
			return "missing_narrator", strings.TrimSpace(narrator)
		}
		return "ok", ""
	}

	if author != "" && composerLower == authorLower {
		return "composer_equals_author", willWrite
	}
	if narrator != "" && composerLower == narratorLower {
		if fixMode == "set_narrator" {
			return "ok", strings.TrimSpace(narrator)
		}
		return "composer_equals_narrator", ""
	}
	return "composer_mismatch", willWrite
}

// Policy: ResumeRestart. CanResume() is true and this job checkpoints nothing,
// so a resume re-runs it; ResumeRestart is what allows that to happen at all.
//
// SCOPE: this makes the declaration correct, and correct is only consulted on
// one path. resumeAfterStartup takes its candidates from ListActiveOperationsV2
// (the opv2:act: index = queued|running), and every clean shutdown writes a
// status that deletes that key -- so a job stopped by a deploy is invisible to
// the sweep whatever its policy says, and only a hard kill leaves a row it can
// act on. That gap is pre-existing, affects every v2 op, and is tracked in
// todo.d/20260823-v2-resume-sweep-is-blind-to-interrupted-rows.md. Declaring
// ResumeDrop here would additionally throw the run away on the one path that
// does work.
//
// This was ResumeDrop until 2026-08-23, on the reasoning that a dry_run:true job
// could not take ResumeRequeue because server.resumeV2Op re-enqueues with nil
// params, under which DryRun resolves to false and a preview runs for real. That
// reasoning no longer applies, on two independent grounds. First, resumeV2Op is
// unreachable for maintenance: its one caller is fed from GetInterruptedOperations
// (v1 rows) and dispatches only when opRegistry.Def(op.Type) resolves, but v1
// maintenance rows are typed "maintenance:<job>" while v2 defs are
// "maintenance.<job>", and RegisterOp rejects ids containing ":". Second, and
// decisively, ResumeRestart never requeues at all — it updates the existing row
// in place, so Params (dry_run included) is preserved by construction rather than
// reconstructed. TestResume_PreservesParamsAcrossRestartAndRequeue pins that.
//
// ResumeDrop was not a no-op choice: until the v1 op minter was retired, these
// jobs were resumed by server.resumeLegacyOp's default branch off the v1 row, so
// the declared policy never had to be correct. That branch is gone, and without
// this a job advertising CanResume() would silently never resume.
func (j *scanComposerTagsJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.RestartPolicy()
}
