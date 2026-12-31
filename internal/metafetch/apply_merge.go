// file: internal/metafetch/apply_merge.go
// guid: 5727240f-d75d-41b2-a838-2da1bb575398

package metafetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// The same-record merge (MATCH-4): when a metadata apply leaves two or more
// books carrying the same external record, all but one are marked merged into
// the survivor. This file holds the election, the merge and its undo.
//
// Until 2026-12-22 the merge wrote merged_into_book_id with no history row, so
// undo-last-apply put the applied fields back and left the books merged, and
// the survivor kept whatever metadata it had even when the copy merged into it
// was the better described one.

// match4Log is MATCH-4's logger.New printf-style logger.
var match4Log = logger.New("metafetch.match4")

// match4Candidate is one book of a metadata-source-hash cluster as the
// survivor choice sees it.
type match4Candidate struct {
	book     database.Book
	files    int
	eligible bool
	tier     int
	// unit is the version group id, or "book:<id>" for an ungrouped book.
	// Books of one unit are versions of each other and never duplicates.
	unit string
}

// match4Better orders two cluster candidates. When rank is true (some
// candidate in the cluster is eligible) the versionprimary signals come
// first: an eligible copy, then the better content tier. Then most book_files,
// the better metadata, the earliest created_at (nil last), and the lowest id so
// the answer is deterministic.
//
// Metadata ranks below the file count on purpose: a stray chapter with a full
// description must not beat the whole book it came from. A survivor that lost
// on metadata is filled from the copies merged into it instead
// (fillMergeSurvivor).
func match4Better(a, b *match4Candidate, rank bool) bool {
	if rank {
		if a.eligible != b.eligible {
			return a.eligible
		}
		if a.tier != b.tier {
			return a.tier > b.tier
		}
	}
	if a.files != b.files {
		return a.files > b.files
	}
	if as, bs := versionprimary.MetadataScore(&a.book), versionprimary.MetadataScore(&b.book); as != bs {
		return as > bs
	}
	ac, bc := a.book.CreatedAt, b.book.CreatedAt
	switch {
	case ac != nil && bc != nil && !ac.Equal(*bc):
		return ac.Before(*bc)
	case ac != nil && bc == nil:
		return true
	case ac == nil && bc != nil:
		return false
	}
	return a.book.ID < b.book.ID
}

// checkMetadataSourceHashDuplicates auto-flags any existing non-merged book
// that shares the same metadata_source_hash as bookID (MATCH-4): every book
// outside the survivor's version group gets merged_into_book_id set to the
// survivor.
//
// Two rules changed on 2026-09-24, after prod showed 146 version groups
// whose organized library copy had been merged into its own unorganized
// source (the organize pair: equal file counts, the source created first, so
// "most files, then earliest" always kept the source ABS cannot list):
//
//   - Members of one version group are versions of each other by design, not
//     duplicates, so they are never flagged against each other. A cluster
//     whose books all sit in one group writes nothing.
//   - The survivor is chosen with versionprimary's signals when any candidate
//     is eligible (live, organized, every file present under the library
//     root): eligible first, then content tier, then the old rule. When no
//     candidate is eligible the old rule alone decides, as before.
//
// Books whose own ASINs differ are never merged (differentASINs): the hash
// says which record a book was last matched from, and an ASIN edited since
// leaves it stale.
//
// Every read the election depends on is completed BEFORE any book is
// demoted, and a failure on any of them aborts the whole cluster with an
// error and no write. Until 2026-09-11 a GetBookFiles error was scored as
// zero files — the same score a book with no files gets — so a transient
// read error on the book that actually had the most files made it lose the
// election, and every other book in the cluster (itself included) was then
// demoted to a primary chosen on bad data, with no log line saying why.
//
// The merge itself is mergeSameRecord: journaled under its own history batch,
// so undo-last-apply reverses it (batchID is the apply that caused it). The
// whole election runs under a per-hash lock: two applies in one cluster could
// otherwise each pick the other's book and merge both away.
func (mfs *Service) checkMetadataSourceHashDuplicates(bookID, hash, batchID string) error {
	defer lockSameRecord(hash)()
	matches, err := mfs.db.GetBooksByMetadataSourceHash(hash)
	if err != nil {
		return fmt.Errorf("MATCH-4 metadata-source-hash lookup for book %s: %w", bookID, err)
	}

	// Build the full set of non-merged books sharing this hash; ensure bookID is included.
	allMap := make(map[string]database.Book, len(matches)+1)
	ids := map[string]bool{bookID: true}
	for _, b := range matches {
		ids[b.ID] = true
	}
	// Each row is read whole: the lookup may answer from memdb, whose rows
	// leave out the long text columns the metadata score counts.
	for id := range ids {
		b, err := mfs.db.GetBookByID(id)
		if err != nil {
			return fmt.Errorf("MATCH-4 load book %s for the primary election: %w", id, err)
		}
		if b != nil {
			allMap[id] = *b
		}
	}

	applied, ok := allMap[bookID]
	if ok {
		for id, b := range allMap {
			if differentASINs(&applied, &b) {
				delete(allMap, id)
			}
		}
	}

	if len(allMap) < 2 {
		return nil // no duplicates
	}

	// Score first, decide second: a read error on ANY candidate aborts the
	// election before a primary is chosen, so it can never be mistaken for a
	// book that legitimately has zero files. The chapter probe is not run
	// here (this is the metadata-apply path); a single m4b's chapter count
	// comes from the chapter table.
	loader := versionprimary.Loader{Files: mfs.db, Chapters: mfs.db, RootDir: libroot.Dir()}
	cands := make([]match4Candidate, 0, len(allMap))
	units := map[string]bool{}
	anyEligible := false
	for id, b := range allMap {
		files, err := mfs.db.GetBookFiles(id)
		if err != nil {
			return fmt.Errorf("MATCH-4 count files for book %s in hash cluster %s: %w", id, hash, err)
		}
		sig, err := loader.Load(context.Background(), &b, true)
		if err != nil {
			return fmt.Errorf("MATCH-4 rank book %s in hash cluster %s: %w", id, hash, err)
		}
		c := match4Candidate{book: b, files: len(files), eligible: versionprimary.Eligible(&b, sig), tier: versionprimary.Tier(sig), unit: "book:" + id}
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			c.unit = *b.VersionGroupID
		}
		anyEligible = anyEligible || c.eligible
		units[c.unit] = true
		cands = append(cands, c)
	}
	if len(units) < 2 {
		return nil // every candidate is a version of the same book
	}

	best := 0
	for i := 1; i < len(cands); i++ {
		if match4Better(&cands[i], &cands[best], anyEligible) {
			best = i
		}
	}
	survivor := cands[best]
	// A hand-picked apply may target a book already in the trash or merged
	// away (ApplyOptions.AllowRetired). Merging live copies into it would hide
	// every copy of the work.
	if survivor.book.IsRetired() {
		match4Log.Warn("MATCH-4 book %s ranks first in hash cluster %s but is retired; nothing merged into it",
			logger.SanitizeLogValue(survivor.book.ID), logger.SanitizeLogValue(hash))
		return nil
	}
	var losers []database.Book
	for i := range cands {
		if cands[i].unit != survivor.unit && !differentASINs(&survivor.book, &cands[i].book) {
			losers = append(losers, cands[i].book)
		}
	}
	if len(losers) == 0 {
		return nil
	}
	sort.Slice(losers, func(i, j int) bool { return losers[i].ID < losers[j].ID })
	return mfs.mergeSameRecord(bookID, batchID, hash, survivor.book.ID, losers)
}

// differentASINs reports whether a and b each carry an ASIN and not the same
// one. A missing or malformed ASIN says nothing.
func differentASINs(a, b *database.Book) bool {
	if a.ASIN == nil || b.ASIN == nil {
		return false
	}
	x, okX := metadata.CanonicalASIN(*a.ASIN)
	y, okY := metadata.CanonicalASIN(*b.ASIN)
	return okX && okY && x != y
}

// historyFieldApply is the field name of rows about a whole apply rather than
// one Book column.
const historyFieldApply = "apply"

const (
	mergeHistorySource   = "same-record merge"
	historyFieldMerged   = "merged_into_book_id"
	historyFieldPrimary  = "is_primary_version"
	mergeUndoFieldSource = "undo-merge"
)

// mergeSet is one same-record merge as its marker rows describe it.
type mergeSet struct {
	// ApplyBatch is the history batch of the apply that caused the merge, on
	// AppliedBook.
	ApplyBatch  string   `json:"apply_batch,omitempty"`
	AppliedBook string   `json:"applied_book"`
	Survivor    string   `json:"survivor"`
	Merged      []string `json:"merged"`
}

// books is every book the merge has history on, each once.
func (s mergeSet) books() []string {
	out := append([]string{s.Survivor}, s.Merged...)
	if !slices.Contains(out, s.AppliedBook) {
		out = append(out, s.AppliedBook)
	}
	return out
}

// sameRecordLocks serializes elections per metadata_source_hash, by stripe.
var sameRecordLocks [64]sync.Mutex

func lockSameRecord(hash string) (unlock func()) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(hash))
	mu := &sameRecordLocks[h.Sum32()%uint32(len(sameRecordLocks))]
	mu.Lock()
	return mu.Unlock
}

// errMergeRowChanged: a book changed between the election and its merge.
var errMergeRowChanged = errors.New("the book changed since the survivor was chosen")

// mergeSameRecord marks losers merged into survivorID and fills the survivor's
// empty fields from them.
//
// The marker rows go first, so a merge that stops part way is still one undo
// can find. After that every book is written, then recorded, and a book whose
// history cannot be recorded is put back: the merge is a side effect nobody
// asked for by name, so it never stands without a way to undo it.
func (mfs *Service) mergeSameRecord(appliedID, applyBatch, hash, survivorID string, losers []database.Book) error {
	set := mergeSet{ApplyBatch: applyBatch, AppliedBook: appliedID, Survivor: survivorID}
	for i := range losers {
		set.Merged = append(set.Merged, losers[i].ID)
	}
	payload, err := json.Marshal(set)
	if err != nil {
		return fmt.Errorf("describe merge into %s: %w", survivorID, err)
	}
	value, batchID, at := string(payload), "merge-"+newApplyBatchID(), time.Now()
	for _, id := range set.books() {
		if err := mfs.db.RecordMetadataChange(&database.MetadataChangeRecord{
			BookID: id, Field: historyFieldApply, NewValue: &value,
			ChangeType: database.ChangeTypeApplyMergeSet, Source: mergeHistorySource, ChangedAt: at, BatchID: batchID,
		}); err != nil {
			return fmt.Errorf("record merge into %s on %s; nothing merged: %w", survivorID, id, err)
		}
	}

	var errs []error
	var donors []*database.Book
	for i := range losers {
		merged, err := mfs.mergeOne(survivorID, hash, batchID, &losers[i])
		switch {
		case errors.Is(err, errMergeRowChanged):
			match4Log.Info("MATCH-4 left book %s alone: %s", logger.SanitizeLogValue(losers[i].ID), logger.SanitizeLogValue(err.Error()))
		case err != nil:
			errs = append(errs, err)
		default:
			donors = append(donors, merged)
			match4Log.Info("MATCH-4 auto-flagged book %s as merged into primary %s (hash %s)",
				logger.SanitizeLogValue(losers[i].ID), logger.SanitizeLogValue(survivorID), logger.SanitizeLogValue(hash))
		}
	}
	if len(donors) > 0 {
		if err := mfs.fillMergeSurvivor(survivorID, batchID, donors); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// mergeOne points one book at the survivor, if it still is the book the
// election ranked, and returns it as written.
func (mfs *Service) mergeOne(survivorID, hash, batchID string, ranked *database.Book) (*database.Book, error) {
	var before *database.Book
	after, err := mfs.db.ModifyBook(ranked.ID, func(row *database.Book) error {
		if row.IsSoftDeleted() != ranked.IsSoftDeleted() || derefStr(row.MetadataSourceHash) != hash ||
			derefStr(row.MergedIntoBookID) != derefStr(ranked.MergedIntoBookID) ||
			derefStr(row.VersionGroupID) != derefStr(ranked.VersionGroupID) {
			return errMergeRowChanged
		}
		var snapErr error
		if before, snapErr = database.SnapshotBook(row); snapErr != nil {
			return snapErr
		}
		primary := false
		row.MergedIntoBookID, row.IsPrimaryVersion = &survivorID, &primary
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("merge book %s into %s: %w", ranked.ID, survivorID, err)
	}
	if after == nil {
		return nil, fmt.Errorf("merge book %s into %s: %w", ranked.ID, survivorID, errMergeRowChanged)
	}
	if err := mfs.recordFieldRows(before, after, nil, nil, mergeHistorySource, batchID, database.ChangeTypeApplyMerge); err != nil {
		return nil, errors.Join(fmt.Errorf("merge book %s into %s not recorded, put back: %w", ranked.ID, survivorID, err),
			mfs.putBack(before, after))
	}
	return after, nil
}

// fillMergeSurvivor fills the survivor's empty fields from the books merged
// into it, best described first. A field that holds a real value, or that the
// user locked, is never changed (the owner's carry-over rule, versionprimary's
// carryover.go). Unlike a version group's carry-over the books here hold the
// same external record, so the fields that describe that record, its series and
// its author included, are carried too.
func (mfs *Service) fillMergeSurvivor(survivorID, batchID string, donors []*database.Book) error {
	sort.SliceStable(donors, func(i, j int) bool {
		return versionprimary.MetadataScore(donors[i]) > versionprimary.MetadataScore(donors[j])
	})
	credits, authorID, err := mfs.fillMergeAuthor(survivorID, donors)
	if err != nil {
		return err
	}
	var before *database.Book
	narratorsBefore, narratorsKnown := mfs.readNarratorCredits(survivorID)
	after, err := mfs.db.ModifyBook(survivorID, func(row *database.Book) error {
		if row.IsRetired() {
			return database.ErrSkipBookWrite
		}
		locks, lockErr := database.LoadFieldLocks(mfs.db, survivorID)
		if lockErr != nil {
			return lockErr
		}
		var snapErr error
		if before, snapErr = database.SnapshotBook(row); snapErr != nil {
			return snapErr
		}
		locks.Apply(row, func(b *database.Book) {
			for _, d := range donors {
				versionprimary.ApplyCarryOverWhere(b, d, FilledString)
				carryRecordFields(b, d, locks)
			}
			if authorID != nil {
				id := *authorID
				b.AuthorID, b.Author = &id, nil
			}
		})
		changed, diffErr := database.ChangedBookFields(before, row)
		if diffErr != nil {
			return diffErr
		}
		if len(changed) == 0 {
			before = nil
			return database.ErrSkipBookWrite
		}
		database.MarkTagChanges(before, row, credits.Changed())
		return nil
	})
	if err == nil && after == nil {
		err = errMergeRowChanged
	}
	if err != nil {
		mfs.revertAuthorCredits(survivorID, credits, err)
		return fmt.Errorf("fill merge survivor %s: %w", survivorID, err)
	}
	if before == nil {
		if !credits.Changed() {
			return nil
		}
		before = after
	}
	if err := mfs.recordFieldRows(before, after, credits, mfs.narratorCreditsAfter(survivorID, narratorsBefore, narratorsKnown), mergeHistorySource, batchID, database.ChangeTypeApplyMerge); err != nil {
		mfs.revertAuthorCredits(survivorID, credits, err)
		return errors.Join(fmt.Errorf("fields filled on merge survivor %s not recorded, put back: %w", survivorID, err),
			mfs.putBack(before, after))
	}
	return nil
}

// carryRecordFields fills dst's empty columns that ApplyCarryOver leaves out
// because it also serves books that are not the same record: the numbers and
// flags of the record, and its series. A series link and its position move
// together, or the position alone into the series dst is already in.
func carryRecordFields(dst, donor *database.Book, locks database.FieldLocks) {
	carryNumber(&dst.AudiobookReleaseYear, donor.AudiobookReleaseYear)
	carryNumber(&dst.PrintYear, donor.PrintYear)
	carryNumber(&dst.PageCount, donor.PageCount)
	carryNumber(&dst.AudibleRuntimeMin, donor.AudibleRuntimeMin)
	carryFlag(&dst.Abridged, donor.Abridged)
	carryFlag(&dst.Explicit, donor.Explicit)
	if !FilledString(dst.SeriesSecondary) && FilledString(donor.SeriesSecondary) {
		dst.SeriesSecondary = copyStr(donor.SeriesSecondary)
		dst.SeriesSecondaryPosition = copyStr(donor.SeriesSecondaryPosition)
	}
	if donor.SeriesID == nil || locks.Locked(database.FieldKeySeriesName) || locks.Locked(database.FieldKeySeriesPosition) {
		return
	}
	if dst.SeriesID == nil {
		dst.SeriesID, dst.Series = copyIntPtr(donor.SeriesID), nil
	}
	if eqIntPtr(dst.SeriesID, donor.SeriesID) && dst.SeriesSequence == nil && !FilledString(dst.SeriesPositionRaw) {
		dst.SeriesSequence = copyIntPtr(donor.SeriesSequence)
		dst.SeriesPositionRaw = copyStr(donor.SeriesPositionRaw)
	}
}

func carryNumber(dst **int, donor *int) {
	if !FilledInt(*dst) && FilledInt(donor) {
		*dst = copyIntPtr(donor)
	}
}

func carryFlag(dst **bool, donor *bool) {
	if *dst == nil && donor != nil {
		v := *donor
		*dst = &v
	}
}

func copyStr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// fillMergeAuthor gives a survivor with no real author ("Unknown Author", or
// none at all) the author credits of the first donor that has one. It returns
// the credits it changed and the author_id to set, both nil when it did
// nothing. A survivor credited to anyone real keeps its credits.
func (mfs *Service) fillMergeAuthor(survivorID string, donors []*database.Book) (*AuthorCredits, *int, error) {
	survivor, err := mfs.db.GetBookByID(survivorID)
	if err != nil {
		return nil, nil, fmt.Errorf("read merge survivor %s: %w", survivorID, err)
	}
	if survivor == nil || survivor.IsRetired() {
		return nil, nil, nil
	}
	locks, err := database.LoadFieldLocks(mfs.db, survivorID)
	if err != nil {
		return nil, nil, err
	}
	if locks.Locked(database.FieldKeyAuthorName) {
		return nil, nil, nil
	}
	cur, err := mfs.db.GetBookAuthors(survivorID)
	if err != nil {
		return nil, nil, fmt.Errorf("read authors of merge survivor %s: %w", survivorID, err)
	}
	real, err := mfs.anyRealAuthor(survivor, cur)
	if err != nil || real {
		return nil, nil, err
	}
	for _, d := range donors {
		join, err := mfs.db.GetBookAuthors(d.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("read authors of merged book %s: %w", d.ID, err)
		}
		real, err := mfs.anyRealAuthor(d, join)
		if err != nil {
			return nil, nil, err
		}
		if !real {
			continue
		}
		if len(join) == 0 {
			join = []database.BookAuthor{{AuthorID: *d.AuthorID, Role: "author"}}
		}
		next := make([]database.BookAuthor, len(join))
		for i, ba := range join {
			ba.BookID = survivorID
			next[i] = ba
		}
		primary := next[0].AuthorID
		if d.AuthorID != nil {
			primary = *d.AuthorID
		}
		var before []database.BookAuthor
		after, err := mfs.db.ModifyBookAuthors(survivorID, func(now []database.BookAuthor) ([]database.BookAuthor, error) {
			if !sameAuthorCredits(now, cur) {
				return nil, database.ErrSkipBookAuthorsWrite
			}
			before = append([]database.BookAuthor{}, now...)
			return next, nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("fill authors of merge survivor %s: %w", survivorID, err)
		}
		if before == nil {
			return nil, nil, nil // credited by someone else meanwhile
		}
		return &AuthorCredits{Before: before, After: after}, &primary, nil
	}
	return nil, nil, nil
}

// anyRealAuthor reports whether the book's author column or any credit in join
// names someone other than a placeholder.
func (mfs *Service) anyRealAuthor(b *database.Book, join []database.BookAuthor) (bool, error) {
	ids := make([]int, 0, len(join)+1)
	if b.AuthorID != nil {
		ids = append(ids, *b.AuthorID)
	}
	for _, ba := range join {
		ids = append(ids, ba.AuthorID)
	}
	for _, id := range ids {
		a, err := mfs.db.GetAuthorByID(id)
		if err != nil {
			return false, fmt.Errorf("read author %d of %s: %w", id, b.ID, err)
		}
		if a != nil && !authorname.IsPlaceholderAuthor(a.Name) {
			return true, nil
		}
	}
	return false, nil
}

// putBack undoes one write of this file whose history was not recorded: each
// field it changed goes back while it still holds what was written.
func (mfs *Service) putBack(before, after *database.Book) error {
	fields, err := database.ChangedBookFields(before, after)
	if err != nil {
		return err
	}
	_, err = mfs.db.ModifyBook(after.ID, func(row *database.Book) error {
		since, err := database.ChangedBookFields(after, row)
		if err != nil {
			return err
		}
		mine := slices.DeleteFunc(slices.Clone(fields), func(f string) bool { return slices.Contains(since, f) })
		if len(mine) == 0 {
			return database.ErrSkipBookWrite
		}
		for _, f := range mine {
			// Rendered, as undo restores it: the store reads a nil description
			// as "not loaded" and keeps the stored text.
			old, err := database.RenderBookField(before, f)
			if err != nil {
				return err
			}
			if err := database.RestoreRenderedBookField(row, f, old); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("put back %s on %s: %w", strings.Join(fields, ", "), after.ID, err)
	}
	return nil
}

// coverForMergeSurvivor downloads a cover for the survivor when the book it was
// just downloaded for has been merged into one that has none. The download runs
// after the merge, so the fill could not carry it.
func (mfs *Service) coverForMergeSurvivor(merged *database.Book, coverURL string) {
	id := derefStr(merged.MergedIntoBookID)
	if id == "" {
		return
	}
	survivor, err := mfs.db.GetBookByID(id)
	if err != nil || survivor == nil || survivor.IsRetired() || FilledString(survivor.CoverURL) {
		return
	}
	mfs.saveCover(id, coverURL, false)
}

// liveMerge is a merge found in a book's history that has not been undone
// there.
type liveMerge struct {
	batchID string
	at      time.Time
	set     mergeSet
}

// liveMerges returns the merges in history not undone on this book, newest
// first.
func liveMerges(history []database.MetadataChangeRecord) []liveMerge {
	undone := map[string]bool{}
	for i := range history {
		if history[i].Field == historyFieldApply && history[i].ChangeType == ChangeTypeApplyUndo {
			undone[history[i].BatchID] = true
		}
	}
	var out []liveMerge
	for i := range history {
		r := &history[i]
		if r.ChangeType != database.ChangeTypeApplyMergeSet || undone[r.BatchID] || r.NewValue == nil {
			continue
		}
		m := liveMerge{batchID: r.BatchID, at: r.ChangedAt}
		if err := json.Unmarshal([]byte(*r.NewValue), &m.set); err != nil {
			applyHistoryLog.Error("merge %s on %s: unreadable marker: %v", r.BatchID, logger.SanitizeLogValue(r.BookID), err)
			continue
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.After(out[j].at) })
	return out
}

// undoneBatches is the set of batches an undo row names.
func undoneBatches(history []database.MetadataChangeRecord) map[string]bool {
	undone := map[string]bool{}
	for _, r := range history {
		if r.ChangeType == ChangeTypeApplyUndo && r.BatchID != "" {
			undone[r.BatchID] = true
		}
	}
	return undone
}

// isMergeRow reports a row a same-record merge recorded.
func isMergeRow(r *database.MetadataChangeRecord) bool {
	return r.ChangeType == database.ChangeTypeApplyMerge || r.ChangeType == database.ChangeTypeApplyMergeSet
}

// undoMerges undoes each merge on every book it touched and reports into res.
func (mfs *Service) undoMerges(merges []liveMerge, res *UndoApplyResult) error {
	var errs []error
	for _, m := range merges {
		errs = append(errs, mfs.undoMerge(m, res))
	}
	return errors.Join(errs...)
}

// undoMerge takes one merge back: the fields filled on the survivor, then the
// merge pointer and primary flag of each book merged into it. Every field is
// the same compare-and-set as any other undo, so one changed since is left. The
// merge is marked undone only once every book went through: after a store error
// on one of them, a second undo started on any book goes over them all again.
func (mfs *Service) undoMerge(m liveMerge, res *UndoApplyResult) error {
	var errs []error
	for _, id := range m.set.books() {
		if err := mfs.undoMergeOn(id, m, res); err != nil {
			errs = append(errs, fmt.Errorf("undo merge %s on %s: %w", m.batchID, id, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	now := time.Now()
	for _, id := range m.set.books() {
		if err := mfs.db.RecordMetadataChange(&database.MetadataChangeRecord{
			BookID: id, Field: historyFieldApply, ChangeType: ChangeTypeApplyUndo,
			Source: mergeUndoFieldSource, ChangedAt: now, BatchID: m.batchID,
		}); err != nil {
			applyHistoryLog.Warn("undo merge %s: marking it undone on %s failed: %v", m.batchID, logger.SanitizeLogValue(id), err)
		}
	}
	return nil
}

func (mfs *Service) undoMergeOn(id string, m liveMerge, res *UndoApplyResult) error {
	book, err := mfs.db.GetBookByID(id)
	if err != nil {
		return err
	}
	isLoser := slices.Contains(m.set.Merged, id)
	switch {
	case book == nil:
		res.leftMerged(isLoser, id, "the book no longer exists")
		return nil
	case isLoser && book.IsSoftDeleted():
		// Restoring it from the trash clears the pointer.
		res.leftMerged(isLoser, id, "the book is in the trash; restore it from there")
		return nil
	}
	history, err := mfs.db.GetBookChangeHistory(id, 1<<30)
	if err != nil {
		return fmt.Errorf("read change history: %w", err)
	}
	var rows []database.MetadataChangeRecord
	for _, r := range history {
		if r.BatchID == m.batchID && r.ChangeType == database.ChangeTypeApplyMerge {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil // never got as far as this book
	}
	crowned, err := mfs.otherExplicitPrimary(book)
	if err != nil {
		return err
	}
	if crowned != "" {
		// Another version became the group's primary after the merge; giving
		// this one its flag back would leave the group with two.
		rows = slices.DeleteFunc(rows, func(r database.MetadataChangeRecord) bool { return r.Field == historyFieldPrimary })
	}
	one, err := mfs.undoRows(id, m.batchID, mergeHistorySource, mergeUndoFieldSource, rows, history, nil)
	if err != nil || !isLoser {
		return err
	}
	switch {
	case slices.Contains(one.Reverted, historyFieldMerged):
		res.Unmerged = append(res.Unmerged, id)
	case !slices.Contains(one.AlreadyRestored, historyFieldMerged):
		res.leftMerged(isLoser, id, "it has been merged elsewhere since")
	}
	return nil
}

// otherExplicitPrimary returns another live member of the book's version group
// explicitly flagged primary, or "". Right after a merge the group has none
// among the merged books, so one found here was chosen since.
func (mfs *Service) otherExplicitPrimary(b *database.Book) (string, error) {
	group := derefStr(b.VersionGroupID)
	if group == "" {
		return "", nil
	}
	members, err := mfs.db.GetBooksByVersionGroup(group)
	if err != nil {
		return "", fmt.Errorf("read version group %s: %w", group, err)
	}
	for i := range members {
		o := &members[i]
		if o.ID != b.ID && !o.IsSoftDeleted() && o.IsPrimaryVersion != nil && *o.IsPrimaryVersion {
			return o.ID, nil
		}
	}
	return "", nil
}

// leftMerged records why a book merged away was not separated again.
func (r *UndoApplyResult) leftMerged(isLoser bool, id, why string) {
	if !isLoser {
		return
	}
	if r.LeftMerged == nil {
		r.LeftMerged = map[string]string{}
	}
	r.LeftMerged[id] = why
}
