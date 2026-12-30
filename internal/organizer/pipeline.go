// file: internal/organizer/pipeline.go
// guid: b2c3d4e5-f6a7-8901-bcde-f01234567890

package organizer

import (
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

var pipelineLog = logger.New("organizer.pipeline")

// ErrDuplicateRenameTarget reports a rename plan in which two files of one book
// would land on the same target path. planTargetPaths returns it when no
// numbering can tell the files apart, and RenameFiles refuses such a plan
// before anything moves: publishing the first file and then failing link(2) on
// the second (what happened in production on 2026-09-13) leaves the book half
// renamed.
var ErrDuplicateRenameTarget = errors.New("two files of one book plan the same target path")

// TmpRenameSuffix is appended to the target path to form the intermediate temp
// path used by RenameFiles' two-phase rename: `<target>.tmp-rename-<nonce>`
// (see renameTempPath; runs before 2026-09-02 used the bare suffix, and
// strandedRenameTemps still recognises that shape). Exported so
// internal/metafetch shares the one constant: a file stranded at a temp path is
// only recoverable by a process that recognizes the suffix, so two copies of
// it would mean two definitions of "recoverable".
const TmpRenameSuffix = ".tmp-rename"

// FileRenameEntry represents a planned file rename operation.
type FileRenameEntry struct {
	SegmentID  string `json:"segment_id"`
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
	// ExpectedSize is the byte length the book_file row records for this
	// file (0 when the row has none). It is reported when a stranded temp is
	// refused; it does not decide the resume, because a tag write refreshes
	// the row's hash columns and leaves file_size as it was.
	ExpectedSize int64 `json:"expected_size,omitempty"`
	// SourceHash is the identity digest the book_file row records for this
	// file (empty when the row has none). RenameFiles resumes a file stranded
	// at a temp path by an interrupted run only when the temp hashes to this
	// value: a stranded temp is bytes of unproven identity at a name derived
	// from the target, and the target is shared by every book that formats to
	// the same path. It is also the stored-hash rung of the
	// pre-flight collision resolver's identity ladder (collision.go): comparing
	// two stored hashes decides "same bytes?" with two index reads and no file
	// I/O, which is what keeps multi-GB .m4b hashing off the common path. It is
	// a filehash.BookFileHash value — the one algorithm that fills
	// book_files.file_hash — so it is comparable with a live digest.
	SourceHash string `json:"source_hash,omitempty"`
}

// FilePipelineResult holds the results of a file pipeline operation.
type FilePipelineResult struct {
	Entries []FileRenameEntry `json:"entries"`
	Renamed int               `json:"renamed"`
	Errors  []string          `json:"errors,omitempty"`
}

// ComputeTargetPaths computes the target file paths for all files of a book
// through BuildRelPath — the SAME composer Organizer.generateTargetPath uses.
//
// It used to run its own builder (FormatPath, driven by path_format) while
// organize ran another (driven by folder_naming_pattern + file_naming_pattern).
// Under the production config of 2026-08-15 they disagreed by two whole
// directory levels, and since ReOrganizeInPlace is a true os.Rename, each one
// dragged a book back toward its own answer indefinitely. Both now expand the
// same two patterns; a book that is already organized produces zero entries
// instead of a rename back and forth.
//
// It returns an error rather than a best-effort path when a pattern is broken:
// a bad pattern must stop the rename, not quietly relocate the whole library to
// a path built from a half-substituted template.
func ComputeTargetPaths(rootDir, folderPattern, filePattern string, files []database.BookFile, vars PathVars, opts BuildOpts) ([]FileRenameEntry, error) {
	planned, err := planTargetPaths(rootDir, folderPattern, filePattern, files, vars, opts)
	if err != nil {
		return nil, err
	}
	var entries []FileRenameEntry
	for _, e := range planned {
		if e.TargetPath != e.SourcePath {
			entries = append(entries, e)
		}
	}
	return entries, nil
}

// planTargetPaths is the shared core: it returns the target path for EVERY
// non-missing file, including files already sitting at their target.
//
// ComputeTargetPaths drops those (a rename plan must not list no-op renames),
// but OrganizeBookDirectory must not: its pathMap is the authority for what each
// book_file row's file_path gets set to, and a file that is already in the right
// place still needs a map entry saying so. Before 2026-08-15 the two computed
// filenames independently -- OrganizeBookDirectory kept filepath.Base(src) and
// never applied the file naming pattern at all -- so a directory book was folder
// aware but not file aware.
func planTargetPaths(rootDir, folderPattern, filePattern string, files []database.BookFile, vars PathVars, opts BuildOpts) ([]FileRenameEntry, error) {
	if rootDir == "" || len(files) == 0 {
		return nil, nil
	}

	// Normalize the row set HERE rather than trusting callers to agree on it.
	//
	// The plan is a pure function of (root, patterns, rows, vars), so the three
	// paths agree only if they pass the same rows -- and they did not:
	// OrganizeDirectoryBook pre-filtered empty-FilePath rows while
	// CreateOrganizedVersion and the metafetch apply paths passed GetBookFiles
	// straight through. One empty-path row is enough to break it: it changes
	// totalTracks, and since "" sorts first it shifts every position-derived
	// track number by one. Organize would copy to "... - 07.mp3" while the row
	// writer planned "... - 08.mp3", found nothing there, and fell back to the
	// un-organized source -- which still exists, because every organize strategy
	// is reflink/hardlink/copy/symlink and never a move. The organized book's
	// rows would then point at the original book's files.
	//
	// A row with no path is not a file, so it is dropped outright. Rows flagged
	// Missing are NOT dropped: see the totalTracks note below.
	sorted := make([]database.BookFile, 0, len(files))
	seenPath := make(map[string]struct{}, len(files))
	dupes := 0
	for _, f := range files {
		if f.FilePath == "" {
			continue
		}
		// Collapse duplicate book_file rows for ONE path. Planning both gives
		// two entries with the same SourcePath: the first rename moves the
		// file and the second fails ENOENT. It also inflates totalTracks,
		// which renumbered a 21-file book as 42 tracks in production on
		// 2026-08-21. This runs BEFORE the sort.Slice below, so "first wins"
		// means first in the caller's order, not first by track number --
		// the sort is not stable with respect to equal (TrackNumber,
		// FilePath) pairs, so deduping after it would make the survivor
		// non-deterministic.
		key := filepath.Clean(strings.TrimSpace(f.FilePath))
		if _, ok := seenPath[key]; ok {
			dupes++
			continue
		}
		seenPath[key] = struct{}{}
		sorted = append(sorted, f)
	}
	if dupes > 0 {
		slog.Warn("duplicate book_file paths collapsed while planning target paths",
			"title", vars.Title, "rows", len(files), "distinct", len(sorted), "collapsed", dupes)
	}
	if len(sorted) == 0 {
		return nil, nil
	}
	byPath := database.FileNamesDecidePlayOrder(sorted)
	sort.Slice(sorted, func(i, j int) bool {
		if byPath {
			return util.NaturalLess(sorted[i].FilePath, sorted[j].FilePath)
		}
		ti := sorted[i].TrackNumber
		tj := sorted[j].TrackNumber
		if ti != 0 && tj != 0 {
			if ti != tj {
				return ti < tj
			}
		} else if ti != 0 {
			return true
		} else if tj != 0 {
			return false
		}
		return util.NaturalLess(sorted[i].FilePath, sorted[j].FilePath)
	})

	// totalTracks counts every row, INCLUDING rows flagged Missing, which are
	// then skipped in the loop. That is deliberate: a 12-file book with 11 files
	// missing off disk is still a 12-track book, so its one surviving file is
	// named "<title> - 07" and keeps the track number it will still have after
	// the others are restored. Counting only the survivors would renumber the
	// whole book every time a file went missing or came back.
	totalTracks := len(sorted)

	// First, the plan every book has always had: each row named by its own
	// TrackNumber, or its position when it has none (legacyTrackNumbers). A
	// book whose planned targets are distinct under that numbering keeps it
	// EXACTLY -- the decision is made on the targets, after the extension and
	// with Missing rows skipped, never on the raw numbers. Two rows on track 1
	// as "01.mp3" and "01.m4a" differ by extension, and a Missing row plans
	// no target at all, so neither is a reason to rename a healthy book.
	entries, err := planWithSuffixRetry(rootDir, folderPattern, filePattern, sorted, legacyTrackNumbers(sorted), totalTracks, vars, opts)
	if err == nil {
		return entries, nil
	}
	if !errors.Is(err, errPlanCollided) {
		return nil, err
	}

	// Two present files still share a target with the suffix on: the numbers
	// themselves repeat. Until 2026-09-13 this plan went to RenameFiles, which
	// published the first file and failed link(2) on the second ("<title> -
	// 01 - 01"). Renumber the book in listening order if that order can be
	// read off the files; otherwise refuse, with nothing moved.
	ordered, nums, rerr := renumberInListeningOrder(sorted)
	if rerr != nil {
		return nil, fmt.Errorf("plan target paths for %q (%d files): %v: %w",
			vars.Title, totalTracks, rerr, ErrDuplicateRenameTarget)
	}
	pipelineLog.Warn("book files repeat track numbers; numbering them in folder, disc and track order so no two share a target: title=%q files=%d",
		logger.SanitizeLogValue(vars.Title), len(ordered))
	entries, err = planWithSuffixRetry(rootDir, folderPattern, filePattern, ordered, nums, totalTracks, vars, opts)
	if errors.Is(err, errPlanCollided) {
		// The numbers are now 1..N, so the patterns expand two different
		// numbers to one name (truncation, say).
		return nil, fmt.Errorf("plan target paths for %q (%d files, file pattern %q): %w",
			vars.Title, totalTracks, filePattern, ErrDuplicateRenameTarget)
	}
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// errPlanCollided is planWithSuffixRetry's "two present files share a target
// even with the track suffix". Internal: planTargetPaths turns it into a
// renumbering or ErrDuplicateRenameTarget.
var errPlanCollided = errors.New("planned targets collide")

// planWithSuffixRetry plans the book with the given numbering, retrying with
// the track suffix forced on when the pattern alone collides.
func planWithSuffixRetry(rootDir, folderPattern, filePattern string, sorted []database.BookFile, trackNums []int, totalTracks int, vars PathVars, opts BuildOpts) ([]FileRenameEntry, error) {
	entries, collided, err := planPass(rootDir, folderPattern, filePattern, sorted, trackNums, totalTracks, vars, opts, false)
	if err != nil {
		return nil, err
	}

	// A file naming pattern with no {track} placeholder gives every file of a
	// multi-file book the SAME target. That was harmless while the destination
	// filename was filepath.Base(src) and this function only planned renames;
	// now that organize copies to these paths, it would collapse a 40-part book
	// into one file. The production pattern on 2026-08-15 was
	// "{title} - {author} - read by {narrator}" — no track placeholder at all —
	// so this is the live configuration, not a hypothetical.
	//
	// Disambiguate rather than refuse: a numbered suffix keeps the book intact
	// and is what the pattern was missing. The suffix goes on EVERY file of the
	// book, not just the colliding ones, so the numbering is uniform.
	if collided {
		slog.Warn("file naming pattern does not distinguish the files of a multi-file book — appending a track suffix so they do not overwrite each other",
			"file_naming_pattern", filePattern,
			"title", vars.Title,
			"files", totalTracks)
		entries, collided, err = planPass(rootDir, folderPattern, filePattern, sorted, trackNums, totalTracks, vars, opts, true)
		if err != nil {
			return nil, err
		}
		// Until 2026-09-13 this second pass's collision result was discarded
		// and the duplicate plan went on to RenameFiles. Report it instead.
		if collided {
			return nil, errPlanCollided
		}
	}

	return entries, nil
}

// legacyTrackNumbers is the numbering every book was named by before
// 2026-09-13: a row's own TrackNumber, or its 1-based position in the sorted
// rows when it has none. planTargetPaths keeps it whenever it plans distinct
// targets, so no healthy book is renamed by the duplicate-target fix.
func legacyTrackNumbers(sorted []database.BookFile) []int {
	nums := make([]int, len(sorted))
	for i, f := range sorted {
		nums[i] = i + 1
		if f.TrackNumber != 0 {
			nums[i] = f.TrackNumber
		}
	}
	return nums
}

// renumberInListeningOrder orders a book whose track numbers repeat and names
// its rows 1..N in that order, or reports that no order can be read off the
// files.
//
// The repeat is almost always a multi-disc rip whose tracks restart on every
// disc. DiscNumber cannot be relied on to separate the discs: only the
// importer writes it, so for most rows it is 0 and "sort by disc" silently
// becomes "sort by track", interleaving the discs (CD1/01, CD2/01, CD1/02...).
// The folder is what separates them on disk, so the order is:
//
//  1. directory, in natural order ("CD2" before "CD10");
//  2. disc, but only within a directory where EVERY row carries a disc
//     number -- a flat folder of disc-tagged files. A directory mixing disc 0
//     and disc N has no trustworthy disc order, and a disc-0 row must not be
//     sorted ahead of its neighbours just because 0 < 1;
//  3. within a group (directory, disc) whose track numbers are distinct:
//     numbered rows before unnumbered ones, in track order (the caller's
//     rule), then unnumbered rows by file name;
//  4. within a group whose track numbers REPEAT (every file tagged track 1,
//     say), the tags cannot order it, so the whole group is ordered by file
//     name in natural order ("Book 2" before "Book 10"). That is how the
//     files read in a file manager, and it is how such books were ripped.
//
// Only names that do not really differ are refused: two files ordered by name
// whose stems are equal to a reader ("01.mp3" beside "01.m4a", "Part 1" beside
// "part 01"). Nothing on disk says which comes first, so the book is refused
// rather than numbered by a guess, and the caller reports
// ErrDuplicateRenameTarget.
//
// Missing rows are left out of the ordering and keep their OWN track number:
// present rows are numbered 1, 2, ... skipping every number a Missing row
// holds. A repointed file then comes back to the number it was planned under
// and the survivors do not shift. A Missing row with no track number reserves
// nothing. Missing rows plan no target, so they never make a book ambiguous.
func renumberInListeningOrder(sorted []database.BookFile) ([]database.BookFile, []int, error) {
	var present, missing []database.BookFile
	reserved := make(map[int]bool)
	for _, f := range sorted {
		if f.Missing {
			missing = append(missing, f)
			if f.TrackNumber > 0 {
				reserved[f.TrackNumber] = true
			}
			continue
		}
		present = append(present, f)
	}

	discTrusted := make(map[string]bool)
	for _, f := range present {
		dir := filepath.Dir(f.FilePath)
		trusted, seen := discTrusted[dir]
		if !seen {
			trusted = true
		}
		discTrusted[dir] = trusted && f.DiscNumber != 0
	}
	type group struct {
		dir  string
		disc int
	}
	groupOf := func(f database.BookFile) group {
		g := group{dir: filepath.Dir(f.FilePath)}
		if discTrusted[g.dir] {
			g.disc = f.DiscNumber
		}
		return g
	}
	stem := func(f database.BookFile) string {
		base := filepath.Base(f.FilePath)
		return strings.TrimSuffix(base, filepath.Ext(base))
	}

	// Groups whose tags repeat a track number are ordered by file name.
	tracks := make(map[group]map[int]bool)
	byName := make(map[group]bool)
	for _, f := range present {
		if f.TrackNumber == 0 {
			continue
		}
		g := groupOf(f)
		if tracks[g] == nil {
			tracks[g] = make(map[int]bool)
		}
		if tracks[g][f.TrackNumber] {
			byName[g] = true
		}
		tracks[g][f.TrackNumber] = true
	}

	// Every row placed by its name must have a name that differs.
	named := make(map[group][]database.BookFile)
	for _, f := range present {
		g := groupOf(f)
		if !byName[g] && f.TrackNumber != 0 {
			continue
		}
		for _, prev := range named[g] {
			if util.EquivalentNatural(stem(prev), stem(f)) {
				return nil, nil, fmt.Errorf("%q and %q in %q cannot be ordered: their track numbers do not tell them apart and neither do their names",
					filepath.Base(prev.FilePath), filepath.Base(f.FilePath), g.dir)
			}
		}
		named[g] = append(named[g], f)
	}

	sort.SliceStable(present, func(i, j int) bool {
		a, b := present[i], present[j]
		if c := util.CompareNatural(filepath.Dir(a.FilePath), filepath.Dir(b.FilePath)); c != 0 {
			return c < 0
		}
		ga, gb := groupOf(a), groupOf(b)
		if ga.disc != gb.disc {
			return ga.disc < gb.disc
		}
		if !byName[ga] {
			if (a.TrackNumber != 0) != (b.TrackNumber != 0) {
				return a.TrackNumber != 0
			}
			if a.TrackNumber != b.TrackNumber {
				return a.TrackNumber < b.TrackNumber
			}
		}
		if c := util.CompareNatural(stem(a), stem(b)); c != 0 {
			return c < 0
		}
		return util.CompareNatural(filepath.Base(a.FilePath), filepath.Base(b.FilePath)) < 0
	})

	ordered := append(present, missing...)
	nums := make([]int, len(ordered))
	next := 1
	for i := range present {
		for reserved[next] {
			next++
		}
		nums[i] = next
		next++
	}
	for i, f := range missing {
		nums[len(present)+i] = f.TrackNumber // planPass skips Missing rows
	}
	return ordered, nums, nil
}

// planPass builds one full set of target paths. trackNums[i] is the track
// number sorted[i] is named by (legacyTrackNumbers, or
// renumberInListeningOrder when those repeat). forceTrackSuffix
// appends that zero-padded number to every stem; planTargetPaths turns it on
// for the second pass when the first produced duplicate targets. It reports
// whether any two files landed on the same target.
func planPass(rootDir, folderPattern, filePattern string, sorted []database.BookFile, trackNums []int, totalTracks int, vars PathVars, opts BuildOpts, forceTrackSuffix bool) ([]FileRenameEntry, bool, error) {
	// Pad to the width of the largest track number so 9/10 sort as 09/10.
	width := max(len(fmt.Sprintf("%d", totalTracks)), 2)

	var entries []FileRenameEntry
	seen := make(map[string]struct{}, len(sorted))
	collided := false

	for i, f := range sorted {
		if f.Missing {
			continue
		}

		trackNum := trackNums[i]

		ext := strings.TrimPrefix(filepath.Ext(f.FilePath), ".")
		if ext == "" {
			ext = f.Format
		}

		segVars := vars
		segVars.Ext = ext
		segVars.Track = trackNum
		segVars.TotalTracks = totalTracks

		// A one-file book has no track to name. Leaving Track set to 1 would
		// make the default pattern "{title} - {track:02d}" produce
		// "Foundation - 01.m4b" for a book that has exactly one file — the
		// segment has to be ABSENT, not 1, for the empty-segment rule to drop
		// it. This is what lets ONE pattern serve both book layouts.
		if totalTracks <= 1 {
			segVars.Track = 0
			segVars.TotalTracks = 0
		}

		relPath, err := BuildRelPath(folderPattern, filePattern, segVars, opts)
		if err != nil {
			return nil, false, err
		}
		if forceTrackSuffix && totalTracks > 1 {
			relPath += fmt.Sprintf(" - %0*d", width, trackNum)
		}
		targetPath := filepath.Join(rootDir, relPath)
		if ext != "" {
			targetPath += "." + ext
		}

		if _, dup := seen[targetPath]; dup {
			collided = true
		}
		seen[targetPath] = struct{}{}

		entries = append(entries, FileRenameEntry{
			SegmentID:    f.ID,
			SourcePath:   f.FilePath,
			TargetPath:   targetPath,
			ExpectedSize: f.FileSize,
			SourceHash:   f.FileHash,
		})
	}

	return entries, collided, nil
}

// ComputeTargetPaths plans the rename of every file of a book using this
// Organizer's config, store and naming patterns.
//
// This method — not the package function — is what other packages should call.
// The metadata-apply path used to assemble its own variables, its own patterns
// and its own builder, and every one of the three differed from organize's.
// Going through the Organizer means the apply path resolves author and series
// through the same store lookups, applies the same "Unknown Author" fallback,
// and expands the same two patterns. It cannot arrive at a different answer,
// which is the only durable form of "the two agree".
func (o *Organizer) ComputeTargetPaths(book *database.Book, files []database.BookFile) ([]FileRenameEntry, error) {
	return ComputeTargetPaths(
		libroot.Dir(),
		o.config.FolderNamingPattern,
		o.config.FileNamingPattern,
		files,
		o.pathVars(book, 0, 0, ""),
		o.buildOpts(),
	)
}

// RenameFilesResult holds the outcome of a rename operation.
type RenameFilesResult struct {
	Succeeded []FileRenameEntry `json:"succeeded"`
	Skipped   []FileRenameEntry `json:"skipped"` // source not found
	Errors    []string          `json:"errors,omitempty"`
	// Resolutions lists the path collisions the pre-flight pass resolved
	// (collision.go). Empty when no CollisionPolicy was supplied.
	Resolutions []CollisionResolution `json:"resolutions,omitempty"`
	// Collisions lists the collisions the pre-flight pass could NOT resolve.
	// They carry the occupant's size and mtime so the caller can record a
	// durable failure that self-heals when the occupant changes or goes away.
	//
	// NOTE there is deliberately no "already at target" list. An entry the
	// resolver settles without a rename needs NOTHING from the caller: the
	// quarantine branch repoints its own row, and the already-linked branch
	// leaves the row alone because it is already correct. A field saying
	// "callers must treat these as path-updated" would be a contract no caller
	// honoured and, after a rollback, one that was false as well.
	Collisions []CollisionFailure `json:"collisions,omitempty"`
}

// renameTemp tracks a file parked at its intermediate temp path during a
// two-phase rename.
type renameTemp struct {
	TempPath string
	Entry    FileRenameEntry
}

// rollbackRenameTemps returns files parked at their temp paths back to their
// original source paths. A rollback failure is loud: a file left at a
// .tmp-rename path is invisible to the library (its DB row points at the old
// source path), so each failure is logged as an Error with both paths and
// recorded in result.Errors — never silently dropped.
//
// The rollback is a safeRename, not a bare os.Rename: the source path was
// vacated by phase 1 moments ago, but "moments ago" is exactly the window in
// which a concurrent worker can land its own file there, and a bare rename
// would replace it. Refusing leaves this file stranded at the temp (reported
// above); replacing would destroy the other one silently.
func rollbackRenameTemps(temps []renameTemp, result *RenameFilesResult) {
	for _, t := range temps {
		if err := safeRename(t.TempPath, t.Entry.SourcePath); err != nil {
			slog.Error("RenameFiles rollback failed — file stranded at temp path",
				"temp_path", t.TempPath,
				"source_path", t.Entry.SourcePath,
				"target_path", t.Entry.TargetPath,
				"error", err)
			result.Errors = append(result.Errors, fmt.Sprintf(
				"rollback failed, file stranded at %s (source %s): %v",
				t.TempPath, t.Entry.SourcePath, err))
		}
	}
}

// renameTempPath returns the phase-1 parking name for target: the target path,
// TmpRenameSuffix, and a per-call nonce. The nonce is what makes two workers
// renaming into the same target independent. With the fixed
// `target+TmpRenameSuffix` both parked on ONE name: the second safeRename saw
// the first worker's temp, refused, and rolled back — the good case — or, when
// the first worker's phase 2 had just vacated the temp, parked on the freed
// name and the two then raced for the target with rename(2), which replaces
// silently. Phase 2 now uses finalizeExclusive, but the shared parking name
// was a second way for the workers to meet, and it is removed rather than
// reasoned about.
func renameTempPath(target string) string {
	return target + TmpRenameSuffix + "-" + tempNonce()
}

// publishRenameTemp is RenameFiles' phase-2 publish. It is a variable only so
// tests can fail one publish after another has landed: the partial-publish
// rollback rules cannot otherwise be reached, since the one natural trigger --
// two entries sharing a target -- is now refused before phase 1.
var publishRenameTemp = finalizeExclusive

// liveRenameTemps holds the temp paths a running RenameFiles call in this
// process has parked (or claimed for resume) and not yet returned from. Such a
// temp has an owner that will publish it or put it back, so it is not stranded:
// another call neither resumes it nor refuses because of it. A temp still on
// disk once its owner has returned is stranded.
var liveRenameTemps sync.Map

// abandonedTemps drops from temps the ones a running call owns and the ones
// gone since they were listed. The order of the two checks matters: a temp is
// registered before it exists and unregistered only after its owner is done
// with it, so one that is unregistered and still on disk has no owner.
func abandonedTemps(temps []string) []string {
	return slices.DeleteFunc(temps, func(p string) bool {
		if _, live := liveRenameTemps.Load(p); live {
			return true
		}
		_, err := os.Lstat(p)
		return errors.Is(err, fs.ErrNotExist)
	})
}

// duplicateTargets lists, as "target <- src1, src2" strings, every target path
// that more than one entry plans. Paths are compared cleaned, so "a/./b" and
// "a/b" are one target, which is what link(2) will think too.
func duplicateTargets(entries []FileRenameEntry) []string {
	sources := make(map[string][]string, len(entries))
	var order []string
	for _, e := range entries {
		key := filepath.Clean(e.TargetPath)
		if _, ok := sources[key]; !ok {
			order = append(order, key)
		}
		sources[key] = append(sources[key], e.SourcePath)
	}
	var out []string
	for _, key := range order {
		if srcs := sources[key]; len(srcs) > 1 {
			out = append(out, key+" <- "+strings.Join(srcs, ", "))
		}
	}
	return out
}

// strandedRenameTemps finds files a previous, interrupted RenameFiles left
// parked for target: the legacy fixed name `target+TmpRenameSuffix` (runs
// before 2026-09-02) and any nonce-suffixed `target+TmpRenameSuffix+"-*"`.
// Directory entries are ignored; a parked file is always a regular file.
//
// An Lstat failure other than not-exist is an error, not "not stranded": a
// parked file behind EACCES is still a parked file, and treating it as absent
// would make the caller skip the entry as "source missing" and never report
// the temp again.
func strandedRenameTemps(target string) ([]string, error) {
	var found []string
	legacy := target + TmpRenameSuffix
	if info, err := os.Lstat(legacy); err == nil {
		if info.Mode().IsRegular() {
			found = append(found, legacy)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("stat stranded temp %s: %w", legacy, err)
	}
	// filepath.Glob treats the target's own characters as pattern syntax, so
	// escape them; only our "-*" tail is meant to match anything.
	matches, err := filepath.Glob(globEscape(legacy) + "-*")
	if err != nil {
		return nil, fmt.Errorf("scan for stranded temps of %s: %w", target, err)
	}
	for _, m := range matches {
		info, err := os.Lstat(m)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // swept between Glob and Lstat
			}
			return nil, fmt.Errorf("stat stranded temp %s: %w", m, err)
		}
		if info.Mode().IsRegular() {
			found = append(found, m)
		}
	}
	return found, nil
}

// tempsBesideSource lists every abandoned file parked for target while the file
// that would be renamed there is still at its source: the nonce-named temps and the
// legacy fixed name (strandedRenameTemps), plus anything else but a directory
// sitting at the legacy name. Each is real bytes of unknown identity that the
// temp sweep deliberately never removes (it is a library file, not scratch).
// Renaming past one would orphan it: nothing looks for a temp again once the
// target is published.
func tempsBesideSource(target string) ([]string, error) {
	found, err := strandedRenameTemps(target)
	if err != nil {
		return nil, err
	}
	legacy := target + TmpRenameSuffix
	info, err := os.Lstat(legacy)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("stat legacy temp %s: %w", legacy, err)
	case !info.IsDir() && !slices.Contains(found, legacy):
		found = append(found, legacy)
	}
	return abandonedTemps(found), nil
}

// strandedTempMismatch returns "" when temp can be resumed as entry's file,
// or the reason it cannot. The proof is the content digest: the temp must hash
// (filehash.BookFileHash) to the file_hash the row records, which tag writes
// and rewrites keep current. Equal size is not identity, so size is never
// accepted on its own, and a row with no hash gives nothing to check against,
// which is a refusal. The digest covers the length (whole content for small
// files, head, tail and size for large ones), so a row whose file_size went
// stale after a tag write does not veto a matching hash. A refused temp is
// left where it is for an operator.
func strandedTempMismatch(temp string, entry FileRenameEntry) string {
	if entry.SourceHash == "" {
		return fmt.Sprintf("stranded temp %s for %s (source %s is gone) cannot be verified: no recorded file hash for this file (book_file row, or the book row for a single-file book); refusing to resume it",
			temp, entry.TargetPath, entry.SourcePath)
	}
	info, err := os.Stat(temp)
	if err != nil {
		return fmt.Sprintf("stranded temp %s for %s: %v", temp, entry.TargetPath, err)
	}
	got, err := filehash.BookFileHash(temp)
	if err != nil {
		return fmt.Sprintf("stranded temp %s for %s cannot be hashed (source %s is gone): %v; refusing to resume it",
			temp, entry.TargetPath, entry.SourcePath, err)
	}
	if got != entry.SourceHash {
		return fmt.Sprintf("stranded temp %s for %s (%d bytes; the row records %d) does not hash to the recorded file hash (source %s is gone); refusing to resume a file of unproven identity",
			temp, entry.TargetPath, info.Size(), entry.ExpectedSize, entry.SourcePath)
	}
	return ""
}

// globEscape quotes every filepath.Match metacharacter in s so it matches
// itself. Library paths contain '[' and '*' (track titles, "[Unabridged]")
// often enough that an unescaped glob would silently match the wrong files or
// none at all.
func globEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', '\\':
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// RenameFiles performs atomic file renames using a temp intermediate step
// to avoid conflicts when source and target overlap.
// Missing source files are skipped (not fatal) and reported in the result.
//
// Failure semantics:
//   - A file stranded at its temp path by a previously interrupted run (temp
//     exists, source doesn't) is picked up and resumed through phase 2 instead
//     of being skipped forever — but only when exactly one such temp exists
//     AND it hashes to the entry's SourceHash. Otherwise (two temps, a
//     different digest, or a row with no recorded hash) the batch fails before
//     anything moves: resuming would publish a file whose identity nobody
//     verified under this row, and the choice is an operator's.
//   - Any temp parked for a target whose source is still PRESENT fails the
//     batch the same way (tempsBesideSource): proceeding beside it would
//     orphan it. A temp another running call owns is not stranded
//     (liveRenameTemps) and is left to its owner.
//   - On any phase failure, every file still parked at a temp path is rolled
//     back to its source path; rollback failures are logged and recorded in
//     result.Errors.
//   - Entries that already reached their final path before the failure remain
//     in result.Succeeded — callers must persist DB path updates for them even
//     when an error is returned.
//   - Phase 1 parks each file on a per-call unique temp name (renameTempPath),
//     and phase 2 publishes it with finalizeExclusive, which cannot replace a
//     destination that exists — a collision fails the batch and rolls back
//     instead of silently destroying bytes, even against a concurrent worker
//     that appeared between the pre-check and the syscall.
//
// policy switches on the pre-flight collision resolver (collision.go). It is an
// EXPLICIT parameter, not a package default, because it changes what happens to
// files on disk: with a policy an occupied target is resolved (quarantine the
// losing copy, or fall back to organize's _copyN ladder); with policy == nil an
// occupied target fails the batch exactly as it always has. Every WRITE-BACK
// caller passes a policy — refusing forever is the bug being fixed and it is a
// bug in all of them. See collision.go for why the pass runs before phase 1 and
// why its own mutations are journalled.
func RenameFiles(entries []FileRenameEntry, policy *CollisionPolicy) (*RenameFilesResult, error) {
	result := &RenameFilesResult{}
	if len(entries) == 0 {
		return result, nil
	}

	// Two entries on one target can never both succeed: phase 2 publishes the
	// first and the second's link(2) fails EEXIST on the file this very batch
	// just put there, after the first file has moved and its row is about to
	// be repointed. The pre-flight resolver cannot see it either -- the target
	// is still free when it looks. Refuse the whole plan before anything moves.
	if dup := duplicateTargets(entries); len(dup) > 0 {
		msg := fmt.Sprintf("rename plan puts more than one file on the same target: %s", strings.Join(dup, "; "))
		pipelineLog.Error("RenameFiles refusing a plan with duplicate targets; nothing was moved: duplicates=%d detail=%s",
			len(dup), logger.SanitizeLogValue(msg))
		result.Errors = append(result.Errors, msg)
		return result, fmt.Errorf("%s: %w", msg, ErrDuplicateRenameTarget)
	}

	// A protected file (Deluge seeding, the iTunes library) is never moved.
	// Refuse the whole plan before anything moves, so no book is left half
	// renamed (SetRenameSourceGuard).
	guarded := guardedRenameSources(entries)
	if prot := guarded.protected; len(prot) > 0 {
		msg := fmt.Sprintf("rename plan would move %d protected file(s), which are never moved: %s", len(prot), strings.Join(prot, "; "))
		pipelineLog.Error("RenameFiles refusing a plan that moves protected files; nothing was moved: detail=%s",
			logger.SanitizeLogValue(msg))
		result.Errors = append(result.Errors, msg)
		return result, fmt.Errorf("%s: %w", msg, ErrProtectedRenameSource)
	}
	// Nothing in the plan is known to be protected, but the Deluge list that
	// would say so has not loaded: held back whole, for the list, not for a file.
	if unverified := guarded.listNotLoaded; len(unverified) > 0 {
		msg := fmt.Sprintf("rename plan of %d file(s) not applied: %s", len(unverified), ProtectedListNotLoadedReason)
		if warn, every := shouldWarnListNotLoaded(); warn {
			pipelineLog.Warn("RenameFiles holding back plans while the Deluge seeding list has not loaded; nothing was moved (logged at most once per %s): detail=%s",
				every, logger.SanitizeLogValue(msg))
		}
		result.Errors = append(result.Errors, msg)
		return result, fmt.Errorf("%s: %w", msg, ErrRenameProtectedListNotLoaded)
	}
	// The guard answered with something that is not a verdict: not cleared.
	if unknown := guarded.unknown; len(unknown) > 0 {
		msg := fmt.Sprintf("rename plan of %d file(s) not applied: %s", len(unknown), UnknownGuardVerdictReason)
		pipelineLog.Error("RenameFiles refusing a plan: the rename-source guard returned an unknown verdict; nothing was moved: detail=%s",
			logger.SanitizeLogValue(msg))
		result.Errors = append(result.Errors, msg)
		return result, fmt.Errorf("%s: %w", msg, ErrRenameGuardVerdictUnknown)
	}

	// Pre-filter: skip entries where source doesn't exist — unless the file
	// was stranded at its temp path by an interrupted phase 2, in which case
	// it re-enters phase 2 below so the rename completes.
	var valid []FileRenameEntry
	var temps []renameTemp
	// Every temp this call owns, released on the way out (liveRenameTemps).
	var owned []string
	defer func() {
		for _, p := range owned {
			liveRenameTemps.Delete(p)
		}
	}()
	for _, entry := range entries {
		// A file already at its target (a re-applied book, or one whose
		// earlier run published it) needs no disk work at all. Parking it on a
		// temp and linking it back is two syscalls of risk for nothing.
		if filepath.Clean(entry.SourcePath) == filepath.Clean(entry.TargetPath) {
			if _, err := os.Lstat(entry.SourcePath); err == nil {
				result.Succeeded = append(result.Succeeded, entry)
				continue
			}
		}
		if _, err := os.Stat(entry.SourcePath); os.IsNotExist(err) {
			stranded, serr := strandedRenameTemps(entry.TargetPath)
			if serr != nil {
				return result, serr
			}
			stranded = abandonedTemps(stranded)
			switch len(stranded) {
			case 0:
				result.Skipped = append(result.Skipped, entry)
			case 1:
				// Claim before hashing: hashing is slow enough for another
				// call to resume and publish this temp underneath us.
				if _, taken := liveRenameTemps.LoadOrStore(stranded[0], struct{}{}); taken {
					result.Skipped = append(result.Skipped, entry)
					continue
				}
				owned = append(owned, stranded[0])
				if _, lerr := os.Lstat(stranded[0]); errors.Is(lerr, fs.ErrNotExist) {
					result.Skipped = append(result.Skipped, entry) // resumed by another call since it was listed
					continue
				}
				if msg := strandedTempMismatch(stranded[0], entry); msg != "" {
					slog.Error("RenameFiles refusing to resume an unverified stranded temp — operator must resolve",
						"temp_path", stranded[0], "target_path", entry.TargetPath, "source_path", entry.SourcePath, "reason", msg)
					result.Errors = append(result.Errors, msg)
					return result, errors.New(msg)
				}
				slog.Warn("RenameFiles resuming stranded temp file from interrupted rename",
					"temp_path", stranded[0], "target_path", entry.TargetPath, "size", entry.ExpectedSize)
				temps = append(temps, renameTemp{TempPath: stranded[0], Entry: entry})
			default:
				msg := fmt.Sprintf("%d stranded temp files for %s (source %s is gone); refusing to guess which is the file: %s",
					len(stranded), entry.TargetPath, entry.SourcePath, strings.Join(stranded, ", "))
				slog.Error("RenameFiles found ambiguous stranded temps — operator must resolve",
					"target_path", entry.TargetPath, "source_path", entry.SourcePath, "temps", stranded)
				result.Errors = append(result.Errors, msg)
				return result, errors.New(msg)
			}
			continue
		}
		// Nothing of this call is parked yet (phase 1 comes later) and running
		// calls' temps are left out, so any temp here was abandoned. It is a
		// plain error, not a CollisionError: it needs an operator, not a
		// durable per-book skip.
		if parked, perr := tempsBesideSource(entry.TargetPath); perr != nil {
			return result, perr
		} else if len(parked) > 0 {
			msg := fmt.Sprintf("stranded temp %s from an interrupted rename sits beside a present source %s; refusing to rename into %s until it is resolved",
				strings.Join(parked, ", "), entry.SourcePath, entry.TargetPath)
			slog.Error("RenameFiles found a parked temp beside a present source",
				"temps", parked, "target_path", entry.TargetPath, "source_path", entry.SourcePath)
			result.Errors = append(result.Errors, msg)
			return result, errors.New(msg)
		}
		valid = append(valid, entry)
	}

	if len(valid) == 0 && len(temps) == 0 {
		return result, nil
	}

	// Pre-flight: resolve every target that is already occupied on disk, BEFORE
	// any file is parked as a temp.
	//
	// The ordering is the whole guarantee. rollbackRenameTemps can return a
	// parked temp to its source, but it cannot resurrect an occupant. Deciding
	// every collision first means a book that fails on its second file never
	// leaves a destroyed occupant behind the first one. The pass's own
	// mutations (a quarantine move, a row repoint) are recorded in `journal`
	// and undone alongside the temps on every later failure.
	//
	// Entries resumed from a stranded temp are deliberately NOT put through the
	// resolver: their source is already gone, there is nothing to quarantine,
	// and their identity was verified by strandedTempMismatch above.
	valid, journal, cerr := resolveTargetCollisions(valid, policy, result)
	if cerr != nil {
		rollbackRenameTemps(temps, result)
		return result, cerr
	}

	// Phase 1: rename source -> temp
	for _, entry := range valid {
		// Ensure target directory exists
		targetDir := filepath.Dir(entry.TargetPath)
		if err := os.MkdirAll(targetDir, 0o775); err != nil {
			rollbackRenameTemps(temps, result)
			journal.rollback(result)
			return result, fmt.Errorf("create target dir %s: %w", targetDir, err)
		}

		tempPath := renameTempPath(entry.TargetPath)
		liveRenameTemps.Store(tempPath, struct{}{})
		owned = append(owned, tempPath)
		if err := placeRecreatingDir(entry.SourcePath, tempPath, func() error {
			return safeRename(entry.SourcePath, tempPath)
		}); err != nil {
			// Rollback temps already moved
			rollbackRenameTemps(temps, result)
			journal.rollback(result)
			return result, fmt.Errorf("rename %s -> temp: %w", entry.SourcePath, err)
		}
		temps = append(temps, renameTemp{TempPath: tempPath, Entry: entry})
	}

	// Phase 2: publish temp -> final without ever replacing an occupant. On
	// failure, roll back this and every remaining temp so no file is left
	// stranded at a .tmp-rename path.
	//
	// The collision journal is rolled back too, but ONLY while nothing has been
	// published yet (Succeeded also holds files that were at their target
	// before this call). Once a temp has been published, undoing an earlier
	// quarantine would move a file back to a source path whose row now points
	// at the published target — an inconsistency worse than the quarantine.
	// Past that point the resolutions stand and are reported instead.
	for i, t := range temps {
		if err := publishRenameTemp(t.TempPath, t.Entry.TargetPath); err != nil {
			rollbackRenameTemps(temps[i:], result)
			if i == 0 {
				journal.rollback(result)
			} else if !journal.empty() {
				slog.Warn("RenameFiles: keeping resolved collisions after a partial publish — rolling them back would contradict rows already updated",
					"published", i, "resolutions", len(result.Resolutions))
			}
			return result, fmt.Errorf("rename temp -> %s: %w", t.Entry.TargetPath, err)
		}
		result.Succeeded = append(result.Succeeded, t.Entry)
	}

	return result, nil
}

// RelocateRequest represents a request to relocate book files.
type RelocateRequest struct {
	SegmentID  string `json:"segment_id,omitempty"`
	NewPath    string `json:"new_path,omitempty"`
	FolderPath string `json:"folder_path,omitempty"`
}

// RelocateResult holds the outcome of a relocate operation.
type RelocateResult struct {
	Updated int      `json:"updated"`
	Errors  []string `json:"errors,omitempty"`
}
