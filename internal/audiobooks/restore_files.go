// file: internal/audiobooks/restore_files.go
// guid: 67ca8b96-4340-4af7-824f-7cd1351e3b30

package audiobooks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/linkintegrity"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// Before the database goes back to a restore point, the library's files go
// back to where the point's records say they are. The journal cannot drive
// that: many moves are not journaled (a rename after a metadata apply), and
// every run since the point is undone with the database, not only the one that
// failed. So the plan compares the two databases (PathsChangedSince) and looks
// at the disk.

const (
	// restoreTempSuffix names a file on its way to a path another file still
	// has to leave. A later attempt finds it and finishes the move.
	restoreTempSuffix = ".restore-tmp"
	// restoreAsideSuffix names a later copy that stood at a path a file has to
	// go back to. Its original is untouched, and nothing is ever deleted.
	restoreAsideSuffix = ".before-restore"
	// restoreFileWorkers bounds the stats and renames in flight.
	restoreFileWorkers = 8
)

// FileMove is one rename of a restore.
type FileMove struct{ From, To string }

// RestorePlan is what putting the files back takes.
type RestorePlan struct {
	Moves []FileMove
	// CopiesLeft counts later copies of files that are still at their old
	// path too: they stay on disk, unknown to the restored database.
	CopiesLeft int
	// Missing are records whose file is at neither path.
	Missing []database.ChangedPath
}

// PlanRestoreFiles works out which files to move so that every changed record
// finds its file at its old path.
func PlanRestoreFiles(ctx context.Context, changes []database.ChangedPath) (RestorePlan, error) {
	type disk struct {
		old, now fs.FileInfo // nil when nothing is there
		temp     bool
	}
	seen := make([]disk, len(changes))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(restoreFileWorkers)
	for i, c := range changes {
		g.Go(func() (err error) {
			if err := gctx.Err(); err != nil {
				return err
			}
			var temp fs.FileInfo
			if temp, err = lstatIfThere(c.Old + restoreTempSuffix); err != nil {
				return err
			}
			seen[i].temp = temp != nil
			if seen[i].old, err = lstatIfThere(c.Old); err != nil {
				return err
			}
			if c.New != "" && !c.NewHeld {
				seen[i].now, err = lstatIfThere(c.New)
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return RestorePlan{}, err
	}

	// claimed are the paths a changed record's file is at now: a file at one
	// of them belongs to that record, not to the one whose old path it is.
	claimed := map[string]bool{}
	for i, c := range changes {
		if seen[i].now != nil {
			claimed[c.New] = true
		}
	}
	var plan RestorePlan
	from, to := map[string]bool{}, map[string]bool{}
	move := func(src, dst string) bool {
		if from[src] || to[dst] {
			return false
		}
		from[src], to[dst] = true, true
		plan.Moves = append(plan.Moves, FileMove{src, dst})
		return true
	}
	var copies []string
	for i, c := range changes {
		d := seen[i]
		taken := d.old != nil && claimed[c.Old]
		switch {
		case d.temp:
			move(c.Old+restoreTempSuffix, c.Old)
		case d.now == nil && d.old != nil && !taken:
			// Already where it belongs.
		case d.now == nil:
			if !c.OldMissing {
				plan.Missing = append(plan.Missing, c)
			}
		case d.old == nil, taken && !backAlready(c, d.old, d.now):
			if to[c.Old] {
				break // another record of the same file moves it
			}
			if !move(c.New, c.Old) {
				plan.Missing = append(plan.Missing, c) // one file, two old paths
			}
		case !taken && !os.SameFile(d.old, d.now):
			copies = append(copies, c.New)
		}
	}
	for _, path := range copies {
		if to[path] && !from[path] {
			move(path, path+restoreAsideSuffix)
		}
		plan.CopiesLeft++
	}
	return plan, nil
}

// backAlready tells a swap an interrupted attempt already finished from one
// still to do: both paths hold a file either way, so the sizes decide.
func backAlready(c database.ChangedPath, old, now fs.FileInfo) bool {
	return c.OldSize > 0 && old.Size() == c.OldSize && now.Size() != c.OldSize
}

func lstatIfThere(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

// Run makes the plan's moves, all or none: a failed move takes back the ones
// before it. No file is ever overwritten. The returned undo puts every file
// where it was before Run.
func (p RestorePlan) Run(ctx context.Context) (undo func() error, err error) {
	leaving := map[string]bool{}
	for _, m := range p.Moves {
		leaving[m.From] = true
	}
	// A file whose place another one still has to leave waits beside it.
	var first, second []FileMove
	for _, m := range p.Moves {
		if !leaving[m.To] {
			first = append(first, m)
			continue
		}
		temp := m.To + restoreTempSuffix
		if m.From != temp {
			first = append(first, FileMove{m.From, temp})
		}
		second = append(second, FileMove{temp, m.To})
	}
	var done []FileMove
	undo = func() error {
		var errs []error
		for _, m := range slices.Backward(done) {
			if err := moveMakingDir(m.To, m.From); err != nil {
				errs = append(errs, err)
			}
		}
		done = nil
		return errors.Join(errs...)
	}
	for _, phase := range [][]FileMove{first, second} {
		moved, err := runMoves(ctx, phase)
		done = append(done, moved...)
		if err != nil {
			return nil, errors.Join(err, undo())
		}
	}
	done = append(done, bringSidecars(p.Moves)...)
	return undo, nil
}

func runMoves(ctx context.Context, moves []FileMove) (done []FileMove, err error) {
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(restoreFileWorkers)
	for _, m := range moves {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			if err := moveMakingDir(m.From, m.To); err != nil {
				return fmt.Errorf("put %s back: %w", m.To, err)
			}
			mu.Lock()
			done = append(done, m)
			mu.Unlock()
			return nil
		})
	}
	return done, g.Wait()
}

func moveMakingDir(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	return organizer.MoveExclusive(from, to)
}

// bringSidecars moves covers and other companions out of the folders the audio
// has left, when all of a folder's audio went to one place, and removes the
// folders that are then empty. It is a courtesy: what cannot move stays.
func bringSidecars(moves []FileMove) (done []FileMove) {
	target := map[string]string{}
	for _, m := range moves {
		src, dst := filepath.Dir(m.From), filepath.Dir(m.To)
		if src == dst {
			continue
		}
		if had, ok := target[src]; ok && had != dst {
			dst = ""
		}
		target[src] = dst
	}
	for src, dst := range target {
		entries, err := os.ReadDir(src)
		if err != nil {
			continue
		}
		stays := slices.ContainsFunc(entries, func(e fs.DirEntry) bool {
			return e.IsDir() || linkintegrity.IsAudioFile(e.Name())
		})
		if dst != "" && !stays {
			for _, e := range entries {
				m := FileMove{filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())}
				if organizer.MoveExclusive(m.From, m.To) == nil {
					done = append(done, m)
				}
			}
		}
		// Remove refuses a folder with anything in it, so this ends at the
		// first one still in use.
		for dir := src; os.Remove(dir) == nil; {
			dir = filepath.Dir(dir)
		}
	}
	return done
}

// RestoreTagFailure is a tag a restore could not put back.
type RestoreTagFailure struct {
	BookID string `json:"book_id"`
	Field  string `json:"field"`
	Error  string `json:"error"`
}

// RestoreFileTags puts back the file tags the given journal rows overwrote,
// newest first within a book, comparing before each write as a revert does.
// Rows of other kinds and rows already reverted are ignored. It reads the live
// records, so it runs before the files move.
func (rs *RevertService) RestoreFileTags(ctx context.Context, rows []*database.OperationChange) (restored int, failed []RestoreTagFailure, err error) {
	books := map[string][]*database.OperationChange{}
	for _, row := range rows {
		if row.ChangeType == undo.ChangeTypeTagWrite && row.RevertedAt == nil {
			books[row.BookID] = append(books[row.BookID], row)
		}
	}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(restoreFileWorkers)
	// One worker per book: a file's rows are never written side by side.
	for _, rows := range books {
		g.Go(func() error {
			slices.SortFunc(rows, func(a, b *database.OperationChange) int {
				return cmp.Compare(undo.CreatedKey(b), undo.CreatedKey(a))
			})
			for _, row := range rows {
				if err := gctx.Err(); err != nil {
					return err
				}
				err := rs.revertTagWrite(row)
				mu.Lock()
				if err != nil {
					failed = append(failed, RestoreTagFailure{row.BookID, row.FieldName, err.Error()})
				} else {
					restored++
				}
				mu.Unlock()
			}
			return nil
		})
	}
	return restored, failed, g.Wait()
}
