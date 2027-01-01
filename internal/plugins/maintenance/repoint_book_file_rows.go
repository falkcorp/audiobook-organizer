// file: internal/plugins/maintenance/repoint_book_file_rows.go
// guid: 9f2c4e71-3b8a-4d06-a5e2-7c1d8b6f0a39

// Package maintenance — op maintenance.repoint-book-file-rows.
//
// Repoints named MISSING book_file rows at a named file that is on disk and
// that no row owns, keeping the row's ID, track, book and history. On
// 2026-09-26 several books had a missing row while the exact audio file sat at
// another path nobody had a row for.
//
// WHY A NEW OP. The existing repairs derive the new path themselves and cannot
// be pointed at an explicit (row, path) pair:
//   - missing-file-repoint only handles its fixed shape rules;
//   - recover-missing-files needs a unique, unclaimed size match.
//
// WRONG FILE. A row can also point at a file that EXISTS and is another book's:
// the 2026-08 organize runs recorded whatever same-named file they found at the
// target path. The item's replace_wrong_file accepts a present old file, but only
// when the row's recorded size says that file is not the one it describes: the
// file at its path has a different size and new_path has the row's. (A tag edit
// also changes a size, so the caller still has to know the file is wrong; the
// gate only rules out replacing a file that matches.) A present file of the row's
// own size is refused, flag or not. The wrong file is left on disk, with a
// warning when no other row records it.
//
// What the row holds about its audio (length, codec, fingerprint, transcript) may
// have been measured from the wrong file, and a fingerprint left behind would match
// this book to the other one. So this repoint clears it all
// (ModifyBookFileNewAudio) and the backfills measure the right file: run
// duration-backfill on the books afterwards, or their lengths read short.
//
// CONTENT PROOF. The recorded size proves nothing when an organize run copied the
// wrong file and recorded THAT file's size, or when the row has no size. For such
// a row the caller names the content instead: new_file_hash, and old_file_hash
// when a file is present at the old path. The op hashes both files and refuses
// unless each is exactly the content named and the two differ, so a stale list or
// a mistyped path is caught where a caller-stated size would let it through. The
// row then takes the new file's size and is cleared as above.
//
// SAME AUDIO. A row whose file under books/itunes is fine may still move to the
// library's own copy of it: same_audio_copy asks for that, and both files are
// read in full to prove they hold the same audio. Nothing measured from the
// audio is cleared. See repoint_book_file_rows_sameaudio.go.
//
// BOOK PATH. A single-file book's own file_path names the same file as its row.
// move_book_path moves it along, only when it is the row's old path, and
// journals it as a book_path_update. See repoint_book_file_rows_bookpath.go.
//
// SWAP. When a hidden or trashed entry records the library's copy,
// swap_with_row_id and swap_with_book_id name that row: with same_audio_copy the
// two rows trade files. See repoint_book_file_rows_swap.go.
//
// GATES, per repoint {row_id, book_id, new_path[, allow_hash_mismatch]
// [, replace_wrong_file][, new_file_hash, old_file_hash][, same_audio_copy]
// [, move_book_path][, swap_with_row_id, swap_with_book_id]}. Each is
// checked at plan time and re-checked with os.Stat (and a fresh hash) at apply
// time, and a row that fails any of them is refused, never guessed:
//   - the row exists under book_id, and its recorded file is MISSING on disk
//     (only fs.ErrNotExist counts; any other stat error refuses), or its path is
//     a folder (a 2026-04-27 iTunes path repair stored the book's folder in its
//     rows), or is shown not to match the row's size under replace_wrong_file
//     (above);
//   - new_path exists and is a regular file (os.Stat follows a symlink; a
//     symlink is reported as a warning, not refused, because rows organized
//     with OrganizeMethod "symlink" point at one);
//   - neither new_path nor the row's old path is under an iTunes root or the
//     frozen books/itunes tree, except that a row may leave it when
//     old_file_hash proves the file there is the wrong one, or when
//     same_audio_copy proves new_path holds the same audio;
//   - no book_file row owns new_path, except the one the item swaps with. Every row counts, a Missing one too. The
//     claim set comes from one GetAllBookFilesCore pass, because
//     GetBookFileByPath is a single-owner CRC index that can hide a row; the
//     path lookup is consulted as well;
//   - without a content proof (above), new_path's size equals the row's recorded
//     FileSize. A row with no size
//     (0) is refused unless it has a file_hash and new_path's hash equals it;
//   - a row whose hash differs from new_path's (same size) is refused unless
//     the item sets allow_hash_mismatch — a tag edit changes the hash — and the
//     mismatch is reported either way.
//
// The hash is filehash.BookFileHash, the one digest book_file.file_hash may
// hold (whole-file SHA-256 at or below 100 MB, sampled above). No audio decode.
//
// APPLY, per planned row, under the scan stand-down: ModifyBookFile reads the
// stored row under its stripe lock, re-checks that it is the row the plan saw,
// journals the WHOLE stored row as an OperationChange ("book_file_repoint")
// BEFORE changing anything (a journal failure writes nothing), then sets
// FilePath, clears Missing and stores the new hash. ModifyBookFile rewrites the
// path index and memdb and recomputes the book; the op recomputes the book once
// more itself so a failed recompute is reported, not only logged.
//
// It never deletes a row or a book, changes Book.FilePath only for
// move_book_path, and never touches a file on disk. DRY RUN unless {"dry_run": false}.
package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/oklog/ulid/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
)

const (
	rbfOpID   = "maintenance.repoint-book-file-rows"
	rbfOpName = "repoint-book-file-rows"

	// rbfMaxRepoints bounds one run. The op is for hand-picked rows.
	rbfMaxRepoints = 500

	// rbfChangeType is the journal ChangeType. OldValue is the whole row as
	// stored before the repoint; NewValue is the new path.
	rbfChangeType = "book_file_repoint"

	rbfStatusPlanned    = "planned"
	rbfStatusRefused    = "refused"
	rbfStatusRepointed  = "repointed"
	rbfStatusFailed     = "failed"
	rbfStatusNotAttempt = "not_attempted"

	rbfGatePass = "pass"
	rbfGateFail = "fail"
	rbfGateSkip = "not_checked"
)

// errRBFRowChanged is returned from the ModifyBookFile callback when the stored
// row is no longer the row the plan approved. It is deliberately not
// database.ErrSkipBookFileWrite, which ModifyBookFile turns into a nil error.
var errRBFRowChanged = errors.New("row changed since it was planned")

// errRBFRowRetired is returned from the ModifyBookFile callback when the stored
// row is a retired version's row. ModifyBookFile does not refuse retired rows
// itself, so the check has to run on the row the write is about to replace: a
// check before the disk re-check would leave the hash-and-stat window (a retire
// can commit in it) between the check and the write.
var errRBFRowRetired = errors.New("row was retired since the plan")

// errRBFNothingWritten marks an error the ModifyBookFile callback returns before
// it has changed any field (the journal row could not be built or stored). The
// store aborts the write on a callback error, so these are provably not applied.
var errRBFNothingWritten = errors.New("nothing was written")

// rbfStat and rbfHash are variables only so a test can change the disk between
// the plan and the apply; production never reassigns them.
var (
	rbfStat = os.Stat
	rbfHash = filehash.BookFileHash
)

// rbfRepoint is one requested repoint.
type rbfRepoint struct {
	RowID             string `json:"row_id"`
	BookID            string `json:"book_id"`
	NewPath           string `json:"new_path"`
	AllowHashMismatch bool   `json:"allow_hash_mismatch,omitempty"`
	// ReplaceWrongFile accepts a row whose file is present, when that file's
	// size differs from the size the row records (see WRONG FILE above).
	ReplaceWrongFile bool `json:"replace_wrong_file,omitempty"`
	// NewFileHash and OldFileHash are filehash.BookFileHash digests that prove
	// the repoint by content instead of by the row's recorded size and hash
	// (see CONTENT PROOF above). OldFileHash is needed when, and only when, a
	// file is present at the row's path.
	NewFileHash string `json:"new_file_hash,omitempty"`
	OldFileHash string `json:"old_file_hash,omitempty"`
	// SameAudioCopy moves a row out of the iTunes tree to a library file proven
	// to hold the same audio (see SAME AUDIO above). It stands alone: it does
	// not combine with the wrong-file and hash options.
	SameAudioCopy bool `json:"same_audio_copy,omitempty"`
	// MoveBookPath also moves the book's own file_path from the row's old path
	// to NewPath.
	MoveBookPath bool `json:"move_book_path,omitempty"`
	// SwapWithRowID and SwapWithBookID name the row of a hidden or trashed entry
	// that holds new_path and takes this row's iTunes file for it (see SWAP).
	SwapWithRowID  string `json:"swap_with_row_id,omitempty"`
	SwapWithBookID string `json:"swap_with_book_id,omitempty"`
}

type rbfParams struct {
	Repoints []rbfRepoint `json:"repoints"`
	rbfUndoParams
	DryRunSnake *bool `json:"dry_run,omitempty"`
	DryRun      *bool `json:"dryRun,omitempty"`
}

func (p rbfParams) dryRun() (bool, error) {
	return opmode.ResolveDryRun(rbfOpID, p.DryRunSnake, p.DryRun)
}

// rbfGates records each gate's outcome for one item, so the preview says which
// gate passed, which failed and which was never reached.
type rbfGates struct {
	RowFound       string `json:"row_found"`
	OldPathMissing string `json:"old_path_missing"`
	NewPathRegular string `json:"new_path_regular_file"`
	NotITunes      string `json:"not_itunes"`
	NoOtherOwner   string `json:"no_other_owner"`
	SizeMatch      string `json:"size_match"`
	HashMatch      string `json:"hash_match"`
}

func newRBFGates() rbfGates {
	return rbfGates{rbfGateSkip, rbfGateSkip, rbfGateSkip, rbfGateSkip, rbfGateSkip, rbfGateSkip, rbfGateSkip}
}

// rbfResult is one repoint's decision and, for a live run, its outcome.
type rbfResult struct {
	RowID     string   `json:"row_id"`
	BookID    string   `json:"book_id"`
	BookTitle string   `json:"book_title,omitempty"`
	OldPath   string   `json:"old_path,omitempty"`
	NewPath   string   `json:"new_path"`
	Track     int      `json:"track,omitempty"`
	RowSize   int64    `json:"row_size_bytes"`
	DiskSize  int64    `json:"disk_size_bytes,omitempty"`
	RowHash   string   `json:"row_hash,omitempty"`
	DiskHash  string   `json:"disk_hash,omitempty"`
	Gates     rbfGates `json:"gates"`
	// HashMismatchAllowed is true when the sizes match, the hashes differ and
	// the item set allow_hash_mismatch.
	HashMismatchAllowed bool `json:"hash_mismatch_allowed,omitempty"`
	// WrongFileReplaced is true when the row's old file is present, its size
	// (OldDiskSize) is not the row's, and the item set replace_wrong_file.
	// The repoint then also clears what was measured from the audio.
	WrongFileReplaced bool  `json:"wrong_file_replaced,omitempty"`
	OldDiskSize       int64 `json:"old_disk_size_bytes,omitempty"`
	// ContentProven is true when the files were matched by the item's hashes,
	// not by the row's size; OldDiskHash is the replaced file's.
	ContentProven bool   `json:"content_proven,omitempty"`
	OldDiskHash   string `json:"old_disk_hash,omitempty"`
	// SameAudio says how same_audio_copy was proven: rbfSameBytes or
	// rbfSameAudioOnly (the tags differ).
	SameAudio string `json:"same_audio,omitempty"`
	// BookPathMove is true when the book's file_path moves (or moves back) with
	// the row.
	BookPathMove bool `json:"book_path_move,omitempty"`
	// SwapRowID is the row that trades files with this one, and SwapBookID its
	// book, whose file_path moves too when SwapBookPathMove is set.
	SwapRowID        string `json:"swap_row_id,omitempty"`
	SwapBookID       string `json:"swap_book_id,omitempty"`
	SwapBookTitle    string `json:"swap_book_title,omitempty"`
	SwapBookPathMove bool   `json:"swap_book_path_move,omitempty"`
	// StubBookIDs are live books whose Book.FilePath is new_path. A book's
	// file_path is not a book_file row, so it does not block the repoint; it
	// is reported so the owner can deal with the stub afterwards.
	StubBookIDs []string `json:"stub_book_ids_at_new_path,omitempty"`
	// OldPathOtherRows are other rows (any book) still on the row's old path.
	// They stay where they are.
	OldPathOtherRows []string `json:"old_path_other_rows,omitempty"`
	// OrphanRows are rows on new_path whose book no longer exists. They do not
	// block the repoint and are left unchanged.
	OrphanRows []string `json:"orphan_rows_at_new_path,omitempty"`
	Status     string   `json:"status"`
	Reason     string   `json:"reason,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// rbfBookState is a book's identity and aggregates as the op saw them.
type rbfBookState struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	FilePath  string `json:"file_path"`
	Duration  int    `json:"duration"`
	FileCount int    `json:"file_count"`
	Missing   int    `json:"missing_rows"`
}

type rbfReport struct {
	DryRun    bool           `json:"dry_run"`
	Planned   int            `json:"planned"`
	Refused   int            `json:"refused"`
	Repointed int            `json:"repointed"`
	Undone    int            `json:"undone,omitempty"`
	Failed    int            `json:"failed"`
	Repoints  []rbfResult    `json:"repoints"`
	Before    []rbfBookState `json:"books_before"`
	After     []rbfBookState `json:"books_after,omitempty"`
}

// rbfStore is the narrow store the op needs. Every method is on
// database.Store, so a Store-embedding decorator satisfies it.
//
// It is the composition of the op's read and write halves: the planner (dry
// run included) only ever reads, and only rbfApplyOne writes. Split along that
// line rather than grown past interfacebloat's cap of 8.
type rbfStore interface {
	rbfReader
	rbfWriter
}

// rbfReader is what planning reads: the row and book under repair, the rows
// already claiming the target path, and the before/after book states.
type rbfReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	LiveBookIDsAtPath(path string) ([]string, error)
}

// rbfWriter is what a live apply writes: the repointed row, the book's
// aggregates recomputed from it, and the undo journal entry.
type rbfWriter interface {
	ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
	RecomputeBookAggregates(bookID string) error
	CreateOperationChange(change *database.OperationChange) error
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

var _ rbfStore = database.Store(nil)

// rbfNewAudioWriter writes a row that leaves another book's file. It is not on
// database.Store (TestStoreFlattenedWidth), so it stays out of rbfWriter: the
// native shell passes its gated writer's, the HEAD shell resolves the store's.
type rbfNewAudioWriter interface {
	ModifyBookFileNewAudio(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

type rbfEnv struct {
	store       rbfStore
	itunesRoots []string
	scan        ScanController
	// allCores is every row's core, retired ones included: the one read the
	// claims pass makes that is not a method of the narrow store. The HEAD shell
	// resolves it as a capability of the store it holds; the native shell hands
	// it the t6g6Store's own method.
	allCores func() ([]database.BookFileCore, error)
	// newAudio writes the rows that replace a wrong file. nil (a preview, or a
	// store without it) refuses those rows at apply.
	newAudio rbfNewAudioWriter
	// journal reads the changes a run recorded, for undo_from_op. nil refuses it.
	journal func(operationID string) ([]*database.OperationChange, error)
}

// rbfJournalReader is the read undo_from_op makes. It is apart from rbfReader,
// which every fake of the planner implements.
type rbfJournalReader interface {
	GetOperationChanges(operationID string) ([]*database.OperationChange, error)
}

// rbfHelp is the def's Description, which the native kind carries as its Help.
const rbfHelp = "Repoints named MISSING book_file rows at a file on disk that no row owns: " +
	"{\"repoints\":[{\"row_id\":..., \"book_id\":..., \"new_path\":...}]}. Keeps the row's id, track, book " +
	"and history. Refuses unless the row's file is missing, new_path is a regular file outside iTunes that " +
	"no row owns, and its size equals the row's (or, for a row with no size, its hash equals the row's). " +
	"A row whose book no longer exists does not own its file; a trashed book's row does. " +
	"\"replace_wrong_file\":true on the item also accepts a row whose file is present but is another file: " +
	"its size must differ from the size the row records. The row's length, fingerprint and transcript are " +
	"then cleared for the backfills to measure again. " +
	"When the row's recorded size is itself wrong or absent, \"new_file_hash\" (and \"old_file_hash\" when a file is " +
	"at the row's path) prove the change by content instead; the row takes the new file's size. " +
	"Only with that proof may a row leave the iTunes tree; its file there stays. " +
	"\"same_audio_copy\":true on the item moves a row out of the iTunes tree to a library file that holds the same audio; " +
	"both files are read in full to prove it, and the row keeps its length, fingerprint and transcript. " +
	"\"move_book_path\":true also moves the book's own file_path when it is the row's old path. " +
	"\"swap_with_row_id\" and \"swap_with_book_id\" on a same_audio_copy item name the row of a hidden or trashed entry that " +
	"holds new_path: the two rows then trade files, and an undo names both. " +
	"A differing hash at an equal size needs \"allow_hash_mismatch\":true on the item. Journals the old row " +
	"first. {\"undo_from_op\":<run id>,\"undo_row_ids\":[...]} puts named rows back as that run found them, if " +
	"they still point where it moved them. Never deletes anything and never touches files. DRY-RUN BY DEFAULT: {\"dry_run\":false} to write."

// rbfClaim is one row holding a path, with the book it says it belongs to.
type rbfClaim struct {
	RowID  string
	BookID string
}

// rbfClaims maps each cleaned new_path in the request to every row holding it,
// from ONE pass over every row's core. Missing rows count: a row flagged missing
// still names the path.
func rbfClaims(allCores func() ([]database.BookFileCore, error), want map[string]bool) (map[string][]rbfClaim, error) {
	// Retired rows count as claims: a retired version still names its path, and
	// a live row repointed onto it would share a path with a file the library is
	// holding. (The row being repointed is refused if retired; see rbfPlanOne.)
	if allCores == nil {
		return nil, fmt.Errorf("%s: no reader for the book_file rows", rbfOpName)
	}
	cores, err := allCores()
	if err != nil {
		return nil, fmt.Errorf("%s: list book_file rows: %w", rbfOpName, err)
	}
	claims := map[string][]rbfClaim{}
	for i := range cores {
		if cores[i].FilePath == "" {
			continue
		}
		if p := filepath.Clean(cores[i].FilePath); want[p] {
			claims[p] = append(claims[p], rbfClaim{RowID: cores[i].ID, BookID: cores[i].BookID})
		}
	}
	return claims, nil
}

// rbfKind is rule R3's kind for the def above.
const rbfKind = tasks.Kind("books." + rbfOpID)

// rbfNativeStore is the rbfStore a native run hands the core: planning reads
// from the store, and every write goes through the run's gated writer.
type rbfNativeStore struct {
	rbfReader
	rbfWriter
}

// rbfPreviewWriter stands in for the writer in a Preview run, which must not
// write: a dry run never reaches the apply phase, so this only fires on a bug.
type rbfPreviewWriter struct{}

func (rbfPreviewWriter) ModifyBookFile(string, string, func(*database.BookFile) error) (*database.BookFile, error) {
	return nil, errors.New(rbfOpName + ": write attempted in a preview run")
}

func (rbfPreviewWriter) ModifyBook(string, func(*database.Book) error) (*database.Book, error) {
	return nil, errors.New(rbfOpName + ": write attempted in a preview run")
}

func (rbfPreviewWriter) RecomputeBookAggregates(string) error {
	return errors.New(rbfOpName + ": write attempted in a preview run")
}

func (rbfPreviewWriter) CreateOperationChange(*database.OperationChange) error {
	return errors.New(rbfOpName + ": write attempted in a preview run")
}

// rbfNativeParams are the native run's params: HEAD's without the dry-run
// switch, which the run's mode decides.
type rbfNativeParams struct {
	Repoints []rbfRepoint `json:"repoints"`
	rbfUndoParams
}

// repointBookFileRowsNative is the native kind. Preview is the dry run HEAD's
// default was; Live applies the planned repoints under the scan stand-down.
func (p *Plugin) repointBookFileRowsNative(deps t6g6Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g6Common(rbfKind, sched)
	c.Title = "Repoint missing book_file rows at a named file"
	c.Help = rbfHelp
	// HEAD declared book_files only. The apply also recomputes the book's
	// aggregates (books) and journals the old row to the undo journal (operations).
	// The shared fileRow of kinds_resources.go: a book_file row write also
	// recomputes the owning book (books, metadata_cache, indexes).
	c.Effects = tasks.Writes(tasks.Res("books", string(bookres.BookFiles)), tasks.Res("books", string(bookres.Books)), tasks.Res("books", string(bookres.Operations)), tasks.Res("books", string(bookres.MetadataCache)), tasks.Res("books", string(bookres.Indexes))).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes))
	// A re-run is safe: a repointed row already points at new_path, so it is
	// refused before any gate.
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books." + rbfOpID)
	return tasks.Task(rbfKind, tasks.TaskSpec[json.RawMessage, rbfReport]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (rbfReport, error) {
			// HEAD decoded strictly (unknown and duplicate keys and trailing data
			// refused before any read), so a mistyped key fails the run instead of
			// being dropped. The mode keys are refused first, by name.
			if err := t6g6RefuseModeKeys(rbfKind, raw); err != nil {
				return rbfReport{}, err
			}
			var in rbfNativeParams
			if err := decodeStrictParams(raw, &in); err != nil {
				return rbfReport{}, fmt.Errorf("%s: decode params: %w", rbfKind, err)
			}
			live := rc.Mode() == tasks.ModeLive
			dry := !live
			params := rbfParams{Repoints: in.Repoints, rbfUndoParams: in.rbfUndoParams, DryRunSnake: &dry}
			if deps.Store == nil {
				return rbfReport{}, fmt.Errorf("database not initialized")
			}
			// Fail closed: without resolvable iTunes roots the op cannot prove a
			// path is outside them.
			if deps.ITunesRoots == nil {
				return rbfReport{}, fmt.Errorf("%s: resolve iTunes roots: not configured", rbfOpName)
			}
			roots, err := deps.ITunesRoots()
			if err != nil {
				return rbfReport{}, fmt.Errorf("%s: resolve iTunes roots: %w", rbfOpName, err)
			}
			var w rbfWriter = rbfPreviewWriter{}
			var newAudio rbfNewAudioWriter
			if live {
				nw, err := t6g6NewWriter(rbfKind, deps, rc)
				if err != nil {
					return rbfReport{}, err
				}
				w, newAudio = nw, nw
			}
			env := rbfEnv{store: rbfNativeStore{deps.Store, w}, itunesRoots: roots, allCores: deps.Store.AllBookFilesCoreIncludingRetired, newAudio: newAudio,
				journal: deps.Store.GetOperationChanges}
			core := t6g6NativeEnv(rc)
			core.StandDown = t6g6NativeStandDown(rc, deps.StandDownKey)
			report, runErr := repointBookFileRowsCore(rc.Context(), env, params, core)
			if report == nil {
				return rbfReport{}, runErr
			}
			return *report, runErr
		},
	})
}

// repointBookFileRowsCore is the body of repointBookFileRows over the env the
// shell hands it: progress, the op id, the logger and the scan stand-down come
// from core, the store (reads and writes) from env.
func repointBookFileRowsCore(ctx context.Context, env rbfEnv, params rbfParams, core t6g6Env) (*rbfReport, error) {
	dryRun, err := params.dryRun()
	if err != nil {
		return nil, err
	}
	if params.undoing() {
		return rbfUndo(ctx, env, params, dryRun, core)
	}
	if len(params.Repoints) == 0 {
		return nil, fmt.Errorf("%s: repoints must not be empty", rbfOpName)
	}
	if len(params.Repoints) > rbfMaxRepoints {
		return nil, fmt.Errorf("%s: %d repoints exceeds the limit of %d", rbfOpName, len(params.Repoints), rbfMaxRepoints)
	}

	// Both the new paths (to find owners) and the old paths (to report other
	// rows left on them) are resolved in the one claim pass.
	want := map[string]bool{}
	for _, rp := range params.Repoints {
		if rp.NewPath != "" {
			want[filepath.Clean(rp.NewPath)] = true
		}
	}
	oldPaths := map[string]string{}
	for _, rp := range params.Repoints {
		if rp.RowID == "" || rp.BookID == "" {
			continue
		}
		row, rErr := env.store.GetBookFileByID(rp.BookID, rp.RowID)
		if rErr != nil {
			return nil, fmt.Errorf("%s: read row %s: %w", rbfOpName, rp.RowID, rErr)
		}
		if row != nil && row.FilePath != "" {
			oldPaths[rp.RowID] = row.FilePath
			want[filepath.Clean(row.FilePath)] = true
		}
	}
	claims, err := rbfClaims(env.allCores, want)
	if err != nil {
		return nil, err
	}

	report := &rbfReport{DryRun: dryRun}
	books := map[string]*database.Book{}
	seenRow := map[string]bool{}
	seenPath := map[string]string{}
	var touched []string
	touchedSet := map[string]bool{}

	for i, rp := range params.Repoints {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		core.Progress(i, len(params.Repoints), "planning row "+rp.RowID)
		r, planErr := rbfPlanOne(env, rp, claims, books, seenRow, seenPath)
		if planErr != nil {
			return report, planErr
		}
		if rp.RowID != "" {
			seenRow[rp.RowID] = true
		}
		if rp.SwapWithRowID != "" {
			seenRow[rp.SwapWithRowID] = true
		}
		if rp.NewPath != "" {
			if _, dup := seenPath[filepath.Clean(rp.NewPath)]; !dup {
				seenPath[filepath.Clean(rp.NewPath)] = rp.RowID
			}
		}
		if r.Status == rbfStatusPlanned {
			report.Planned++
			for _, id := range []string{r.BookID, r.SwapBookID} {
				if id != "" && !touchedSet[id] {
					touchedSet[id] = true
					touched = append(touched, id)
				}
			}
		} else {
			report.Refused++
		}
		report.Repoints = append(report.Repoints, r)
	}
	report.Before = rbfBookStates(env.store, touched)

	if dryRun || report.Planned == 0 {
		return report, nil
	}

	if core.StandDown == nil {
		return report, fmt.Errorf("%s: scan stand-down: none available, refusing to apply without it", rbfOpName)
	}
	hold, sdErr := core.StandDown(ctx, rbfOpName+" apply")
	if sdErr != nil {
		return report, fmt.Errorf("%s: scan stand-down: %w", rbfOpName, sdErr)
	}
	defer hold.Release()

	opID := core.OpID
	if opID == "" {
		core.Logger.Warn(rbfOpName + ": no operation id; journal rows will be uncorrelated")
	}

	// The claim set is re-read for the apply: a row created at a new path
	// between the plan and now must block the repoint.
	applyWant := map[string]bool{}
	for _, r := range report.Repoints {
		if r.Status == rbfStatusPlanned {
			applyWant[filepath.Clean(r.NewPath)] = true
			applyWant[filepath.Clean(r.OldPath)] = true // a swap checks it
		}
	}
	applyClaims, err := rbfClaims(env.allCores, applyWant)
	if err != nil {
		return report, err
	}

	for i := range report.Repoints {
		r := &report.Repoints[i]
		if r.Status != rbfStatusPlanned {
			continue
		}
		core.Progress(i, len(report.Repoints), "repointing row "+r.RowID)
		if ctx.Err() != nil || hold.Lost() {
			r.Status = rbfStatusNotAttempt
			r.Error = "run canceled or scan stand-down lost before this row"
			continue
		}
		release, lockErr := booklock.Hold(ctx, r.BookID, r.SwapBookID)
		if lockErr != nil {
			return report, lockErr
		}
		b, readErr := env.store.GetBookByID(r.BookID)
		if readErr != nil {
			release()
			return report, readErr
		}
		if b == nil {
			release()
			r.Status = rbfStatusNotAttempt
			r.Error = "book disappeared"
			report.Refused++
			continue
		}
		reason := rbfApplyOne(env, r, applyClaims, opID)
		release()
		if reason != "" {
			r.Status = rbfStatusFailed
			r.Error = reason
			report.Failed++
			continue
		}
		r.Status = rbfStatusRepointed
		report.Repointed++
	}

	report.After = rbfBookStates(env.store, touched)
	return report, nil
}

// rbfIsITunes reports whether p is under a configured iTunes root or the frozen
// books/itunes tree (either spelling).
func rbfIsITunes(env rbfEnv, p string) bool {
	return underITunes(p, env.itunesRoots) || pathutil.UnderFrozenITunesTree(p)
}

// rbfPlanOne evaluates every gate for one item. It returns an error only for a
// store read failure; a failed gate is a refused result.
func rbfPlanOne(env rbfEnv, rp rbfRepoint, claims map[string][]rbfClaim, books map[string]*database.Book,
	seenRow map[string]bool, seenPath map[string]string) (rbfResult, error) {
	r := rbfResult{RowID: rp.RowID, BookID: rp.BookID, NewPath: rp.NewPath, Gates: newRBFGates(), Status: rbfStatusRefused}
	refuse := func(reason string) (rbfResult, error) {
		r.Status = rbfStatusRefused
		r.Reason = reason
		return r, nil
	}
	if rp.RowID == "" || rp.BookID == "" || rp.NewPath == "" {
		return refuse("row_id, book_id and new_path are required")
	}
	if !filepath.IsAbs(rp.NewPath) {
		return refuse("new_path must be absolute")
	}
	if seenRow[rp.RowID] || (rp.SwapWithRowID != "" && (seenRow[rp.SwapWithRowID] || rp.SwapWithRowID == rp.RowID)) {
		return refuse("row named more than once in this run")
	}
	if other, dup := seenPath[filepath.Clean(rp.NewPath)]; dup {
		return refuse("new_path is already the target of row " + other + " in this run")
	}

	row, err := env.store.GetBookFileByID(rp.BookID, rp.RowID)
	if err != nil {
		return r, fmt.Errorf("%s: read row %s: %w", rbfOpName, rp.RowID, err)
	}
	if row == nil {
		r.Gates.RowFound = rbfGateFail
		return refuse("row not found under book " + rp.BookID)
	}
	if row.Retired {
		r.Gates.RowFound = rbfGateFail
		return refuse("row is a retired version (version " + row.VersionID + "); restore it instead of repointing it")
	}
	if row.FilePath == "" {
		r.Gates.RowFound = rbfGateFail
		return refuse("row has no file_path")
	}
	r.Gates.RowFound = rbfGatePass
	r.OldPath = row.FilePath
	r.Track = row.TrackNumber
	r.RowSize = row.FileSize
	r.RowHash = row.FileHash

	book, ok := books[rp.BookID]
	if !ok {
		book, err = env.store.GetBookByID(rp.BookID)
		if err != nil {
			return r, fmt.Errorf("%s: read book %s: %w", rbfOpName, rp.BookID, err)
		}
		books[rp.BookID] = book
	}
	if book != nil {
		r.BookTitle = book.Title
		if isSoftDeleted(book) {
			r.Warnings = append(r.Warnings, "the row's book is soft-deleted")
		}
	}
	if filepath.Clean(row.FilePath) == filepath.Clean(rp.NewPath) {
		return refuse("row already points at new_path")
	}

	// Other rows on the old path: reported only.
	for _, c := range claims[filepath.Clean(row.FilePath)] {
		if c.RowID != row.ID {
			r.OldPathOtherRows = append(r.OldPathOtherRows, c.RowID)
		}
	}
	if rp.MoveBookPath {
		if reason := rbfBookPathGate(book, row, rp.NewPath); reason != "" {
			return refuse(reason)
		}
		r.BookPathMove = true
	}
	// Stub books whose Book.FilePath is new_path: reported only, unless this
	// book is to take that path.
	if ids, lErr := env.store.LiveBookIDsAtPath(rp.NewPath); lErr != nil {
		if rp.MoveBookPath {
			return refuse("cannot check whether another book is at new_path: " + lErr.Error())
		}
		r.Warnings = append(r.Warnings, "stub-book check unavailable: "+lErr.Error())
	} else {
		for _, id := range ids {
			if id != rp.BookID && id != rp.SwapWithBookID { // a swap moves that book's path away
				r.StubBookIDs = append(r.StubBookIDs, id)
			}
		}
		if len(r.StubBookIDs) > 0 && rp.MoveBookPath {
			return refuse(fmt.Sprintf("another book has file_path = new_path, so this book's path cannot move there: %v", r.StubBookIDs))
		}
		if len(r.StubBookIDs) > 0 {
			r.Warnings = append(r.Warnings, fmt.Sprintf(
				"%d other book(s) have file_path = new_path (not a book_file row, so not an owner); they are left unchanged",
				len(r.StubBookIDs)))
		}
	}

	if reason := rbfCheckDisk(env, rp, row, &r, claims); reason != "" {
		return refuse(reason)
	}
	r.Status = rbfStatusPlanned
	return r, nil
}

// rbfCheckDisk runs the gates that read the disk and the claim set. It is
// shared by the plan and the apply, so the apply re-checks exactly what the
// plan checked. It fills r's gate outcomes, sizes and disk hash and returns ""
// when every gate passes, else the refusal reason.
func rbfCheckDisk(env rbfEnv, rp rbfRepoint, row *database.BookFile, r *rbfResult, claims map[string][]rbfClaim) string {
	// Old file must be missing. Only "does not exist" counts: a permission or
	// I/O error is not proof the file is gone.
	old, err := rbfStat(row.FilePath)
	switch {
	case rp.SameAudioCopy:
		if reason := rbfSameAudioGate(env, rp, row, old, err, r); reason != "" {
			return reason
		}
	case err == nil && old.IsDir():
		// A folder is not an audio file, so this row has no file at its path. The
		// size gate below still has to prove new_path is the row's file.
		r.Gates.OldPathMissing = rbfGatePass
		r.addWarning("the row's path is a folder, not a file: " + row.FilePath)
	case err == nil:
		r.Gates.OldPathMissing = rbfGateFail
		if !rp.ReplaceWrongFile {
			return "the row's file is present on disk: " + row.FilePath
		}
		if rp.NewFileHash != "" {
			hash, reason := rbfProveOldFile(rp, row, old)
			if reason != "" {
				return reason
			}
			r.OldDiskHash = hash
		} else if reason := rbfNotWrongFile(row, old); reason != "" {
			return reason
		}
		r.WrongFileReplaced = true
		r.OldDiskSize = old.Size()
		if len(r.OldPathOtherRows) == 0 {
			r.addWarning("no other row records the wrong file; it stays on disk without a row: " + row.FilePath)
		}
	case !errors.Is(err, fs.ErrNotExist):
		r.Gates.OldPathMissing = rbfGateFail
		return "cannot prove the row's file is missing: " + err.Error()
	default:
		r.Gates.OldPathMissing = rbfGatePass
	}
	if rp.OldFileHash != "" && r.OldDiskHash == "" {
		return "old_file_hash is only for a file present at the row's path, together with new_file_hash and replace_wrong_file"
	}

	info, err := rbfStat(rp.NewPath)
	if err != nil {
		r.Gates.NewPathRegular = rbfGateFail
		return "new_path cannot be read: " + err.Error()
	}
	if !info.Mode().IsRegular() {
		r.Gates.NewPathRegular = rbfGateFail
		return "new_path is not a regular file"
	}
	r.Gates.NewPathRegular = rbfGatePass
	if li, lErr := os.Lstat(rp.NewPath); lErr == nil && li.Mode()&fs.ModeSymlink != 0 {
		r.addWarning("new_path is a symlink")
	}
	r.DiskSize = info.Size()

	for _, p := range []string{rp.NewPath, row.FilePath} {
		// The row may leave the iTunes tree when its file there is proven to be
		// the wrong one, or new_path to hold the same audio (proven below): only
		// the row moves, that file is not touched.
		if p == row.FilePath && (r.OldDiskHash != "" || rp.SameAudioCopy) {
			continue
		}
		if rbfIsITunes(env, p) {
			r.Gates.NotITunes = rbfGateFail
			return "itunes-path: " + p
		}
	}
	r.Gates.NotITunes = rbfGatePass

	owners, orphans, err := rbfOwners(env, rp.NewPath, row.ID, claims)
	if err != nil {
		r.Gates.NoOtherOwner = rbfGateFail
		return err.Error()
	}
	if rp.swaps() {
		if reason := rbfSwapGate(env, rp, row, owners, claims, r); reason != "" {
			r.Gates.NoOtherOwner = rbfGateFail
			return reason
		}
		owners = nil
	}
	if len(owners) > 0 {
		r.Gates.NoOtherOwner = rbfGateFail
		return fmt.Sprintf("new_path is owned by row(s) %v", owners)
	}
	r.OrphanRows = orphans
	if len(orphans) > 0 {
		r.addWarning(fmt.Sprintf("%d row(s) of a book that no longer exists also record new_path; they are left unchanged", len(orphans)))
	}
	r.Gates.NoOtherOwner = rbfGatePass

	if rp.SameAudioCopy {
		return rbfProveSameAudio(env, row.FilePath, old, rp.NewPath, info, r)
	}
	if rp.NewFileHash != "" {
		return rbfProveNewFile(rp, r)
	}

	sizeKnown := row.FileSize > 0
	if sizeKnown {
		if info.Size() != row.FileSize {
			r.Gates.SizeMatch = rbfGateFail
			return fmt.Sprintf("size differs: row %d bytes, new_path %d bytes", row.FileSize, info.Size())
		}
		r.Gates.SizeMatch = rbfGatePass
	} else if row.FileHash == "" {
		r.Gates.SizeMatch = rbfGateFail
		return "the row has no recorded size and no file_hash; nothing proves new_path is its file"
	}

	hash, err := rbfHash(rp.NewPath)
	if err != nil {
		r.Gates.HashMatch = rbfGateFail
		return "hash new_path: " + err.Error()
	}
	r.DiskHash = hash
	switch {
	case row.FileHash == "":
		// Size matched; there is no hash to compare.
		r.Gates.HashMatch = rbfGateSkip
	case hash == row.FileHash:
		r.Gates.HashMatch = rbfGatePass
		if !sizeKnown {
			r.Gates.SizeMatch = rbfGateSkip
		}
	case !sizeKnown:
		r.Gates.HashMatch = rbfGateFail
		return "the row has no recorded size and new_path's hash differs from the row's"
	case rp.AllowHashMismatch:
		r.Gates.HashMatch = rbfGateFail
		r.HashMismatchAllowed = true
		r.addWarning("hash differs from the row's at an equal size; allowed by allow_hash_mismatch")
	default:
		r.Gates.HashMatch = rbfGateFail
		return "hash differs from the row's at an equal size (a tag edit changes the hash); set allow_hash_mismatch to accept"
	}
	return ""
}

// rbfOwners splits the other rows holding newPath into owners, which block the
// repoint, and orphans, whose book record no longer exists. No book can play or
// show an orphan's file, so it does not hold the path against a book that can. A
// trashed book still exists and still owns its files. A failed read is an error:
// not knowing whether the book exists must not free its file.
func rbfOwners(env rbfEnv, newPath, rowID string, claims map[string][]rbfClaim) (owners, orphans []string, err error) {
	others := slices.Clone(claims[filepath.Clean(newPath)])
	// The single-owner path index as a second opinion.
	f, err := env.store.GetBookFileByPath(newPath)
	if err != nil {
		return nil, nil, fmt.Errorf("path lookup failed: %w", err)
	}
	if f != nil && !slices.ContainsFunc(others, func(c rbfClaim) bool { return c.RowID == f.ID }) {
		others = append(others, rbfClaim{RowID: f.ID, BookID: f.BookID})
	}
	exists := map[string]bool{}
	for _, c := range others {
		if c.RowID == rowID {
			continue
		}
		known, seen := exists[c.BookID]
		if !seen {
			b, bErr := env.store.GetBookByID(c.BookID)
			if bErr != nil {
				return nil, nil, fmt.Errorf("read book %s, which holds new_path: %w", c.BookID, bErr)
			}
			known = b != nil
			exists[c.BookID] = known
		}
		if known {
			owners = append(owners, c.RowID)
		} else {
			orphans = append(orphans, c.RowID)
		}
	}
	sort.Strings(owners)
	sort.Strings(orphans)
	return owners, orphans, nil
}

// rbfNotWrongFile returns why the present file at the row's path cannot be called
// the wrong one, or "" when its size is not the one the row records. Size is the
// measure because it is what new_path is matched on: a present file of that size
// may well be the row's own.
func rbfNotWrongFile(row *database.BookFile, old fs.FileInfo) string {
	switch {
	case !old.Mode().IsRegular():
		return "the row's path is present and is not a regular file: " + row.FilePath
	case row.FileSize <= 0:
		return "the row has no recorded size, so nothing proves the file at its path is the wrong one"
	case old.Size() == row.FileSize:
		return "the file at the row's path has the row's recorded size; it is not proven wrong: " + row.FilePath
	}
	return ""
}

func (r *rbfResult) addWarning(w string) {
	if slices.Contains(r.Warnings, w) {
		return
	}
	r.Warnings = append(r.Warnings, w)
}

// rbfApplyOne re-checks every gate against the disk and the fresh claim set,
// then repoints the row, journaling the stored row first. It returns "" on
// success, else why nothing was written (or, for a failed recompute, that the
// row WAS written but the book's totals may be stale).
func rbfApplyOne(env rbfEnv, r *rbfResult, claims map[string][]rbfClaim, opID string) string {
	row, err := env.store.GetBookFileByID(r.BookID, r.RowID)
	if err != nil {
		return "re-read row: " + err.Error()
	}
	if row == nil {
		return "row vanished since the plan"
	}
	planned := *r
	rp := rbfRepoint{RowID: r.RowID, BookID: r.BookID, NewPath: r.NewPath, AllowHashMismatch: r.HashMismatchAllowed,
		ReplaceWrongFile: r.WrongFileReplaced, SameAudioCopy: r.SameAudio != "", MoveBookPath: r.BookPathMove,
		SwapWithRowID: r.SwapRowID, SwapWithBookID: r.SwapBookID}
	if r.ContentProven {
		rp.NewFileHash, rp.OldFileHash = r.DiskHash, r.OldDiskHash
	}
	r.OldDiskHash = ""
	if reason := rbfCheckDisk(env, rp, row, r, claims); reason != "" {
		return "apply-time re-check: " + reason
	}
	if r.DiskHash != planned.DiskHash || r.DiskSize != planned.DiskSize || row.FilePath != planned.OldPath {
		return "apply-time re-check: new_path or the row changed since the plan"
	}

	modify := env.store.ModifyBookFile
	if r.WrongFileReplaced || r.ContentProven {
		if env.newAudio == nil {
			return "the store cannot clear what was measured from the wrong file; nothing written"
		}
		modify = env.newAudio.ModifyBookFileNewAudio
	}

	var swap *rbfSwapMove
	if r.SwapRowID != "" {
		var reason string
		if swap, reason = rbfMoveHolder(env, r, opID); reason != "" {
			return reason
		}
	}

	newHash, newSize := r.DiskHash, r.DiskSize
	// ModifyBookFile re-runs its callback on a fresh copy of the row each time
	// another writer changes the row under it, so the callback must not mint
	// anything of its own: the journal row is keyed by ONE id for the whole
	// apply, so each run rewrites the same row (the last run's pre-image, the
	// one the write commits against) instead of leaving one row per attempt.
	changeID := ulid.Make().String()
	var journaled *database.OperationChange // the row stored under changeID, nil until one is written
	updated, err := modify(r.BookID, r.RowID, func(f *database.BookFile) error {
		if f.Retired {
			return errRBFRowRetired
		}
		if f.FilePath != planned.OldPath || f.FileSize != planned.RowSize || f.FileHash != planned.RowHash {
			return errRBFRowChanged
		}
		blob, mErr := json.Marshal(f)
		if mErr != nil {
			return fmt.Errorf("%w: serialize row for the undo ledger: %w", errRBFNothingWritten, mErr)
		}
		change := &database.OperationChange{
			ID:          changeID,
			OperationID: opID,
			BookID:      f.BookID,
			ChangeType:  rbfChangeType,
			FieldName:   f.ID,
			OldValue:    string(blob), // the ENTIRE row, so the repoint can be replayed back
			NewValue:    planned.NewPath,
		}
		// Journal first: a failure here returns before any field changes, so
		// ModifyBookFile writes nothing.
		if jErr := database.RecordOperationChange(env.store, change); jErr != nil {
			return fmt.Errorf("%w: journal row: %w", errRBFNothingWritten, jErr)
		}
		journaled = change
		f.FilePath = planned.NewPath
		f.Missing = false
		f.FileHash = newHash
		if f.FileSize == 0 || r.ContentProven || r.SameAudio != "" {
			f.FileSize = newSize
		}
		return nil
	})
	if err != nil || updated == nil {
		// An earlier run of the callback may have journaled the repoint (a lost
		// CAS round, then a refusal or a conflict on the next one). Take the row
		// back, so the undo ledger never claims a repoint that did not happen,
		// only when the write provably did not happen: the row changed since the
		// plan or was retired since it, the store gave up on it (database.ErrBookFileConflict), the
		// callback failed before changing a field, or the row vanished. Any other
		// error keeps its row (JOURNAL FIRST), the rule the repairs writer
		// follows: a commit whose fsync failed (database.ErrBookFileDurabilityUnknown)
		// WAS applied and its journal row is what undoes it, and an error type
		// this code does not know may be a post-commit one too.
		var voidErr error
		if err == nil || rbfProvablyUnwritten(err) {
			voidErr = rbfVoidJournal(env.store, journaled)
			if swap != nil {
				voidErr = errors.Join(voidErr, rbfPutHolderBack(env, r, swap))
			}
		}
		if err != nil {
			if voidErr != nil {
				return err.Error() + "; " + voidErr.Error()
			}
			return err.Error()
		}
		if voidErr != nil {
			return "row vanished before the write; " + voidErr.Error()
		}
		return "row vanished before the write"
	}
	if rErr := env.store.RecomputeBookAggregates(r.BookID); rErr != nil {
		r.addWarning("row repointed; book aggregate recompute failed: " + rErr.Error())
	}
	if swap != nil {
		rbfFinishSwap(env, r, opID)
	}
	if r.BookPathMove {
		if mErr := rbfMoveBookPath(env.store, r.BookID, planned.OldPath, planned.NewPath, opID); mErr != nil {
			return "row repointed, but the book's file_path was not moved: " + mErr.Error()
		}
	}
	return ""
}

// rbfProvablyUnwritten reports whether err means ModifyBookFile wrote nothing.
func rbfProvablyUnwritten(err error) bool {
	return errors.Is(err, errRBFRowChanged) ||
		errors.Is(err, errRBFRowRetired) ||
		errors.Is(err, errRBFNothingWritten) ||
		errors.Is(err, database.ErrBookFileConflict)
}

// rbfVoidJournal takes back the journal row of a repoint that was refused after
// its row was written (database.OperationChange.Voided: nothing happened, so no
// revert, count or preflight sees it). journaled is the row stored under the
// apply's id, nil when no run of the callback wrote one (nothing to take back).
// A void that cannot be written is reported: a live row for a write that never
// happened is worse than a failed op.
func rbfVoidJournal(store rbfWriter, journaled *database.OperationChange) error {
	if journaled == nil {
		return nil
	}
	v := *journaled
	now := time.Now()
	v.RevertedAt, v.Voided = &now, true
	if err := database.RecordOperationChange(store, &v); err != nil {
		return fmt.Errorf("void journal row %s: %w", v.ID, err)
	}
	return nil
}

// rbfBookStates reads each touched book's aggregates. A book that cannot be
// read is left out of the list rather than failing the report.
func rbfBookStates(store rbfStore, ids []string) []rbfBookState {
	out := make([]rbfBookState, 0, len(ids))
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		if err != nil || b == nil {
			continue
		}
		st := rbfBookState{ID: b.ID, Title: b.Title, FilePath: b.FilePath}
		if b.Duration != nil {
			st.Duration = *b.Duration
		}
		if rows, rErr := store.GetBookFiles(id); rErr == nil {
			st.FileCount = len(rows)
			for i := range rows {
				if rows[i].Missing {
					st.Missing++
				}
			}
		}
		out = append(out, st)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
