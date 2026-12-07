// file: internal/plugins/maintenance/repoint_unrecorded_renames_head_test.go
// version: 1.0.0
// guid: 194ee318-853e-415c-a614-3375e0d0c422
// last-edited: 2026-12-07

// Repoints rows whose file a rename MOVED ON DISK but whose new path the
// rename could not write to the database, even after retrying.
//
// The rename pipelines (metafetch writeMovedPath) record each such pair under
// organizer.RenamePathWriteFailurePrefix in the `_system` preference
// keyspace. This op reads the records and, for each one, writes new_path into
// the row when the row still holds old_path -- checked and written as ONE step
// under the row's store lock (ModifyBookFile / ModifyBook) -- and, for that
// row: (b) new_path exists on disk as the right kind of entry, (c) old_path is
// GONE from disk, and (d) no other row of the same kind already holds new_path.
// (c) and (d) close the A->B->A hazard: a row put back at A with its files back
// at A fails (c), and a B someone else now owns fails (d). A multi-file book's
// old_path is its old directory, which the rename leaves behind (sometimes with
// cover art or .nfo/.cue files in it); a directory holding no audio file counts
// as gone for (c). Nothing on disk is deleted. Anything else is skipped and the
// record is KEPT, so nothing is guessed. A record is blanked only after its
// repoint write succeeded, or when the row already holds new_path -- whatever
// (b)-(d) would say, since those guard a write that is then not needed.
//
// It never moves a file, never deletes a row, and refuses any record with a
// path under an iTunes library root. A dry run writes and clears nothing.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

type repointUnrecordedRenamesParams struct {
	// Apply must be explicitly true to write. Default false = report only.
	Apply bool `json:"apply"`
}

func (p *Plugin) repointUnrecordedRenamesDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.repoint-unrecorded-renames",
		Preview:         sdk.PreviewSpec{Params: repointUnrecordedRenamesParams{}},
		Liveness:        sdk.LivenessRunItems,
		ProgressTimeout: 10 * time.Minute,
		Plugin:          "maintenance",
		DisplayName:     "Repoint unrecorded renames",
		Description:     repointUnrecordedRenamesHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.repoint-unrecorded-renames",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runRepointUnrecordedRenames,
	}
}

func (p *Plugin) runRepointUnrecordedRenames(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params repointUnrecordedRenamesParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("repoint-unrecorded-renames: no store")
	}
	env := repointUnrecordedRenamesEnv{
		t6g7Env: t6g7HeadEnv(reporter, params.Apply),
		Store:   repointUnrecordedRenamesHeadStore{store},
		Writer:  store,
	}
	res, runErr := repointUnrecordedRenamesCore(ctx, params.Apply, env)
	if res.Outcomes != nil {
		if err := env.SetResult(res); err != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("could not persist result data: %v", err))
		}
	}
	return runErr
}

// repointUnrecordedRenamesHeadStore is HEAD's reads: the retired-aware list of
// book_file rows resolves through the store's capability (it fails closed).
type repointUnrecordedRenamesHeadStore struct {
	repointHeadReads
}

// repointHeadReads is the calls HEAD's store answers directly.
type repointHeadReads interface {
	GetAllPreferencesForUser(userID string) ([]database.UserPreferenceKV, error)
	LiveBookIDsAtPath(path string) ([]string, error)
	GetBookByID(id string) (*database.Book, error)
	ModifyBookFile(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

// GetBookFileByID reads the row the way HEAD's dry run always did: through the
// row's own compare-and-write with a callback that skips the write, so the row
// is read under its stripe and nothing is written.
func (s repointUnrecordedRenamesHeadStore) GetBookFileByID(bookID, fileID string) (*database.BookFile, error) {
	var got *database.BookFile
	_, err := s.ModifyBookFile(bookID, fileID, func(bf *database.BookFile) error {
		c := *bf
		got = &c
		return database.ErrSkipBookFileWrite
	})
	return got, err
}

func (s repointUnrecordedRenamesHeadStore) GetAllBookFilesCoreIncludingRetired() ([]database.BookFileCore, error) {
	return database.AllBookFilesCoreIncludingRetired(s.repointHeadReads)
}
