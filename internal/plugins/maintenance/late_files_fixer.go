// file: internal/plugins/maintenance/late_files_fixer.go
// guid: affa9312-799b-458a-bfef-54a3cd42f9e8

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

const lateFilesFixerID = "maintenance.late-files"

// Classes and skip kinds of a late-files row.
const (
	// lfClassAfter: the missing files play after the copy's own.
	lfClassAfter = "missing_at_the_end"
	// lfClassBefore: one plays before them, so the copy's files may be renamed
	// and listening positions move.
	lfClassBefore = "missing_in_front"

	lfSkipHeld     = "cannot_be_added"
	lfSkipComplete = "copy_is_complete"
)

// lateFilesFixer completes library copies that lack files their hidden
// original has.
//
// WHY THESE BOOKS EXIST. Organizing an import makes a copy in the library and
// hides the original. When more of the book arrives later, the scan adds the
// files to the original. The organize step after a scan takes them into the
// copy, but only within 72 hours, and until 2026-12-28 not when the late files
// play first ("CD 1" after "CD 2"). A copy left partial by either is only
// completed here, because files can also have been left out on purpose.
//
// WHICH BOOKS. Hidden originals with more files than an organized member of
// their version group, whose copy is still exactly what organize made from the
// files the book had then. organizer.PlanLateFiles decides that, the same code
// the organize step runs; a book it refuses is listed held with its reason.
// Of several library copies the primary one is completed. A book with a second
// copy that already has as many files as the original is not listed. An original
// can also have several records of one recording, so the audio of all files is
// compared, and a book whose "missing" file is audio the copy has is held.
//
// WHAT IT WRITES. It copies the missing files into the copy's folder with their
// records. Files that play first get their places by renaming and renumbering
// the copy's own files; positions, bookmarks and chapters move along. The
// original is not touched and nothing is removed. A failure puts every file and
// record back. There is no undo entry: the renames are in the copy's path
// history, and the original still has every file.
//
// CONCURRENCY. The plan is a bounded pool; each worker reads one original and
// writes only its own row slot.
type lateFilesFixer struct{ p *Plugin }

func newLateFilesFixer(p *Plugin) *lateFilesFixer { return &lateFilesFixer{p: p} }

var _ repairs.Fixer = (*lateFilesFixer)(nil)

func (f *lateFilesFixer) ID() string    { return lateFilesFixerID }
func (f *lateFilesFixer) Title() string { return "Fix library copies missing late files" }
func (f *lateFilesFixer) Description() string {
	return "Library copies that lack chapters or discs their hidden original has, because those files arrived after the " +
		"book was copied into the library. Apply copies the missing files in. When they belong in front, the copy's own " +
		"files are renamed and renumbered to make room, and listening positions, bookmarks and chapters move along. " +
		"The original stays as it is. A copy that was changed since it was made is listed held and is not written. " +
		"Check that the missing files were not left out on purpose."
}

// Meta implements repairs.Fixer.
func (f *lateFilesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupFiles,
		Rank:    4,
		Summary: "Completes library copies that miss chapters or discs which arrived later.",
	}
}

// Writes implements repairs.Fixer: everything AddLateFiles writes beside the
// copy itself. Positions and bookmarks are user state; the sync id is only read.
func (f *lateFilesFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Files, bookres.UserState}
}

func (f *lateFilesFixer) store(ctx context.Context) (OpsStore, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil || f.p.deps == nil {
		return nil, fmt.Errorf("%s: database not initialized", lateFilesFixerID)
	}
	return st.OpsStore(), nil
}

// Plan implements repairs.Fixer. It writes nothing.
func (f *lateFilesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	store, err := f.store(ctx)
	if err != nil {
		return nil, err
	}
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	files, err := store.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("list book files: %w", err)
	}
	candidates := lfCandidates(books, files)
	rows := make([]*repairs.Row, len(candidates))
	var done atomic.Int64
	if err := taskkit.RunItems(ctx, rep, indexesOf(len(candidates)), func(ctx context.Context, i int) error {
		defer done.Add(1)
		if row := f.row(ctx, candidates[i].ID, candidates[i].Title); row.Skipped != lfSkipComplete {
			rows[i] = &row
		}
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: min(runtime.NumCPU(), 8),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Library copies %d/%d", done.Load(), total) },
	}); err != nil {
		return nil, err
	}
	var out []repairs.Row
	held := 0
	for _, r := range rows {
		if r != nil {
			out = append(out, *r)
			if r.Skipped != "" {
				held++
			}
		}
	}
	_ = rep.Log(slog.LevelInfo, fmt.Sprintf("%s: %d original(s) have more files than a library copy; %d copies can be completed, %d are held, %d books have a complete copy",
		lateFilesFixerID, len(candidates), len(out)-held, held, len(candidates)-len(out)))
	return out, nil
}

// lfCandidates are the hidden originals with more files than an organized book
// of their version group.
func lfCandidates(books []database.BookCore, files []database.BookFileCore) []database.BookCore {
	count := make(map[string]int, len(books))
	for i := range files {
		if !files[i].Missing {
			count[files[i].BookID]++
		}
	}
	fewest := map[string]int{}
	for i := range books {
		b := &books[i]
		if g := mcDeref(b.VersionGroupID); g != "" && !b.IsSoftDeleted() && mcDeref(b.LibraryState) == "organized" {
			if n, seen := fewest[g]; !seen || count[b.ID] < n {
				fewest[g] = count[b.ID]
			}
		}
	}
	var out []database.BookCore
	for i := range books {
		b := &books[i]
		n, hasCopy := fewest[mcDeref(b.VersionGroupID)]
		if hasCopy && !b.IsSoftDeleted() && mcDeref(b.LibraryState) == "organized_source" && count[b.ID] > n {
			out = append(out, *b)
		}
	}
	return out
}

// Replan implements repairs.Fixer.
func (f *lateFilesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	if _, err := f.store(ctx); err != nil {
		return repairs.Row{}, err
	}
	return f.row(ctx, planned.RowID, planned.Title), nil
}

// row decides one hidden original.
func (f *lateFilesFixer) row(ctx context.Context, sourceID, title string) repairs.Row {
	r := repairs.Row{RowID: sourceID, BookIDs: []string{sourceID}, Title: title, Class: lfClassAfter, Risk: repairs.RiskReview}
	p, err := f.p.deps.PlanLateFiles(ctx, sourceID)
	switch {
	case err != nil:
		return smHeld(r, lfSkipHeld, err.Error())
	case p == nil:
		return smHeld(r, lfSkipComplete, "the library copy lacks none of the original's files")
	}
	r.BookIDs = append(r.BookIDs, p.CopyID)
	r.Current = map[string]string{"files": strconv.Itoa(len(p.Copy)), "library_copy": p.CopyID}
	r.Proposed = map[string]string{"files": strconv.Itoa(len(p.Copy) + len(p.Added)), "added": lfNames(p.Added)}
	r.Reason = fmt.Sprintf("the library copy lacks %d file(s) with %d minutes of audio that arrived after it was made", len(p.Added), p.Seconds/60)
	if p.InFront {
		r.Class = lfClassBefore
		r.Evidence = append(r.Evidence, "missing files play before files the copy has, so listening positions, bookmarks and chapters move along")
	}
	if len(p.Renamed) > 0 {
		r.Proposed["renamed"] = strconv.Itoa(len(p.Renamed))
		r.Evidence = append(r.Evidence, fmt.Sprintf("%d of the copy's files get a later name, the first %s", len(p.Renamed),
			filepath.Base(p.Renamed[0][0])+" as "+filepath.Base(p.Renamed[0][1])))
	}
	r.Fingerprint = lfFingerprint(p)
	return r
}

// lfNames lists at most ten file names.
func lfNames(paths []string) string {
	const most = 10
	names := make([]string, 0, most)
	for _, p := range paths[:min(len(paths), most)] {
		names = append(names, filepath.Base(p))
	}
	out := strings.Join(names, ", ")
	if more := len(paths) - most; more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}

func lfFingerprint(p *organizer.LateFiles) string {
	h := sha256.Sum256(fmt.Appendf(nil, "%s|%q|%q|%q|%v|%d", p.CopyID, p.Copy, p.Added, p.Renamed, p.InFront, p.Seconds))
	return hex.EncodeToString(h[:])
}

// Apply implements repairs.Fixer. The run holds the original and the copy.
func (f *lateFilesFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	if fresh.Skipped != "" || len(fresh.BookIDs) != 2 {
		return fmt.Errorf("%s: row %s is held and is never written", lateFilesFixerID, fresh.RowID)
	}
	if err := repairs.CheckBooks(w, fresh.BookIDs...); err != nil {
		return err
	}
	n, err := f.p.deps.AddLateFiles(ctx, fresh.RowID)
	if err == nil && n == 0 {
		return repairs.ErrChangedSincePlan
	}
	return err
}
