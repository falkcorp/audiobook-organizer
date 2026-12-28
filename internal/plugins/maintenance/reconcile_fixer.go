// file: internal/plugins/maintenance/reconcile_fixer.go
// guid: 4e4de696-418a-4936-9e25-23a68ff19562

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// reconcileFixerID is the Repairs-lane id of the missing-files fixer. It takes
// over from the Reconcile tab of the old dedup page (the tab is retired in
// 03-PR10): the latest scan's matches, applying picked ones, and the books
// with no candidate file.
const reconcileFixerID = "reconcile.missing-files"

var rmLog = logger.New("repairs.reconcile-missing-files")

// Row class of a book the scan found no file for. A match row's class is the
// scan's match type (hash, original_hash, filename), so every per-type count
// in the lane lists its rows.
const rmClassNoCandidate = "no_candidate"

// Skip kinds of a missing-files row (the framework adds its own guard kinds;
// iTunes uses repairs.SkipITunes).
const (
	// rmSkipNoCandidate: the scan found no untracked file for the book. The
	// reason is exactly "no candidate file".
	rmSkipNoCandidate = "no_candidate"
	// rmSkipGone: the book is gone or retired since the scan.
	rmSkipGone = "book_gone"
	// rmSkipPathChanged: the book's path is no longer the one the scan found
	// missing (another writer, or an earlier apply, repointed it).
	rmSkipPathChanged = "path_changed"
	// rmSkipNotMissing: the book's file is on disk again.
	rmSkipNotMissing = "not_missing"
	// rmSkipFileGone: the matched file is no longer on disk.
	rmSkipFileGone = "file_gone"
	// rmSkipFileTracked: the matched file now belongs to another book (its
	// path, or a book_file row at it).
	rmSkipFileTracked = "file_tracked"
	// rmSkipNoFileRow: the book has no book_file row at its path, or more
	// than one, so there is no single row to repoint.
	rmSkipNoFileRow = "no_file_row"
	// rmSkipOwnRowAtMatch: the book already has a book_file row at the
	// matched file; repointing its row at the old path there would make two
	// rows of one book at one path.
	rmSkipOwnRowAtMatch = "own_row_at_match"
	// rmSkipSharedMatch: the scan matched this row's file to more than one
	// book. Every such row is skipped, not the first kept: which book owns
	// the file is a decision for a person, and skipping them all keeps the
	// applicable rows disjoint by file as well as by book (see rmCandidates).
	rmSkipSharedMatch = "shared_match"
	// rmSkipIndexWarming: the file index (memdb) is warming up, so who holds
	// the matched file cannot be told yet. Transient (Row.RetryLater).
	rmSkipIndexWarming = "index_warming"
	// rmSkipError: something the decision needs could not be read.
	rmSkipError = "error"
)

// rmReasonIndexWarming is the plan's refusal, and a re-plan's hold, while the
// file index is warming up.
const rmReasonIndexWarming = "file index warming up; retry in a few minutes"

// Skip reasons shown to the owner, by kind.
const (
	rmReasonNoCandidate = "no candidate file"
	rmReasonITunes      = "iTunes"
)

// reconcileFixer lists the latest saved reconcile scan as Repairs rows and
// applies a picked match by repointing the book at the matched file.
//
// PLAN SOURCE. The latest saved scan, picked by the rule GET
// /operations/reconcile/scan/latest uses (ServerDeps.LatestReconcileScan,
// served by the server's pickLatestReconcileScan over recentReconcileScans):
// the newest reconcile.scan run that completed with a result that decodes,
// read on the registry's canonical def id. A newer run that has not
// completed is named in the plan log but does not hide the scan. With no
// usable scan the plan fails with a message to run "Match missing files"
// first, rather than listing nothing, which would read as "no file is
// missing".
//
// ROWS. One row per book: each scan match (book -> untracked file, its match
// type, confidence and score) and each book the scan found no file for. The
// scan matches a book at most once and a file at most once, and unmatched
// books are the broken books it did not match, so the row count is the
// Reconcile tab's matches plus its unmatched books for the same scan.
//
//   - A match row is applicable only while, read now: the book is live, its
//     path is still the one the scan found missing and that path does not
//     exist (fs.ErrNotExist; an existing folder is present, and any other
//     stat error is an error row, never "missing"), the book has exactly one
//     book_file row at that path and none at the matched file (a second row
//     there would duplicate it), the matched file is a regular file on disk,
//     and no other book holds it (no live book at that path and no other
//     book's book_file row at it; the scan's own "untracked" test reads book
//     paths only). Every one of those answers, and the matched file's size
//     and modification time, is in the fingerprint, so a re-plan at apply
//     refuses a row that drifted.
//   - A book with no candidate file is a skipped row with the reason "no
//     candidate file", so the count stays clickable.
//   - iTunes: a row whose book is an iTunes book, or whose matched file is
//     an iTunes file, is skipped with the reason "iTunes". The predicate is
//     duplicate-copies' (itunesCopyWhy) over the book's path, its iTunes path
//     and ids, its book_file rows and external ids AND the matched file's
//     path: the scan walks the iTunes Media/Audiobooks folder for candidates,
//     and the framework guard reads only the book's own paths.
//   - While the file index (memdb) is warming up the "who holds this file"
//     read cannot be complete: a plan then fails with "file index warming
//     up; retry in a few minutes", and a re-plan at apply holds the row
//     retry_later (Row.RetryLater) instead of guessing.
//
// Written Evaluate-style for the ops v3 port: evaluate decides ONE candidate
// from reads it makes itself and never writes. Plan reads the scan once and
// evaluates every candidate; Replan evaluates the planned candidate, carried
// in the row's State, without reading the scan again (a newer scan does not
// invalidate a plan; drift in the library does).
//
// APPLY (owner decision 2026-10-14: the fixer writes directly; it no longer
// hands its picks to reconcile.apply). Right before writing, Apply reads again
// who holds the matched file (the strict book_file read and the live-book
// read), the book, and the iTunes predicate, and checks the file is still the
// one planned (size and modification time); any change refuses the row with
// nothing written. Then two separate compare-and-set writes through the
// Writer (scan stand-down held, fenced, each journaled first):
//
//  1. the book's path, as a restorable book_path_update (Writer.JournalStep:
//     a refusal voids its journal row): the book must still be live and
//     still point at the scan's old path;
//  2. the book_file row at the old path, as a restorable
//     book_file_repoint_location (Writer.RepointBookFile, through
//     Writer.Step: its journal row stands even when the write is refused),
//     compare-and-set on the row's location; nothing moves on disk.
//
// A run stopped between the two (cancel, watchdog, lost lease, crash) leaves
// step 1 written; the engine reports the row canceled_skipped or aborted, not
// settled, so a resumed apply re-runs it, and evaluate and Apply recognise
// the book already at the matched file with its row still at the old path
// (rmStepOneOf: the state AND this fixer's own journaled step 1) and write
// step 2 only, journaling in the finishing op the step-1 changes it depends
// on so that op reverts on its own (rmFinishStepTwo). Any other refusal of
// step 2 after this op's own step 1 -- in the same run, or when the resumed
// run IS the op that wrote step 1 -- is reported partially_applied; a refusal
// by an op that wrote nothing on the book is changed_since_plan. No book_file
// row is ever deleted or created. Reverting the apply operation puts the book's path and the row
// back.
type reconcileFixer struct{ p *Plugin }

func newReconcileFixer(p *Plugin) *reconcileFixer { return &reconcileFixer{p: p} }

var (
	_ repairs.Fixer            = (*reconcileFixer)(nil)
	_ repairs.PermissionScoped = (*reconcileFixer)(nil)
)

func (f *reconcileFixer) ID() string    { return reconcileFixerID }
func (f *reconcileFixer) Title() string { return "Relink missing files to files on disk" }
func (f *reconcileFixer) Description() string {
	return "Books whose file has gone missing, from the latest reconcile scan (\"Match missing files\"): each " +
		"match to an untracked file on disk with its match type and confidence, and the books the scan found " +
		"no candidate file for (listed as skipped). A match is offered only while the book is still missing " +
		"its file, the matched file is still on disk and no other book holds it; iTunes books and iTunes files " +
		"are skipped. Applying a row points the book, and its file row, at the matched file; nothing moves on " +
		"disk and no file row is deleted. Reverting the apply operation puts both back."
}

// Meta implements repairs.Fixer.
func (f *reconcileFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupFiles,
		Rank:    2,
		Summary: "Points books whose file went missing at the matching file the reconcile scan found.",
	}
}

// RequiredPermissions implements repairs.PermissionScoped: repointing books
// at files is what the reconcile apply op does, and that op is settings.manage
// (owner decision 2026-10-14), above the lane's default library.edit_metadata.
func (f *reconcileFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{auth.PermSettingsManage}
}

// rmCandidate is one book of the scan: its match, or none. It is the row's
// State, so a re-plan decides the same candidate without reading the scan.
type rmCandidate struct {
	BookID     string  `json:"book_id"`
	Title      string  `json:"title"`
	OldPath    string  `json:"old_path"`
	NewPath    string  `json:"new_path,omitempty"`
	MatchType  string  `json:"match_type,omitempty"`
	Confidence string  `json:"confidence,omitempty"`
	Score      float64 `json:"score,omitempty"`
	// ScanOpID and ScanCompleted name the scan the candidate came from, for
	// the row's evidence. They are not decision inputs.
	ScanOpID      string `json:"scan_op_id"`
	ScanCompleted string `json:"scan_completed,omitempty"`
	// SharedWith lists the other books the scan matched to NewPath (sorted);
	// non-empty makes the row a shared_match skip.
	SharedWith []string `json:"shared_with,omitempty"`
}

func (c rmCandidate) hasMatch() bool { return c.NewPath != "" }

// rmDecision is what Apply writes for one fresh row, carried in Row.Detail.
type rmDecision struct {
	bookID, oldPath, newPath string
	// matchType decides whether the book's current-file hashes stay
	// (rmKeepsHashes).
	matchType string
	// newFile is the matched file as evaluate saw it; Apply refuses a file
	// that changed since.
	newFile rmFileState
	// fileID is the book's book_file row at oldPath; was its location as
	// read, to the location Apply writes.
	fileID  string
	was, to database.BookFileLocation
}

// rmReader is what evaluate reads: the book, its book_file rows and external
// ids (the iTunes predicate), and who holds the matched file's path.
// BookFilesAtPath (through database.BookFileRowsAtPathStrict) is the complete
// "which rows claim this path" read; OpsStore does not declare it, so the
// store is asserted (reader).
type rmReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetExternalIDsForBook(bookID string) ([]database.ExternalIDMapping, error)
	LiveBookIDsAtPath(path string) ([]string, error)
	// GetBookChanges is the book's op journal: the evidence that a cut-off
	// apply of this fixer, not another writer, moved the book (rmStepOne).
	GetBookChanges(bookID string) ([]*database.OperationChange, error)
	database.BookFilePathLookup
}

// reader returns the store evaluate reads. Production's OpsStore() is the
// server's database.Store, which satisfies rmReader (asserted at compile time
// in reconcile_fixer_test.go). A store that does not refuses the fixer.
func (f *reconcileFixer) readerVia(st FixerStores) (rmReader, error) {
	store := st.OpsStore()
	if store == nil {
		return nil, errors.New("database not initialized")
	}
	rd, ok := store.(rmReader)
	if !ok {
		return nil, fmt.Errorf("%s: store %T cannot tell who holds a file path; refusing", reconcileFixerID, store)
	}
	return rd, nil
}

// kept for the fixer's tests, which call it with no shell
func (f *reconcileFixer) reader() (rmReader, error) {
	return f.readerVia(f.p.fixerStores(context.Background()))
}

// rmCandidates turns a scan into one candidate per book: its matches, then
// its unmatched books. A book listed twice (the scan never does this) keeps
// its first entry, so row ids stay unique.
//
// A file matched to more than one book (the scan matches a file at most once,
// but nothing here relies on it) marks EVERY one of those candidates with the
// other books (SharedWith), and evaluate skips them all. That keeps the
// applicable rows disjoint by file as well as by book: the apply engine
// partitions parallel workers by BookIDs only, so two applicable rows naming
// one file could otherwise both repoint a book at it on different workers,
// each passing its "no other owner" check before the other wrote.
func rmCandidates(scan ReconcileScan) []rmCandidate {
	completed := ""
	if scan.CompletedAt != nil {
		completed = scan.CompletedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	seen := map[string]bool{}
	var out []rmCandidate
	add := func(c rmCandidate) {
		if c.BookID == "" {
			return
		}
		if seen[c.BookID] {
			rmLog.Warn("%s: scan %s lists book %s more than once; keeping its first entry",
				reconcileFixerID, logger.SanitizeLogValue(scan.OpID), logger.SanitizeLogValue(c.BookID))
			return
		}
		seen[c.BookID] = true
		c.ScanOpID, c.ScanCompleted = scan.OpID, completed
		out = append(out, c)
	}
	for _, m := range scan.Preview.Matches {
		add(rmCandidate{BookID: m.BookID, Title: m.BookTitle, OldPath: m.OldPath, NewPath: m.NewPath,
			MatchType: m.MatchType, Confidence: m.Confidence, Score: m.Score})
	}
	for _, u := range scan.Preview.UnmatchedBooks {
		add(rmCandidate{BookID: u.BookID, Title: u.Title, OldPath: u.FilePath})
	}
	byFile := map[string][]string{}
	for _, c := range out {
		if c.hasMatch() {
			byFile[c.NewPath] = append(byFile[c.NewPath], c.BookID)
		}
	}
	for i := range out {
		books := byFile[out[i].NewPath]
		if !out[i].hasMatch() || len(books) < 2 {
			continue
		}
		for _, id := range books {
			if id != out[i].BookID {
				out[i].SharedWith = append(out[i].SharedWith, id)
			}
		}
		sort.Strings(out[i].SharedWith)
	}
	return out
}

// rmRowID is a book's row id. The scan lists a book at most once, so the
// book names the row.
func rmRowID(bookID string) string { return "missing:" + bookID }

// Plan reads the latest saved scan once and decides every candidate with
// evaluate on a bounded pool: each makes a few reads and two stats. While the
// file index is warming up it fails rather than offer rows it cannot check.
func (f *reconcileFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	scan, err := f.p.deps.LatestReconcileScan()
	if err != nil {
		return nil, fmt.Errorf("%s: read the latest reconcile scan: %w", reconcileFixerID, err)
	}
	if scan.Preview == nil {
		msg := "no completed reconcile scan to read; run \"Match missing files\" and try again"
		if scan.AttemptOpID != "" {
			msg += fmt.Sprintf(" (the newest scan, %s, is %s)", scan.AttemptOpID, scan.AttemptStatus)
		}
		return nil, fmt.Errorf("%s: %s", reconcileFixerID, msg)
	}
	rd, err := f.readerVia(f.p.fixerStores(ctx))
	if err != nil {
		return nil, err
	}
	cands := rmCandidates(scan)
	res := repairs.NewPathResolver()
	rows := make([]repairs.Row, len(cands))
	var done atomic.Int64
	// Each worker writes only rows[i] for its own i; candidates are
	// book-disjoint (rmCandidates), and evaluate writes nothing.
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(cands)), func(ictx context.Context, i int) error {
		defer done.Add(1)
		row, err := f.evaluate(ictx, rd, res, cands[i])
		if err != nil {
			row = rmErrorRow(cands[i], err)
		}
		rows[i] = row
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Missing-file books %d/%d", done.Load(), total) },
	})
	if runErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	applicable := 0
	for _, r := range rows {
		if r.RetryLater {
			return nil, fmt.Errorf("%s: %s", reconcileFixerID, rmReasonIndexWarming)
		}
		if r.Applicable() {
			applicable++
		}
	}
	if rep != nil {
		msg := fmt.Sprintf("%s: reconcile scan %s: %d matches, %d books with no candidate file; %d rows, %d applicable",
			reconcileFixerID, scan.OpID, len(scan.Preview.Matches), len(scan.Preview.UnmatchedBooks), len(rows), applicable)
		if scan.AttemptOpID != "" {
			msg += fmt.Sprintf("; a newer scan %s is %s and was not read", scan.AttemptOpID, scan.AttemptStatus)
		}
		_ = rep.Log(slog.LevelInfo, msg)
	}
	return rows, nil
}

// Replan decides the planned candidate (its State) again with fresh reads.
func (f *reconcileFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	var c rmCandidate
	if err := json.Unmarshal(planned.State, &c); err != nil {
		return repairs.Row{}, fmt.Errorf("%s: row %s: unreadable plan state: %w", reconcileFixerID, planned.RowID, err)
	}
	rd, err := f.readerVia(f.p.fixerStores(ctx))
	if err != nil {
		return repairs.Row{}, err
	}
	row, err := f.evaluate(ctx, rd, repairs.NewPathResolver(), c)
	if err != nil {
		return repairs.Row{}, err
	}
	if row.RowID != planned.RowID {
		return repairs.Row{}, fmt.Errorf("%s: candidate re-planned as %s, not %s", reconcileFixerID, row.RowID, planned.RowID)
	}
	return row, nil
}

// rmFileState is the matched file as evaluate found it on disk.
type rmFileState struct {
	exists bool
	size   int64
	mtime  time.Time
}

// same reports whether a and b are the same file state (time.Equal, not ==).
func (a rmFileState) same(b rmFileState) bool {
	return a.exists == b.exists && a.size == b.size && a.mtime.Equal(b.mtime)
}

// rmNewFile stats the matched file: present only as a regular file.
func rmNewFile(path string) rmFileState {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return rmFileState{}
	}
	return rmFileState{exists: true, size: fi.Size(), mtime: fi.ModTime()}
}

// rmOldPathMissing says whether the book's path is gone. Only fs.ErrNotExist
// is "missing": an existing folder (a folder book) or file is present, and
// any other stat error (a permission error, an I/O error on a share) is
// returned, because it does not say the file is gone.
func rmOldPathMissing(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	default:
		return false, err
	}
}

// evaluate decides one candidate. It reads the book, its book_file rows and
// external ids, who holds the matched path, and stats both paths; it never
// writes. An error is returned only when ctx is done or the state cannot be
// encoded; a failed read is an error row (skipped).
func (f *reconcileFixer) evaluate(ctx context.Context, rd rmReader, res *repairs.PathResolver, c rmCandidate) (repairs.Row, error) {
	if err := ctx.Err(); err != nil {
		return repairs.Row{}, err
	}
	st, err := json.Marshal(c)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("encode row state of book %s: %w", c.BookID, err)
	}
	r := repairs.Row{
		RowID:   rmRowID(c.BookID),
		BookIDs: []string{c.BookID},
		Title:   c.Title,
		Class:   rmClassNoCandidate,
		Risk:    repairs.RiskReview,
		State:   st,
	}
	r.Evidence = []string{fmt.Sprintf("reconcile scan %s (completed %s)", c.ScanOpID, c.ScanCompleted)}
	if c.hasMatch() {
		r.Class = c.MatchType
		if c.MatchType == "hash" || c.MatchType == "original_hash" {
			r.Risk = repairs.RiskLow
		}
		r.Evidence = append(r.Evidence, fmt.Sprintf("matched by %s, confidence %s, score %.2f", c.MatchType, c.Confidence, c.Score))
		r.Proposed = map[string]string{"path": c.NewPath}
	}
	r.Current = map[string]string{"path": c.OldPath}

	var fp strings.Builder
	fmt.Fprintf(&fp, "book=%s|old=%s|new=%s|type=%s|conf=%s", c.BookID, c.OldPath, c.NewPath, c.MatchType, c.Confidence)
	skip := func(kind, reason, why string) repairs.Row {
		r.Skipped, r.SkipReason, r.Reason = kind, reason, why
		r.Fingerprint = rmFingerprint(r, fp.String())
		return r
	}

	if len(c.SharedWith) > 0 {
		fmt.Fprintf(&fp, "|shared=%s", strings.Join(c.SharedWith, ","))
		return skip(rmSkipSharedMatch, "the scan matched this file to more than one book",
			fmt.Sprintf("The scan matched %s to this book and to book(s) %s; decide which book it belongs to.",
				c.NewPath, strings.Join(c.SharedWith, ", "))), nil
	}

	book, err := rd.GetBookByID(c.BookID)
	if err != nil {
		fp.WriteString("|unreadable")
		return skip(rmSkipError, err.Error(), fmt.Sprintf("Book %s could not be read: %v", c.BookID, err)), nil
	}
	if book == nil || book.IsSoftDeleted() {
		fp.WriteString("|gone")
		return skip(rmSkipGone, "book gone", fmt.Sprintf("Book %s is gone or retired since the scan.", c.BookID)), nil
	}
	r.Title = book.Title
	files, err := rd.GetBookFiles(c.BookID)
	if err != nil {
		fp.WriteString("|files-unreadable")
		return skip(rmSkipError, err.Error(), fmt.Sprintf("The file rows of %s could not be read: %v", c.BookID, err)), nil
	}
	member := repairs.RowMember{BookID: book.ID, Title: book.Title, Role: "missing", Files: len(files)}
	for _, bf := range files {
		if bf.Missing {
			member.MissingFiles++
		}
	}
	r.Members = []repairs.RowMember{member}
	// A cut-off apply (fenced, lease lost, crash) can stop between step 1
	// and step 2: the book already points at the matched file while its one
	// file row is still at the old path. That is this fixer's own unfinished
	// write, not drift: decide it exactly as the planned state, with the
	// planned fingerprint, so a resumed apply finishes step 2 (repairs.apply
	// re-runs a canceled_skipped/aborted row and the fixer recognises its
	// own finished steps).
	//
	// The state alone is not evidence: a book the legacy reconcile.apply
	// (ExecuteReconcile) repointed before 2026-11-18 is in exactly that state
	// too (it wrote the book and left its rows; it now repoints the row with
	// the book, but those older books remain). rmStepOneOf requires the
	// book's journal to show this fixer wrote it.
	stepOne, err := rmStepOneOf(rd, c, book, files)
	if err != nil {
		fp.WriteString("|journal-unreadable")
		return skip(rmSkipError, err.Error(), fmt.Sprintf("The change journal of %s could not be read: %v", c.BookID, err)), nil
	}
	bookPath := book.FilePath
	if stepOne != nil {
		bookPath = c.OldPath
		r.Evidence = append(r.Evidence, fmt.Sprintf("operation %s already pointed the book at the matched file; "+
			"applying finishes its file row", stepOne.opID))
	}
	fmt.Fprintf(&fp, "|path=%s", bookPath)

	// iTunes first: a row whose book or matched file is iTunes is skipped as
	// iTunes whatever else holds.
	why, unsure, err := rmITunesWhy(rd, res, book, files, c.NewPath)
	switch {
	case err != nil:
		fp.WriteString("|itunes-unreadable")
		return skip(rmSkipError, err.Error(), "Could not tell whether this is an iTunes book: "+err.Error()), nil
	case unsure:
		// A path that cannot be resolved is usually one that cannot be
		// stat'ed (an unreadable parent): name that error when it is the
		// book's path, rather than only "could not tell".
		if _, serr := rmOldPathMissing(book.FilePath); serr != nil {
			fp.WriteString("|old-unreadable")
			return skip(rmSkipError, serr.Error(),
				fmt.Sprintf("Could not tell whether %s is missing: %v", book.FilePath, serr)), nil
		}
		fp.WriteString("|itunes-unsure")
		return skip(repairs.SkipGuardUnreadable, "could not tell whether a path is under books/itunes/**",
			"Could not tell whether the book or the matched file is in the iTunes library (a path could not be resolved)."), nil
	case why != "":
		fmt.Fprintf(&fp, "|itunes=%s", why)
		return skip(repairs.SkipITunes, rmReasonITunes, "iTunes books and iTunes files are never written: "+why), nil
	}

	if bookPath != c.OldPath {
		r.Current["path"] = book.FilePath
		return skip(rmSkipPathChanged, "the book's path changed since the scan",
			fmt.Sprintf("The scan found %q missing; the book now points at %q.", c.OldPath, book.FilePath)), nil
	}
	missing, serr := rmOldPathMissing(c.OldPath)
	if serr != nil {
		fp.WriteString("|old-unreadable")
		return skip(rmSkipError, serr.Error(),
			fmt.Sprintf("Could not tell whether %s is missing: %v", c.OldPath, serr)), nil
	}
	fmt.Fprintf(&fp, "|old-missing=%t", missing)
	if !missing {
		return skip(rmSkipNotMissing, "the book's file is on disk again",
			fmt.Sprintf("%s is on disk again; there is nothing to repair.", c.OldPath)), nil
	}
	r.Current["path"] = c.OldPath + " (missing)"
	if !c.hasMatch() {
		return skip(rmSkipNoCandidate, rmReasonNoCandidate,
			fmt.Sprintf("The file %s is missing and the scan found no untracked file on disk that matches it.", c.OldPath)), nil
	}
	var atOld []database.BookFile
	for _, bf := range files {
		if bf.FilePath == c.OldPath {
			atOld = append(atOld, bf)
		}
	}
	if len(atOld) != 1 {
		fmt.Fprintf(&fp, "|rows-at-old=%d", len(atOld))
		return skip(rmSkipNoFileRow, "no single file row at the book's path",
			fmt.Sprintf("The book has %d file rows at %s, not exactly one to repoint.", len(atOld), c.OldPath)), nil
	}
	if rmHasRowAt(files, c.NewPath) {
		fp.WriteString("|own-row-at-new")
		return skip(rmSkipOwnRowAtMatch, "the book already has a file row at the matched file",
			fmt.Sprintf("The book already has a file row at %s; repointing its row at %s there would make two rows for one file.",
				c.NewPath, c.OldPath)), nil
	}
	row := atOld[0]
	was := database.BookFileLocationOf(&row)
	fmt.Fprintf(&fp, "|row=%s|row-loc=%s|%t", row.ID, was.Path, was.Missing)
	nf := rmNewFile(c.NewPath)
	fmt.Fprintf(&fp, "|new-exists=%t|new-size=%d|new-mtime=%d", nf.exists, nf.size, nf.mtime.UnixNano())
	if !nf.exists {
		return skip(rmSkipFileGone, "the matched file is no longer on disk",
			fmt.Sprintf("The matched file %s is no longer on disk.", c.NewPath)), nil
	}
	owners, err := rmPathOwners(rd, c.NewPath, c.BookID)
	if errors.Is(err, database.ErrOwnershipLookupIncomplete) {
		// Transient: the index finishes warming up without the row changing.
		// RetryFingerprint is this row's fingerprint once it does and finds
		// no other owner (the applicable row's), so the engine reports the
		// hold retry_later only when every other input is as planned.
		clear := repairs.Row{RowID: r.RowID, Class: r.Class}
		retryFP := rmFingerprint(clear, fp.String()+"|owners=")
		fp.WriteString("|owners-warming")
		row := skip(rmSkipIndexWarming, rmReasonIndexWarming, "Who holds the matched file cannot be told while the file index is warming up.")
		row.RetryLater, row.RetryFingerprint = true, retryFP
		return row, nil
	}
	if err != nil {
		fp.WriteString("|owners-unreadable")
		return skip(rmSkipError, err.Error(), "Could not tell whether another book holds the matched file: "+err.Error()), nil
	}
	fmt.Fprintf(&fp, "|owners=%s", strings.Join(owners, ","))
	if len(owners) > 0 {
		return skip(rmSkipFileTracked, "the matched file belongs to another book",
			fmt.Sprintf("The matched file %s now belongs to book(s) %s.", c.NewPath, strings.Join(owners, ", "))), nil
	}

	to := database.BookFileLocation{Path: c.NewPath, Missing: false, Size: nf.size}
	if rmKeepsHashes(c.MatchType) {
		// The matched file's content is the content the row's hash names.
		// Any other match type leaves the row's hash empty for the
		// backfill-file-hashes job (see rmKeepsHashes).
		to.Hash = was.Hash
	}
	r.Reason = fmt.Sprintf("The file %s is missing; the scan matched the untracked file %s by %s (confidence %s). "+
		"Applying points the book and its file row at that file; nothing moves on disk.",
		c.OldPath, c.NewPath, c.MatchType, c.Confidence)
	r.Detail = &rmDecision{bookID: c.BookID, oldPath: c.OldPath, newPath: c.NewPath, matchType: c.MatchType, newFile: nf,
		fileID: row.ID, was: was, to: to}
	r.Fingerprint = rmFingerprint(r, fp.String())
	return r, nil
}

// rmKeepsHashes reports whether a match of this type proves the matched
// file's content is what the book's current-file hashes (Book.FileHash,
// Book.OrganizedFileHash) and its file row's hash name. Only "hash" does:
// the scan matched Book.FileHash itself. "original_hash" is tried only for a
// book whose FileHash found no file (internal/reconcile, step 3b after 3a),
// so the matched file holds the ORIGINAL content, which the current-file
// hashes do not name; a "filename" match proves nothing about content.
// Those hashes are cleared in the same writes that repoint the book and its
// row, so dedup's exact-hash collectors never pair the book on content it no
// longer points at.
//
// What fills them again differs. The row's hash comes back when the
// backfill-file-hashes job (internal/maintenance/jobs) is run: it is not
// scheduled and previews by default, and it hashes every book_file row with
// an empty hash. The book's two hashes have no backfill:
// that job writes only rows, and they are written by the scanner when it
// re-reads the file (applyScannerFields), by organize
// (scanner.ApplyOrganizedFileMetadata) or by an iTunes import. An ordinary
// scan does not re-read the matched file when its scan-cache entry is
// unchanged (classifySkipFile), so the book's hashes stay empty until the
// file misses the cache, is marked NeedsRescan, changes on disk, is seen by a
// force_update scan, or is organized
// (todo.d/2026-10-15-missing-files-book-hash-refill.md).
//
// Book.OriginalFileHash is never cleared: it is the import-time identity of
// the book's content, not a claim about the file at FilePath, and it is what
// a later reconcile's original_hash pass finds the book by. A filename match
// to a different file therefore leaves it naming content the book may no
// longer point at (todo.d/2026-10-14-missing-files-original-hash.md).
func rmKeepsHashes(matchType string) bool { return matchType == "hash" }

// rmStepOne is the journal evidence that an apply of this fixer wrote step 1
// for a candidate and was cut off before step 2.
type rmStepOne struct {
	// opID is the operation whose book_path_update is the book's latest
	// path change.
	opID string
	// hashOld is what that operation's step 1 cleared, by field
	// (rmFieldFileHash, rmFieldOrganizedHash): the values a revert puts back.
	hashOld map[string]string
	// handOff lists, per operation, the live rows of this fixer on the book
	// of every operation whose live book_path_update is THIS move (old path
	// to matched file): the cut-off op, and any later op cut off after its
	// journal-only rows. The op that finishes step 2 takes them over
	// (rmHandOff); an op listed here also wrote (or journaled) step 1.
	handOff map[string][]string
}

// wroteStepOne reports whether op has a live step 1 of this move.
func (st *rmStepOne) wroteStepOne(op string) bool {
	_, ok := st.handOff[op]
	return ok
}

// rmPathChangeTypes are the journal change types that move a book's path.
var rmPathChangeTypes = map[string]bool{
	undo.ChangeTypeBookPathUpdate: true, "file_path_update": true, "file_move": true, "organize_rename": true,
}

// rmStepOneOf reports whether book is in the state a cut-off apply of c
// leaves after step 1 only, written by this fixer: the book points at the
// matched file, exactly one of its rows is still at the old path and none is
// at the matched file, AND the book's latest path change in the op journal
// is this fixer's book_path_update from the old path to the matched file,
// not reverted. A book the legacy reconcile.apply (ExecuteReconcile) set the
// path of before 2026-11-18 and left its rows is in the same state, journaled
// without this fixer's Source; without the journal check it would be claimed
// as ours, finished, and its undo would move only the row.
// Any operation counts (a cancel then a new apply starts a new op). The
// hashes must be as that step 1 left them: cleared for a match that clears
// them, and not cleared by it for a "hash" match. nil when not.
func rmStepOneOf(rd rmReader, c rmCandidate, book *database.Book, files []database.BookFile) (*rmStepOne, error) {
	if !c.hasMatch() || c.NewPath == c.OldPath || book.FilePath != c.NewPath || rmHasRowAt(files, c.NewPath) {
		return nil, nil
	}
	n := 0
	for _, bf := range files {
		if bf.FilePath == c.OldPath {
			n++
		}
	}
	if n != 1 {
		return nil, nil
	}
	changes, err := rd.GetBookChanges(book.ID)
	if err != nil {
		return nil, fmt.Errorf("journal of %s: %w", book.ID, err)
	}
	var latest *database.OperationChange
	for _, ch := range changes {
		if ch == nil || ch.Voided || !(rmPathChangeTypes[ch.ChangeType] || ch.FieldName == "file_path") {
			continue
		}
		if latest == nil || ch.CreatedAt.After(latest.CreatedAt) ||
			(ch.CreatedAt.Equal(latest.CreatedAt) && ch.ID > latest.ID) {
			latest = ch
		}
	}
	if latest == nil || latest.ChangeType != undo.ChangeTypeBookPathUpdate || latest.Source != reconcileFixerID ||
		latest.OldValue != c.OldPath || latest.NewValue != c.NewPath || latest.RevertedAt != nil {
		return nil, nil
	}
	st := &rmStepOne{opID: latest.OperationID, hashOld: map[string]string{}}
	for _, ch := range changes {
		if ch == nil || ch.Voided || ch.RevertedAt != nil || ch.OperationID != latest.OperationID ||
			ch.Source != reconcileFixerID || ch.ChangeType != "metadata_update" || ch.NewValue != "" ||
			(ch.FieldName != rmFieldFileHash && ch.FieldName != rmFieldOrganizedHash) {
			continue
		}
		st.hashOld[ch.FieldName] = ch.OldValue
	}
	st.handOff = map[string][]string{}
	for _, ch := range changes {
		if ch != nil && !ch.Voided && ch.RevertedAt == nil && ch.Source == reconcileFixerID &&
			ch.ChangeType == undo.ChangeTypeBookPathUpdate && ch.OldValue == c.OldPath && ch.NewValue == c.NewPath {
			st.handOff[ch.OperationID] = nil
		}
	}
	for _, ch := range changes {
		if ch == nil || ch.Voided || ch.RevertedAt != nil || ch.Source != reconcileFixerID {
			continue
		}
		if ids, ok := st.handOff[ch.OperationID]; ok {
			st.handOff[ch.OperationID] = append(ids, ch.ID)
		}
	}
	if rmKeepsHashes(c.MatchType) {
		if len(st.hashOld) > 0 {
			return nil, nil
		}
	} else if rmStr(book.FileHash) != "" || rmStr(book.OrganizedFileHash) != "" {
		return nil, nil
	}
	return st, nil
}

// rmHasRowAt reports whether any of files is at path.
func rmHasRowAt(files []database.BookFile, path string) bool {
	for _, bf := range files {
		if bf.FilePath == path {
			return true
		}
	}
	return false
}

// rmITunesWhy is duplicate-copies' iTunes predicate (itunesCopyWhy) for the
// book together with the matched file: why the row is iTunes ("" when it is
// not), or unsure when a path could not be settled. The book's own iTunes
// path counts like a row's.
func rmITunesWhy(rd rmReader, res *repairs.PathResolver, b *database.Book, files []database.BookFile, newPath string) (why string, unsure bool, err error) {
	//lint:ignore SA1019 the legacy book.itunes_path still marks an iTunes book until it is drained; reading it only widens the skip
	if itp := b.ITunesPath; itp != nil && *itp != "" {
		return "book iTunes path " + *itp, false, nil
	}
	exts, err := rd.GetExternalIDsForBook(b.ID)
	if err != nil {
		return "", false, fmt.Errorf("external ids of %s: %w", b.ID, err)
	}
	paths := []string{b.FilePath}
	if newPath != "" {
		paths = append(paths, newPath)
	}
	ff := make([]fragFile, 0, len(files))
	for _, bf := range files {
		paths = append(paths, bf.FilePath)
		ff = append(ff, fragFile{ID: bf.ID, ITunesPID: bf.ITunesPersistentID, ITunesPath: bf.ITunesPath})
	}
	pid := ""
	if b.ITunesPersistentID != nil {
		pid = *b.ITunesPersistentID
	}
	why, unsure = itunesCopyWhy(res, b.ID, pid, paths, ff, exts)
	return why, unsure, nil
}

// rmPathOwners lists the books other than self that hold path: live books
// whose path it is, and books with a book_file row at it (a Missing row
// counts: it is a claim on the file). Sorted, unique. The book_file read is
// the strict one: while memdb is warming up it returns an error wrapping
// database.ErrOwnershipLookupIncomplete, never "nobody holds it".
func rmPathOwners(rd rmReader, path, self string) ([]string, error) {
	rows, err := database.BookFileRowsAtPathStrict(rd, path)
	if err != nil {
		return nil, fmt.Errorf("file rows at %s: %w", path, err)
	}
	live, err := rd.LiveBookIDsAtPath(path)
	if err != nil {
		return nil, fmt.Errorf("books at %s: %w", path, err)
	}
	set := map[string]bool{}
	for _, id := range live {
		set[id] = true
	}
	for _, bf := range rows {
		set[bf.BookID] = true
	}
	delete(set, self)
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// rmFingerprint hashes the row's identity, class, skip and every decision
// input (extra).
func rmFingerprint(r repairs.Row, extra string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Class + "\n" + r.Skipped + "\n" + extra))
	return hex.EncodeToString(sum[:])[:32]
}

// rmErrorRow is a candidate Plan could not decide.
func rmErrorRow(c rmCandidate, err error) repairs.Row {
	r := repairs.Row{RowID: rmRowID(c.BookID), BookIDs: []string{c.BookID}, Title: c.Title, Class: rmClassNoCandidate,
		Skipped: rmSkipError, SkipReason: err.Error(), Reason: err.Error(), Risk: repairs.RiskReview}
	if c.hasMatch() {
		r.Class = c.MatchType
	}
	r.Fingerprint = rmFingerprint(r, "error")
	return r
}

// Writes implements repairs.Fixer: RepointBookFile, JournalSteps and SupersedeChanges (book_files,
// operations) beside Modify.
func (f *reconcileFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Operations}
}

// Apply repoints one fresh row's book and its file row at the matched file
// (see APPLY on reconcileFixer). It re-reads, right before writing, what a
// write could otherwise get wrong between the re-plan and now; every refusal
// before the first write leaves nothing written.
func (f *reconcileFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*rmDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no match", reconcileFixerID, fresh.RowID)
	}
	rd, err := f.readerVia(f.p.fixerStores(ctx))
	if err != nil {
		return err
	}
	book, stepOne, err := rmPrecheck(rd, d)
	if err != nil {
		return err
	}
	if stepOne != nil {
		return rmFinishStepTwo(w, d, book, stepOne)
	}
	// 1. The book's path, and (unless the match proves the content,
	// rmKeepsHashes) its current-file hashes cleared, in ONE compare-and-set
	// Modify. Every change is journaled first (book_path_update, and a
	// restorable metadata_update per hash cleared); a refusal voids them all.
	steps := []repairs.BookStep{{BookID: d.bookID, Entry: repairs.UndoEntry{
		ChangeType: undo.ChangeTypeBookPathUpdate, Field: "file_path", Old: d.oldPath, New: d.newPath}}}
	clearHashes := !rmKeepsHashes(d.matchType)
	oldHash, oldOrganized := rmStr(book.FileHash), rmStr(book.OrganizedFileHash)
	if clearHashes {
		for _, h := range []struct{ field, old string }{{rmFieldFileHash, oldHash}, {rmFieldOrganizedHash, oldOrganized}} {
			if h.old != "" {
				steps = append(steps, repairs.BookStep{BookID: d.bookID, Entry: repairs.UndoEntry{
					ChangeType: "metadata_update", Field: h.field, Old: h.old, New: ""}})
			}
		}
	}
	err = w.JournalSteps(steps, func() ([]bool, error) {
		_, merr := w.Modify(d.bookID, func(b *database.Book) error {
			switch {
			case b.IsSoftDeleted():
				return fmt.Errorf("%w: book %s was retired", repairs.ErrChangedSincePlan, d.bookID)
			case b.FilePath != d.oldPath:
				return fmt.Errorf("%w: book %s now points at %q, not %q", repairs.ErrChangedSincePlan, d.bookID, b.FilePath, d.oldPath)
			case clearHashes && (rmStr(b.FileHash) != oldHash || rmStr(b.OrganizedFileHash) != oldOrganized):
				return fmt.Errorf("%w: book %s's file hashes changed", repairs.ErrChangedSincePlan, d.bookID)
			}
			b.FilePath = d.newPath
			if clearHashes {
				b.FileHash, b.OrganizedFileHash = nil, nil
			}
			return nil
		})
		if merr != nil {
			return nil, merr
		}
		done := make([]bool, len(steps))
		for i := range done {
			done[i] = true
		}
		return done, nil
	})
	if err != nil {
		return err
	}
	// 2. The file row at the old path, compare-and-set on its location.
	return rmRepointRow(w, d)
}

// rmFinishStepTwo finishes a row whose step 1 an earlier, cut-off apply of
// this fixer wrote (rmStepOneOf): it writes step 2 only.
//
// The operation finishing it must be revertible ON ITS OWN: a cancel and a
// new apply leave step 1 in the first op's journal and step 2 in this one,
// and reverting only this one would otherwise put the row back while the book
// stayed at the matched file with its hashes cleared. So this op journals,
// before step 2, the step-1 changes it depends on -- the book_path_update and
// each hash the earlier op cleared, with that op's old values -- as
// journal-only rows (nothing is written for them; the book already holds
// their NewValue). Reverting this op then restores book, row and hashes; the
// other op's rows find their values already restored, in either order. When
// this op IS the earlier one (a resume of the same op), the rows are already
// in its journal and the writer records nothing new.
//
// One JournalSteps call: a no-change compare-and-set Modify that the book is
// still as step 1 left it, then the row repoint. A refusal of either voids
// the journal-only rows this call created. When this op is NOT the one that
// wrote step 1 the refusal is reported as itself (changed_since_plan, a
// fence, a lost lease), never partially_applied: this op wrote nothing. When
// it IS (a resume of the same op), its own step 1 stands and the refusal is
// partially_applied, as in Apply (rmRepointRow).
func rmFinishStepTwo(w *repairs.Writer, d *rmDecision, book *database.Book, st *rmStepOne) error {
	steps := []repairs.BookStep{{BookID: d.bookID, Entry: repairs.UndoEntry{
		ChangeType: undo.ChangeTypeBookPathUpdate, Field: "file_path", Old: d.oldPath, New: d.newPath}}}
	for _, field := range []string{rmFieldFileHash, rmFieldOrganizedHash} {
		if old, ok := st.hashOld[field]; ok {
			steps = append(steps, repairs.BookStep{BookID: d.bookID, Entry: repairs.UndoEntry{
				ChangeType: "metadata_update", Field: field, Old: old, New: ""}})
		}
	}
	hash, organized := rmStr(book.FileHash), rmStr(book.OrganizedFileHash)
	err := w.JournalSteps(steps, func() ([]bool, error) {
		_, merr := w.Modify(d.bookID, func(b *database.Book) error {
			switch {
			case b.IsSoftDeleted():
				return fmt.Errorf("%w: book %s was retired", repairs.ErrChangedSincePlan, d.bookID)
			case b.FilePath != d.newPath:
				return fmt.Errorf("%w: book %s now points at %q, not %q", repairs.ErrChangedSincePlan, d.bookID, b.FilePath, d.newPath)
			case rmStr(b.FileHash) != hash || rmStr(b.OrganizedFileHash) != organized:
				return fmt.Errorf("%w: book %s's file hashes changed", repairs.ErrChangedSincePlan, d.bookID)
			}
			return nil
		})
		if merr != nil {
			return nil, merr
		}
		if rerr := w.RepointBookFile(d.bookID, d.fileID, d.was, d.to); rerr != nil {
			return nil, rerr
		}
		done := make([]bool, len(steps))
		for i := range done {
			done[i] = true
		}
		return done, nil
	})
	if err != nil {
		if st.wroteStepOne(w.OpID()) {
			return fmt.Errorf("%w: book %s points at %s but its file row %s was not repointed: %w",
				repairs.ErrPartiallyApplied, d.bookID, d.newPath, d.fileID, err)
		}
		return fmt.Errorf("book %s: the file row of operation %s's unfinished apply not repointed: %w", d.bookID, st.opID, err)
	}
	rmHandOff(w, d.bookID, st)
	return nil
}

// rmHandOff gives the op that just finished step 2 sole ownership of the
// move. Every other op with a live step 1 of it (st.handOff) still holds its
// own rows for the same changes, and this op journaled them again; left
// live, whichever op is reverted first undoes the book's path and hashes and
// the other op's rows stay live, so reverting only the cut-off op would put
// the book back at the missing file while its row stays at the matched one.
// Their rows (the path change, the hash clears, and any repoint row for a
// write that op never made) are marked reverted with no write
// (Writer.SupersedeChanges): that op's revert then counts them already
// reverted and leaves this book alone, and this op's revert undoes the whole
// move.
//
// Best-effort, after the write. A journal that cannot mark another op's rows,
// or a failed mark, leaves both ops' rows live and is logged; so does a crash
// between step 2 and the mark. That is the state before this hand-off
// existed: reverting this op alone still restores everything, reverting the
// other op alone does not.
func rmHandOff(w *repairs.Writer, bookID string, st *rmStepOne) {
	ops := make([]string, 0, len(st.handOff))
	for op := range st.handOff {
		if op != w.OpID() {
			ops = append(ops, op)
		}
	}
	sort.Strings(ops)
	for _, op := range ops {
		if err := w.SupersedeChanges(op, st.handOff[op]); err != nil {
			rmLog.Warn("%s: book %s: operation %s's rows for this move not handed to operation %s; reverting %s alone will not undo it cleanly: %s",
				reconcileFixerID, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(op),
				logger.SanitizeLogValue(w.OpID()), logger.SanitizeLogValue(op), logger.SanitizeLogValue(err.Error()))
		}
	}
}

// Book fields Apply clears, as their metadata_update rows name them (both
// restorable: undo.RestoreBookField).
const (
	rmFieldFileHash      = "file_hash"
	rmFieldOrganizedHash = "organized_file_hash"
)

// rmStr is *p, or "" for nil.
func rmStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// rmRepointRow is step 2: the book's file row at the old path, repointed at
// the matched file (journaled, compare-and-set on its location). Its error
// keeps the engine's classification: a fence or a lost lease is reported as
// such (the row is re-run on resume, and evaluate recognises step 1 as
// done); any other refusal after step 1 is partially_applied.
func rmRepointRow(w *repairs.Writer, d *rmDecision) error {
	if err := w.RepointBookFile(d.bookID, d.fileID, d.was, d.to); err != nil {
		return fmt.Errorf("%w: book %s points at %s but its file row %s was not repointed: %w",
			repairs.ErrPartiallyApplied, d.bookID, d.newPath, d.fileID, err)
	}
	return nil
}

// rmPrecheck re-reads, just before the first write, who holds the matched
// file, the book, whether its old path is still missing and the iTunes
// predicate, and checks the file is the one planned. The re-plan read all of it moments ago; this closes the window up
// to the write. ErrChangedSincePlan on any change; ErrRetryLater while the
// file index is warming up. stepOne is the evidence of this fixer's own
// cut-off step 1 (rmStepOneOf) when the book already points at the matched
// file; nil when it still points at the old path.
func rmPrecheck(rd rmReader, d *rmDecision) (book *database.Book, stepOne *rmStepOne, err error) {
	owners, err := rmPathOwners(rd, d.newPath, d.bookID)
	switch {
	case errors.Is(err, database.ErrOwnershipLookupIncomplete):
		return nil, nil, fmt.Errorf("%w: %s: %w", repairs.ErrRetryLater, rmReasonIndexWarming, err)
	case err != nil:
		return nil, nil, err
	case len(owners) > 0:
		return nil, nil, fmt.Errorf("%w: %s now belongs to book(s) %s", repairs.ErrChangedSincePlan, d.newPath, strings.Join(owners, ", "))
	}
	b, err := rd.GetBookByID(d.bookID)
	if err != nil {
		return nil, nil, fmt.Errorf("read book %s: %w", d.bookID, err)
	}
	switch {
	case b == nil || b.IsSoftDeleted():
		return nil, nil, fmt.Errorf("%w: book %s is gone or retired", repairs.ErrChangedSincePlan, d.bookID)
	case b.FilePath != d.oldPath && b.FilePath != d.newPath:
		return nil, nil, fmt.Errorf("%w: book %s now points at %q", repairs.ErrChangedSincePlan, d.bookID, b.FilePath)
	}
	// The old file back on disk means there is nothing to repair; a path
	// that cannot be stat'ed is not "missing" either (see rmOldPathMissing).
	if missing, serr := rmOldPathMissing(d.oldPath); serr != nil || !missing {
		why := "is on disk again"
		if serr != nil {
			why = "cannot be checked: " + serr.Error()
		}
		return nil, nil, fmt.Errorf("%w: the book's old path %s %s", repairs.ErrChangedSincePlan, d.oldPath, why)
	}
	files, err := rd.GetBookFiles(d.bookID)
	if err != nil {
		return nil, nil, fmt.Errorf("files of %s: %w", d.bookID, err)
	}
	if b.FilePath == d.newPath {
		// Only this fixer's own cut-off step 1 (rmStepOneOf), never another
		// writer's move to the same file.
		stepOne, err = rmStepOneOf(rd, rmCandidate{BookID: d.bookID, OldPath: d.oldPath, NewPath: d.newPath,
			MatchType: d.matchType}, b, files)
		if err != nil {
			return nil, nil, err
		}
		if stepOne == nil {
			return nil, nil, fmt.Errorf("%w: book %s already points at %s, and not by this fixer's own unfinished apply",
				repairs.ErrChangedSincePlan, d.bookID, d.newPath)
		}
	}
	if rmHasRowAt(files, d.newPath) {
		return nil, nil, fmt.Errorf("%w: book %s now has a file row at %s", repairs.ErrChangedSincePlan, d.bookID, d.newPath)
	}
	why, unsure, err := rmITunesWhy(rd, repairs.NewPathResolver(), b, files, d.newPath)
	switch {
	case err != nil:
		return nil, nil, err
	case unsure:
		return nil, nil, fmt.Errorf("%w: could not tell whether book %s or %s is in the iTunes library", repairs.ErrChangedSincePlan, d.bookID, d.newPath)
	case why != "":
		return nil, nil, fmt.Errorf("%w: iTunes: %s", repairs.ErrChangedSincePlan, why)
	}
	if nf := rmNewFile(d.newPath); !nf.same(d.newFile) {
		return nil, nil, fmt.Errorf("%w: the matched file %s changed or is gone", repairs.ErrChangedSincePlan, d.newPath)
	}
	return b, stepOne, nil
}
