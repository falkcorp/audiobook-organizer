// file: internal/server/scan_process.go
// guid: 5f5a0219-1bc5-4fd7-8b26-2b3a11143224

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
)

// reasonScan: what a scan batch holds for its whole run, narrowed to its
// folders and their books by Subjects.
const reasonScan = "scan batch: its folders' files, authors and series, narrowed by Subjects"

// scanBookRows are the rows a scan writes per book, declared per item: the
// book row and the rows keyed by it (a new book's ident: rows, a rescan's
// stale stamp and ident: rows, the dirty marks). The scanner writes them only
// while it holds the book (its core ref and its scan lock, internal/scanner
// scan_book_lock.go), a book it creates included, whose id it mints and holds
// first; the auto-organize hook organizes each book under its lock (its
// version group and the organized copy's id with it); the import's closing
// auto-quarantine pass quarantines each book under its lock. So a scan runs
// beside the per-book writers of these rows (metadata.candidate-fetch, the
// maintenance fixers) and waits only for the books both touch, and still
// waits for a whole-run writer of them (ident-index-rebuild, pcache-sweep).
var scanBookRows = []ops.Resource{ops.ResBooks, ops.ResMetadataCache, ops.ResIndexes}

// scanKeyedRows are the scanBookRows that are not the book row: a batch's
// Subjects name them kind-wide (processSubjects), and its books by id.
var scanKeyedRows = []ops.Resource{ops.ResMetadataCache, ops.ResIndexes}

// scanProcessEffects is books.library.scan-process's Effects: the per-book
// rows per item, everything else for the whole run, narrowed by Subjects.
func scanProcessEffects() tasks.Effects {
	whole := []ops.Resource{ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles, ops.ResActivity, ops.ResEmbeddings, ops.ResScanPending}
	return t7Writes(append(slices.Clone(whole), scanBookRows...)...).
		PerItem(t7Res(scanBookRows...)...).
		WholeKindOf(reasonScan, t7Res(whole...)...)
}

const scanProcessKind tasks.Kind = "books.library.scan-process"

type processParams struct {
	IDs []string `json:"ids,omitempty"`
	// MaxFolders bounds the whole chain of batches this run starts, its own IDs
	// included. Zero drains the queue: every batch then starts the next until
	// nothing is waiting.
	MaxFolders int `json:"max_folders,omitempty"`
	// SkipOrganize keeps the auto-organize hook off for the whole chain, so its
	// folders are read without a book being copied or moved. It does not touch
	// the auto_organize setting.
	SkipOrganize bool `json:"skip_organize,omitempty"`
}

func decodeProcessParams(raw json.RawMessage) (processParams, error) {
	p, err := t7DecodeNative[processParams](scanProcessKind, raw)
	switch {
	case err != nil:
		return p, err
	case p.MaxFolders < 0:
		return p, fmt.Errorf("%s: max_folders must not be negative", scanProcessKind)
	case p.MaxFolders > 0 && len(p.IDs) > p.MaxFolders:
		return p, fmt.Errorf("%s: %d ids exceed max_folders %d", scanProcessKind, len(p.IDs), p.MaxFolders)
	}
	return p, nil
}

// next is the params of the batch that follows p, without its IDs, and how many
// folders it may take. ok is false when p used up the chain's limit.
func (p processParams) next(batch int) (next processParams, limit int, ok bool) {
	next = processParams{SkipOrganize: p.SkipOrganize}
	if p.MaxFolders == 0 {
		return next, batch, true
	}
	next.MaxFolders = p.MaxFolders - len(p.IDs)
	return next, min(batch, next.MaxFolders), next.MaxFolders > 0
}

func processKey(raw json.RawMessage) (string, error) {
	p, err := decodeProcessParams(raw)
	if err != nil || len(p.IDs) > 0 {
		return "", err
	}
	// A bounded start must not collapse into a queued unbounded one.
	if p.MaxFolders > 0 || p.SkipOrganize {
		return fmt.Sprintf("oldest:max=%d:skip_organize=%t", p.MaxFolders, p.SkipOrganize), nil
	}
	return "oldest", nil
}

// The empty coordinator enqueues concrete ids before any scanning. This lets
// dispatch compute the batch's subjects before its first write. Include the
// unchanged siblings too, since a new chapter may belong to their book.
func (s *Server) processSubjects(raw json.RawMessage) ([]entity.Ref, error) {
	p, err := decodeProcessParams(raw)
	if err != nil {
		return nil, err
	}
	if len(p.IDs) == 0 {
		return t7Res(ops.ResScanPending), nil
	}
	db, ok := s.storeForWiring().(database.ScanPendingStore)
	if !ok {
		return nil, errors.New("pending scans unavailable")
	}
	// The rows keyed by a book, kind-wide and per item (scanProcessEffects):
	// the dispatcher uses only what Subjects returns, so without them a
	// whole-run writer of those rows would run beside the batch. The books
	// themselves are named by id below; one the batch creates or reaches
	// outside them it holds with LockRefs (booklock) before writing it.
	refs := t7Res(scanKeyedRows...)
	seen := map[string]bool{}
	for _, id := range p.IDs {
		if id == "" {
			return nil, errors.New("empty folder id")
		}
		refs = append(refs, tasks.ResID("books", string(ops.ResScanPending), id))
		row, err := db.GetScanPending(context.Background(), id)
		if err != nil {
			return nil, err
		}
		if row == nil {
			continue
		}
		entries, err := os.ReadDir(row.Folder)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			files, err := database.BookFileRowsAtPath(s.storeForWiring(), filepath.Join(row.Folder, entry.Name()))
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				if file.BookID != "" && !seen[file.BookID] {
					seen[file.BookID] = true
					refs = append(refs, tasks.ResID("books", string(ops.ResBooks), file.BookID))
				}
			}
		}
	}
	return refs, nil
}

func (s *Server) scanProcessNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	head := s.libraryScanDef()
	head.ID = "library.scan-process"
	head.ConcurrencyKey = head.ID
	head.DedupeQueuedRuns = false
	c := t7Common(head, sched)
	c.Title = "Process pending scan folders"
	c.Help = "Read tags and process new or changed files in small folder batches."
	c.Dedupe.Key = processKey
	c.Resume = t7Resume(opsregistry.ResumeRestart, true)
	c.Effects = scanProcessEffects()
	c.Subjects = s.processSubjects
	c.Yields = true
	c.Enqueues = []tasks.Kind{scanProcessKind}
	return tasks.Task(scanProcessKind, tasks.TaskSpec[json.RawMessage, scanProcessResult]{Common: c, Run: func(rc *tasks.RC, raw json.RawMessage) (scanProcessResult, error) {
		if err := t7LiveOnly(rc, scanProcessKind); err != nil {
			return nil, err
		}
		p, err := decodeProcessParams(raw)
		if err != nil {
			return nil, err
		}
		w, err := t7NewWriter(scanProcessKind, deps, rc)
		if err != nil {
			return nil, err
		}
		result := scanProcessResult{}
		err = w.ProcessPending(rc.Context(), func() error { return s.runPending(rc, p, result) })
		return result, err
	}})
}

// scanProcessResult is one scan-process batch's result (runPending's keys).
type scanProcessResult map[string]any

// RunSummary is the batch's line under itself: the books it saved, and how
// many of them are new, from how many files and folders, and what is left in
// the queue.
func (r scanProcessResult) RunSummary() string {
	if why, ok := r["skipped"].(string); ok && why != "" {
		return "skipped: " + why
	}
	n := func(k string) int {
		switch v := r[k].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
		return 0
	}
	if n("files") == 0 && n("folders_done") == 0 && n("folders_failed") == 0 {
		return "nothing waiting to process"
	}
	parts := []string{fmt.Sprintf("%d books saved (%d new) from %d files in %d folders", n("books_saved"), n("books_created"), n("files"), n("folders_done"))}
	if f := n("folders_failed"); f > 0 {
		parts = append(parts, fmt.Sprintf("%d folders failed", f))
	}
	if f := n("files_failed"); f > 0 {
		parts = append(parts, fmt.Sprintf("%d files failed", f))
	}
	if f := n("folders_still_arriving"); f > 0 {
		parts = append(parts, fmt.Sprintf("%d folders left for later, their files are still arriving", f))
	}
	parts = append(parts, leftAloneSummary(n)...)
	if limited, _ := r["folder_limit_reached"].(bool); limited {
		parts = append(parts, "stopped at its folder limit")
	}
	if left, ok := r["files_left_after"]; ok && left != nil {
		parts = append(parts, fmt.Sprintf("%d files left in the queue", n("files_left_after")))
	}
	return strings.Join(parts, ", ")
}

// addLeftAlone adds what a scan left alone on purpose to a run's result.
func addLeftAlone(out map[string]any, t scanner.LeftAlone) {
	add := func(k string, n int) {
		before, _ := out[k].(int)
		out[k] = before + n
	}
	add("files_of_trashed_books", t.Files)
	add("new_files_held_back", t.NewHeld)
	add("changed_files_held_back", t.ChangedHeld)
	add("repeated_files_not_added", t.Repeats)
	add("lookalike_files_held_back", t.Lookalikes)
	add("copies_kept_apart", t.Copies)
	add("books_not_imported_copy", t.CopyBooks)
	add("books_not_imported_only_hidden", t.HiddenBooks)
	add("books_not_imported_only_trashed", t.TrashedBooks)
	add("books_not_imported_lookalike", t.AlikeBooks)
	add("loose_pieces_held_back", t.LoosePieces)
	add("stub_books_not_filled", t.StubBooks)
	if len(t.Held) > 0 {
		before, _ := out["held_back_sample"].([]string)
		held := append(before, t.Held...)
		out["held_back_sample"] = held[:min(len(held), scanner.MaxFileFailureSamples)]
	}
}

// leftAloneSummary is the run summary's share of addLeftAlone. Files that can be
// new audio come first and by themselves: someone may be waiting for them.
func leftAloneSummary(n func(key string) int) []string {
	var parts []string
	for _, r := range []struct{ key, text string }{
		{"new_files_held_back", "%d new files held back beside a trashed book (paths in the log)"},
		{"changed_files_held_back", "%d changed files of trashed books held back (paths in the log)"},
		{"lookalike_files_held_back", "%d new files held back, they look like files their books have (paths in the log)"},
		{"books_not_imported_lookalike", "%d new books held back, they look like books the library has (paths in the log)"},
		{"loose_pieces_held_back", "%d loose files held back, they look like pieces of one book (paths in the log)"},
		{"stub_books_not_filled", "%d unfinished entries not filled up, the library lists the book whole elsewhere (paths in the log)"},
		{"books_not_imported_only_hidden", "%d new books held back, only hidden books have their audio (paths in the log)"},
		{"books_not_imported_only_trashed", "%d new books held back, only trashed books have their audio (paths in the log)"},
		{"books_not_imported_copy", "%d copies of books the library has not imported"},
		{"repeated_files_not_added", "%d files not added, their books have them already"},
		{"copies_kept_apart", "%d copies of books stored elsewhere left alone"},
		{"files_of_trashed_books", "%d files left alone, they belong to trashed books"},
	} {
		if c := n(r.key); c > 0 {
			parts = append(parts, fmt.Sprintf(r.text, c))
		}
	}
	return parts
}

// scanPoint follows the executor-stamped parent, never a point name
// supplied in start parameters. Each child persists the decision for its
// own restart and for the next low-priority batch.
func (s *Server) scanPoint(rc *tasks.RC) taskkit.PointHandle {
	if rc.Kind() == scanProcessKind && s.taskClient != nil {
		client := s.taskClient()
		if records, ok := client.(tasks.RunRecords); ok {
			view, err := client.Get(rc.Context(), rc.RunID())
			if err == nil && view.Parent != "" {
				raw, found, e := records.Checkpoint(rc.Context(), view.Parent, taskkit.PointCheckpoint)
				var name string
				if e == nil && found && json.Unmarshal(raw, &name) == nil {
					return taskkit.RunPoint(rc, s.restorePoints, &name)
				}
			}
		}
	}
	if !scanAutoOrganizeEnabled() {
		return taskkit.PointHandle{}
	}
	return taskkit.RunPoint(rc, s.restorePoints, nil)
}

func (s *Server) runPending(rc *tasks.RC, p processParams, out map[string]any) (runErr error) {
	db, ok := s.storeForWiring().(database.ScanPendingStore)
	if !ok || s.scanService == nil {
		return errors.New("pending scanner unavailable")
	}
	ctx := rc.Context()
	if p.SkipOrganize {
		ctx = withoutAutoOrganize(ctx)
		out["organize_skipped"] = true
	}
	// The timer and boot start an empty coordinator. While a chain of batches
	// is already draining the queue (each batch enqueues the next), another
	// coordinator would only start a second chain racing it for the same
	// folders, and sit in the queue as an idle run the whole time.
	if len(p.IDs) == 0 {
		busy, err := s.otherScanProcessActive(ctx, rc.RunID())
		if err != nil {
			return err
		}
		if busy {
			out["skipped"] = "another batch is already processing the scan queue"
			return nil
		}
	}
	// Empty coordinators only enqueue work. The first concrete batch
	// owns a point if discovery did not already checkpoint one.
	var point taskkit.PointHandle
	chained := false
	if len(p.IDs) > 0 {
		point = s.scanPoint(rc)
		point.Record(out)
		defer func() {
			more := chained
			if !more && p.MaxFolders > 0 {
				// A bounded batch can have siblings from the same discovery,
				// which share its restore point: only the last one releases it.
				// An unreadable run list keeps the point.
				active, err := s.otherScanProcessActive(context.WithoutCancel(ctx), rc.RunID())
				more = err != nil || active
			}
			o := taskkit.Outcome{Written: count(out, "books_saved", "folders_done"), Attempted: count(out, "files"), Failed: count(out, "files_failed"), Err: runErr, Continue: more}
			folders := o
			folders.Attempted = count(out, "folders_done", "folders_failed")
			folders.Failed = count(out, "folders_failed")
			var thresholds taskkit.Thresholds
			if s.restoreThresholds != nil {
				thresholds = s.restoreThresholds()
			}
			if folders.Reason(thresholds) != "" {
				o = folders
			}
			s.finishMap(rc, point, out, o)
		}()
	}
	// This kind owns every claim and has a single exclusive concurrency key.
	// Reclaim our own interrupted attempt. Preserve unknown or live owners.
	if err := db.ReclaimStaleScanPending(ctx, func(owner string) bool {
		if owner == string(rc.RunID()) {
			return false
		}
		if s.taskClient == nil || s.taskClient() == nil {
			return true
		}
		view, e := s.taskClient().Get(ctx, tasks.RunID(owner))
		return e != nil || !view.State.Terminal()
	}); err != nil {
		return err
	}
	var state scanner.PendingProgress
	if _, err := rc.Restore(&state); err != nil {
		return err
	}
	env := t7NativeEnv(rc)
	// The scan pipeline reports its own (current, total) per folder step, which
	// would replace the batch's bar with a sub-step's ("done 0 of 189"). Keep the
	// batch's files done / files claimed as the run's progress, and take only the
	// pipeline's message.
	var filesDone, filesTotal atomic.Int64
	log := operations.LoggerFromReporter(pendingReporter{t7ProgressReporter: env.reporter(), done: &filesDone, total: &filesTotal})
	// One read of the whole queue per run: each run drains one batch and
	// chains the next, so the batch total alone restarts at every run and
	// never says how much of the scan is left (SCAN-PROGRESS-ESTIMATE). A
	// failed count only drops the overall figure from the message.
	queued := -1
	if _, files, cerr := db.CountScanPending(ctx); cerr == nil {
		queued = files
	}
	err := scanner.DrainPending(ctx, db, string(rc.RunID()), p.IDs, &state, func(folder string) error {
		filesDone.Store(int64(state.Files))
		env.progress(state.Files, state.Total, pendingProgressMessage(state.Files, state.Total, queued, filepath.Base(folder)))
		return rc.Checkpoint(state)
	}, func(batch scanner.PendingBatch) error {
		filesDone.Store(int64(state.Files))
		filesTotal.Store(int64(state.Total))
		req := &scanner.ScanRequest{OnBookCounts: func(_, saved, created int) {
			out["books_saved"] = count(out, "books_saved") + saved
			out["books_created"] = count(out, "books_created") + created
		}, OnFileFailures: func(n int, sample []scanner.FileFailure) {
			out["files_failed"] = count(out, "files_failed") + n
			out["files_failed_sample"] = sample
		}, OnOrganizeTally: func(counts map[string]int) { out["organize_outcomes"] = counts }, OnLeftAlone: func(t scanner.LeftAlone) { addLeftAlone(out, t) }}
		// A full sweep marks even cache hits changed. Force the deep
		// pipeline to honor that decision instead of skipping those files.
		for _, row := range batch.Rows {
			if row.FullSweep {
				req.ForceUpdate = new(true)
				break
			}
		}
		return s.scanService.ProcessPending(ctx, req, log, batch)
	})
	out["folders_done"], out["folders_released"], out["folders_failed"], out["files"] = state.Done, state.Released, state.Failed, state.Files
	if _, files, cerr := db.CountScanPending(ctx); cerr == nil {
		out["files_left_after"] = files
	}
	if err != nil {
		return err
	}
	out["folders_deferred"], out["folders_still_arriving"] = state.Deferred, state.Arriving
	// Keep chaining while ready folders remain, even when this batch finished
	// none of its own. A folder that was not ready is parked (NotBefore), so
	// the next batch cannot pick it again and there is no tight loop. Stopping
	// here instead (as before 2026-12-21) left the whole queue to the
	// 15-minute timer, which picked the same unready folders every time.
	skip := map[string]bool{}
	for _, id := range p.IDs {
		skip[id] = true
	}
	limit := 200
	if s.pendingBatchSize != nil {
		if n := s.pendingBatchSize(); n > 0 {
			limit = n
		}
	}
	next, limit, ok := p.next(limit)
	if !ok {
		out["folder_limit_reached"] = true
		return nil
	}
	next.IDs, err = scanner.PendingIDs(ctx, db, limit, skip)
	if err != nil || len(next.IDs) == 0 {
		return err
	}
	chained = true
	_, err = rc.Enqueue(scanProcessKind, next, nextBatchPriority)
	return err
}

// nextBatchPriority queues a chained batch at low priority. Dispatch order is
// priority, then enqueue time, and a batch enqueues its successor before it
// ends. At the batch's own normal priority the successor was always the first
// candidate once the batch finished, so a low-priority job waiting on the
// scan's books (the credits backfill, say) never got a turn until the whole
// backlog drained, which can take days. At low priority every job that was
// already waiting when the batch ended goes first, and the scan continues
// after it.
func nextBatchPriority(r *tasks.StartRequest) { r.Priority = tasks.PriorityLow }

// pendingReporter keeps a deep run's bar on the batch's files done out of files
// claimed while the scan pipeline's own progress calls supply the message.
type pendingReporter struct {
	t7ProgressReporter
	done, total *atomic.Int64
}

func (r pendingReporter) UpdateProgress(_, _ int, message string) error {
	r.env.progress(int(r.done.Load()), int(r.total.Load()), message)
	return nil
}

// otherScanProcessActive reports whether a scan-process run other than self is
// queued or running.
func (s *Server) otherScanProcessActive(ctx context.Context, self tasks.RunID) (bool, error) {
	if s.taskClient == nil || s.taskClient() == nil {
		return false, nil
	}
	for view, err := range s.taskClient().Runs(ctx, tasks.RunQuery{Kinds: []tasks.Kind{scanProcessKind}, RunFilter: tasks.RunFilter{Limit: 1000}}) {
		if err != nil {
			return false, err
		}
		if view.ID != self && !view.State.Terminal() {
			return true, nil
		}
	}
	return false, nil
}

// pendingProgressMessage is the deep run's progress line: this batch's count
// and, when the queue could be read at the run's start (queued >= 0), the
// files still waiting across the whole scan queue, this batch's rest included.
func pendingProgressMessage(done, batchTotal, queued int, folder string) string {
	msg := fmt.Sprintf("Processed %d of %d new or changed files in this batch (folder: %s)", done, batchTotal, folder)
	if queued >= 0 {
		msg += fmt.Sprintf("; %d files left in the scan queue", max(queued-done, 0))
	}
	return msg
}

// SetPendingBatchSize binds the live configuration reader at registration.
func (s *Server) SetPendingBatchSize(read func() int) { s.pendingBatchSize = read }

// HasPendingScans includes abandoned claims so a crash can be recovered even
// when no new files have appeared since the last batch.
func (s *Server) HasPendingScans() (bool, error) {
	db, ok := s.storeForWiring().(database.ScanPendingStore)
	if !ok {
		return false, nil
	}
	n, _, err := db.CountScanPending(context.Background())
	return n > 0, err
}
