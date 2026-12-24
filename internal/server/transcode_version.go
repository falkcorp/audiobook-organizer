// file: internal/server/transcode_version.go
// guid: 9e2b7c41-3d58-4a16-8f0e-6c1d4a7b2e93

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	ulid "github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// transcodedNotes is the version_notes of the row created for a transcode's
// output, which finishInterruptedTranscode recognises it by.
const transcodedNotes = "Transcoded to M4B"

var transcodeLog = logger.New("transcode-version")

// transcodeVersionStore is what recording a transcode's output needs: the
// version-primary hand-off, plus creating the output's book and file rows.
type transcodeVersionStore interface {
	versionprimary.EnsureStore
	CreateBook(book *database.Book) (*database.Book, error)
	CreateBookFile(file *database.BookFile) error
	// GetBookAuthors reads the original's author credits, which the output's
	// CreateBook carries over (Book.Authors).
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
}

// recordTranscodedVersion records a finished transcode's output as a new
// version of original and decides the group's primary.
//
// Until 2026-09-24 the op demoted the original, then created the output as
// explicit primary with no library_state and no book_file row. That broke the
// group two ways: when the original was not the group's primary, the output
// became a SECOND primary beside the real one; and the output itself could
// never be shown by ABS (which needs primary AND organized), so a transcoded
// primary hid the book. Now:
//
//   - The output inherits the original's library_state (it is written beside
//     the original), downgraded to "imported" when an organized original's
//     output would land outside the library root, and gets a book_file row
//     for its one file. That is what makes it eligible under the shared rule.
//   - It is created as explicit false, and the original is not demoted up
//     front.
//   - If the original held the group's primary role (explicit true, or it had
//     no group yet) and the output is eligible, the output takes the role
//     with versionprimary.Crown: replacing the original's format is the
//     point of the transcode. Otherwise versionprimary.EnsureSinglePrimary
//     decides, so an ineligible output never takes the primary from a copy
//     ABS can show, and a group whose primary was another member keeps it.
//
// When the output's book row cannot be created the original row is rewritten
// in place to the output (the fallback the op always had); it keeps its own
// flag and the group is handed to EnsureSinglePrimary, instead of being
// forced to true beside a possible other primary. inPlace reports that.
func recordTranscodedVersion(ctx context.Context, store transcodeVersionStore, original *database.Book,
	newID, outputPath string, bitrate int, rootDir string, logf func(level, msg string)) (newBook *database.Book, inPlace bool, err error) {
	// The original's role is read from the row under its lock, not from the
	// snapshot taken before the (long) transcode.
	wasPrimary := false
	origNotes := "Original format"
	//
	// Membership lock: the original's current group (the no-group sentinel
	// when it has none) and groupID, in one acquisition, across this write
	// only; the hand-off further down runs after the release.
	//
	// groupID is planned from the original's group, which was read before the
	// (long) transcode, so the locked write is refused
	// (ErrMembershipChanged) if the original changed group since; the plan is
	// then redone from a fresh read, at most three times.
	var groupID string
	var grouped *database.Book
	for attempt := 1; ; attempt++ {
		plannedGroup := ""
		if original.VersionGroupID != nil {
			plannedGroup = *original.VersionGroupID
		}
		if strings.TrimSpace(plannedGroup) != "" {
			groupID = plannedGroup
		} else {
			groupID = ulid.Make().String()
		}
		grouped, err = transcodeLockedGroupWrite(store, original.ID, plannedGroup, groupID, func(b *database.Book) error {
			wasPrimary = b.VersionGroupID == nil || *b.VersionGroupID == "" ||
				(b.IsPrimaryVersion != nil && *b.IsPrimaryVersion)
			b.VersionGroupID = &groupID
			b.VersionNotes = &origNotes
			return nil
		})
		if !errors.Is(err, versionprimary.ErrMembershipChanged) || attempt == 3 {
			break
		}
		fresh, rerr := store.GetBookByID(original.ID)
		if rerr != nil || fresh == nil {
			break
		}
		original = fresh
	}
	switch {
	case err != nil:
		logf("warn", fmt.Sprintf("Failed to update original book version info: %v", err))
	case grouped == nil:
		logf("warn", fmt.Sprintf("Failed to update original book version info: book %s no longer exists", original.ID))
	}
	if err != nil || grouped == nil {
		// The original was not put in groupID (its group kept changing, or
		// the write failed), so groupID is a stale or never-used plan: the
		// M4B record is created ungrouped rather than linked into it, and
		// the hand-offs below are no-ops for an empty group.
		groupID = ""
		err = nil
	}

	m4bFormat, aacCodec := "m4b", "aac"
	notPrimary := false
	m4bNotes := transcodedNotes
	var state *string
	if original.LibraryState != nil {
		st := *original.LibraryState
		if st == "organized" && (rootDir == "" || !pathutil.IsWithin(outputPath, rootDir)) {
			st = "imported"
		}
		state = &st
	}
	// newID is the caller's: it holds that id from before the book exists
	// (libraryTranscodeCore). Empty mints one (tests that hold nothing).
	if newID == "" {
		newID = ulid.Make().String()
	}
	nb := &database.Book{
		ID:                   newID,
		Title:                original.Title,
		FilePath:             outputPath,
		Format:               m4bFormat,
		Codec:                &aacCodec,
		Bitrate:              &bitrate,
		AuthorID:             original.AuthorID,
		SeriesID:             original.SeriesID,
		SeriesSequence:       original.SeriesSequence,
		Duration:             original.Duration,
		Narrator:             original.Narrator,
		Publisher:            original.Publisher,
		PrintYear:            original.PrintYear,
		AudiobookReleaseYear: original.AudiobookReleaseYear,
		ISBN10:               original.ISBN10,
		ISBN13:               original.ISBN13,
		ASIN:                 original.ASIN,
		Language:             original.Language,
		CoverURL:             original.CoverURL,
		LibraryState:         state,
		IsPrimaryVersion:     &notPrimary,
		VersionGroupID:       nonEmpty(groupID),
		VersionNotes:         &m4bNotes,
		// The M4B is the same book the user added, re-encoded: it lists as
		// added when the original was, not as a new book on AudioBooth's
		// Recently Added shelf (database.InheritedAddedAt).
		AddedAt: database.InheritedAddedAt(original),
	}
	if groupID == "" {
		// Ungrouped: no group to be a non-primary member of.
		nb.IsPrimaryVersion = nil
	}
	// The M4B record inherits the original's series link verbatim; a series
	// since deleted is not carried onto a new row, which the store would refuse
	// (and the transcode's record with it).
	database.DropDanglingSeriesRef(store, nb, "transcode.m4b-record")
	nb.InheritAudience(original)
	// The output is the same book, so it is credited exactly as the original is:
	// its ordered credits, or none when the original has none (a book the
	// credits backfill's guards hold, such as the owner's hands-off books, is
	// credited nobody on purpose, and CreateBook crediting AuthorID would give
	// the copy a credit the original lacks). A read that fails is not "none":
	// the record is created uncredited, with a warning, rather than crediting
	// AuthorID without knowing what the original holds; the credits backfill
	// lists it.
	if credits, cerr := store.GetBookAuthors(original.ID); cerr != nil {
		nb.NoDerivedCredit = true
		logf("warn", fmt.Sprintf("Could not read the original's author credits, the M4B record is created without any: %v", cerr))
	} else {
		nb.InheritCredits(credits)
	}
	if _, cerr := store.CreateBook(nb); cerr != nil {
		logf("warn", fmt.Sprintf("Failed to create M4B version record, updating original: %v", cerr))
		rewritten, updateErr := transcodeLockedGroupWrite(store, original.ID, groupID, groupID, func(b *database.Book) error {
			fallbackNotes := fmt.Sprintf("Transcoded to M4B (in-place, original was at %s)", b.FilePath)
			b.FilePath = outputPath
			b.Format = m4bFormat
			b.Codec = &aacCodec
			b.Bitrate = &bitrate
			if groupID != "" {
				b.VersionGroupID = &groupID
			}
			b.VersionNotes = &fallbackNotes
			return nil
		})
		if updateErr != nil {
			return nil, true, updateErr
		}
		if rewritten == nil {
			return nil, true, fmt.Errorf("transcode: book %s no longer exists; transcoded file left at %s", original.ID, outputPath)
		}
		// The same row, so it keeps the role it had: re-crowned when it was
		// the primary (demoting nobody else unless another member had also
		// been left primary), otherwise the group decides.
		if wasPrimary {
			handOffTranscodeGroup(ctx, store, groupID, original.ID, rootDir, true)
		} else {
			handOffTranscodeGroup(ctx, store, groupID, "", rootDir, false)
		}
		return rewritten, true, nil
	}

	createTranscodeFileRow(store, nb, outputPath, bitrate, logf)
	handOffTranscodeGroup(ctx, store, groupID, nb.ID, rootDir, wasPrimary && transcodeOutputCrownable(ctx, store, nb, groupID, rootDir))
	return nb, false, nil
}

// createTranscodeFileRow creates the book_file row of nb, the transcode output
// whose one file is outputPath. A failure is logged: the output then has no
// active file, so the primary rule keeps it from the primary, and the next scan
// of its folder adds the row.
func createTranscodeFileRow(store transcodeVersionStore, nb *database.Book, outputPath string, bitrate int, logf func(level, msg string)) {
	bf := &database.BookFile{
		ID:               ulid.Make().String(),
		BookID:           nb.ID,
		FilePath:         outputPath,
		OriginalFilename: filepath.Base(outputPath),
		Format:           "m4b",
		Codec:            "aac",
		BitrateKbps:      bitrate,
		TrackNumber:      1,
	}
	if fi, serr := os.Stat(outputPath); serr == nil {
		bf.FileSize = fi.Size()
	}
	// The transcode output is the new book's only file, so its duration is
	// the book's (copied from the original); failing that, a header read of
	// the output. Without it the row carried Duration 0 and ABS, summing row
	// durations, showed the transcoded version as a "0" book.
	known := bookfileaudio.Known{SingleFileBook: true}
	if nb.Duration != nil {
		known.BookDurationSec = *nb.Duration
	}
	bookfileaudio.EnsureDuration(bf, known, transcodeLog)
	if ferr := store.CreateBookFile(bf); ferr != nil {
		logf("warn", fmt.Sprintf("Failed to create the M4B version's file row: %v", ferr))
	}
}

// transcodeOutputCrownable reports whether nb, the output of a transcode whose
// original held the group's primary role, may take that role: replacing the
// original's format is the point of the transcode, but an output the primary
// rule finds ineligible is left to the group.
func transcodeOutputCrownable(ctx context.Context, store transcodeVersionStore, nb *database.Book, groupID, rootDir string) bool {
	loader := versionprimary.Loader{Files: store, Chapters: store, RootDir: rootDir}
	sig, lerr := loader.Load(ctx, nb, true)
	if lerr != nil {
		transcodeLog.Warn("transcode: reading signals of %s failed: %v", logger.SanitizeLogValue(nb.ID), lerr)
		return false
	}
	if reason := versionprimary.IneligibleReason(nb, sig); reason != "" {
		transcodeLog.Info("transcode: output %s not crowned (%s); version group %s decides its primary",
			logger.SanitizeLogValue(nb.ID), reason, logger.SanitizeLogValue(groupID))
		return false
	}
	return true
}

// finishInterruptedTranscode recognises a transcode an interrupted earlier run
// already wrote and recorded, and finishes it instead of transcoding again.
//
// recordTranscodedVersion creates the output's book row, then its file row,
// then hands the group's primary off. A run killed after the book row and
// before its end left that row behind, and a re-run transcoded again (up to
// the op's six hours) and created a SECOND version row for the same output
// file. The output's name is a function of the original's files, up to the
// _copyN it gets when the name was taken (transcode.PlannedOutputPath,
// transcode.IsOutputName), so a live member of the original's version group,
// other than the original, that has such a name and transcodedNotes is the
// earlier run's output: this adds its file row if it has none and runs the
// hand-off, and returns it. The notes matter: another edition in the group can
// own the planned name, and taking it for the output would crown it and report
// a conversion that never ran. It returns nil when there is no such member
// (nothing to finish), and an error only when the group could not be read.
//
// Not covered, by design: a run killed after ffmpeg wrote the output and
// before the book row was created leaves no row to recognise, so the re-run
// transcodes again and leaves that file where it is, under its own name
// (nothing proves whose it is, so it is not replaced); one whose CreateBook failed
// and rewrote the original row in place holds the path on the original itself,
// which this cannot tell from an original that already was that .m4b; and one
// whose group write failed created the output ungrouped, outside the group this
// looks in.
func finishInterruptedTranscode(ctx context.Context, store transcodeVersionStore, original *database.Book,
	bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, error) {
	if original.VersionGroupID == nil || strings.TrimSpace(*original.VersionGroupID) == "" {
		// recordTranscodedVersion puts the original in a group before it
		// creates the output, so an ungrouped original has no recorded output.
		return nil, nil
	}
	files, ferr := store.GetBookFiles(original.ID)
	if ferr != nil {
		files = nil // Transcode falls back to the book's own path the same way
	}
	plannedPath, perr := transcode.PlannedOutputPath(original, files)
	if perr != nil {
		// Transcode will fail on the same inputs and say why.
		return nil, nil
	}
	groupID := *original.VersionGroupID
	members, err := store.GetBooksByVersionGroup(groupID)
	if err != nil {
		return nil, fmt.Errorf("transcode: reading version group %s to look for an earlier run's output: %w", groupID, err)
	}
	var out *database.Book
	for i := range members {
		m := &members[i]
		if m.ID != original.ID && m.VersionNotes != nil && *m.VersionNotes == transcodedNotes &&
			transcode.IsOutputName(plannedPath, m.FilePath) {
			out = m
			break
		}
	}
	if out == nil {
		return nil, nil
	}
	logf("info", fmt.Sprintf("Book %s already has its M4B version %s at %s (an earlier run was interrupted after "+
		"recording it); finishing that run instead of transcoding again", original.ID, out.ID, out.FilePath))

	if have, gerr := store.GetBookFiles(out.ID); gerr != nil {
		logf("warn", fmt.Sprintf("Could not read the M4B version's file rows, leaving them as they are: %v", gerr))
	} else if len(have) == 0 {
		createTranscodeFileRow(store, out, out.FilePath, bitrate, logf)
	}

	// The original is not demoted before the hand-off, so one that still holds
	// the primary role is the case the first run would have crowned the output
	// in. One that no longer does (the first run's hand-off ran) leaves it to
	// the group, which then keeps what the hand-off decided.
	wasPrimary := original.IsPrimaryVersion != nil && *original.IsPrimaryVersion
	handOffTranscodeGroup(ctx, store, groupID, out.ID, rootDir, wasPrimary && transcodeOutputCrownable(ctx, store, out, groupID, rootDir))
	return out, nil
}

// handOffTranscodeGroup crowns keepID when crown is set, and otherwise runs
// EnsureSinglePrimary on gid. Best-effort: the transcode has committed; a
// failure is logged and left for version-group-primary-repair.
func handOffTranscodeGroup(ctx context.Context, store versionprimary.EnsureStore, gid, keepID, rootDir string, crown bool) {
	var (
		res versionprimary.HandoffResult
		err error
	)
	if crown {
		res, err = versionprimary.Crown(store, gid, keepID)
	} else {
		res, err = versionprimary.EnsureSinglePrimary(ctx, store, gid, versionprimary.Env{RootDir: rootDir})
	}
	if err != nil {
		transcodeLog.Warn("transcode: primary hand-off in version group %s failed: %v", logger.SanitizeLogValue(gid), err)
		return
	}
	transcodeLog.Info("transcode: version group %s primary %s (%s)",
		logger.SanitizeLogValue(gid), logger.SanitizeLogValue(res.PrimaryID), res.Outcome)
}

// transcodeLockedGroupWrite runs fn through ModifyBook on book id while
// holding the version-group locks of the group the book is in (the no-group
// sentinel when none) and groupID, the group fn puts it in, taken in one
// versionprimary.LockPlannedGroups acquisition and released on return.
// plannedGroup is the group the caller planned groupID from; a book no
// longer in it is refused (versionprimary.ErrMembershipChanged) before fn
// runs, and so is one that moves after the lock.
func transcodeLockedGroupWrite(store transcodeVersionStore, id, plannedGroup, groupID string, fn func(*database.Book) error) (*database.Book, error) {
	unlock, locked, err := versionprimary.LockPlannedGroups(store, nil, map[string]string{id: plannedGroup}, groupID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return store.ModifyBook(id, func(b *database.Book) error {
		if g, ok := locked[b.ID]; ok {
			if err := versionprimary.CheckMembership(b, g); err != nil {
				return err
			}
		}
		return fn(b)
	})
}

// nonEmpty returns &s, or nil for "" (no version group).
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
