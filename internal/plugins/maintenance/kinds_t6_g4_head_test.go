// file: internal/plugins/maintenance/kinds_t6_g4_head_test.go
// guid: f0135cc4-98dc-4de1-86a3-77b9c1326522

package maintenance

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"log/slog"
	"runtime"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"

	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// withStats returns b with the stats sink set (a HEAD shell of one of the two
// transcribe kinds).
func (b t6g4Base) withStats(s t6g4StatsSink) t6g4Base {
	b.Stats = s
	return b
}

// t6g4RunEachHEAD is HEAD's loop runner: taskkit.RunItems with HEAD's options.
func t6g4RunEachHEAD(reporter taskkit.Reporter) func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error {
	return func(ctx context.Context, n int, o t6g4EachOpts, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		conc := o.Concurrency
		if conc == t6g4CPU {
			conc = runtime.NumCPU()
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		opts := taskkit.ItemsOptions{
			Concurrency:    conc,
			PerItemTimeout: o.ItemTimeout,
			Label:          lbl,
			ProgressTotal:  o.ProgressTotal,
			ProgressOffset: o.ProgressBase,
		}
		if o.Collect {
			opts.ErrMode = taskkit.ErrModeCollect
		}
		return headops.RunItems(ctx, reporter, idx, func(ctx context.Context, i int) error { return fn(ctx, i) }, opts)
	}
}

// t6g4HeadBase is HEAD's shell filling the part of the env every core shares from
// the reporter (rule R2 item 2). store is what HEAD's body read; writer is the
// adapter over the HEAD writer (rule R10 item 5).
func t6g4HeadBase(reporter taskkit.Reporter, live bool, store t6g4Store, writer t6g4Writer) t6g4Base {
	return t6g4Base{
		Live:     live,
		OpID:     taskkit.OpID(reporter),
		Log:      func(level slog.Level, msg string, attrs ...slog.Attr) { _ = reporter.Log(level, msg, attrs...) },
		Logger:   reporter.Logger,
		Progress: func(done, total int, msg string) { _ = reporter.UpdateProgress(done, total, msg) },
		SetItem:  reporter.SetCurrentItem,
		Canceled: reporter.IsCanceled,
		Touch:    func() { taskkit.TouchLiveness(reporter) },
		// No SaveCheckpoint here: of HEAD's v2 defs of this group only
		// ai-dedup-batch checkpoints (its job id), and its shell sets the field
		// itself. The rest are restartWithoutCheckpoint entries in internal/arch,
		// and forwarding reporter.Checkpoint for them would only make the resume
		// guard believe they checkpoint.
		Writer: writer,
		Store:  store,
		Each:   t6g4RunEachHEAD(reporter),
	}
}

// headT6G4Store is the t6g4Store HEAD's shells hand a core: the store HEAD's body
// read (every method of t6g4Store is one of OpsStore's) plus the non-store
// reads the plugin's deps answer.
type headT6G4Store struct {
	OpsStore
	deps ServerDeps
	// ident is the identification-index capability database.AsCapability
	// resolved off the store (ident-index-rebuild only).
	ident identIndexRebuilder
	// aiParser answers ai-dedup-batch's in-flight read (books' AI layer).
	aiParser t6g4AIBatchSubmitter
	// prov is the file_prov keyspace resolved off the deps (nil when absent).
	prov database.FileProvenanceStore
}

// headVisitBookFiles walks a HEAD store's rows: its visitor when it has one, else
// its listing (the fakes).
func headVisitBookFiles(store OpsStore, complete bool, fn func(*database.BookFileCore)) error {
	if v, ok := database.AsCapability[database.BookFileVisitor](store); ok {
		if complete {
			return v.VisitBookFilesComplete(fn)
		}
		return v.VisitBookFiles(fn)
	}
	list := store.GetAllBookFilesCore
	if complete {
		list = store.GetAllBookFilesCoreComplete
	}
	rows, err := list()
	for i := range rows {
		fn(&rows[i])
	}
	return err
}

func (h headT6G4Store) VisitBookFiles(fn func(*database.BookFileCore)) error {
	return headVisitBookFiles(h.OpsStore, false, fn)
}

func (h headT6G4Store) FileProvenanceAvailable() bool { return h.prov != nil }

// errT6G4StoreLacks is the error of an adapter method whose store method is not
// part of OpsStore (HEAD's fs-regroup-xml reaches it by a type assertion, and
// refuses to run when the store lacks it).
func errT6G4StoreLacks(method string) error {
	return fmt.Errorf("store lacks %s; refusing to run", method)
}

func (h headT6G4Store) BookFilesAtPath(path string) ([]database.BookFile, error) {
	r, ok := any(h.OpsStore).(interface {
		BookFilesAtPath(string) ([]database.BookFile, error)
	})
	if !ok {
		return nil, errT6G4StoreLacks("BookFilesAtPath")
	}
	return r.BookFilesAtPath(path)
}

func (h headT6G4Store) GetChaptersForBook(bookID string) ([]database.Chapter, error) {
	r, ok := any(h.OpsStore).(interface {
		GetChaptersForBook(string) ([]database.Chapter, error)
	})
	if !ok {
		return nil, errT6G4StoreLacks("GetChaptersForBook")
	}
	return r.GetChaptersForBook(bookID)
}

func (h headT6G4Store) DeferAggregatesAvailable() bool {
	_, ok := t6g4DeferAggregatesWriter(h.OpsStore)
	return ok
}

// ReportingRecomputeAvailable resolves reportingRecomputeWriter the way the
// writer does (headT6G4Writer.ModifyBookFileReportingRecompute), so the probe and
// the write cannot disagree about which store layer has it.
func (h headT6G4Store) ReportingRecomputeAvailable() bool {
	_, ok := database.AsCapability[reportingRecomputeWriter](h.OpsStore)
	return ok
}

func (h headT6G4Store) FileIntroWritesAvailable() bool {
	_, ok := database.AsCapability[database.BookFileIntroStore](h.OpsStore)
	return ok
}

func (h headT6G4Store) FindFileEventsByHash(hash string) ([]database.FileEvent, error) {
	return h.prov.FindFileEventsByHash(hash)
}

func (h headT6G4Store) GetFileProvExportCursor() (uint64, error) {
	return h.prov.GetFileProvExportCursor()
}

func (h headT6G4Store) MaxFileEventSeq() (uint64, error) { return h.prov.MaxFileEventSeq() }

func (h headT6G4Store) ScanFileEventsBySeq(afterSeq uint64, limit int) ([]database.FileEventSeqRow, error) {
	return h.prov.ScanFileEventsBySeq(afterSeq, limit)
}

func (h headT6G4Store) GetFileHistory(bookFileID string) ([]database.FileEvent, error) {
	return h.prov.GetFileHistory(bookFileID)
}

func (h headT6G4Store) RootDir() string { return h.deps.RootDir() }

func (h headT6G4Store) HasDedupEngine() bool { return h.deps.HasDedupEngine() }

func (h headT6G4Store) DedupTriagePreview(ctx context.Context) (*TriageReport, error) {
	return h.deps.DedupTriageExactPending(ctx, false)
}

func (h headT6G4Store) HasAIParsing() bool { return h.deps.HasAIParsing() }

func (h headT6G4Store) AuthorDedupInFlight(ctx context.Context) (string, error) {
	if h.aiParser == nil {
		return "", nil
	}
	return h.aiParser.AuthorDedupInFlight(ctx)
}

func (h headT6G4Store) VerifyIdentIndex(ctx context.Context) (database.IdentIndexReport, error) {
	return h.ident.VerifyIdentIndex(ctx)
}

// headT6G4Writer is the t6g4Writer HEAD's shells hand a core: each method calls
// exactly what HEAD's body called, in the same order with the same arguments.
type headT6G4Writer struct {
	store OpsStore
	ident identIndexRebuilder
	// aiParser is what submits the batch (books' AI layer since the flip).
	aiParser t6g4AIBatchSubmitter
	// deps is the server dependency set whose service dedup-exact-triage calls.
	deps ServerDeps
	// prov is the file_prov keyspace resolved off the deps (nil when absent).
	prov database.FileProvenanceStore
}

func (h headT6G4Writer) MarkOperationChangesReverted(operationID string, changeIDs []string) error {
	r, ok := any(h.store).(interface {
		MarkOperationChangesReverted(string, []string) error
	})
	if !ok {
		return errT6G4StoreLacks("MarkOperationChangesReverted")
	}
	return r.MarkOperationChangesReverted(operationID, changeIDs)
}

func (h headT6G4Writer) CreateBookFile(file *database.BookFile) error {
	return h.store.CreateBookFile(file)
}

func (h headT6G4Writer) FollowRetiredShell(opID, shellID, survivorID string, slice merge.SliceMapping) error {
	return followRetiredShell(h.store, opID, shellID, survivorID, slice)
}

func (h headT6G4Writer) MoveBookFilesToBookBulk(moves []database.BookFileMove, targetBookID string) error {
	return h.store.MoveBookFilesToBookBulk(moves, targetBookID)
}

func (h headT6G4Writer) ReassignExternalID(source, externalID, newBookID string) error {
	return h.store.ReassignExternalID(source, externalID, newBookID)
}

func (h headT6G4Writer) UpdateBookFiles(ctx context.Context, files []*database.BookFile, afterRow func(i int, applied bool)) (int, error) {
	return h.store.UpdateBookFiles(ctx, files, afterRow)
}

func (h headT6G4Writer) ModifyBookFileDeferAggregates(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	w, ok := t6g4DeferAggregatesWriter(h.store)
	if !ok {
		return nil, fmt.Errorf("the store cannot defer aggregates")
	}
	return w.ModifyBookFileDeferAggregates(bookID, fileID, fn)
}

func (h headT6G4Writer) ModifyBookFileReportingRecompute(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	w, ok := database.AsCapability[reportingRecomputeWriter](h.store)
	if !ok {
		return nil, fmt.Errorf("the store cannot report a book's aggregate recompute")
	}
	return w.ModifyBookFileReportingRecompute(bookID, fileID, fn)
}

func (h headT6G4Writer) intros() (database.BookFileIntroStore, error) {
	intros, ok := database.AsCapability[database.BookFileIntroStore](h.store)
	if !ok {
		return nil, fmt.Errorf("the store does not support per-file intro writes")
	}
	return intros, nil
}

func (h headT6G4Writer) SetBookFileIntro(bookID, fileID string, r database.BookFileIntroResult) (database.BookFileIntroWrite, error) {
	intros, err := h.intros()
	if err != nil {
		return 0, err
	}
	return intros.SetBookFileIntro(bookID, fileID, r)
}

func (h headT6G4Writer) ClearBookFileIntro(bookID, fileID, runOpID string) (*database.BookFile, bool, error) {
	intros, err := h.intros()
	if err != nil {
		return nil, false, err
	}
	return intros.ClearBookFileIntro(bookID, fileID, runOpID)
}

func (h headT6G4Writer) RecordIntroTimeout(bookID, fileID string, s database.IntroTimeoutStrike) (database.IntroTimeoutOutcome, error) {
	intros, err := h.intros()
	if err != nil {
		return database.IntroTimeoutOutcome{}, err
	}
	return intros.RecordIntroTimeout(bookID, fileID, s)
}

func (h headT6G4Writer) ClearIntroTimeouts(bookID, fileID, sourceHash string) (bool, error) {
	intros, err := h.intros()
	if err != nil {
		return false, err
	}
	return intros.ClearIntroTimeouts(bookID, fileID, sourceHash)
}

// headT6G4Stats is the t6g4StatsSink HEAD's shells hand a core: best effort, as
// HEAD's sinks are, so a store without the capability simply persists no counters.
type headT6G4Stats struct{ store OpsStore }

func (h headT6G4Stats) PutFileIntroStats(st *database.FileIntroStats) error {
	sink, ok := database.AsCapability[database.FileIntroStatsStore](h.store)
	if !ok {
		return nil
	}
	return sink.PutFileIntroStats(st)
}

func (h headT6G4Stats) PutTranscribeStats(st *database.TranscribeStats) error {
	sink, ok := database.AsCapability[database.TranscribeStatsStore](h.store)
	if !ok {
		return nil
	}
	return sink.PutTranscribeStats(st)
}

func (h headT6G4Writer) OpenWhisperJournal() (transcribe.ResultJournal, error) {
	j, err := resultjournal.New(h.store, whisperJournalKind)
	if err != nil {
		return nil, err
	}
	return j, nil
}

func (h headT6G4Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return h.store.ModifyBook(id, fn)
}

func (h headT6G4Writer) AppendFileEvent(e database.FileEvent) error { return h.prov.AppendFileEvent(e) }

func (h headT6G4Writer) SetFileProvExportCursor(seq uint64) error {
	return h.prov.SetFileProvExportCursor(seq)
}

func (h headT6G4Writer) CarryOverFingerprintWindows(from []database.FingerprintWindowRef, to database.FingerprintWindowRef) (int, error) {
	return h.store.CarryOverFingerprintWindows(from, to)
}

// RepointSyncFile moves the ABS sync file (the ino a phone app streams and
// downloads by) from a row about to be deleted onto the row that keeps the
// file. A store without the sync-file keyspace has no sync files to move.
func (h headT6G4Writer) RepointSyncFile(bookID, oldFileID, newFileID string) error {
	sf := database.AsSyncFileStore(h.store)
	if sf == nil {
		return nil
	}
	return sf.RepointSyncFile(bookID, oldFileID, newFileID)
}

func (h headT6G4Writer) AddScanSkips(a0 []database.ScanSkip) error {
	s, ok := database.AsCapability[database.ScanSkipWriter](h.store)
	if !ok {
		return nil
	}
	return s.AddScanSkips(a0)
}

func (h headT6G4Writer) RemoveScanSkips(a0 []string) error {
	s, ok := database.AsCapability[database.ScanSkipWriter](h.store)
	if !ok {
		return nil
	}
	return s.RemoveScanSkips(a0)
}

func (h headT6G4Writer) CreateOperationChange(change *database.OperationChange) error {
	// Through the classification check, as HEAD's body did (an unclassified change
	// type is refused there); a bare store call is what TestJournalRowsAreCreatedThroughTheClassificationCheck forbids.
	return database.RecordOperationChange(h.store, change)
}

func (h headT6G4Writer) DeleteBookFilesByIDs(refs []database.BookFileRef) ([]database.BookFile, error) {
	return h.store.DeleteBookFilesByIDs(refs)
}

func (h headT6G4Writer) RecomputeBookAggregates(bookID string) error {
	return h.store.RecomputeBookAggregates(bookID)
}

func (h headT6G4Writer) UpdateBookFile(id string, file *database.BookFile) error {
	return h.store.UpdateBookFile(id, file)
}

func (h headT6G4Writer) SetBookFileHash(id, hash string) error {
	return h.store.SetBookFileHash(id, hash)
}

func (h headT6G4Writer) DedupTriageApply(ctx context.Context) (*TriageReport, error) {
	return h.deps.DedupTriageExactPending(ctx, true)
}

func (h headT6G4Writer) SubmitAuthorDedupJob(ctx context.Context, sourceID string, inputs []aitypes.AuthorDiscoveryInput) (string, error) {
	return h.aiParser.SubmitAuthorDedup(ctx, sourceID, inputs)
}

func (h headT6G4Writer) RebuildIdentIndex(ctx context.Context) (database.IdentRebuildStats, error) {
	return h.ident.RebuildIdentIndex(ctx)
}
