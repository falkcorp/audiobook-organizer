// file: internal/maintenance/jobs/fix_version_groups.go
// guid: a1000004-0000-0000-0000-000000000004

package jobs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/oklog/ulid/v2"
)

var vgLog = logger.New("fix-version-groups")

func init() { maintenance.Register(&fixVersionGroupsJob{}) }

type fixVersionGroupsJob struct{}

func (j *fixVersionGroupsJob) ID() string       { return "fix-version-groups" }
func (j *fixVersionGroupsJob) Name() string     { return "Fix Version Groups" }
func (j *fixVersionGroupsJob) Category() string { return "library" }
func (j *fixVersionGroupsJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: true}
}
func (j *fixVersionGroupsJob) Description() string { return "Fix and normalize version groups" }
func (j *fixVersionGroupsJob) CanResume() bool     { return false }

// errVGRefused marks an author-dir fix the job declines to make (no audio in
// the target, ambiguous file matching). Counted as refused, not failed.
var errVGRefused = errors.New("fix-version-groups refused")

func (j *fixVersionGroupsJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	allBooks, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("failed to list books: %w", err)
	}
	reporter.SetTotal(len(allBooks))

	// Phase 1: title mismatch within version groups
	groupMap := make(map[string][]database.BookCore)
	for i := range allBooks {
		b := &allBooks[i]
		if b.VersionGroupID == nil || *b.VersionGroupID == "" {
			continue
		}
		groupMap[*b.VersionGroupID] = append(groupMap[*b.VersionGroupID], *b)
	}

	var mismatchFixed, mismatchErrors int
	for groupID, books := range groupMap {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if len(books) < 2 {
			continue
		}

		cores := make([]vgBookCore, len(books))
		for i, b := range books {
			cores[i] = vgBookCore{book: b, core: vgExtractCoreTitle(b.Title)}
		}
		majorityCore := vgFindMajorityCore(cores)

		var outliers []database.BookCore
		for _, bc := range cores {
			if !vgCoreTitlesMatch(bc.core, majorityCore) {
				outliers = append(outliers, bc.book)
			}
		}

		if len(outliers) == 0 {
			continue
		}

		if !dryRun {
			if applyErr := vgUnlinkOutliers(ctx, store, groupID, outliers, libroot.Dir()); applyErr != nil {
				vgLog.Error("unlink outliers group=%s: %s", logger.SanitizeLogValue(groupID), logger.SanitizeLogValue(applyErr.Error()))
				mismatchErrors++
			} else {
				mismatchFixed++
			}
		} else {
			mismatchFixed++
		}
	}

	// Phase 2: author-directory file_path detection
	var authorDirFixed, authorDirRefused, authorDirErrors int
	for i := range allBooks {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		b := &allBooks[i]
		reporter.Increment()

		if b.FilePath == "" {
			continue
		}
		fi, statErr := os.Stat(b.FilePath)
		if statErr != nil || !fi.IsDir() {
			continue
		}
		if !vgIsAuthorDirectory(b.FilePath) {
			continue
		}

		suggested := vgBestMatchSubdir(b.FilePath, b.Title)
		if suggested == "" {
			continue
		}
		// The plan is built in both modes, so dry-run reports the same refusals
		// apply would hit and never counts a fix apply would not make.
		release, lockErr := booklock.Hold(ctx, b.ID)
		if lockErr != nil {
			return lockErr
		}
		fresh, err := store.GetBookByID(b.ID)
		if err != nil {
			release()
			return err
		}
		if fresh == nil || fresh.FilePath != b.FilePath || fresh.Title != b.Title {
			release()
			authorDirRefused++
			continue
		}
		plan, planErr := vgPlanAuthorDirFix(store, b.ID, suggested)
		if planErr == nil && !dryRun {
			planErr = vgApplyAuthorDirFix(store, plan)
		}
		release()
		switch {
		case planErr == nil:
			authorDirFixed++
		case merge.IsRefusal(planErr) || errors.Is(planErr, errVGRefused):
			authorDirRefused++
			vgLog.Warn("author-dir fix refused book=%s: %s", logger.SanitizeLogValue(b.ID), logger.SanitizeLogValue(planErr.Error()))
		default:
			authorDirErrors++
			vgLog.Error("author-dir fix failed book=%s: %s", logger.SanitizeLogValue(b.ID), logger.SanitizeLogValue(planErr.Error()))
		}
	}

	summary := fmt.Sprintf("dry_run=%v mismatch_fixed=%d mismatch_errors=%d author_dir_fixed=%d author_dir_refused=%d author_dir_errors=%d",
		dryRun, mismatchFixed, mismatchErrors, authorDirFixed, authorDirRefused, authorDirErrors)
	reporter.Log("info", summary, nil)
	vgLog.Info("done: %s", summary)
	if mismatchErrors+authorDirErrors > 0 {
		return fmt.Errorf("fix-version-groups: %d write(s) failed (%s)", mismatchErrors+authorDirErrors, summary)
	}
	return nil
}

type vgBookCore struct {
	book database.BookCore
	core string
}

var vgParentheticalRE = regexp.MustCompile(`\s*\([^)]*\)\s*$`)
var vgLeadingNumberRE = regexp.MustCompile(`^\d+[\s.\-–]+`)

func vgExtractCoreTitle(title string) string {
	s := title
	for {
		trimmed := vgParentheticalRE.ReplaceAllString(s, "")
		if trimmed == s {
			break
		}
		s = strings.TrimSpace(trimmed)
	}
	s = vgLeadingNumberRE.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func vgFindMajorityCore(cores []vgBookCore) string {
	counts := make(map[string]int)
	for _, bc := range cores {
		counts[bc.core]++
	}
	best := ""
	bestCount := 0
	for core, count := range counts {
		if count > bestCount {
			bestCount = count
			best = core
		}
	}
	return best
}

func vgCoreTitlesMatch(a, b string) bool {
	aLow := strings.ToLower(a)
	bLow := strings.ToLower(b)
	if aLow == bLow {
		return true
	}
	if strings.Contains(aLow, bLow) || strings.Contains(bLow, aLow) {
		return true
	}
	aWords := vgLongWords(aLow)
	bWords := vgLongWords(bLow)
	for w := range aWords {
		if bWords[w] {
			return true
		}
	}
	return false
}

func vgLongWords(s string) map[string]bool {
	set := make(map[string]bool)
	for w := range strings.FieldsSeq(s) {
		w = strings.Trim(w, ".,;:!?\"'")
		if len([]rune(w)) >= 4 {
			set[w] = true
		}
	}
	return set
}

// vgUnlinkOutliers moves each outlier out of version group groupID into a
// fresh group of its own, every write under the book's lock (ModifyBook).
//
// Primary bookkeeping, both sides:
//   - The outlier is the sole member of its new group, so it is made that
//     group's primary. A singleton whose only member is not primary is
//     invisible under the UI's default is_primary_version filter.
//   - The old group is handed to versionprimary.EnsureSinglePrimary once the
//     outliers have left, including after a failed unlink (deferred), so an
//     outlier that was its primary hands the flag on with the shared rule: a
//     healthy remaining primary is kept, otherwise the best eligible member
//     (organized, files present under the library root) is crowned, and when
//     none is eligible the group is held and left for
//     version-group-primary-repair. Until 2026-09-24 the lowest-ID remaining
//     member was promoted blindly, whether or not ABS could show it.
func vgUnlinkOutliers(ctx context.Context, store versionprimary.EnsureStore, groupID string,
	outliers []database.BookCore, rootDir string) (err error) {
	ids := make([]string, 0, len(outliers))
	for _, b := range outliers {
		ids = append(ids, b.ID)
	}
	release, err := booklock.HoldGroups(ctx, store, ids...)
	if err != nil {
		return err
	}
	defer release()
	defer func() {
		res, herr := versionprimary.EnsureSinglePrimary(ctx, store, groupID, versionprimary.Env{RootDir: rootDir})
		switch {
		case herr != nil:
			err = errors.Join(err, fmt.Errorf("hand on the primary of %s: %w", groupID, herr))
		case res.Outcome == versionprimary.OutcomeHeld:
			vgLog.Info("fix-version-groups: group %s held after unlinking outliers; left for version-group-primary-repair",
				logger.SanitizeLogValue(groupID))
		}
	}()
	for _, ob := range outliers {
		newGroupID := ulid.Make().String()
		// Hold the group the outlier leaves and its new one across this one
		// write (per outlier; the deferred hand-off runs after the release).
		// An outlier that has already left groupID was moved by someone else
		// and is not ours to move.
		unlockGroups := versionprimary.LockGroups(groupID, newGroupID)
		updated, merr := store.ModifyBook(ob.ID, func(b *database.Book) error {
			if versionprimary.CheckMembership(b, groupID) != nil {
				return database.ErrSkipBookWrite
			}
			t := true
			b.VersionGroupID = &newGroupID
			b.IsPrimaryVersion = &t
			return nil
		})
		unlockGroups()
		if merr != nil {
			return fmt.Errorf("unlink %s: %w", ob.ID, merr)
		}
		if updated == nil {
			continue
		}
	}
	return nil
}

func vgIsAuthorDirectory(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	bookSubdirs := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		subPath := filepath.Join(dir, e.Name())
		if len(metafetch.AudioFilesInDir(subPath)) > 0 {
			bookSubdirs++
			if bookSubdirs >= 2 {
				return true
			}
		}
	}
	return false
}

func vgBestMatchSubdir(parent, title string) string {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return ""
	}
	titleWords := vgLongWords(strings.ToLower(vgExtractCoreTitle(title)))
	bestPath := ""
	bestScore := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sub := filepath.Join(parent, e.Name())
		if len(metafetch.AudioFilesInDir(sub)) == 0 {
			continue
		}
		dirWords := vgLongWords(strings.ToLower(e.Name()))
		score := 0
		for w := range titleWords {
			if dirWords[w] {
				score++
			}
		}
		if score > bestScore {
			bestScore = score
			bestPath = sub
		}
	}
	if bestScore == 0 {
		return ""
	}
	return bestPath
}

// vgAuthorDirPlan is what moving a book from an author directory to its own
// subdirectory will do. Existing book_file rows are REPOINTED, never deleted
// and recreated: a row carries its fingerprint, intro transcript, duration,
// iTunes PID and track/disc numbers, none of which a disk scan can rebuild.
type vgAuthorDirPlan struct {
	bookID string
	subdir string
	// keep counts rows already at a path inside subdir.
	keep int
	// repoint holds existing rows (full, as read) with FilePath set to the
	// subdir file of the same name. Same ID, same BookID, every other field
	// untouched.
	repoint []database.BookFile
	// create holds subdir files with no row anywhere: only these get new rows.
	create []string
	// ownedElsewhere holds subdir files another book already has a row for.
	// They are left alone; taking them would steal that book's file.
	ownedElsewhere []string
	// heldRetired holds subdir files a RETIRED version holds, whoever it is keyed
	// under (the book's own retired version included). A retired row is a claim on
	// its file: no row is created on it and no live row is repointed onto it.
	heldRetired []string
	// left counts this book's rows that match nothing in subdir, or whose
	// name match could not be verified. They are kept as they are, never
	// deleted.
	left int
	// unverified holds subdir files whose name matched a row that could not
	// be proven to be the same file (old path still present, or size
	// differs). Neither the row nor the file is touched, and no row is
	// created for the file, since it may be the same audio.
	unverified []string
}

// vgSameFileMoved reports whether row r's file was moved to fp: nothing is at
// r's old path any more (Lstat reports not-exist) and fp has the row's size.
// A row with no recorded size cannot be verified and is not repointed. A stat
// error other than not-exist is returned: the fix does not guess.
func vgSameFileMoved(r database.BookFile, fp string) (bool, error) {
	if _, err := os.Lstat(r.FilePath); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("stat old path %s: %w", r.FilePath, err)
	}
	if r.FileSize <= 0 {
		return false, nil
	}
	info, err := os.Stat(fp)
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", fp, err)
	}
	return info.Size() == r.FileSize, nil
}

// vgPlanAuthorDirFix reads everything and writes nothing, so dry-run and
// apply share it. It refuses (errVGRefused) when the subdir holds no audio --
// the old code wiped the book's rows and then reported success with none --
// and when two of the book's rows share a file name, so the match is
// ambiguous. The iTunes guard covers the book, its rows and the target files.
func vgPlanAuthorDirFix(store maintenance.JobStore, bookID, subdir string) (*vgAuthorDirPlan, error) {
	if err := merge.GuardITunesProtected(store, []string{bookID}); err != nil {
		return nil, err
	}
	disk := metafetch.AudioFilesInDir(subdir)
	if len(disk) == 0 {
		return nil, fmt.Errorf("%w: %s holds no audio files; the book is left as it is", errVGRefused, subdir)
	}
	target := make([]database.BookFile, len(disk))
	for i, fp := range disk {
		target[i] = database.BookFile{BookID: bookID, FilePath: fp}
	}
	if err := merge.GuardITunesProtectedLoaded(
		[]*database.Book{{ID: bookID, FilePath: subdir}},
		map[string][]database.BookFile{bookID: target},
	); err != nil {
		return nil, err
	}

	rows, err := store.GetBookFiles(bookID)
	if err != nil {
		return nil, fmt.Errorf("read files of %s: %w", bookID, err)
	}
	onDisk := make(map[string]bool, len(disk))
	for _, fp := range disk {
		onDisk[fp] = true
	}
	rowAt := make(map[string]bool, len(rows))
	unmatched := make(map[string][]database.BookFile)
	for _, r := range rows {
		if onDisk[r.FilePath] {
			rowAt[r.FilePath] = true
			continue
		}
		base := filepath.Base(r.FilePath)
		unmatched[base] = append(unmatched[base], r)
	}

	plan := &vgAuthorDirPlan{bookID: bookID, subdir: subdir}
	for _, fp := range disk {
		if rowAt[fp] {
			plan.keep++
			continue
		}
		// Every row at fp, retired ones included: GetBookFileByPath answers live
		// rows only, so a file held by a retired version read as free and got a
		// second row (create) or a live row repointed onto it. A lookup that
		// cannot be complete is an error, never "no row".
		at, err := database.BookFileRowsAtPathForWrite(store, fp)
		if err != nil {
			return nil, fmt.Errorf("look up rows for %s: %w", fp, err)
		}
		if database.RetiredClaimOnPath(at) != nil {
			plan.heldRetired = append(plan.heldRetired, fp)
			continue
		}
		elsewhere := false
		for i := range at {
			if at[i].BookID != bookID {
				elsewhere = true
				break
			}
		}
		if elsewhere {
			plan.ownedElsewhere = append(plan.ownedElsewhere, fp)
			continue
		}
		base := filepath.Base(fp)
		switch cands := unmatched[base]; len(cands) {
		case 0:
			plan.create = append(plan.create, fp)
		case 1:
			r := cands[0]
			// A shared file name alone is not identity ("01.mp3" is in every
			// book). Repoint only when the row's old path is gone and the
			// file at fp is the same size; otherwise leave both alone.
			same, err := vgSameFileMoved(r, fp)
			if err != nil {
				return nil, err
			}
			delete(unmatched, base)
			if !same {
				plan.unverified = append(plan.unverified, fp)
				plan.left++
				continue
			}
			r.FilePath = fp
			plan.repoint = append(plan.repoint, r)
		default:
			return nil, fmt.Errorf("%w: %d rows of book %s are named %q; cannot tell which one is %s",
				errVGRefused, len(cands), bookID, base, fp)
		}
	}
	for _, rs := range unmatched {
		plan.left += len(rs)
	}
	if len(rows) > 0 && plan.keep+len(plan.repoint) == 0 {
		// None of the book's rows is, or verifiably becomes, a file in
		// subdir. Moving the book's path -- even with new rows for the
		// subdir's files -- would leave every old row behind under a book
		// that no longer points at them. A book with no rows at all has
		// nothing to leave behind, so only its new files are created.
		return nil, fmt.Errorf("%w: none of book %s's %d row(s) could be verified in %s (%d unverified name match(es), %d unmatched file(s), %d owned by other books, %d held by retired versions)",
			errVGRefused, bookID, len(rows), subdir, len(plan.unverified), len(plan.create), len(plan.ownedElsewhere), len(plan.heldRetired))
	}
	if plan.keep+len(plan.repoint)+len(plan.create) == 0 {
		return nil, fmt.Errorf("%w: no file in %s could be tied to book %s (%d owned by other books, %d held by retired versions)",
			errVGRefused, subdir, bookID, len(plan.ownedElsewhere), len(plan.heldRetired))
	}
	return plan, nil
}

// vgApplyAuthorDirFix writes a plan: repoint rows, create rows only for files
// that have none, then move the book's own path. The book path is written
// last so a failure part-way leaves the book where it was, with every row it
// had still present.
func vgApplyAuthorDirFix(store maintenance.JobStore, plan *vgAuthorDirPlan) error {
	for i := range plan.repoint {
		r := plan.repoint[i]
		if err := store.UpdateBookFile(r.ID, &r); err != nil {
			return fmt.Errorf("repoint file %s to %s: %w", r.ID, r.FilePath, err)
		}
	}
	if err := vgCreateBookFiles(store, plan.bookID, plan.create); err != nil {
		return err
	}
	updated, err := store.ModifyBook(plan.bookID, func(b *database.Book) error {
		b.FilePath = plan.subdir
		return nil
	})
	if err != nil {
		return fmt.Errorf("set path of %s: %w", plan.bookID, err)
	}
	if updated == nil {
		return fmt.Errorf("book %s not found", plan.bookID)
	}
	if plan.left > 0 || len(plan.ownedElsewhere) > 0 || len(plan.heldRetired) > 0 {
		vgLog.Warn("author-dir fix book=%s kept=%d repointed=%d created=%d left_untouched=%d owned_by_other_books=%d held_by_retired_versions=%d",
			logger.SanitizeLogValue(plan.bookID), plan.keep, len(plan.repoint), len(plan.create), plan.left, len(plan.ownedElsewhere), len(plan.heldRetired))
	}
	return nil
}

func vgCreateBookFiles(store bookFileCreator, bookID string, filePaths []string) error {
	for _, fp := range filePaths {
		ext := strings.ToLower(filepath.Ext(fp))
		format := strings.TrimPrefix(ext, ".")
		var fileSize int64
		if info, err := os.Stat(fp); err == nil {
			fileSize = info.Size()
		}
		bf := &database.BookFile{
			ID:               ulid.Make().String(),
			BookID:           bookID,
			FilePath:         fp,
			OriginalFilename: filepath.Base(fp),
			Format:           format,
			FileSize:         fileSize,
		}
		// These rows join a book that already has others (kept or repointed),
		// so the book's duration says nothing about one file: header read.
		// Duration 0 would under-report the book in ABS, which sums rows.
		bookfileaudio.EnsureDuration(bf, bookfileaudio.Known{}, vgLog)
		if err := store.CreateBookFile(bf); err != nil {
			return fmt.Errorf("CreateBookFile(%q): %w", fp, err)
		}
	}
	return nil
}

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *fixVersionGroupsJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
