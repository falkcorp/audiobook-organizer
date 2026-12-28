// file: internal/plugins/maintenance/kinds_t6_g3_head_test.go
// guid: 57428551-1b73-46d6-af63-31180624cce9

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	pathutil "github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/sweep"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
	"github.com/falkcorp/audiobook-organizer/internal/versions"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// headT6g3Writer is t6g3Writer over HEAD's dependencies: each method calls what
// HEAD's body called, in the same order with the same arguments. The store the
// shell captured (HEAD's OpsStore at the start of the run) is read eagerly, once,
// in t6g3HeadBase, and is the one every store-reaching write uses, so the writer
// never re-reads the plugin's dependencies for it (nil: errT6g3NoStore). Only the
// non-store dependencies (purge, activity, trash, the operation queue) are read
// lazily, so a test double is touched only by the method a test reaches.
type headT6g3Writer struct {
	p     *Plugin
	store OpsStore
}

func (w headT6g3Writer) RunAutoPurgeSoftDeleted(ctx context.Context, opID string) error {
	return w.p.deps.RunAutoPurgeSoftDeleted(ctx, opID)
}

func (w headT6g3Writer) ActivityFlushOp(opID string) { w.p.deps.ActivityFlushOp(opID) }

func (w headT6g3Writer) ResolveTombstoneChains() (int, error) {
	store := w.store
	if store == nil {
		return 0, errT6g3NoStore
	}
	return store.ResolveTombstoneChains()
}

func (w headT6g3Writer) CleanupTrashedVersions(ctx context.Context) (versions.CleanupResult, error) {
	return w.p.deps.CleanupTrashedVersions(ctx)
}

func (w headT6g3Writer) CleanupOrphanedTempFiles(rootDir string, opID string) int {
	return w.p.deps.CleanupOrphanedTempFiles(rootDir, opID)
}

func (w headT6g3Writer) CleanupStaleTempFiles(root string, app pathutil.AppDirs, maxAge time.Duration) int {
	return transcode.CleanupStaleTempFiles(root, app, maxAge, false)
}

func (w headT6g3Writer) RemoveOldBackupFiles(ctx context.Context, root string, app pathutil.AppDirs,
	match func(name string) (time.Time, bool), maxAge time.Duration,
	log func(level slog.Level, msg string, kv ...any)) (int, error) {
	return sweep.RemoveOldBackupFiles(ctx, root, app, match, maxAge, log)
}

func (w headT6g3Writer) CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error) {
	return w.p.deps.CompactActivityEntries(ctx, cutoff, progress)
}

func (w headT6g3Writer) MaintainActivityLog(ctx context.Context, changeDays, debugDays int) (int, int, int64, error) {
	return w.p.deps.MaintainActivityLog(ctx, changeDays, debugDays)
}

func (w headT6g3Writer) SetUserPreferenceForUser(userID, key, value string) error {
	store := w.store
	if store == nil {
		return errT6g3NoStore
	}
	return store.SetUserPreferenceForUser(userID, key, value)
}

func (w headT6g3Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	store := w.store
	if store == nil {
		return nil, errT6g3NoStore
	}
	return store.ModifyBook(id, fn)
}

func (w headT6g3Writer) SetRaw(key string, value []byte) error {
	store := w.store
	if store == nil {
		return errT6g3NoStore
	}
	return store.SetRaw(key, value)
}

func (w headT6g3Writer) ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	store := w.store
	if store == nil {
		return nil, database.BookCreditsEdit{}, errT6g3NoStore
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](store)
	if !ok {
		return nil, database.BookCreditsEdit{}, fmt.Errorf("%w: store is %T, which cannot write a book's credits and row together (ModifyBookCredits)", errT6g3NoCapability, store)
	}
	return m.ModifyBookCredits(bookID, fn)
}

func (w headT6g3Writer) CreateNarrator(name string) (*database.Narrator, error) {
	store := w.store
	if store == nil {
		return nil, errT6g3NoStore
	}
	return store.CreateNarrator(name)
}

func (w headT6g3Writer) DeleteNarrator(id int) error {
	store := w.store
	if store == nil {
		return errT6g3NoStore
	}
	return store.DeleteNarrator(id)
}

func (w headT6g3Writer) CreateOperationChange(change *database.OperationChange) error {
	store := w.store
	if store == nil {
		return errT6g3NoStore
	}
	return database.RecordOperationChange(store, change)
}

func (w headT6g3Writer) InvalidateAuthorsCache() { w.p.deps.InvalidateAuthorsCache() }

// ReplaceOpRowsPrefix writes through the ops store's row store, as the judged
// markers always did.
func (w headT6g3Writer) ReplaceOpRowsPrefix(opID, rowPrefix string, n int, at func(i int) (database.OpRow, error)) error {
	rows, ok := database.AsCapability[database.OpRowStore](w.store)
	if !ok {
		return fmt.Errorf("%w: no operation row store", errT6g3NoCapability)
	}
	return rows.ReplaceOpRowsPrefix(opID, rowPrefix, n, at)
}

// SaveClassLists and ClearClassLists write through the operation queue's row
// store, as the result's class lists always did.
func (w headT6g3Writer) SaveClassLists(opID string, lists map[string][]string) (*database.ClassListSummary, error) {
	rows, ok := database.AsCapability[database.OpRowStore](w.p.deps.OperationQueueStore())
	if !ok {
		return nil, fmt.Errorf("%w: the operation store %T cannot keep the class id lists (database.OpRowStore)", errT6g3NoCapability, w.p.deps.OperationQueueStore())
	}
	return database.SaveClassLists(rows, opID, lists)
}

func (w headT6g3Writer) ClearClassLists(opID string) error {
	rows, ok := database.AsCapability[database.OpRowStore](w.p.deps.OperationQueueStore())
	if !ok {
		return fmt.Errorf("%w: no operation row store", errT6g3NoCapability)
	}
	return database.ClearClassLists(rows, opID)
}

// errT6g3NoStore is HEAD's "database not initialized".
var errT6g3NoStore = errors.New("database not initialized")

// headT6g3Store is t6g3Store over HEAD's dependencies. The embedded OpsStore is
// HEAD's own store, answering the reads t6g3Store names; it is nil when HEAD
// has none, and a read then fails the way HEAD's own call on it did.
type headT6g3Store struct {
	OpsStore
	p *Plugin
}

func (s headT6g3Store) RootDir() string { return s.p.deps.RootDir() }

func (s headT6g3Store) BackupRetentionDays() int { return s.p.deps.BackupRetentionDays() }

func (s headT6g3Store) ActivityLogNightlyCompactionEnabled() bool {
	return s.p.deps.ActivityLogNightlyCompactionEnabled()
}

func (s headT6g3Store) ActivityLogCompactionDays() int { return s.p.deps.ActivityLogCompactionDays() }

func (s headT6g3Store) ActivityLogRetentionChangeDays() int {
	return s.p.deps.ActivityLogRetentionChangeDays()
}

func (s headT6g3Store) ActivityLogRetentionDebugDays() int {
	return s.p.deps.ActivityLogRetentionDebugDays()
}

// ListActiveOperationsV2 reads HEAD's operation queue. HEAD may have none
// (OperationQueueStore() is nil), which the cover op's scan check treats as
// "cannot verify": errT6g3NoCapability says so.
func (s headT6g3Store) ListActiveOperationsV2() ([]database.OperationV2Row, error) {
	queue := s.p.deps.OperationQueueStore()
	if queue == nil {
		return nil, fmt.Errorf("%w: no operation queue", errT6g3NoCapability)
	}
	return queue.ListActiveOperationsV2()
}

// Can answers from HEAD's stores: the optional reads resolve through
// database.AsCapability, as the credits backfill always resolved them.
func (s headT6g3Store) Can(c t6g3Capability) bool {
	switch c {
	case t6g3CapNameIndex:
		_, ok := database.AsCapability[narratorByNameReader](s.OpsStore)
		return ok
	case t6g3CapOpsLister:
		_, ok := database.AsCapability[database.OperationsV2SinceLister](s.OpsStore)
		return ok
	case t6g3CapOpRows:
		_, ok := database.AsCapability[database.OpRowStore](s.OpsStore)
		return ok
	}
	return false
}

func headCap[T any](s headT6g3Store, what string) (T, error) {
	store := s.OpsStore
	if store == nil {
		var zero T
		return zero, errT6g3NoStore
	}
	v, ok := database.AsCapability[T](store)
	if !ok {
		var zero T
		return zero, fmt.Errorf("%w: store is %T, which has no %s", errT6g3NoCapability, store, what)
	}
	return v, nil
}

func (s headT6g3Store) GetNarratorByName(name string) (*database.Narrator, error) {
	r, err := headCap[narratorByNameReader](s, "narrator name index")
	if err != nil {
		return nil, err
	}
	return r.GetNarratorByName(name)
}

func (s headT6g3Store) ListOperationsV2Since(since time.Time, limit int) ([]database.OperationV2Row, error) {
	r, err := headCap[database.OperationsV2SinceLister](s, "operation lister (OperationsV2SinceLister)")
	if err != nil {
		return nil, err
	}
	return r.ListOperationsV2Since(since, limit)
}

func (s headT6g3Store) GetOpRows(opID string, rowIDs []string) ([][]byte, error) {
	r, err := headCap[database.OpRowStore](s, "operation row store")
	if err != nil {
		return nil, err
	}
	return r.GetOpRows(opID, rowIDs)
}

func (s headT6g3Store) ScanOpRowIndex(opID string, fn func(rowID string, index []byte) error) error {
	r, err := headCap[database.OpRowStore](s, "operation row store")
	if err != nil {
		return err
	}
	return r.ScanOpRowIndex(opID, fn)
}

func (s headT6g3Store) GetAllNarratorRefs() (database.NarratorRefs, error) {
	r, err := headCap[database.NarratorRefStore](s, "narrator reference reads")
	if err != nil {
		return database.NarratorRefs{}, err
	}
	return r.GetAllNarratorRefs()
}

func (s headT6g3Store) CountNarratorBookLinks(narratorID int) (int, error) {
	r, err := headCap[database.NarratorRefStore](s, "narrator reference reads")
	if err != nil {
		return 0, err
	}
	return r.CountNarratorBookLinks(narratorID)
}

func (s headT6g3Store) BookNarratorsLinking(narratorIDs map[int]bool) (map[string][]database.BookNarrator, error) {
	r, err := headCap[database.NarratorRefStore](s, "narrator reference reads")
	if err != nil {
		return nil, err
	}
	return r.BookNarratorsLinking(narratorIDs)
}

// GetRaw and ScanPrefix resolve the raw-key surface through
// database.AsCapability, because OpsStore() can be a decorator that hides the
// concrete store's methods (the same resolution the combine-journal check has
// always used). A store without it answers errT6g3NoCapability.
func (s headT6g3Store) GetRaw(key string) ([]byte, error) {
	kv, err := s.rawKV()
	if err != nil {
		return nil, err
	}
	return kv.GetRaw(key)
}

func (s headT6g3Store) ScanPrefix(prefix string) ([]database.KVPair, error) {
	kv, err := s.rawKV()
	if err != nil {
		return nil, err
	}
	return kv.ScanPrefix(prefix)
}

func (s headT6g3Store) rawKV() (combineJournalKV, error) {
	store := s.OpsStore
	if store == nil {
		return nil, errT6g3NoStore
	}
	kv, ok := database.AsCapability[combineJournalKV](store)
	if !ok {
		return nil, fmt.Errorf("%w: store is %T, which has no raw-key reads", errT6g3NoCapability, store)
	}
	return kv, nil
}

// t6g3HeadItems is HEAD's loop: taskkit.RunItems over the indexes with the
// def's own worker count (workers 0 or 1 is sequential, as there).
func t6g3HeadItems(ctx context.Context, reporter sdk.Reporter, workers int) t6g3ItemsFunc {
	return func(n int, o t6g3ItemsOpts, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		opts := opsregistry.RunItemsOptions{Concurrency: workers, PerItemTimeout: o.ItemTimeout, Label: lbl}
		if o.Collect {
			opts.ErrMode = opsregistry.ErrModeCollect
		}
		return headops.RunItems(ctx, reporter, idx, func(ctx context.Context, i int) error { return fn(ctx, i) }, opts)
	}
}

// t6g3HeadBase fills the base the way HEAD's shells do: from the reporter and
// the plugin's dependencies.
func (p *Plugin) t6g3HeadBase(ctx context.Context, reporter sdk.Reporter, live bool) t6g3Base {
	store := p.deps.OpsStore()
	return t6g3Base{
		Live:     live,
		Log:      func(level slog.Level, msg string, attrs ...slog.Attr) { _ = reporter.Log(level, msg, attrs...) },
		Progress: func(done, total int, msg string) { _ = reporter.UpdateProgress(done, total, msg) },
		OpID:     ctxOpID(ctx),
		Writer:   headT6g3Writer{p: p, store: store},
		Store:    headT6g3Store{OpsStore: store, p: p},
	}
}
