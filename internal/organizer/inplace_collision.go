// file: internal/organizer/inplace_collision.go
// guid: df0b8ccd-c8b3-4b73-b9ab-89836b0d4c37

// Destination-conflict resolution for ReOrganizeInPlace.
//
// # The bug this closes
//
// ReOrganizeInPlace moves a book that already lives under RootDir to the path
// its current metadata computes. DL-2 (eade00f72) replaced a rename that
// silently OVERWROTE an occupied destination with moveExclusive, which refuses
// — correct, and deliberately not changed here. What DL-2 did not add was any
// resolution: every occupied destination became a hard "destination already
// exists — refusing to overwrite" error with no record, so the same pairs were
// retried on every scan (18,121 failure lines over 9,259 pairs in 72h of
// production logs), invisibly, because organize runs as a hook inside
// library.scan.
//
// # What happens now
//
// The occupant is classified with classifyDestination — the same helper the
// folder landing's adoptExistingDestination uses, so the in-place path and the
// out-of-root paths cannot disagree about what "the same file" means:
//
//   - same inode, or whole-file SHA-256 equal → ADOPT. The book is linked into
//     the occupant book's version group, which is left with one primary that can
//     be listed (see adoptPrimary). Nothing moves, no file or row is deleted,
//     and the source file stays where it is.
//   - same or near size (within 1%) but different bytes → the same recording
//     with rewritten tags is the usual cause. Adopt only when it is CONFIRMED:
//     both files carry a raw Chromaprint that matches AND durations agree
//     within max(2%, 60s). A fingerprint mismatch is a different recording
//     (suffix). No fingerprint on either side, or durations that disagree, is
//     "same_audio_unverified": both files and rows are left alone and a
//     durable skip is recorded, to be picked up once fingerprint coverage
//     improves.
//   - anything else → a genuinely different file. Organize's _copyN ladder
//     (nextAvailableTargetPath — the one scheme organize's single-file path and
//     the apply resolver in collision.go already share).
//
// Unlike collision.go's quarantine branch this never moves the losing source
// aside: the in-place source is a live library file with live book_file rows,
// and the version link keeps both reachable.
package organizer

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	ulid "github.com/oklog/ulid/v2"
	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptershape"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// Outcome categories for an organize that met an occupied destination, or was
// held back before trying. They are the keys of Stats.Collisions and of the
// scan op result's organize_outcomes map.
const (
	OutcomeAdopted              = "adopted"
	OutcomeAdoptedSameRecording = "adopted_same_recording"
	OutcomeSuffixed             = "suffixed"
	OutcomeSameAudioUnverified  = "same_audio_unverified"
	OutcomeFragmentCollapse     = "fragment_collapse"
	OutcomePlaceholderSkipped   = "placeholder_skipped"
	// OutcomeVersionGroupUnreadable counts non-primary books the filter held
	// back because their version group could not be read, so it could not tell
	// whether the group already has a primary. The next run retries them.
	OutcomeVersionGroupUnreadable = "version_group_unreadable"
	// OutcomeAlreadyPlaced counts organized library books whose metadata names
	// another path, left where they are by Request.KeepPlacedBooks.
	OutcomeAlreadyPlaced = "already_placed"
	// OutcomeCopyInTrash counts hidden books with no visible version left whose
	// version group has a member in the trash: organizing one would bring the
	// trashed book back.
	OutcomeCopyInTrash    = "copy_in_trash"
	OutcomeSkippedDurable = "skipped_durable"
	// OutcomeKeptListed is the durable skip of an adopted book that stayed its
	// group's primary, because the copy at its target cannot be listed. The
	// pair is not read again until one of them changes.
	OutcomeKeptListed = "kept_listed"
	// OutcomeUnreadableAudio counts books the filter held back under
	// Request.RequireReadableAudio: a book_file with a recorded duration-probe
	// failure, or no measured duration at all. Later runs offer them again; see
	// Request.RequireReadableAudio for what releases one.
	OutcomeUnreadableAudio = "unreadable_audio"
	// OutcomeNeedsMetadata counts books left where they are under
	// Request.RequireConfirmedMetadata: no match was applied to them and nobody
	// set their title, author or series.
	OutcomeNeedsMetadata = "needs_metadata"
	// OutcomeUnresolvedConflict covers occupied destinations this code does
	// not decide: a directory book meeting a non-empty directory, a byte-equal
	// occupant no other book row owns (nothing to link to), and two books that
	// already sit in DIFFERENT version groups (merging groups is its own
	// decision).
	OutcomeUnresolvedConflict = "unresolved_conflict"
)

// sameRecordingMinSimilarity is the WholeFileSimilarity floor for treating two
// fingerprints as the same recording. It is the identity threshold
// reconcile/itunes_heal.go uses (0.9), not dedup's fuzzy candidate threshold
// (fingerprint.FuzzyMinSimilarity, 0.80): a match here LINKS two rows, so it
// has to mean "same audio", not "worth a human's look".
const sameRecordingMinSimilarity = 0.90

// ErrDestinationConflictUnresolved is wrapped by every DestinationConflictError,
// so a caller that only needs "declined, not failed" (duplicates_ops counts
// ErrAuthorUnresolved the same way) can errors.Is on it.
var ErrDestinationConflictUnresolved = errors.New("organize: destination conflict left unresolved")

// DestinationConflictError is a deliberate refusal to move a book, with the
// outcome category it is counted under. It is not a failure: the files and
// rows are exactly as they were.
type DestinationConflictError struct {
	Category string
	Source   string
	Target   string
	Reason   string
}

func (e *DestinationConflictError) Error() string {
	return fmt.Sprintf("organize: %s: %s -> %s: %s", e.Category, e.Source, e.Target, e.Reason)
}

func (e *DestinationConflictError) Unwrap() error { return ErrDestinationConflictUnresolved }

// InPlaceResolution reports how ReOrganizeInPlace resolved an occupied
// destination. It rides Landing.Resolution so CommitLanding — the step that
// knows the operation id — can write the change-ledger rows.
type InPlaceResolution struct {
	Outcome        string
	OriginalTarget string
	FinalTarget    string

	// Adopt only: the occupant book this one was linked to, the group it
	// joined, and the prior values the ledger records.
	OccupantBookID      string
	VersionGroupID      string
	PriorVersionGroupID string
	PriorPrimary        string
	// NewPrimary is the book's flag once the group was settled.
	NewPrimary string
	// OccupantGroupSet is true when the occupant had no group and was given
	// VersionGroupID.
	OccupantGroupSet bool
	// OccupantPriorPrimary and OccupantNewPrimary are the occupant's flag
	// before the adopt and once the group was settled.
	OccupantPriorPrimary string
	OccupantNewPrimary   string
	// OccupantClearedMark is the merged-into mark removed from an occupant that
	// was made primary over the very book it said it was merged into.
	OccupantClearedMark string
}

func (r *InPlaceResolution) adopted() bool {
	return r != nil && (r.Outcome == OutcomeAdopted || r.Outcome == OutcomeAdoptedSameRecording)
}

// inPlaceDestLocks serializes destination-conflict decisions per destination
// DIRECTORY. The race it closes is stat → classify → pick _copyN → move: two
// workers moving different books onto one occupied target would otherwise both
// see "_copy1 free" and one would fail, or both would adopt against a group
// they each read before the other wrote. Keying on the directory rather than
// the file means every _copyN candidate of a target is covered by the same
// lock, so two workers can never choose the same suffixed name. moveExclusive
// (link(2)/EEXIST) stays the backstop against writers outside organize.
//
// Striped rather than a map of per-path mutexes so memory stays fixed over a
// library-scale run. This is a NEW lock, deliberately not organizeBooksHeld'
// pathMu, which guards the detection-only DEC-11 claim map and must not start
// serializing file I/O.
const inPlaceDestStripes = 256

var inPlaceDestLocks [inPlaceDestStripes]sync.Mutex

func lockInPlaceDestination(target string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(filepath.Clean(filepath.Dir(target))))
	mu := &inPlaceDestLocks[h.Sum32()%inPlaceDestStripes]
	mu.Lock()
	return mu.Unlock
}

// IsPlaceholderTitle reports whether title is empty or one of the system's own
// placeholders rather than a real title. Organizing such a book bakes the
// placeholder into a path that every other placeholder book computes too — the
// 2026-08-11 "848 books onto one path" collapse.
//
// The predicate itself lives in internal/authorname so internal/dedup can use
// the same one (dedup must not pair two books on a placeholder title); this
// wrapper keeps the organizer's exported name.
func IsPlaceholderTitle(title string) bool {
	return authorname.IsPlaceholderTitle(title)
}

// resolveOccupiedInPlace decides what to do about a destination that already
// exists. Callers hold lockInPlaceDestination(target). It returns the
// resolution for an adopt or a suffix, or a *DestinationConflictError (with a
// durable skip already recorded) for everything it declines.
func (orgSvc *Service) resolveOccupiedInPlace(book *database.Book, src, target string, srcInfo, dstLink os.FileInfo, log logger.Logger) (*InPlaceResolution, error) {
	res := &InPlaceResolution{OriginalTarget: target, FinalTarget: target}
	record := func(category, reason string) {
		orgSvc.recordOrganizeSkip(book, category, reason, src, srcInfo, target, dstLink)
	}
	decline := func(category, reason string) error {
		record(category, reason)
		return &DestinationConflictError{Category: category, Source: src, Target: target, Reason: reason}
	}

	if srcInfo.IsDir() || dstLink.IsDir() {
		return nil, decline(OutcomeUnresolvedConflict,
			"directory book or directory occupant: which tracks belong to which book is not decided here")
	}
	// Identity is about bytes, so follow a symlinked occupant.
	dstInfo, err := os.Stat(target)
	if err != nil || !dstInfo.Mode().IsRegular() {
		return nil, decline(OutcomeUnresolvedConflict, "occupant is not a readable regular file")
	}

	switch classifyDestination(src, target, srcInfo, dstInfo) {
	case destinationSame:
		return orgSvc.adopt(book, src, target, res, OutcomeAdopted, decline, record, log)
	case destinationNearSize:
		verdict, reason := orgSvc.sameRecording(book, src, target, srcInfo, dstInfo)
		switch verdict {
		case recordingConfirmed:
			return orgSvc.adopt(book, src, target, res, OutcomeAdoptedSameRecording, decline, record, log)
		case recordingUnverified:
			return nil, decline(OutcomeSameAudioUnverified, reason)
		}
		log.Debug("organize: %s vs %s: %s — suffixing", src, target, reason)
	}

	// A file that already holds one of the occupied name's _copyN names stays
	// there. Asking for the next free one would rename it on every run, because
	// its own name is taken by itself: _copy1 to _copy2, and back.
	if isCopyNameOf(src, target) {
		res.Outcome, res.FinalTarget = OutcomeSuffixed, src
		return res, nil
	}
	next, err := nextAvailableTargetPath(target)
	if err != nil {
		return nil, fmt.Errorf("cannot move %s -> %s: destination occupied by a different file and no free _copyN name: %w", src, target, err)
	}
	res.Outcome = OutcomeSuffixed
	res.FinalTarget = next
	return res, nil
}

// isCopyNameOf reports whether path is target with a _copyN suffix, the names
// nextAvailableTargetPath gives out.
func isCopyNameOf(path, target string) bool {
	ext := filepath.Ext(target)
	n, ok := strings.CutPrefix(path, strings.TrimSuffix(target, ext)+"_copy")
	if !ok {
		return false
	}
	n, ok = strings.CutSuffix(n, ext)
	if !ok {
		return false
	}
	i, err := strconv.Atoi(n)
	return err == nil && i > 0 && strconv.Itoa(i) == n
}

type recordingVerdict int

const (
	recordingUnverified recordingVerdict = iota
	recordingConfirmed
	recordingDifferent
)

// sameRecording decides whether a near-size, different-bytes occupant is the
// same recording as src. Confirmation needs BOTH a raw Chromaprint match and
// durations within max(2%, 60s); duration alone is never enough.
func (orgSvc *Service) sameRecording(book *database.Book, src, target string, srcInfo, dstInfo os.FileInfo) (recordingVerdict, string) {
	occupant, _ := orgSvc.db.GetBookByFilePath(target)
	if occupant == nil || occupant.ID == book.ID {
		return recordingUnverified, "no other book row owns the occupant, so its fingerprint cannot be read"
	}
	srcRow := orgSvc.bookFileAt(book.ID, src)
	occRow := orgSvc.bookFileAt(occupant.ID, target)
	if srcRow == nil || occRow == nil || len(srcRow.AcoustIDFingerprint) == 0 || len(occRow.AcoustIDFingerprint) == 0 {
		return recordingUnverified, "no Chromaprint fingerprint on one or both files; duration alone does not prove the same recording"
	}
	if !srcRow.HasCurrentPrint() || !occRow.HasCurrentPrint() {
		return recordingUnverified, "a fingerprint predates the 2026-09-19 decoder fix (not comparable); re-fingerprint to compare"
	}
	sim, err := fingerprint.WholeFileSimilarity(srcRow.AcoustIDFingerprint, occRow.AcoustIDFingerprint)
	if err != nil {
		return recordingUnverified, "fingerprint comparison failed: " + err.Error()
	}
	if sim < sameRecordingMinSimilarity {
		return recordingDifferent, fmt.Sprintf("fingerprints differ (similarity %.3f < %.2f)", sim, sameRecordingMinSimilarity)
	}
	a := fileDurationSec(srcRow, book, srcInfo.Size())
	b := fileDurationSec(occRow, occupant, dstInfo.Size())
	if a <= 0 || b <= 0 {
		return recordingUnverified, "fingerprints match but a duration is unknown"
	}
	if !durationsAgree(a, b) {
		return recordingUnverified, fmt.Sprintf("fingerprints match but durations disagree (%.0fs vs %.0fs)", a, b)
	}
	return recordingConfirmed, fmt.Sprintf("fingerprint similarity %.3f, durations %.0fs / %.0fs", sim, a, b)
}

// durationsAgree is the max(2%, 60s) tolerance.
func durationsAgree(a, b float64) bool {
	tol := math.Max(0.02*math.Max(a, b), 60)
	return math.Abs(a-b) <= tol
}

// fileDurationSec prefers the duration fpcalc measured while decoding (it is a
// probe of the actual audio), then the row's stored duration, then the book's.
// Stored durations go through NormalizeDurationSec because some rows hold
// milliseconds.
func fileDurationSec(bf *database.BookFile, b *database.Book, size int64) float64 {
	if bf.AcoustIDFingerprintDurationSec > 0 {
		return bf.AcoustIDFingerprintDurationSec
	}
	if sec, ok := bf.DurationSec(); ok {
		return float64(database.NormalizeDurationSec(size, sec))
	}
	if b != nil && b.Duration != nil && *b.Duration > 0 {
		return float64(database.NormalizeDurationSec(size, *b.Duration))
	}
	return 0
}

// bookFileAt returns bookID's row for path. GetBookFiles reads the full rows,
// including the fingerprint memdb strips from Core projections.
func (orgSvc *Service) bookFileAt(bookID, path string) *database.BookFile {
	files, err := orgSvc.db.GetBookFiles(bookID)
	if err != nil {
		return nil
	}
	for i := range files {
		if files[i].FilePath == path {
			return &files[i]
		}
	}
	return nil
}

// adopt links book into the version group of the book that owns target, then
// settles the group's primary outside the group locks (settlePrimary takes them
// itself) and reads back what the two rows ended up with, for the ledger.
func (orgSvc *Service) adopt(book *database.Book, src, target string, res *InPlaceResolution, outcome string, decline func(string, string) error, record func(string, string), log logger.Logger) (*InPlaceResolution, error) {
	res, err := orgSvc.adoptIntoOccupantGroup(book, src, target, res, outcome, decline)
	if err != nil {
		return nil, err
	}
	orgSvc.settlePrimary(res.VersionGroupID, log)

	if b, err := orgSvc.db.GetBookByID(book.ID); err == nil && b != nil {
		book.IsPrimaryVersion = b.IsPrimaryVersion
		res.NewPrimary = boolPtrString(b.IsPrimaryVersion)
	}
	if o, err := orgSvc.db.GetBookByID(res.OccupantBookID); err == nil && o != nil {
		res.OccupantNewPrimary = boolPtrString(o.IsPrimaryVersion)
	}
	if res.NewPrimary == "true" {
		// A primary is organized again on every run, and this one meets the same
		// occupant each time: both files would be read end to end every night.
		record(OutcomeKeptListed, fmt.Sprintf("book %s at the target holds the same audio but cannot be listed, so this copy stays the listed one where it is", res.OccupantBookID))
	}
	return res, nil
}

// adoptPrimary picks the primary of the group book and occupant end in. members
// are the group's rows now, without the two when they are not in it yet.
//
// A book is listed only through a primary that is fit to be one
// (versionprimary.Eligible), so a fit copy goes first: another member that is
// primary already, then the occupant, which holds the organized path, then
// book. An imported or merged-away occupant therefore never hides a listed book
// (issue #6170).
//
// With no fit copy the group keeps the live primary it has, else the occupant
// gets it, else book. "" means every copy is merged into some other book.
func (orgSvc *Service) adoptPrimary(book, occupant *database.Book, members []database.Book) (string, error) {
	alive := versionprimary.StoreAlive(orgSvc.db)
	// A mark saying the occupant was merged INTO book does not count against
	// it: it is removed when the occupant becomes the primary.
	occ := *occupant
	if derefString(occ.MergedIntoBookID) == book.ID {
		occ.MergedIntoBookID = nil
	}
	loader := versionprimary.Loader{Files: orgSvc.db, Chapters: orgSvc.db, RootDir: libroot.Dir()}
	fit := func(b *database.Book) (bool, error) {
		if !versionprimary.Electable(b, alive) {
			return false, nil
		}
		s, err := loader.Load(context.Background(), b, true)
		return err == nil && versionprimary.Eligible(b, s), err
	}

	var order []*database.Book
	for i := range members {
		m := &members[i]
		if m.ID != book.ID && m.ID != occ.ID && m.IsPrimaryVersion != nil && *m.IsPrimaryVersion {
			order = append(order, m)
		}
	}
	order = append(order, &occ, book)
	for _, b := range order {
		ok, err := fit(b)
		if err != nil {
			return "", err
		}
		if ok {
			return b.ID, nil
		}
	}
	for _, b := range order {
		if versionprimary.Electable(b, alive) {
			return b.ID, nil
		}
	}
	return "", nil
}

// adoptIntoOccupantGroup links book into the version group of the book that
// owns target, the way CreateOrganizedVersion links an organized copy, and
// gives the group the primary adoptPrimary picks. Both rows are written through
// modifyBook so a Core projection never wipes Author/Series.
func (orgSvc *Service) adoptIntoOccupantGroup(book *database.Book, src, target string, res *InPlaceResolution, outcome string, decline func(string, string) error) (*InPlaceResolution, error) {
	occupant, err := orgSvc.db.GetBookByFilePath(target)
	if err != nil || occupant == nil || occupant.ID == book.ID {
		return nil, decline(OutcomeUnresolvedConflict, "occupant holds this book's audio but no other book row owns it, so there is no version group to join")
	}
	occGroup := derefString(occupant.VersionGroupID)
	bookGroup := derefString(book.VersionGroupID)
	if occGroup != "" && bookGroup != "" && occGroup != bookGroup {
		return nil, decline(OutcomeUnresolvedConflict,
			fmt.Sprintf("book is already in version group %s and the occupant in %s; merging groups is a separate decision", bookGroup, occGroup))
	}
	group := occGroup
	if group == "" {
		group = bookGroup
	}
	minted := false
	if group == "" {
		group = ulid.Make().String()
		minted = true
	}

	// Membership lock: both books' current groups (the no-group sentinel
	// for an ungrouped one) and the group they end in, in one acquisition,
	// held across the primary read and both writes. Nothing below hands off
	// a primary; adopt settles the group after the locks are released. A book that moved since it was read above declines.
	unlockGroups, lockedGroups, lerr := versionprimary.LockBookGroups(orgSvc.db, []string{book.ID, occupant.ID}, group)
	if lerr != nil {
		return nil, decline(OutcomeUnresolvedConflict, fmt.Sprintf("could not lock the version groups: %v", lerr))
	}
	defer unlockGroups()
	// LockBookGroups returns the raw stored ids, as derefString reads them.
	if lockedGroups[book.ID] != bookGroup || lockedGroups[occupant.ID] != occGroup {
		return nil, decline(OutcomeUnresolvedConflict, "the book or its occupant changed version group while the adopt was being planned")
	}

	res.Outcome = outcome
	res.OccupantBookID = occupant.ID
	res.VersionGroupID = group
	res.PriorVersionGroupID = bookGroup
	res.FinalTarget = src // nothing moved

	// Every read the choice needs fails closed: guessing could hide the listed
	// copy, or leave the group with two primaries.
	var members []database.Book
	if !minted {
		var merr error
		if members, merr = orgSvc.db.GetBooksByVersionGroup(group); merr != nil {
			return nil, decline(OutcomeUnresolvedConflict,
				fmt.Sprintf("could not read version group %s to see whether it already has a primary: %v", group, merr))
		}
	}
	// book may be a projection read before the locks.
	stored, err := orgSvc.db.GetBookByID(book.ID)
	if err != nil || stored == nil {
		return nil, decline(OutcomeUnresolvedConflict, fmt.Sprintf("could not read the book again under the version group locks: %v", err))
	}
	occupant, err = orgSvc.db.GetBookByID(occupant.ID)
	if err != nil || occupant == nil {
		return nil, decline(OutcomeUnresolvedConflict, fmt.Sprintf("could not read the occupant again under the version group locks: %v", err))
	}
	primaryID, err := orgSvc.adoptPrimary(stored, occupant, members)
	if err != nil {
		return nil, decline(OutcomeUnresolvedConflict, fmt.Sprintf("could not tell which copy can be listed: %v", err))
	}
	res.PriorPrimary = boolPtrString(stored.IsPrimaryVersion)
	res.OccupantPriorPrimary = boolPtrString(occupant.IsPrimaryVersion)

	// The occupant is written first so the book is never left pointing at a
	// group its occupant is not in. If the book's own write then fails, the
	// occupant is put back: CommitLanding records change rows only for an
	// adopt that finished, so an unrolled occupant change would have none.
	priorOccGroup, priorOccPrimary := occupant.VersionGroupID, occupant.IsPrimaryVersion
	var priorOccMark *string
	occupantWritten := false
	occPrimary := primaryID == occupant.ID
	if occGroup == "" || boolPtrString(occupant.IsPrimaryVersion) != strconv.FormatBool(occPrimary) ||
		(occPrimary && derefString(occupant.MergedIntoBookID) == book.ID) {
		res.OccupantGroupSet = occGroup == ""
		if err := orgSvc.modifyBook(occupant.ID, func(b *database.Book) error {
			if err := versionprimary.CheckMembership(b, occGroup); err != nil {
				return err
			}
			b.VersionGroupID = &group
			b.IsPrimaryVersion = &occPrimary
			if occPrimary {
				// The occupant now stands for the group and book becomes its
				// version, so a mark saying the occupant was merged INTO book
				// is false. Left in place it made every job that skips retired
				// books skip the copy the library lists. A mark naming any
				// other book is not this adopt's to judge.
				if derefString(b.MergedIntoBookID) == book.ID {
					priorOccMark = b.MergedIntoBookID
					b.MergedIntoBookID = nil
				}
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("adopt %s into version group of %s: update occupant: %w", book.ID, occupant.ID, err)
		}
		occupantWritten = true
		res.OccupantClearedMark = derefString(priorOccMark)
	}

	bookPrimary := primaryID == book.ID
	res.NewPrimary, res.OccupantNewPrimary = strconv.FormatBool(bookPrimary), strconv.FormatBool(occPrimary)
	if err := orgSvc.modifyBook(book.ID, func(b *database.Book) error {
		if err := versionprimary.CheckMembership(b, bookGroup); err != nil {
			return err
		}
		b.VersionGroupID = &group
		b.IsPrimaryVersion = &bookPrimary
		return nil
	}); err != nil {
		if occupantWritten {
			if rbErr := orgSvc.modifyBook(occupant.ID, func(b *database.Book) error {
				b.VersionGroupID = priorOccGroup
				b.IsPrimaryVersion = priorOccPrimary
				if priorOccMark != nil {
					b.MergedIntoBookID = priorOccMark
				}
				return nil
			}); rbErr != nil {
				return nil, fmt.Errorf("adopt %s into version group %s: %w; restoring occupant %s also failed: %v", book.ID, group, err, occupant.ID, rbErr)
			}
		}
		return nil, fmt.Errorf("adopt %s into version group %s: %w", book.ID, group, err)
	}
	book.VersionGroupID = &group
	book.IsPrimaryVersion = &bookPrimary
	return res, nil
}

// recordOrganizeSkip persists the durable skip for a declined pair, keyed on
// the target and fingerprinted by BOTH files' size and mtime, so the pair is
// not re-attempted until one of them changes (see OrganizeCollisionBlocked).
func (orgSvc *Service) recordOrganizeSkip(book *database.Book, category, reason, src string, srcInfo os.FileInfo, target string, dstLink os.FileInfo) {
	rec := ApplyRenameFailure{
		BookID:       book.ID,
		Category:     category,
		TargetPath:   target,
		OccupantPath: target,
		SourcePath:   src,
		Reason:       reason,
	}
	var srcSize, dstSize int64
	if dstLink != nil {
		dstSize = dstLink.Size()
		rec.OccupantSize = dstSize
		rec.OccupantModUnix = dstLink.ModTime().Unix()
	}
	if srcInfo != nil {
		srcSize = srcInfo.Size()
		rec.SourceSize = srcSize
		rec.SourceModUnix = srcInfo.ModTime().Unix()
	}
	rec.Evidence = orgSvc.skipEvidence(book, src, target, srcSize, dstSize)
	RecordOrganizeCollisionSkip(orgSvc.db, rec)
}

// dirIsEmpty reports whether path is a directory with no entries. An empty
// directory at the target is not a conflict: rename(2) replaces it, which is
// what the in-place move always did.
func dirIsEmpty(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	// Readdirnames(1) on an empty directory returns io.EOF; any other error
	// is "cannot tell", which must not be mistaken for empty (that would send a
	// directory book into rename(2) against an occupied directory).
	names, err := f.Readdirnames(1)
	return len(names) == 0 && errors.Is(err, io.EOF)
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func boolPtrString(b *bool) string {
	if b == nil {
		return ""
	}
	if *b {
		return "true"
	}
	return "false"
}

// recordAdoptChanges writes the change-ledger rows for an adopt: an
// organize_skipped row naming the pair and outcome, and metadata_update rows
// carrying the prior version_group_id / is_primary_version of every row the
// adopt wrote. The revert engine classifies metadata_update rows for those two
// fields as record-only (undo/restorable.go, kept that way by c5e7a2786), so
// they are the record a manual reversal works from, not a one-click revert.
// No file was moved and no row was created or deleted, so there is nothing
// else to reverse.
func (orgSvc *Service) recordAdoptChanges(book *database.Book, r *InPlaceResolution, operationID string) {
	if operationID == "" {
		return
	}
	add := func(bookID, changeType, field, oldV, newV string) {
		orgSvc.recordChange(&database.OperationChange{
			ID:          ulid.Make().String(),
			OperationID: operationID,
			BookID:      bookID,
			ChangeType:  changeType,
			FieldName:   field,
			OldValue:    oldV,
			NewValue:    newV,
		})
	}
	add(book.ID, "organize_skipped", "file_path", r.OriginalTarget,
		fmt.Sprintf("%s: kept at %s as a version of book %s (version group %s)", r.Outcome, r.FinalTarget, r.OccupantBookID, r.VersionGroupID))
	add(book.ID, "metadata_update", "version_group_id", r.PriorVersionGroupID, r.VersionGroupID)
	add(book.ID, "metadata_update", "is_primary_version", r.PriorPrimary, r.NewPrimary)
	if r.OccupantGroupSet {
		add(r.OccupantBookID, "metadata_update", "version_group_id", "", r.VersionGroupID)
	}
	if r.OccupantNewPrimary != r.OccupantPriorPrimary {
		add(r.OccupantBookID, "metadata_update", "is_primary_version", r.OccupantPriorPrimary, r.OccupantNewPrimary)
	}
	if r.OccupantClearedMark != "" {
		add(r.OccupantBookID, "metadata_update", "merged_into_book_id", r.OccupantClearedMark, "")
	}
}

// detectFragmentCollapse returns bookID -> shared target for every in-library
// single-file book whose computed destination is also computed by another book
// from the SAME source directory: "Title - 1/12.mp3", "Title - 2/12.mp3", ...
// all carrying the title "Title". Moving the first and suffixing the rest would
// scatter one book's chapters as _copyN files; merging those rows is a separate
// decision (the fragment/consolidation ops), so none of them move.
//
// Target computation reads the store (author/series lookups), so it runs on a
// bounded pool sized to NumCPU. Each goroutine writes only its own index of
// targets, so no lock is needed; grouping happens after Wait.
func (orgSvc *Service) detectFragmentCollapse(ctx context.Context, books []database.Book) map[string]string {
	root := libroot.Dir()
	if root == "" || len(books) < 2 {
		return nil
	}
	exts := config.SupportedExtensionSet()
	targets := make([]string, len(books))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i := range books {
		b := &books[i]
		if !pathutil.IsWithin(b.FilePath, root) || !exts.MatchPath(b.FilePath) {
			continue
		}
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			if t, err := orgSvc.newOrganizer().GenerateTargetPath(b); err == nil && t != b.FilePath {
				targets[i] = t
			}
			return nil
		})
	}
	_ = g.Wait()

	// Two grouping keys. (source directory, target) catches "Title - 01.mp3"
	// and "Title - 02.mp3" side by side in one folder. (book folder,
	// normalised prefix) catches the one-chapter-per-folder layout, where each
	// chapter is alone in its own "<Book> - N" folder, so the first key never
	// groups them. reOrganizeInPlace also declines that layout from the source
	// path alone (declineChapterFolder), which covers siblings split across
	// batches; this key makes the batch count them before any worker runs.
	type key struct{ kind, a, b string }
	groups := make(map[key][]int)
	for i, t := range targets {
		if t == "" {
			continue
		}
		k := key{"dir", filepath.Dir(books[i].FilePath), t}
		groups[k] = append(groups[k], i)
		if parent, prefix, ok := chaptershape.IsChapterFolderFile(books[i].FilePath); ok {
			ck := key{"chapters", parent, chaptershape.NormPrefix(prefix)}
			groups[ck] = append(groups[ck], i)
		}
	}
	out := make(map[string]string)
	for _, idxs := range groups {
		if len(idxs) < 2 {
			continue
		}
		for _, i := range idxs {
			out[books[i].ID] = targets[i]
		}
	}
	return out
}

// recordFragmentCollapse records the durable skip for a fragment_collapse
// book. The pre-pass re-detects fragments every run anyway; the record is what
// makes the skip visible and clearable like every other declined pair.
func (orgSvc *Service) recordFragmentCollapse(book *database.Book, target string) {
	srcInfo, _ := os.Stat(book.FilePath)
	dstLink, _ := os.Lstat(target)
	orgSvc.recordOrganizeSkip(book, OutcomeFragmentCollapse,
		"several books from one source directory compute this destination; merging them is a separate decision",
		book.FilePath, srcInfo, target, dstLink)
}

// addCollision counts one outcome category. Callers hold the stats lock.
func (s *Stats) addCollision(category string, n int) {
	if n <= 0 || category == "" {
		return
	}
	if s.Collisions == nil {
		s.Collisions = make(map[string]int)
	}
	s.Collisions[category] += n
}

// formatCollisionTally renders "adopted=3 suffixed=1 ..." in a stable order.
func formatCollisionTally(c map[string]int) string {
	if len(c) == 0 {
		return ""
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, c[k]))
	}
	return strings.Join(parts, " ")
}

// declineChapterFolder refuses to move src when it sits in a
// one-chapter-per-folder layout (<Book>/<Book> - N/file, see
// internal/chaptershape). The folder name is the only place the chapter
// number lives: the scanner makes one single-file row per chapter folder, a
// single-file row has no track, and the default "{title} - {track:02d}" file
// pattern then drops " - NN", so every chapter computes the same target.
// Moving chapter 1 there and suffixing the rest would scramble the order, and
// cleanupEmptyParents would delete the emptied chapter folders, so it could
// not be undone. The layout is merged by the scanner's coalesce and the
// regroup ops, not here. Returns nil when src does not have the shape.
func (orgSvc *Service) declineChapterFolder(book *database.Book, src string, srcInfo os.FileInfo, target string) error {
	probe := src
	if srcInfo != nil && srcInfo.IsDir() {
		probe = filepath.Join(src, "_") // a directory book IS the chapter folder
	}
	if _, _, ok := chaptershape.IsChapterFolderFile(probe); !ok {
		return nil
	}
	reason := "source is one chapter of a book laid out one chapter per folder (<Book>/<Book> - N/); moving it would drop the chapter number its folder carries, so it stays until the chapters are merged"
	// Written once per (source, target): the check runs on every scan and the
	// record is informational (it is what the clear op lists).
	if rec, ok := loadDurableSkip(orgSvc.db, OrganizeCollisionSkipPrefix, book.ID); !ok ||
		rec.Category != OutcomeFragmentCollapse || rec.SourcePath != src || rec.TargetPath != target {
		dstLink, _ := os.Lstat(target)
		orgSvc.recordOrganizeSkip(book, OutcomeFragmentCollapse, reason, src, srcInfo, target, dstLink)
	}
	return &DestinationConflictError{Category: OutcomeFragmentCollapse, Source: src, Target: target, Reason: reason}
}

// skipEvidence summarises the database facts an in-place decision read: which
// book owns the occupant, both version groups, and whether each side has a
// fingerprint and a known duration. A durable skip stores it and
// OrganizeCollisionBlocked re-evaluates the pair when it changes. Size and
// mtime cannot see these: a fingerprint backfill or a version-group merge
// writes only rows, so without this a same_audio_unverified skip would never
// clear once fingerprints arrived.
func (orgSvc *Service) skipEvidence(book *database.Book, src, target string, srcSize, dstSize int64) string {
	var occ *database.Book
	var occRow *database.BookFile
	occID, occGroup := "", ""
	if o, _ := orgSvc.db.GetBookByFilePath(target); o != nil && o.ID != book.ID {
		occ, occID, occGroup = o, o.ID, derefString(o.VersionGroupID)
		occRow = orgSvc.bookFileAt(o.ID, target)
	}
	srcRow := orgSvc.bookFileAt(book.ID, src)
	hasFP := func(r *database.BookFile) bool { return r != nil && len(r.AcoustIDFingerprint) > 0 }
	durKnown := func(r *database.BookFile, b *database.Book, size int64) bool {
		return r != nil && fileDurationSec(r, b, size) > 0
	}
	return fmt.Sprintf("owner=%s;vg=%s|%s;fp=%t|%t;dur=%t|%t", occID, derefString(book.VersionGroupID), occGroup,
		hasFP(srcRow), hasFP(occRow), durKnown(srcRow, book, srcSize), durKnown(occRow, occ, dstSize))
}
