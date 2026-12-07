// file: internal/plugins/maintenance/kinds_t6_g2_head_test.go
// version: 1.0.0
// guid: adce955e-1913-40b4-94a1-ec8b85f8afea
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/opreport"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/walkresume"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// headT6G2Env is the env of a v2 run: the reporter's own methods. It leaves
// Checkpoint nil: only a shell that checkpoints sets it (t6g2HeadBootEnv, the
// acoustid and chapters shells), because the resume-restart guard reads
// reporter.Checkpoint calls to tell a def that checkpoints from one that does
// not.
func headT6G2Env(p *Plugin, reporter sdk.Reporter) t6g2Env {
	return t6g2Env{
		Log:    func(l slog.Level, m string, a ...slog.Attr) { _ = reporter.Log(l, m, a...) },
		Logger: reporter.Logger(),
		NoOp:   opsregistry.NoOpAttr(),
		Progress: func(done, total int, msg string) {
			_ = reporter.UpdateProgress(done, total, msg)
		},
		Touch:    func() { opreport.TouchLiveness(reporter) },
		Continue: opsregistry.ErrContinueInPlace,
		NewYieldDue: func(ctx context.Context) func() bool {
			return newYieldDue(ctx, bootYieldMargin)
		},
		ReportPath: func(explicit, prefix string) (string, error) {
			return p.resolveReportPath(explicit, opReportFileName(reporter, prefix))
		},
	}
}

// headT6G2Items is HEAD's pool: opsregistry.RunItems over an index slice, with
// the shell's worker count (Concurrency is set; it defaults to one).
func headT6G2Items(r sdk.Reporter, workers int) t6g2Items {
	return func(ctx context.Context, n int, loop t6g2Loop, fn func(context.Context, int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		mode := taskkit.ErrModeFail
		if loop.Collect {
			mode = taskkit.ErrModeCollect
		}
		return taskkit.RunItems(ctx, r, idx, fn, taskkit.ItemsOptions{
			Concurrency:       workers,
			ErrMode:           mode,
			Label:             loop.Label,
			ResumeFrom:        loop.ResumeFrom,
			CheckpointEvery:   loop.CheckpointEvery,
			CheckpointStateFn: loop.CheckpointState,
			ProgressOffset:    loop.ProgressOffset,
			ProgressTotal:     loop.ProgressTotal,
		})
	}
}

// headT6G2Store reads through the plugin's OpsStore, resolving optional
// capabilities the way HEAD always has (database.AsCapability, then a bare
// assertion where HEAD asserted).
type headT6G2Store struct{ ops OpsStore }

func (s headT6G2Store) GetBookByID(id string) (*database.Book, error) { return s.ops.GetBookByID(id) }
func (s headT6G2Store) GetMetadataFieldStates(bookID string) ([]database.MetadataFieldState, error) {
	return s.ops.GetMetadataFieldStates(bookID)
}
func (s headT6G2Store) GetUserPreference(key string) (*database.UserPreference, error) {
	return s.ops.GetUserPreference(key)
}
func (s headT6G2Store) ListBookIDs() ([]string, error) { return s.ops.ListBookIDs() }
func (s headT6G2Store) GetBookSnapshots(id string, limit int) ([]database.BookSnapshot, error) {
	return s.ops.GetBookSnapshots(id, limit)
}
func (s headT6G2Store) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	return s.ops.GetAllBooksCore(limit, offset)
}
func (s headT6G2Store) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	return s.ops.GetAllBookFilesCore()
}
func (s headT6G2Store) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return s.ops.GetBookFiles(bookID)
}
func (s headT6G2Store) LiveBookIDsAtPath(path string) ([]string, error) {
	return s.ops.LiveBookIDsAtPath(path)
}

func (s headT6G2Store) BookFilesAtPath(path string) ([]database.BookFile, error) {
	f, ok := any(s.ops).(interface {
		BookFilesAtPath(string) ([]database.BookFile, error)
	})
	if !ok {
		return nil, t6g2Unsupported(s, t6g2CapFolderBuild)
	}
	return f.BookFilesAtPath(path)
}

func (s headT6G2Store) BookAtPathIndexBuilt() (bool, error) {
	f, ok := any(s.ops).(interface{ BookAtPathIndexBuilt() (bool, error) })
	if !ok {
		return false, t6g2Unsupported(s, t6g2CapAtPathIndexBuilt)
	}
	return f.BookAtPathIndexBuilt()
}

func (s headT6G2Store) GetChaptersForBook(bookID string) ([]database.Chapter, error) {
	c, ok := database.AsCapability[chapterPersister](s.ops)
	if !ok {
		return nil, t6g2Unsupported(s, t6g2CapChapters)
	}
	return c.GetChaptersForBook(bookID)
}

func (s headT6G2Store) VerifyBookAtPathIndex(ctx context.Context) (database.BookAtPathIndexReport, error) {
	v, ok := database.AsCapability[bookAtPathVerifier](s.ops)
	if !ok {
		return database.BookAtPathIndexReport{}, t6g2Unsupported(s, t6g2CapAtPathVerify)
	}
	return v.VerifyBookAtPathIndex(ctx)
}

func (s headT6G2Store) CheckBookHashIndex(ctx context.Context, progress database.BookHashIndexProgress) (t6g2HashIndexRun, error) {
	c, ok := database.AsCapability[bookHashIndexChecker](s.ops)
	if !ok {
		return t6g2HashIndexRun{}, t6g2Unsupported(s, t6g2CapHashIndex)
	}
	rep, err := c.CheckBookHashIndex(ctx, progress)
	return t6g2NewHashIndexRun(rep), err
}

func (s headT6G2Store) ScanBookFileAcoustIDIndex(after string, limit int) ([]database.BookFileAcoustIDEntry, string, error) {
	r, ok := database.AsCapability[bookFileAcoustIDIndexRepairer](s.ops)
	if !ok {
		return nil, "", t6g2Unsupported(s, t6g2CapAcoustIDRepair)
	}
	return r.ScanBookFileAcoustIDIndex(after, limit)
}

func (s headT6G2Store) JudgeBookFileAcoustIDEntry(e database.BookFileAcoustIDEntry) (database.BookFileAcoustIDVerdict, error) {
	r, ok := database.AsCapability[bookFileAcoustIDIndexRepairer](s.ops)
	if !ok {
		return 0, t6g2Unsupported(s, t6g2CapAcoustIDRepair)
	}
	return r.JudgeBookFileAcoustIDEntry(e)
}

func (s headT6G2Store) ClassifyBookSigMigration(id string) (database.BookSigMigrateOutcome, error) {
	m := database.AsBookSigMigrateStore(s.ops)
	if m == nil {
		return 0, t6g2Unsupported(s, t6g2CapSigMigrate)
	}
	return m.MigrateBookSigToSidecar(id, true)
}

func (s headT6G2Store) CheckAuthorBooksLegacyRetire(ctx context.Context, progress database.AuthorBooksLegacyRetireProgress) (database.AuthorBooksLegacyRetireReport, error) {
	r, ok := database.AsCapability[authorBooksLegacyRetirer](s.ops)
	if !ok {
		return database.AuthorBooksLegacyRetireReport{}, t6g2Unsupported(s, t6g2CapAuthorBooksLegacyRetire)
	}
	return r.CheckAuthorBooksLegacyRetire(ctx, progress)
}

func (s headT6G2Store) Describe() string { return fmt.Sprintf("%T", s.ops) }

func (s headT6G2Store) Supports(c t6g2Capability) bool {
	switch c {
	case t6g2CapAtPathVerify:
		_, ok := database.AsCapability[bookAtPathVerifier](s.ops)
		return ok
	case t6g2CapAtPathRebuild:
		_, ok := database.AsCapability[bookAtPathRebuilder](s.ops)
		return ok
	case t6g2CapAtPathBackfill:
		_, ok := database.AsCapability[bookAtPathBackfiller](s.ops)
		return ok
	case t6g2CapHashIndex:
		_, ok := database.AsCapability[bookHashIndexChecker](s.ops)
		return ok
	case t6g2CapAcoustIDRepair:
		_, ok := database.AsCapability[bookFileAcoustIDIndexRepairer](s.ops)
		return ok
	case t6g2CapSigMigrate:
		return database.AsBookSigMigrateStore(s.ops) != nil
	case t6g2CapChapters:
		_, ok := database.AsCapability[chapterPersister](s.ops)
		return ok
	case t6g2CapFolderBuild:
		_, ok := any(s.ops).(folderBuildStore)
		return ok
	case t6g2CapAuthorBooksLegacyRetire:
		_, ok := database.AsCapability[authorBooksLegacyRetirer](s.ops)
		return ok
	}
	return false
}

// headT6G2Writer writes through the plugin's ServerDeps and OpsStore.
type headT6G2Writer struct {
	deps ServerDeps
	ops  OpsStore
}

func (w headT6G2Writer) BackfillExternalIDs(ctx context.Context, ifNeeded bool, progress func(int, int, string), run walkresume.Run) (bool, error) {
	return w.deps.BackfillExternalIDs(ctx, ifNeeded, progress, run)
}
func (w headT6G2Writer) StripMovementAtoms(ctx context.Context, run walkresume.Run) (bool, error) {
	return w.deps.StripMovementAtoms(ctx, run)
}
func (w headT6G2Writer) RemuxMalformedM4BFiles(ctx context.Context, progress func(int, int, string), run walkresume.Run) (bool, error) {
	return w.deps.RemuxMalformedM4BFiles(ctx, progress, run)
}
func (w headT6G2Writer) TranscodeMalformedM4BFiles(ctx context.Context, progress func(int, int, string), run walkresume.Run) (bool, error) {
	return w.deps.TranscodeMalformedM4BFiles(ctx, progress, run)
}
func (w headT6G2Writer) QuarantineKnownBadFiles(ctx context.Context) (int, bool, error) {
	return w.deps.QuarantineKnownBadFiles(ctx)
}

func (w headT6G2Writer) RepairBookHashIndex(ctx context.Context, progress database.BookHashIndexProgress) (t6g2HashIndexRun, error) {
	c, ok := database.AsCapability[bookHashIndexChecker](w.ops)
	if !ok {
		return t6g2HashIndexRun{}, t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapHashIndex)
	}
	rep, err := c.RepairBookHashIndex(ctx, progress)
	return t6g2NewHashIndexRun(rep), err
}

func (w headT6G2Writer) RebuildBookAtPathIndex(ctx context.Context, progress database.BookAtPathProgress) (database.BookAtPathBackfillResult, error) {
	r, ok := database.AsCapability[bookAtPathRebuilder](w.ops)
	if !ok {
		return database.BookAtPathBackfillResult{}, t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapAtPathRebuild)
	}
	return r.RebuildBookAtPathIndex(ctx, progress)
}

func (w headT6G2Writer) BackfillBookAtPathIndex(ctx context.Context, progress database.BookAtPathProgress) (database.BookAtPathBackfillResult, error) {
	b, ok := database.AsCapability[bookAtPathBackfiller](w.ops)
	if !ok {
		return database.BookAtPathBackfillResult{}, t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapAtPathBackfill)
	}
	return b.BackfillBookAtPathIndex(ctx, progress)
}

func (w headT6G2Writer) DeleteOrphanBookFileAcoustIDEntries(ctx context.Context, entries []database.BookFileAcoustIDEntry) (int, error) {
	r, ok := database.AsCapability[bookFileAcoustIDIndexRepairer](w.ops)
	if !ok {
		return 0, t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapAcoustIDRepair)
	}
	return r.DeleteOrphanBookFileAcoustIDEntries(ctx, entries)
}

func (w headT6G2Writer) RetireAuthorBooksLegacy(ctx context.Context, progress database.AuthorBooksLegacyRetireProgress) (database.AuthorBooksLegacyRetireReport, error) {
	r, ok := database.AsCapability[authorBooksLegacyRetirer](w.ops)
	if !ok {
		return database.AuthorBooksLegacyRetireReport{}, t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapAuthorBooksLegacyRetire)
	}
	return r.RetireAuthorBooksLegacy(ctx, progress)
}

func (w headT6G2Writer) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return w.ops.ModifyBook(id, fn)
}

func (w headT6G2Writer) SaveChaptersForBook(bookID string, chapters []database.Chapter) error {
	c, ok := database.AsCapability[chapterPersister](w.ops)
	if !ok {
		return t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapChapters)
	}
	return c.SaveChaptersForBook(bookID, chapters)
}

func (w headT6G2Writer) BatchCreateBookFiles(files []*database.BookFile) error {
	return w.ops.BatchCreateBookFiles(files)
}

func (w headT6G2Writer) MigrateBookSigToSidecar(id string) (database.BookSigMigrateOutcome, error) {
	m := database.AsBookSigMigrateStore(w.ops)
	if m == nil {
		return 0, t6g2Unsupported(headT6G2Store{w.ops}, t6g2CapSigMigrate)
	}
	return m.MigrateBookSigToSidecar(id, false)
}

// headT6G2Wire fills the env's store and writer from the plugin's deps, for a
// def whose HEAD shell needs them. A nil OpsStore leaves both unset: a core
// that needs a store checks env.Store for nil at the point HEAD's body checked
// for "database not initialized", so the refusals keep HEAD's order (a shell
// that checks first is wrong where HEAD validated params or logged before it).
func headT6G2Wire(env t6g2Env, p *Plugin, ops OpsStore) t6g2Env {
	if ops == nil {
		return env
	}
	env.Store = headT6G2Store{ops: ops}
	env.Writer = headT6G2Writer{deps: p.deps, ops: ops}
	return env
}
