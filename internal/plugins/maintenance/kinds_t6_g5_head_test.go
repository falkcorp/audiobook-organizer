// file: internal/plugins/maintenance/kinds_t6_g5_head_test.go
// guid: 30debefe-6081-46ec-9544-32db6966075c

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"os"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/rbac"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// t6g5HeadItems is HEAD's loop: registry.RunItems over the indexes with the
// loop's own worker count (0 or 1 is sequential, as there).
func t6g5HeadItems(reporter sdk.Reporter) t6g5ItemsFunc {
	return func(ctx context.Context, n int, o t6g5ItemsOpts, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		opts := opsregistry.RunItemsOptions{Concurrency: o.Pool.Workers, Label: lbl}
		if o.Collect {
			opts.ErrMode = opsregistry.ErrModeCollect
		}
		return opsregistry.RunItems(ctx, reporter, idx, func(ctx context.Context, i int) error { return fn(ctx, i) }, opts)
	}
}

// t6g5HeadBase fills the base the way HEAD's shells do: from the reporter and
// the plugin's dependencies.
func (p *Plugin) t6g5HeadBase(ctx context.Context, reporter sdk.Reporter, live bool) t6g5Base {
	b := t6g5ReporterBase(ctx, reporter, live)
	// The plugin's stores are resolved here, once, and the adapters answer from
	// what they hold: an adapter that reached for p.deps on every call would
	// look to the fixer-stores guard like a way for a fixer to reach a store.
	ops := p.deps.OpsStore()
	b.Writer = headT6g5Writer{p: p, ops: ops}
	b.Store = headT6g5Store{p: p, ops: ops, vps: p.deps.VersionPrimaryStore()}
	return b
}

// t6g5ReporterBase is the base without a writer or a store: the reporter-derived
// part both t6g5HeadBase and a test building a core's env around its own fake
// store need.
func t6g5ReporterBase(ctx context.Context, reporter sdk.Reporter, live bool) t6g5Base {
	return t6g5Base{
		Live:     live,
		Log:      func(level slog.Level, msg string) { _ = reporter.Log(level, msg) },
		Logger:   reporter.Logger(),
		Progress: func(done, total int, msg string) { _ = reporter.UpdateProgress(done, total, msg) },
		Touch:    func() { taskkit.TouchLiveness(reporter) },
		OpID:     t6g5HeadOpID(ctx, reporter),
	}
}

// t6g5HeadOpID is the operation ID HEAD's report names carry: the reporter's,
// else the run context's.
func t6g5HeadOpID(ctx context.Context, reporter sdk.Reporter) string {
	if id := taskkit.OpID(reporter); id != "" {
		return id
	}
	return ctxOpID(ctx)
}

// t6g5HeadLease is HEAD's acquire: the scan controller the plugin holds,
// keyed by the operation's own ID.
func (p *Plugin) t6g5HeadLease(reporter sdk.Reporter) t6g5LeaseFunc {
	return t6g5HeadLeaseOn(p.deps, reporter)
}

// t6g5HeadLeaseOn is HEAD's acquire over a scan controller of the caller's
// own (nil holds nothing, as in acquireScanStandDownForApply).
func t6g5HeadLeaseOn(scan ScanController, reporter sdk.Reporter) t6g5LeaseFunc {
	return func(ctx context.Context, reason string) (t6g5Lease, error) {
		holderID, held, release, err := acquireScanStandDownForApply(ctx, scan, reporter, reason)
		if err != nil {
			return t6g5Lease{Lost: func() bool { return false }, Release: release}, err
		}
		return t6g5Lease{
			Lost:    func() bool { return scanStandDownLostForApply(scan, holderID, held) },
			Release: release,
		}, nil
	}
}

// t6g5HeadHold is HEAD's hold (headops.HoldScanStandDown over the plugin's
// scan controller).
func (p *Plugin) t6g5HeadHold(reporter sdk.Reporter) t6g5HoldFunc {
	return func(ctx context.Context, reason string) (t6g5Held, error) {
		h, err := headops.HoldScanStandDown(ctx, p.deps, reporter, reason)
		if err != nil {
			return t6g5Held{}, err
		}
		return t6g5Held{Ctx: h.Context(), Progress: newOpsAdapter(h.Reporter()), Finish: h.Finish}, nil
	}
}

// t6g5StartRequirement is rule R6: HEAD's empty permission list is its default
// settings.manage, and so is an explicit settings.manage. Any other atom has no
// row here and yields the zero requirement, which registration refuses (fail
// closed) rather than starting on a guessed scope.
func t6g5StartRequirement(def sdk.OperationDef) rbac.Requirement {
	for _, perm := range def.Permissions {
		if perm != auth.PermSettingsManage {
			return rbac.Requirement{}
		}
	}
	return rbac.AllOf(t6g5SettingsManageScopes()...)
}

// headT6g5Writer is t6g5Writer over HEAD's dependencies: each method calls what
// HEAD's body called, in the same order with the same arguments. The plugin's
// stores are resolved once, in t6g5HeadBase, and the adapters answer from what
// they hold, so a deps double is asked for OpsStore and VersionPrimaryStore on
// every HEAD run, whichever method the run goes on to reach.
type headT6g5Writer struct {
	p   *Plugin
	ops OpsStore
}

// headT6g5Store is t6g5Store over HEAD's dependencies.
type headT6g5Store struct {
	p   *Plugin
	ops OpsStore
	vps VersionPrimaryStore
}

// opsStore is the plugin's store as t6g5HeadBase resolved it, or HEAD's
// "database not initialized".
func (w headT6g5Writer) opsStore() (OpsStore, error) {
	if w.ops == nil {
		return nil, errT6g5NoStore
	}
	return w.ops, nil
}

// opsStore is headT6g5Writer.opsStore for the reads.
func (s headT6g5Store) opsStore() (OpsStore, error) {
	if s.ops == nil {
		return nil, errT6g5NoStore
	}
	return s.ops, nil
}

func (s headT6g5Store) RunMetadataRefreshScan(ctx context.Context, progress operations.ProgressReporter) error {
	return s.p.deps.RunMetadataRefreshScan(ctx, progress)
}

func (s headT6g5Store) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetAllBookFilesCore()
}

func (s headT6g5Store) GetAllBooksCoreComplete(limit, offset int) ([]database.BookCore, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetAllBooksCoreComplete(limit, offset)
}

func (s headT6g5Store) RootDir() string { return s.p.deps.RootDir() }

func (w headT6g5Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	st, err := w.opsStore()
	if err != nil {
		return nil, err
	}
	return st.ModifyBook(id, fn)
}

func (w headT6g5Writer) SetLibraryStateOrganized(id, from string) (found, applied bool, err error) {
	st, err := w.opsStore()
	if err != nil {
		return false, false, err
	}
	return setLibraryStateOrganizedListed(st, id, from)
}

func (s headT6g5Store) ListMetadataCacheKeys() ([]database.MetadataCacheSummary, error) {
	c := s.p.deps.MetadataCacheStore()
	if c == nil {
		return nil, errT6g5NoStore
	}
	return c.ListMetadataCacheKeys()
}

func (s headT6g5Store) GetBookByID(id string) (*database.Book, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetBookByID(id)
}

func (w headT6g5Writer) DeleteMetadataCache(bookID string) error {
	c := w.p.deps.MetadataCacheStore()
	if c == nil {
		return errT6g5NoStore
	}
	return c.DeleteMetadataCache(bookID)
}

func (s headT6g5Store) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetAllBooksCore(limit, offset)
}

func (s headT6g5Store) GetBookFiles(bookID string) ([]database.BookFile, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetBookFiles(bookID)
}

func (s headT6g5Store) t6g5Retired() (database.RetiredBookFileReader, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	r, ok := database.AsCapability[database.RetiredBookFileReader](st)
	if !ok {
		return nil, errors.New("the store cannot list book_file rows including retired ones")
	}
	return r, nil
}

func (s headT6g5Store) GetBookFilesIncludingRetired(bookID string) ([]database.BookFile, error) {
	r, err := s.t6g5Retired()
	if err != nil {
		return nil, err
	}
	return r.GetBookFilesIncludingRetired(bookID)
}

func (s headT6g5Store) GetRetiredBookFiles(holderID string) ([]database.BookFile, error) {
	r, err := s.t6g5Retired()
	if err != nil {
		return nil, err
	}
	return r.GetRetiredBookFiles(holderID)
}

func (s headT6g5Store) GetRetiredVersionsFromBook(shellID string) ([]database.BookVersion, error) {
	r, err := s.t6g5Retired()
	if err != nil {
		return nil, err
	}
	return r.GetRetiredVersionsFromBook(shellID)
}

func (s headT6g5Store) GetBookFileByPIDIncludingRetired(pid string) (*database.BookFile, error) {
	r, err := s.t6g5Retired()
	if err != nil {
		return nil, err
	}
	return r.GetBookFileByPIDIncludingRetired(pid)
}

func (s headT6g5Store) GetBookFileByPathIncludingRetired(path string) (*database.BookFile, error) {
	r, err := s.t6g5Retired()
	if err != nil {
		return nil, err
	}
	return r.GetBookFileByPathIncludingRetired(path)
}

func (s headT6g5Store) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return database.AllBookFilesCoreIncludingRetired(st)
}

func (s headT6g5Store) GetBookFileByID(bookID, fileID string) (*database.BookFile, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetBookFileByID(bookID, fileID)
}

func (s headT6g5Store) ListNarrators() ([]database.Narrator, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.ListNarrators()
}

func (s headT6g5Store) NarratorRefCounts() (database.NarratorRefs, error) {
	st, err := s.opsStore()
	if err != nil {
		return database.NarratorRefs{}, err
	}
	return database.NarratorRefCounts(st)
}

func (s headT6g5Store) NarratorLinkCount(narratorID int) (int, error) {
	st, err := s.opsStore()
	if err != nil {
		return 0, err
	}
	return database.NarratorLinkCount(st, narratorID)
}

func (w headT6g5Writer) RecordOperationChange(change *database.OperationChange) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return database.RecordOperationChange(st, change)
}

func (w headT6g5Writer) DeleteNarrator(id int) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return st.DeleteNarrator(id)
}

func (w headT6g5Writer) InvalidateAuthorsCache() { w.p.deps.InvalidateAuthorsCache() }

func (w headT6g5Writer) MoveBookFilesToBookBulk(moves []database.BookFileMove, targetBookID string) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return st.MoveBookFilesToBookBulk(moves, targetBookID)
}

func (w headT6g5Writer) ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	st, err := w.opsStore()
	if err != nil {
		return nil, err
	}
	return st.ModifyBookFile(bookID, fileID, fn)
}

func (w headT6g5Writer) RecordMetadataChange(rec *database.MetadataChangeRecord) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return recordMetadataChange(st, rec)
}

func (w headT6g5Writer) MergeBooks(opID string, bookIDs []string, primaryID string) (int, error) {
	return w.p.deps.MergeBooks(opID, bookIDs, primaryID)
}

func (w headT6g5Writer) UpdateBookFiles(ctx context.Context, files []*database.BookFile, afterRow func(i int, applied bool)) (int, error) {
	st, err := w.opsStore()
	if err != nil {
		return 0, err
	}
	return st.UpdateBookFiles(ctx, files, afterRow)
}

func (s headT6g5Store) BooksLinkingNarrators(ids map[int]bool) (map[string][]database.BookNarrator, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return database.BooksLinkingNarrators(st, ids)
}

func (s headT6g5Store) GetMetadataFieldStates(bookID string) ([]database.MetadataFieldState, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetMetadataFieldStates(bookID)
}

func (s headT6g5Store) GetUserPreference(key string) (*database.UserPreference, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetUserPreference(key)
}

func (s headT6g5Store) GetBookAuthors(bookID string) ([]database.BookAuthor, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetBookAuthors(bookID)
}

func (s headT6g5Store) GetAuthorByID(id int) (*database.Author, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetAuthorByID(id)
}

func (s headT6g5Store) GetBookNarrators(bookID string) ([]database.BookNarrator, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetBookNarrators(bookID)
}

func (w headT6g5Writer) CreateNarrator(name string) (*database.Narrator, error) {
	st, err := w.opsStore()
	if err != nil {
		return nil, err
	}
	return st.CreateNarrator(name)
}

func (w headT6g5Writer) SetBookNarrators(bookID string, narrators []database.BookNarrator) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return st.SetBookNarrators(bookID, narrators)
}

func (w headT6g5Writer) ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	st, err := w.opsStore()
	if err != nil {
		return nil, database.BookCreditsEdit{}, err
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](st)
	if !ok {
		return nil, database.BookCreditsEdit{}, fmt.Errorf("%w: store is %T", database.ErrBookCreditsUnsupported, st)
	}
	return m.ModifyBookCredits(bookID, fn)
}

func (s headT6g5Store) GetBooksByVersionGroup(groupID string) ([]database.Book, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetBooksByVersionGroup(groupID)
}

func (s headT6g5Store) GetAllPreferencesForUser(userID string) ([]database.UserPreferenceKV, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetAllPreferencesForUser(userID)
}

func (s headT6g5Store) GetSeriesByID(id int) (*database.Series, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetSeriesByID(id)
}

func (s headT6g5Store) GetBookTagsDetailed(bookID string) ([]database.BookTag, error) {
	tr := s.p.deps.BookTagReader()
	if tr == nil {
		return nil, errT6g5NoStore
	}
	return tr.GetBookTagsDetailed(bookID)
}

func (s headT6g5Store) GetAuthorByName(name string) (*database.Author, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	return st.GetAuthorByName(name)
}

func (s headT6g5Store) GetChaptersForBook(bookID string) ([]database.Chapter, error) {
	vps := s.vps
	if vps == nil {
		return nil, errT6g5NoStore
	}
	return vps.GetChaptersForBook(bookID)
}

func (s headT6g5Store) BookFileRowsAtPathStrict(path string) ([]database.BookFile, error) {
	st, err := s.opsStore()
	if err != nil {
		return nil, err
	}
	lk, ok := database.AsCapability[database.BookFilePathLookup](st)
	if !ok {
		return nil, errors.New("the store cannot look up which rows name a path")
	}
	return database.BookFileRowsAtPathStrict(lk, path)
}

func (s headT6g5Store) RefuseWhileLibraryScanActive(opName string) error {
	return refuseWhileLibraryScanActive(s.p.deps.OperationQueueStore(), opName)
}

func (s headT6g5Store) PlanLibraryClone(book *database.Book, files []database.BookFile) ([]string, error) {
	return s.p.deps.PlanLibraryClone(book, files)
}

func (s headT6g5Store) LibraryITunesPath(path string) string { return s.p.deps.LibraryITunesPath(path) }

func (w headT6g5Writer) DeleteBook(id string) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return st.DeleteBook(id)
}

func (w headT6g5Writer) DeleteBookFilesByIDs(refs []database.BookFileRef) ([]database.BookFile, error) {
	st, err := w.opsStore()
	if err != nil {
		return nil, err
	}
	return st.DeleteBookFilesByIDs(refs)
}

func (w headT6g5Writer) SetBookAuthors(bookID string, authors []database.BookAuthor) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return st.SetBookAuthors(bookID, authors)
}

func (w headT6g5Writer) SetUserPreferenceForUser(userID, key, value string) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	return st.SetUserPreferenceForUser(userID, key, value)
}

func (w headT6g5Writer) SaveChaptersForBook(bookID string, chapters []database.Chapter) error {
	st, err := w.opsStore()
	if err != nil {
		return err
	}
	cp, ok := database.AsCapability[chapterPersister](st)
	if !ok {
		return errors.New("store cannot write chapter tables")
	}
	return cp.SaveChaptersForBook(bookID, chapters)
}

func (w headT6g5Writer) CloneBookIntoLibrary(book *database.Book, files []organizer.CloneFile, opID string) (string, error) {
	return w.p.deps.CloneBookIntoLibrary(book, files, opID)
}

func (w headT6g5Writer) Reflink(src, dst string) error {
	if w.p.reflinkFile != nil {
		return w.p.reflinkFile(src, dst)
	}
	return fileops.Reflink(src, dst)
}

func (w headT6g5Writer) RemoveClonePath(path string) error {
	return os.Remove(path)
}

func (w headT6g5Writer) userState() (merge.UserProgressMerger, error) {
	um := w.p.deps.MergeUserStateStore()
	if um == nil {
		return nil, errT6g5NoStore
	}
	return um, nil
}

func (w headT6g5Writer) CarryStateBeforeHardDelete(keepID, doomedID string) error {
	um, err := w.userState()
	if err != nil {
		return err
	}
	return merge.CarryStateBeforeHardDelete(um, keepID, doomedID)
}

func (w headT6g5Writer) HardDeleteWithoutUserState(bookID string, del func() error) error {
	um, err := w.userState()
	if err != nil {
		return err
	}
	return merge.HardDeleteWithoutUserState(um, bookID, del)
}

func (w headT6g5Writer) CarryStateBetweenLiveBooks(toID, fromID string) error {
	um, err := w.userState()
	if err != nil {
		return err
	}
	return merge.CarryStateBetweenLiveBooks(um, toID, fromID)
}
