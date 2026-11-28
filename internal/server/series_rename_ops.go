// file: internal/server/series_rename_ops.go
// version: 1.9.1
// guid: f9b6a9b0-62cc-40eb-8c93-e281b6dce050
// last-edited: 2026-11-28

// series_rename_ops registers entities.series-rename, the queued operation
// behind PUT /series/:id/name and PATCH /series/:id. Both endpoints used to
// rename synchronously and record nothing, so a rename could not be undone.
// The op performs the same rename and journals one series_rename change row
// under its own op id, which RevertService.RevertOperation already knows how
// to reverse (compare-and-set against the recorded new name).

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	ulid "github.com/oklog/ulid/v2"
)

// seriesRenameOpID is the OperationDef id the entities handlers enqueue.
const seriesRenameOpID = "entities.series-rename"

// seriesRenameOpParams holds the parameters for entities.series-rename. The
// entities package mirrors it; the json tags MUST stay identical.
//
// There is deliberately no old-name field: the op reads the current name
// itself. A read alone does not make the journal correct, because another
// writer (dedup.MergeSeries, series-normalize) can rename the series between
// the read and the write; runSeriesRename's compare-and-set write is what
// guarantees the journaled OldValue is the name actually replaced.
type seriesRenameOpParams struct {
	SeriesID int    `json:"series_id"`
	Name     string `json:"name"`
}

// seriesRenameStore is the store surface the op needs.
type seriesRenameStore interface {
	GetSeriesByID(id int) (*database.Series, error)
	RenameSeriesIfCurrent(id int, expectCurrent, newName string) error
	CreateOperationChange(change *database.OperationChange) error
	MarkOperationChangesReverted(operationID string, changeIDs []string) error
}

// seriesRenameMaxAttempts bounds runSeriesRename's read-journal-write retries
// when another writer renames the series between the read and the write.
const seriesRenameMaxAttempts = 3

// runSeriesRename renames series seriesID to name and journals the undo row.
// It returns changed=false, and writes nothing, when the series already has
// that exact name.
//
// Each attempt reads the current name, journals it as OldValue, then writes
// with RenameSeriesIfCurrent: the rename lands only if the series still holds
// the name just journaled, checked under the store's series name-index lock.
// So the journaled OldValue is always the name the write replaced, and a later
// undo cannot restore a name some other writer had already replaced.
//
// If the series was renamed in between, the attempt's row names a change that
// never happened. It is marked reverted at once, so neither the revert nor the
// undo preflight acts on it, and the attempt repeats against the new name, up
// to seriesRenameMaxAttempts times.
//
// The journal row is written BEFORE the rename, so every rename that lands has
// its undo row. If the op dies between the two, the row names a change that
// never happened; the revert counts it already restored (the series still
// holds OldValue), so it is harmless. The other order would leave a completed
// rename with no way back whenever the journal write failed.
//
// RenameSeriesIfCurrent keeps UpdateSeriesName's collision behaviour: it does
// not refuse a name another series under the same author already holds (the
// series:name: index key is overwritten), and neither did the synchronous
// handlers, so collisions behave as before.
func runSeriesRename(store seriesRenameStore, opID string, seriesID int, name string) (changed bool, err error) {
	for attempt := 1; ; attempt++ {
		series, err := store.GetSeriesByID(seriesID)
		if err != nil {
			return false, fmt.Errorf("series-rename: read series %d: %w", seriesID, err)
		}
		if series == nil {
			return false, fmt.Errorf("series-rename: series %d not found", seriesID)
		}
		oldName := series.Name
		if oldName == name {
			return false, nil
		}
		id := seriesID
		rowID := ulid.Make().String()
		if err := database.RecordOperationChange(store, &database.OperationChange{
			ID:          rowID,
			OperationID: opID,
			SeriesID:    &id,
			ChangeType:  undo.ChangeTypeSeriesRename,
			FieldName:   "series_name",
			OldValue:    oldName,
			NewValue:    name,
		}); err != nil {
			return false, fmt.Errorf("series-rename: journal undo row for series %d: %w", seriesID, err)
		}
		werr := store.RenameSeriesIfCurrent(seriesID, oldName, name)
		if werr == nil {
			return true, nil
		}
		if !errors.Is(werr, database.ErrRenameSeriesRenamedSince) {
			return false, fmt.Errorf("series-rename: rename series %d: %w", seriesID, werr)
		}
		// Renamed by another writer since the read: this attempt's row never
		// happened. Retire it before retrying so a later undo skips it.
		if merr := store.MarkOperationChangesReverted(opID, []string{rowID}); merr != nil {
			return false, fmt.Errorf("series-rename: series %d renamed concurrently; retire unused undo row: %w", seriesID, merr)
		}
		if attempt >= seriesRenameMaxAttempts {
			return false, fmt.Errorf("series-rename: series %d kept being renamed by another writer (%d attempts): %w", seriesID, attempt, werr)
		}
	}
}

// invalidateSeriesCaches drops the caches a series rename makes stale: the
// GET /series list and the series-duplicates tab. The forward op and the undo
// revert both call it.
func (s *Server) invalidateSeriesCaches() {
	if s.dedupCache != nil {
		s.dedupCache.Invalidate("series-duplicates")
	}
	if s.seriesCache != nil {
		s.seriesCache.InvalidateAll()
	}
}

// invalidateBookDuplicateCaches drops the "book-dedup-scan" entry that the
// dedup.book-scan op writes; the retired merge-undo routes did the same, and
// revertOperation now does it for a reverted combine or sibling move. That key
// currently has no reader: its
// only one, GET /audiobooks/duplicates/scan-results, went with 03-PR12, and the
// op has no HTTP launcher left. Whether the op and this invalidation stay is
// the open decision with brief area 04, recorded in
// todo.d/2026-10-17-remove-audiobooks-duplicates-410-stubs.md.
// Behaviour is kept until then. (The group-list key "book-duplicates" went with
// GET /audiobooks/duplicates, 03-PR12.)
func (s *Server) invalidateBookDuplicateCaches() {
	if s.dedupCache != nil {
		s.dedupCache.Invalidate("book-dedup-scan")
	}
}

// revertOperation is the operations handler's revert: it reverses the
// operation's change ledger and, when any series row was restored (a
// rename, a created or deleted series, a book's series link), drops the series
// caches so GET /series shows the restored state at once;
// when any merge_combine_journal or merge_sibling_journal row was restored (a
// combine or sibling move undone), it drops the book duplicate caches, as the
// retired merge-undo routes did; when any
// author merge or reclassify row was restored, it drops the author list and
// dedup caches, as the merge itself does (entities.author-merge), so the
// restored author is listed again at once.
// A partial revert still invalidates, since its restored rows did land.
// actor is the user who asked for the revert; the decision records it writes
// name them.
func (s *Server) revertOperation(id string, actor audiobookspkg.RevertActor) (*audiobookspkg.RevertResult, error) {
	res, err := audiobookspkg.NewRevertService(s.storeForWiring()).WithActor(actor).RevertOperation(id)
	// A restored series_rename, series_create or series_row_delete row, or a
	// book's series link put back (series-denumber), changes what GET /series lists.
	if res.RestoredSeriesRows() {
		s.invalidateSeriesCaches()
	}
	// A merge_sibling_journal row (a merge's sibling move undone) changes
	// version groups the same way, so it drops the same caches.
	if res != nil && (res.RestoredTypes[undo.ChangeTypeMergeCombineJournal] > 0 || res.RestoredTypes[undo.ChangeTypeMergeSiblingJournal] > 0) {
		s.invalidateBookDuplicateCaches()
	}
	if res != nil && restoredAuthorRows(res) {
		s.invalidateAuthorCaches()
	}
	// Whatever the result: a run that finds every row reverted already ("has
	// already been reverted", no result) may follow a run that marked the notes
	// but stopped before reopening the results. It is idempotent.
	s.reopenAppliedScanResults(id)
	return res, err
}

// restoredAuthorRows reports whether a revert wrote any author row the author
// caches read: a merge or reclassify row, an author rename, or an
// author_id_repoint (a book's primary going back to a dangling id moves it out
// of its successor's book count) that it restored, or an author delete row that
// brought the author back but failed over an alias (AuthorsPartlyRestored),
// which no restored type counts even when the author has no books to restore.
func restoredAuthorRows(res *audiobookspkg.RevertResult) bool {
	if res.AuthorsPartlyRestored > 0 {
		return true
	}
	for _, t := range []string{undo.ChangeTypeAuthorMergeCredits, undo.ChangeTypeAuthorMergeDelete, undo.ChangeTypeAuthorRename,
		undo.ChangeTypeAuthorIDRepoint, undo.ChangeTypeAuthorReclassifyCredits, undo.ChangeTypeAuthorReclassifyDelete} {
		if res.RestoredTypes[t] > 0 {
			return true
		}
	}
	return false
}

// invalidateAuthorCaches drops the caches an undone author merge or reclassify
// makes stale: the author list and every dedup tab (the merge drops the same two).
func (s *Server) invalidateAuthorCaches() {
	if s.dedupCache != nil {
		s.dedupCache.InvalidateAll()
	}
	if s.authorsCache != nil {
		s.authorsCache.InvalidateAll()
	}
}

// reopenAppliedScanResults marks the AI scan results an undone ai.author-scan-apply
// operation had applied pending again, so the review list offers them once more.
// The operation wrote one ledger note per result it applied
// (undo.ChangeTypeAIScanResultApplied); the revert marks those notes reverted only
// when every restorable row of the operation was, so a result whose merge was only
// partly undone stays applied. Runs after a partial revert too: it acts on whatever
// notes ended up reverted. Idempotent.
func (s *Server) reopenAppliedScanResults(opID string) {
	if s.aiScanStore == nil {
		return
	}
	rows, err := s.storeForWiring().GetOperationChanges(opID)
	if err != nil {
		logger.WarnCtx(context.Background(), "revert: could not read the operation's ledger to reopen its scan results", "operation_id", opID, "err", err)
		return
	}
	for _, c := range rows {
		if c.ChangeType != undo.ChangeTypeAIScanResultApplied || c.Voided || c.RevertedAt == nil {
			continue
		}
		note, derr := undo.DecodeAIScanResultApplied(c)
		if derr != nil {
			logger.WarnCtx(context.Background(), "revert: unreadable scan-result note", "operation_id", opID, "change_id", c.ID, "err", derr)
			continue
		}
		if cerr := s.aiScanStore.ClearResultApplied(note.ScanID, note.ResultID); cerr != nil {
			logger.WarnCtx(context.Background(), "revert: could not mark a scan result pending again",
				"operation_id", opID, "scan_id", note.ScanID, "result_id", note.ResultID, "err", cerr)
		}
	}
}

// seriesRenameReads is the read the series rename makes: the series row.
type seriesRenameReads interface {
	GetSeriesByID(id int) (*database.Series, error)
}

// seriesRenameWriter is the writes of the series rename: the compare-and-set
// rename, its undo journal rows, and the caches the rename makes stale.
type seriesRenameWriter interface {
	RenameSeriesIfCurrent(id int, expectCurrent, newName string) error
	CreateOperationChange(change *database.OperationChange) error
	MarkOperationChangesReverted(operationID string, changeIDs []string) error
	// InvalidateSeriesCaches drops the series list and series-duplicates caches.
	InvalidateSeriesCaches()
}

// seriesRenamePair is the seriesRenameStore runSeriesRename takes: reads from the
// env's Store, writes from its Writer.
type seriesRenamePair struct {
	seriesRenameReads
	seriesRenameWriter
}

// seriesRenameEnv is what the shared core takes from its shell (rules R2, R10).
type seriesRenameEnv struct {
	t7Env
	Store  seriesRenameReads
	Writer seriesRenameWriter
}

// seriesRenameCore is the body of the op, shared by HEAD's shell and the native
// kind.
func seriesRenameCore(p seriesRenameOpParams, env seriesRenameEnv) error {
	if p.SeriesID <= 0 || p.Name == "" {
		return fmt.Errorf("series-rename: invalid params (series_id %d, empty name %t)", p.SeriesID, p.Name == "")
	}
	opID := env.OpID
	changed, err := runSeriesRename(seriesRenamePair{env.Store, env.Writer}, opID, p.SeriesID, p.Name)
	if err != nil {
		return err
	}
	if changed {
		env.Writer.InvalidateSeriesCaches()
	}
	msg := fmt.Sprintf("Renamed series %d to %q", p.SeriesID, p.Name)
	if !changed {
		msg = fmt.Sprintf("Series %d already named %q; nothing to do", p.SeriesID, p.Name)
	}
	env.Log(slog.LevelInfo, msg)
	slog.Info("series rename op finished", "op", logger.SanitizeLogValue(opID),
		"series_id", p.SeriesID, "name", logger.SanitizeLogValue(p.Name), "changed", changed)
	return nil
}

// headSeriesRename is HEAD's side of both interfaces: the server's full store
// (s.store, not s.Ops(): ServerOpsStore does not carry the series writers, and the
// synchronous handlers wrote through the same full store) and its series caches.
type headSeriesRename struct {
	seriesRenameStore
	s *Server
}

func (h headSeriesRename) InvalidateSeriesCaches() { h.s.invalidateSeriesCaches() }

// seriesRenameDef is HEAD's definition. Its Run is the v2 shell.
func (s *Server) seriesRenameDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              seriesRenameOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "entities",
		DisplayName:     "Series Rename",
		Description:     "Rename a series. Undoable from the operation's revert.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     false,
		Isolate:         false,
		Timeout:         5 * time.Minute,
		// Interactive: a person clicked this and a single write is all it does, so it
		// does not wait out the post-restart startup warmup (see NoWarmupWait).
		NoWarmupWait: true,
		// ResumeDrop: the journal row is written before the rename, so a re-run
		// after a crash between the two could add a second row under the same op
		// id. The rename is one write; an interrupted one surfaces as
		// interrupted_dropped for the user to re-issue.
		ResumePolicy:   opsregistry.ResumeDrop,
		ConcurrencyKey: seriesRenameOpID,
		// Writes: the dispatcher's write-set gate keeps this op from starting
		// while another series writer (dedup.series-merge, series-normalize)
		// runs. The compare-and-set in runSeriesRename is what keeps the
		// journal correct; this just makes the retry path rare.
		Writes:       []opsregistry.Resource{opsregistry.ResSeries},
		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p seriesRenameOpParams
			if err := json.Unmarshal(rawParams, &p); err != nil {
				return fmt.Errorf("series-rename: decode params: %w", err)
			}
			h := headSeriesRename{seriesRenameStore: s.storeForWiring(), s: s}
			return seriesRenameCore(p, seriesRenameEnv{t7Env: t7HeadEnv(reporter, true), Store: h, Writer: h})
		},
	}
}

// RegisterSeriesRenameOp registers the "entities.series-rename" v2 OperationDef.
func (s *Server) RegisterSeriesRenameOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.seriesRenameDef())
}

// seriesRenameNative is the native books.entities.series-rename kind. It renames
// one series and journals the undo row under the run id.
func (s *Server) seriesRenameNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(seriesRenameOpID)
	c := t7Common(s.seriesRenameDef(), sched)
	// The effects are the union of the kind's gated rows (booksT7SeriesRenameRow,
	// traced in books_t7_library_a5.go). HEAD declared series alone: the undo
	// journal the op writes under its own id is the operations resource.
	c.Effects = t7Writes(booksT7SeriesRenameRow()...)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			p, err := t7DecodeNative[seriesRenameOpParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, seriesRenameCore(p, seriesRenameEnv{t7Env: t7NativeEnv(rc), Store: deps.Store, Writer: w})
		},
	})
}

func init() {
	addOpRegistrar(func(s *Server, reg *opsregistry.Registry) error { return s.RegisterSeriesRenameOp(reg) })
}
