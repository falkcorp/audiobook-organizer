// file: internal/books/store/pebble_store_bookfiles.go
// guid: bee03868-fbc4-48b0-9c9a-11180e19779e

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// getBookFileByID fetches a BookFile by its primary key (book_file:<bookID>:<fileID>).
func (s *PebbleStore) getBookFileByID(bookID, fileID string) (*BookFile, error) {
	f, _, err := s.loadBookFileRowAt(bookFileKey(bookID, fileID), false)
	return f, err
}

// deleteBookFileSecondaryIndexes removes PID, path, and acoustid secondary
// index entries from the batch for the given BookFile. The store pointer
// is used to read the LSH meta-row from the committed DB state — Pebble's
// non-indexed batch can't satisfy that lookup itself.
func (s *PebbleStore) deleteBookFileSecondaryIndexes(batch *GatedBatch, f *BookFile) error {
	// Delete book_file_id secondary index.
	if f.ID != "" {
		if err := batch.Delete([]byte(fmt.Sprintf("book_file_id:%s", f.ID)), nil); err != nil {
			return err
		}
	}

	if f.ITunesPersistentID != "" {
		pidKey := []byte(fmt.Sprintf("book_file_pid:%s", f.ITunesPersistentID))
		if f.Retired {
			// A retired row must never delete the key of the live row that
			// took over its PID: delete only an entry that is its own.
			if err := s.deleteSingleOwnerIndexIfOwned(batch, pidKey, f); err != nil {
				return err
			}
		} else if err := batch.Delete(pidKey, nil); err != nil {
			return err
		}
	}

	// book_file_path is single-owner too: two rows at one path (or two paths
	// whose CRCs collide) share one entry naming whichever wrote last. Deleting
	// it unconditionally on the other row's update left GetBookFileByPath
	// returning nothing while the owner still sat at the path, so delete only
	// an entry that points at this row, as for the hash indexes below.
	if f.FilePath != "" {
		if err := s.deleteSingleOwnerIndexIfOwned(batch, []byte(fmt.Sprintf("book_file_path:%s", bookFilePathCRC(f.FilePath))), f); err != nil {
			return err
		}
	}

	// The two content-hash indexes are NOT unique: identical files share a
	// hash, and the entry holds whichever row wrote it last. Deleting it
	// unconditionally on one row's update dropped the other row's lookup, so
	// delete only an entry that points at this row.
	if f.FileHash != "" {
		if err := s.deleteSingleOwnerIndexIfOwned(batch, []byte(fmt.Sprintf("book_file_hash:%s", f.FileHash)), f); err != nil {
			return err
		}
	}

	if f.OriginalFileHash != "" && f.OriginalFileHash != f.FileHash {
		if err := s.deleteSingleOwnerIndexIfOwned(batch, []byte(fmt.Sprintf("book_file_orig_hash:%s", f.OriginalFileHash)), f); err != nil {
			return err
		}
	}

	// Delete secondary index for each non-empty fingerprint segment.
	for _, seg := range [7]string{f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2, f.AcoustIDSeg3,
		f.AcoustIDSeg4, f.AcoustIDSeg5, f.AcoustIDSeg6} {
		if seg != "" {
			acoustKey := []byte(fmt.Sprintf("book_file_acoustid:%s", seg))
			if f.Retired {
				if err := s.deleteSingleOwnerIndexIfOwned(batch, acoustKey, f); err != nil {
					return err
				}
			} else if err := batch.Delete(acoustKey, nil); err != nil {
				return err
			}
		}
	}

	// LSH index — best-effort delete via the fpidx_meta side-table.
	if err := deleteFingerprintLSHIndexesByIDWithStore(s, batch, f.ID); err != nil {
		return err
	}
	return nil
}

// deleteSingleOwnerIndexIfOwned stages the deletion of a single-owner index
// entry (a content hash, or book_file_path) only when it holds f's
// "<bookID>:<fileID>" reference (the value writeBookFileSecondaryIndexes
// stores). An entry owned by another row with the same key is left alone.
//
// The entry is read through the batch first. A multi-row batch (a batch
// upsert, a bulk move or delete) can already have pointed the entry at another
// row earlier in the same batch while the committed value still names f;
// deleting on the committed value dropped that row's fresh entry at commit.
// Every book_file batch that reaches here is an indexed batch for that reason.
// Pebble's Batch.Get answers from the batch alone, so a key the batch has not
// touched falls back to the committed state.
func (s *PebbleStore) deleteSingleOwnerIndexIfOwned(batch *GatedBatch, key []byte, f *BookFile) error {
	val, found, err := s.hashIndexValue(batch, key)
	if err != nil || !found {
		return err
	}
	if val != f.BookID+":"+f.ID {
		return nil
	}
	return batch.Delete(key, nil)
}

// hashIndexValue reads key through batch when it is indexed, then from the
// committed state. found is false when neither holds the key.
func (s *PebbleStore) hashIndexValue(batch *GatedBatch, key []byte) (val string, found bool, err error) {
	if batch.Indexed() {
		v, closer, gerr := batch.Get(key)
		if gerr == nil {
			val = string(v)
			closer.Close()
			return val, true, nil
		}
		if gerr != pebble.ErrNotFound {
			return "", false, gerr
		}
	}
	v, closer, gerr := s.db.Get(key)
	if gerr == pebble.ErrNotFound {
		return "", false, nil
	}
	if gerr != nil {
		return "", false, gerr
	}
	val = string(v)
	closer.Close()
	return val, true, nil
}

// LookupAcoustIDCandidates returns BookFile IDs whose LSH subprints collide
// with fp on ≥ fingerprint.LSHMinBandHits bands. Sorted by hit-count desc,
// capped at maxCandidates. Empty fp ⇒ ([], nil).
func (s *PebbleStore) LookupAcoustIDCandidates(fp []byte, maxCandidates int) ([]string, error) {
	if len(fp) == 0 {
		return nil, nil
	}
	subs, bands, err := fingerprint.Subprints(fp)
	if err != nil {
		return nil, err
	}
	if len(subs) == 0 {
		return nil, nil
	}
	if maxCandidates <= 0 {
		maxCandidates = 200
	}

	hits := make(map[string]int, 256)
	for i := range subs {
		// Iterate fpidx:<band><subprint>:* — the trailing ':' anchors us at
		// the start of the per-(band,subprint) range; upper bound is the
		// next subprint by lexicographic order.
		lower := lshIndexKey(bands[i], subs[i], "")
		upper := append([]byte{}, lower...)
		// Bump the last byte (':') to ';' to form the exclusive upper bound.
		upper[len(upper)-1] = ';'
		iter, ierr := s.db.NewIter(&pebble.IterOptions{
			LowerBound: lower,
			UpperBound: upper,
		})
		if ierr != nil {
			return nil, ierr
		}
		for iter.First(); iter.Valid(); iter.Next() {
			key := iter.Key()
			// key = fpidx:<band:1><subprint:8>:<bookFileID>
			// id starts after prefix(6) + 1 + 8 + 1 = 16
			if len(key) <= 16 {
				continue
			}
			id := string(key[16:])
			hits[id]++
		}
		_ = iter.Close()
	}

	type scoredID struct {
		id  string
		hit int
	}
	scored := make([]scoredID, 0, len(hits))
	for id, n := range hits {
		if n < fingerprint.LSHMinBandHits {
			continue
		}
		scored = append(scored, scoredID{id, n})
	}
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].hit != scored[j].hit {
			return scored[i].hit > scored[j].hit
		}
		return scored[i].id < scored[j].id
	})
	if len(scored) > maxCandidates {
		scored = scored[:maxCandidates]
	}
	out := make([]string, len(scored))
	for i, s := range scored {
		out[i] = s.id
	}
	return out, nil
}

// HasLSHIndex reports whether a BookFile has an LSH meta entry that matches
// the current LSHIndexVersion. Returns false for missing entries AND for
// entries written by an older index version, so the build op rewrites stale
// rows whenever LSHIndexVersion or LSHBandCount changes.
func (s *PebbleStore) HasLSHIndex(bookFileID string) bool {
	val, closer, err := s.db.Get(lshMetaKey(bookFileID))
	if err != nil {
		return false
	}
	defer closer.Close()
	return len(val) > 0 && val[0] == fingerprint.LSHIndexVersion
}

// stagePIDTransfer guarantees that at most one book_file row carries a given
// iTunes persistent ID, staging the whole transfer INTO the caller's batch.
//
// If `file` carries a non-empty PID already held by a DIFFERENT row, ownership is
// TRANSFERRED to `file`: the prior owner's row is rewritten with its PID fields
// cleared and its secondary indexes rebuilt, all as operations on `batch`. Only
// itunes_persistent_id and itunes_path are touched — never an audio file, never
// the prior row's other data. A no-op (nil, nil) when the PID is empty or already
// uniquely owned by this same row.
//
// WHY THIS TAKES A BATCH. This replaced enforceBookFilePIDUniqueness, which did
// the transfer through a per-row clear-the-PID call (since removed) that went
// through UpdateBookFile — and that commits a batch of its OWN. Both callers ran it BEFORE committing their own write, so a failure
// anywhere after it (marshal, batch.Set, or the commit) left the prior owner's PID
// erased while the row meant to take it was never stored: a PID lost by BOTH rows,
// silently. Staging into the caller's batch makes the transfer land exactly when
// the row taking the PID lands, or not at all.
//
// ORDERING IS LOAD-BEARING. This stages a Delete of book_file_pid:<PID>, and the
// caller stages a Set of that same key for `file`. Pebble applies batch operations
// in sequence order, not key order, so the caller MUST call this BEFORE writing
// `file`'s own secondary indexes. Reversing the two deletes the index just written
// and the PID resolves to nothing.
//
// SAFE TO REWRITE THE PRIOR ROW WHOLESALE because it comes from getBookFileByID,
// a direct Pebble read of the primary key — the full stored value, not the slim
// memdb projection. UpdateBookFile needs preserve-on-nil guards for
// AcoustIDFingerprint and IntroTranscription precisely because its caller may hand
// it a stripped row; here the struct written back IS the stored row, so those
// guards would be no-ops. Do not repoint this at a memdb read.
//
// The returned prior owner (nil when nothing transferred) is the caller's to
// refresh in memdb and recompute AFTER a successful commit. This function performs
// no post-commit side effects, because nothing is committed when it returns.
func (s *PebbleStore) stagePIDTransfer(batch *GatedBatch, file *BookFile) (*BookFile, []byte, error) {
	if file == nil || file.ITunesPersistentID == "" {
		return nil, nil, nil
	}
	prior, priorRaw, err := s.getBookFileByPIDRaw(file.ITunesPersistentID)
	if err != nil {
		return nil, nil, fmt.Errorf("stagePIDTransfer: PID-uniqueness lookup for %q: %w", file.ITunesPersistentID, err)
	}
	if prior == nil || prior.ID == file.ID {
		return nil, nil, nil // unowned, or already owned by this same row
	}
	if prior.Retired {
		// A retired row holds the PID key only because no live row carried the
		// PID (RetireBookFiles hands the key to a live row when there is one).
		// The row taking it now is live: it simply claims the key, and the
		// retired row is left exactly as it was, PID field included.
		return nil, nil, nil
	}

	// Drop the prior owner's indexes (book_file_pid:<PID> among them) before its
	// row is rewritten, exactly as UpdateBookFile does.
	if err := s.deleteBookFileSecondaryIndexes(batch, prior); err != nil {
		return nil, nil, fmt.Errorf("stagePIDTransfer: drop indexes of prior owner %s: %w", prior.ID, err)
	}

	prior.ITunesPersistentID = ""
	prior.ITunesPath = ""
	prior.stampUpdatedAt(time.Now())

	data, err := marshalBookFileDropSegs(prior)
	if err != nil {
		return nil, nil, fmt.Errorf("stagePIDTransfer: marshal prior owner %s: %w", prior.ID, err)
	}
	priorKey := []byte(fmt.Sprintf("book_file:%s:%s", prior.BookID, prior.ID))
	if err := batch.Set(priorKey, data, nil); err != nil {
		return nil, nil, fmt.Errorf("stagePIDTransfer: rewrite prior owner %s: %w", prior.ID, err)
	}
	// Rebuilds every index except book_file_pid, which is skipped now that the PID
	// is empty — that is what releases the PID for `file` to claim.
	if err := writeBookFileSecondaryIndexes(batch, prior); err != nil {
		return nil, nil, fmt.Errorf("stagePIDTransfer: reindex prior owner %s: %w", prior.ID, err)
	}

	slog.Info("book_file PID uniqueness: transferred to new row",
		"pid", file.ITunesPersistentID, "priorOwner", prior.ID, "priorBook", prior.BookID,
		"newFile", file.ID, "newBook", file.BookID)
	return prior, priorRaw, nil
}

// CreateBookFile stores a new BookFile, generating a ULID if the ID is empty.
// It writes the primary key book_file:<bookID>:<fileID> and secondary indexes
// for iTunes PID and file path (when non-empty) atomically in a single batch.
func (s *PebbleStore) CreateBookFile(file *BookFile) error {
	// Re-staged when a row it rewrites (a prior PID owner) vanished after it
	// was read: the re-read then finds no prior owner and the create proceeds
	// without the transfer. A missing owner book is final (ErrBookFileOwnerMissing).
	var err error
	for range maxStageRetries {
		if err = s.createBookFileAttempt(file); !errors.Is(err, errBookFileRowVanished) || errors.Is(err, ErrBookFileOwnerMissing) {
			return err
		}
	}
	return fmt.Errorf("CreateBookFile %s: %w: %w", file.ID, ErrBookFileConflict, err)
}

func (s *PebbleStore) createBookFileAttempt(file *BookFile) error {
	if err := refuseRetiredInsert(file); err != nil {
		return err
	}
	// CONS-18: repair millisecond-valued durations at the write chokepoint so no
	// ingest path can re-create the ms/seconds corruption (CONS-16).
	normalizeBookFileDuration(file)
	normalizeDurationStage(file) // a new row has nothing to merge with, so the pair is made consistent here

	if file.ID == "" {
		id, err := newULID()
		if err != nil {
			return err
		}
		file.ID = id
	}

	now := time.Now()
	if file.CreatedAt.IsZero() {
		file.CreatedAt = now
	}
	file.UpdatedAt = now

	// PID uniqueness invariant (2026-07-23): a book_file iTunes persistent ID must
	// identify exactly ONE row. Version-split copies (internal/organizer/service.go,
	// internal/metafetch/service_apply.go) do `newBF := bf`, carrying the PID onto
	// the new organized primary while the demoted original keeps it too — producing
	// the duplicate ("shared_skipped") PIDs the census found. Transfer ownership to
	// THIS new row by clearing the PID from any prior owner. Only the
	// itunes_persistent_id DB field moves; no audio file is touched. The new
	// (organized) row is the one a relocate repoints the ITL track at, so it is the
	// correct owner. See docs/specs/2026-07-23-itunes-2way-sync-continuation-findings.md.
	//
	// The transfer is STAGED into this row's own batch rather than committed
	// separately, so the prior owner loses the PID only if this row is stored and
	// takes it. It must run before writeBookFileSecondaryIndexes below, which sets
	// the same book_file_pid key this deletes; see stagePIDTransfer.
	batch := s.db.NewIndexedBatch()

	priorPIDOwner, priorPIDRaw, err := s.stagePIDTransfer(batch, file)
	if err != nil {
		batch.Close()
		return err
	}

	// T020: drop AcoustIDSeg0..6 from the stored value via a copy; the
	// original struct is preserved for writeBookFileSecondaryIndexes and
	// UpsertBookFileToMemDB below.
	data, err := marshalBookFileDropSegs(file)
	if err != nil {
		batch.Close()
		return err
	}

	key := []byte(fmt.Sprintf("book_file:%s:%s", file.BookID, file.ID))
	if err := batch.Set(key, data, nil); err != nil {
		batch.Close()
		return err
	}

	if err := writeBookFileSecondaryIndexes(batch, file); err != nil {
		batch.Close()
		return err
	}

	// Under the book's owner stripe, refusing a row for a book that has no
	// row (book_delete_owns_files.go): that row would be born orphaned. The
	// prior PID owner's row is rewritten by this batch too, so its key is
	// re-checked under its own book's stripe, and compared with the bytes it
	// was read as.
	var rewrite []bookFileRewrite
	if priorPIDOwner != nil {
		rewrite = []bookFileRewrite{bookFileUnchanged(bookFileKey(priorPIDOwner.BookID, priorPIDOwner.ID), priorPIDRaw)}
	}
	durErr := s.commitBookFileBatch(batch, nil, []string{file.BookID}, rewrite)
	if !bookFileApplied(durErr) {
		return durErr
	}
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "create_book_file")
	s.UpsertBookFileToMemDB(file)
	// Recompute book-level Duration/FileSize aggregates now that a file was added.
	// Best-effort: the file write already committed; don't fail on aggregate errors.
	s.notifyBookFileChange(file.BookID)
	// The prior PID owner's row changed in the same commit, so refresh it too.
	// Its aggregates cannot have moved (clearing a PID touches neither Duration nor
	// FileSize), but the recompute is kept because the per-row PID clear this
	// replaced (it went through UpdateBookFile) did exactly this, and dropping it is
	// an optimisation to make on its own
	// terms rather than a silent rider on an atomicity fix.
	if priorPIDOwner != nil {
		s.UpsertBookFileToMemDB(priorPIDOwner)
		if priorPIDOwner.BookID != file.BookID {
			s.notifyBookFileChange(priorPIDOwner.BookID)
		}
	}
	return durErr
}

// BatchCreateBookFiles stores several new BookFiles in one atomic batch and
// recomputes each affected book's aggregates ONCE.
//
// WHY THIS EXISTS: callers that create a book's files in a loop pay
// RecomputeBookAggregates per row, and each recompute re-reads the book's entire
// file set — so an N-file book costs 1+2+...+N reads. Production log attribution
// measured a single such loop (maintenance relink) at 92.1% of all attributed
// recomputes. One recompute per book after the write deletes that amplification.
//
// SEMANTICS ARE CreateBookFile's, NOT BatchUpsertBookFiles': every row here is
// created. There is deliberately no match-by-path or match-by-PID step, so a
// caller that may be re-running over rows that already exist must check first —
// relinkOne does exactly that, re-reading GetBookFiles under the write path
// before it builds anything. Using this where an upsert was meant produces
// duplicate rows, not updates.
//
// The write is atomic: on any error nothing is committed and no book is
// recomputed, so a partial failure cannot leave aggregates describing rows that
// were never stored.
//
// That claim was FALSE when first written (#2866). The PID-uniqueness step went
// through a per-row clear-the-PID call (since removed) that commits a batch of
// its own, so a failure on row K
// discarded this batch while rows 1..K-1 had already stripped the PID off their
// prior owners — lost by the old row and never gained by the new one. It held only
// because the sole caller (relink's ShapeDirectory loop) builds rows via
// buildBookFileFor, which sets no ITunesPersistentID, so the transfer never ran.
// stagePIDTransfer now stages that work into THIS batch, so the claim is true for
// a caller that does supply PIDs.
func (s *PebbleStore) BatchCreateBookFiles(files []*BookFile) error {
	return s.partitionedBookFileWrite(files, nil, func(fs []*BookFile, _ []bool) (*stagedBookFileRows, error) {
		return s.batchCreateBookFilesAttempt(fs)
	})
}

// batchCreateBookFilesAttempt is one staging pass of BatchCreateBookFiles. It
// returns the staged rows grouped by owner book, so partitionedBookFileWrite
// can refuse exactly the rows of an owner that turned out to be missing.
func (s *PebbleStore) batchCreateBookFilesAttempt(files []*BookFile) (*stagedBookFileRows, error) {
	if len(files) == 0 {
		return nil, nil
	}

	now := time.Now()
	batch := s.db.NewIndexedBatch()

	// Books whose aggregates this batch invalidates, in first-touched order.
	affectedBooks := make([]string, 0, len(files))
	seenBooks := make(map[string]struct{}, len(files))

	// stagePIDTransfer resolves the prior owner via a COMMITTED read,
	// so it cannot see a row staged earlier in this same batch. Two rows sharing a
	// PID would therefore both pass and both be written, silently breaking the very
	// invariant that function exists to hold. Track PIDs within the call and refuse
	// rather than create a second owner.
	seenPIDs := make(map[string]string, len(files))

	staged := make([]*BookFile, 0, len(files))
	// Prior PID owners rewritten by this batch. They need the same post-commit
	// memdb refresh the staged rows get; nothing else in this loop tracks them.
	var clearedPriorOwners []*BookFile
	priorRawFor := map[string][]byte{} // stored bytes each prior owner was read as
	priorFor := map[string]*BookFile{}
	for _, file := range files {
		if file == nil {
			continue
		}
		if err := refuseRetiredInsert(file); err != nil {
			batch.Close()
			return nil, err
		}

		// CONS-18: repair millisecond-valued durations at the write chokepoint, as
		// every other ingest path does.
		normalizeBookFileDuration(file)
		normalizeDurationStage(file)

		if file.ID == "" {
			id, err := newULID()
			if err != nil {
				batch.Close()
				return nil, err
			}
			file.ID = id
		}
		if file.CreatedAt.IsZero() {
			file.CreatedAt = now
		}
		file.UpdatedAt = now

		// A row with no BookID belongs to no book. It would still be written, under
		// the key "book_file::<id>", and then be invisible to GetBookFiles and
		// counted in no aggregate. CreateBookFile at least reaches
		// RecomputeBookAggregates("") and logs "book not found, skipping"; this path
		// suppressed even that and returned nil. Refuse instead: it is a caller bug,
		// it is cheap to detect, and silence is the worst of the three options.
		if file.BookID == "" {
			batch.Close()
			return nil, fmt.Errorf("BatchCreateBookFiles: row %s has an empty BookID; a book_file must belong to a book", file.ID)
		}

		if file.ITunesPersistentID != "" {
			if prior, dup := seenPIDs[file.ITunesPersistentID]; dup {
				batch.Close()
				return nil, fmt.Errorf("BatchCreateBookFiles: iTunes persistent ID %q appears on two rows in one batch (%s and %s); "+
					"a PID must identify exactly one row", file.ITunesPersistentID, prior, file.ID)
			}
			seenPIDs[file.ITunesPersistentID] = file.ID
		}

		// Transfers the PID from any prior COMMITTED owner, staged INTO this batch
		// so the transfer and the row taking the PID commit together. Must precede
		// this row's writeBookFileSecondaryIndexes below, which re-Sets the same
		// book_file_pid key; see stagePIDTransfer.
		prior, priorRaw, err := s.stagePIDTransfer(batch, file)
		if err != nil {
			batch.Close()
			return nil, err
		}
		if prior != nil {
			priorFor[string(bookFileKey(prior.BookID, prior.ID))] = file
			priorRawFor[string(bookFileKey(prior.BookID, prior.ID))] = priorRaw
			// Deliberately NOT added to affectedBooks. Taking a PID away rewrites
			// only ITunesPersistentID and ITunesPath; RecomputeBookAggregates
			// derives Duration and FileSize, neither of which those fields feed.
			// So a recompute of the prior owner's book is guaranteed to find no
			// change and take the Debug early return -- after re-reading that
			// book's entire file set. One wasted full read per PID-carrying row,
			// inside the method whose whole purpose is coalescing recomputes.
			// The memdb refresh below is what the prior owner actually needs.
			clearedPriorOwners = append(clearedPriorOwners, prior)
		}

		// T020: drop AcoustIDSeg0..6 from the stored value via a copy; the original
		// struct is preserved for the memdb upsert below.
		data, err := marshalBookFileDropSegs(file)
		if err != nil {
			batch.Close()
			return nil, err
		}

		key := []byte(fmt.Sprintf("book_file:%s:%s", file.BookID, file.ID))
		if err := batch.Set(key, data, nil); err != nil {
			batch.Close()
			return nil, err
		}
		if err := writeBookFileSecondaryIndexes(batch, file); err != nil {
			batch.Close()
			return nil, err
		}

		if _, ok := seenBooks[file.BookID]; !ok && file.BookID != "" {
			seenBooks[file.BookID] = struct{}{}
			affectedBooks = append(affectedBooks, file.BookID)
		}
		staged = append(staged, file)
	}

	if len(staged) == 0 {
		batch.Close()
		return nil, nil
	}
	byOwner := make(map[string][]*BookFile, len(affectedBooks))
	for _, f := range staged {
		byOwner[f.BookID] = append(byOwner[f.BookID], f)
	}
	priorKeys := make([]bookFileRewrite, 0, len(clearedPriorOwners))
	for _, pr := range clearedPriorOwners {
		k := bookFileKey(pr.BookID, pr.ID)
		priorKeys = append(priorKeys, bookFileUnchanged(k, priorRawFor[string(k)]))
	}

	// Every staged row is new, so every book in affectedBooks must exist,
	// checked under their owner stripes; prior PID owners' rows are rewritten
	// and re-checked, unchanged since they were read (book_delete_owns_files.go).
	durErr := s.commitBookFileBatch(batch, nil, affectedBooks, priorKeys)
	if !bookFileApplied(durErr) {
		return &stagedBookFileRows{byOwner: byOwner, byRewriteKey: priorFor}, durErr
	}

	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "batch_create_book_files")
	for _, file := range staged {
		s.UpsertBookFileToMemDB(file)
	}
	// Prior PID owners were rewritten by the same commit, so their memdb rows are
	// stale in exactly the way the staged rows' would be. This upsert is the whole
	// of what they need: their aggregates cannot have changed (see above), so they
	// are intentionally absent from affectedBooks and get no recompute.
	for _, prior := range clearedPriorOwners {
		s.UpsertBookFileToMemDB(prior)
	}

	// ONE recompute per affected book, not one per row — the whole point of this
	// method. Best-effort like every other caller: the rows are committed, and a
	// failure to refresh a derived aggregate must not be reported as a failed write.
	s.notifyBookFileChanges(affectedBooks)
	return &stagedBookFileRows{byOwner: byOwner, byRewriteKey: priorFor}, durErr
}

// UpdateBookFile replaces an existing BookFile, cleaning up stale secondary
// indexes when the PID or path changes.
func (s *PebbleStore) UpdateBookFile(id string, file *BookFile) error {
	return s.updateBookFile(id, file, bookFileMergeReplace, true, nil)
}

// ErrBookAggregatesRecompute marks an UpdateBookFiles error from a book's
// aggregate recompute (the rows were written; the book's totals may be stale),
// so a caller can tell it apart from a row failure or a cancel with errors.Is.
var ErrBookAggregatesRecompute = errors.New("book aggregate recompute failed")

// UpdateBookFiles replaces each existing BookFile in files by its ID, exactly
// as UpdateBookFile does (same merge rule, one committed write per row, same
// memdb refresh), but recomputes the book aggregates ONCE per affected book
// after the rows are written instead of once per row.
//
// WHY: UpdateBookFile recomputes its book's aggregates on every call that
// moves Duration or FileSize, and RecomputeBookAggregates re-reads every row
// of the book. A caller rewriting all N segments of one book therefore paid
// N full re-reads -- O(N^2). On 2026-09-19 maintenance.duration-reextract
// spent ~25 minutes on one 1,494-file book that way (~1 s per recompute) and
// was killed by the stuck-op watchdog.
//
// Why not BatchUpsertBookFiles, which already coalesces its recompute: it
// matches rows by iTunes PID and then by FilePath, not by ID. Two rows of one
// book that share a path would be merged or misdirected, and a PID match can
// retarget the row to another book. This method writes the row the caller
// named.
//
// ctx is checked before each row. On cancellation the method stops, still
// recomputes the aggregates of the books whose rows it already wrote (so the
// book agrees with its committed rows), and returns ctx.Err() joined with any
// row errors. Every row it wrote is a complete UpdateBookFile write; a row is
// never half-written.
//
// afterRow, if non-nil, is called after each row attempt with the row's index
// in files and whether that row was applied (a durability-unknown write counts
// as applied), so a long-running caller can report liveness from inside the
// loop and journal exactly the rows that landed.
//
// Returns the number of rows applied. A row whose write failed is skipped and
// its error (wrapped with the row ID) is joined into the returned error; the
// remaining rows are still written. A row that was applied but whose fsync
// failed (ErrBookFileDurabilityUnknown) counts as written, gets its book
// recomputed, and still reports its error. Unlike the per-row notify path,
// aggregate recompute failures are RETURNED (joined), not only logged: the
// caller wrote these rows to change the book's totals and must be able to
// tell that the totals did not follow.
func (s *PebbleStore) UpdateBookFiles(ctx context.Context, files []*BookFile, afterRow func(i int, applied bool)) (int, error) {
	var (
		written  int
		errs     []error
		affected []string
		seen     = make(map[string]bool)
	)
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if file == nil || file.ID == "" {
			errs = append(errs, fmt.Errorf("UpdateBookFiles: row %d has no ID", i))
			continue
		}
		recompute, err := s.updateBookFileNoNotify(file.ID, file)
		applied := bookFileApplied(err)
		if applied {
			written++
			if recompute && !seen[file.BookID] {
				seen[file.BookID] = true
				affected = append(affected, file.BookID)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("book file %s: %w", file.ID, err))
		}
		if afterRow != nil {
			afterRow(i, applied)
		}
	}
	for _, bookID := range affected {
		if err := s.RecomputeBookAggregates(bookID); err != nil {
			// Not logged here: unlike notifyBookFileChange, which swallows the
			// error and must therefore be loud, this failure is RETURNED to the
			// caller (wrapped with ErrBookAggregatesRecompute), and every caller
			// logs it with its own operation's context.
			errs = append(errs, fmt.Errorf("%w for book %s: %w", ErrBookAggregatesRecompute, bookID, err))
		}
	}
	return written, errors.Join(errs...)
}

// updateBookFileNoNotify is updateBookFile without the trailing aggregate
// recompute: it reports whether one is needed and leaves it to the caller
// (UpdateBookFiles), which coalesces it per book.
func (s *PebbleStore) updateBookFileNoNotify(id string, file *BookFile) (bool, error) {
	unlock := s.lockBookFile(id)
	defer unlock()
	return s.updateBookFileLocked(id, file, bookFileMergeReplace, true, nil)
}

// errBookFileMatchStale is updateBookFileLocked's refusal when its stillMatches
// guard rejects the row a retry re-read: the caller matched a different row
// than the one that is there now and must match again.
var errBookFileMatchStale = errors.New("book_file row no longer matches the upsert")

// bookFileMerge selects the merge rule updateBookFileLocked applies between
// the caller's row and the stored row it re-reads.
type bookFileMerge uint8

const (
	// bookFileMergeReplace is UpdateBookFile's rule: the caller's row is the
	// whole row, so only the memdb-stripped heavy fields and the store-owned
	// fields are restored from the stored row (bookFileWriteReplace).
	bookFileMergeReplace bookFileMerge = iota
	// bookFileMergeUpsert is UpsertBookFile's rule: the caller's row may be
	// partial, so every zero field keeps its stored value (bookFileWriteUpsert).
	// Running the replace rule instead would restore the fingerprint and
	// transcript that a changed-content upsert deliberately drops.
	bookFileMergeUpsert
	// bookFileMergeNewAudio is ModifyBookFileNewAudio's rule: the replace rule,
	// except that cleared audio-derived fields stay cleared
	// (bookFileWriteNewAudio).
	bookFileMergeNewAudio
)

// updateBookFile is UpdateBookFile's body. merge is bookFileMergeUpsert only
// for UpsertBookFile.
//
// recomputeAggregates is false only for a caller that has its own rule for
// when the aggregates are stale (writeHashesOver: a hash feeds the aggregate
// through equality with a sibling's hash) or that recomputes once per batch
// itself (ModifyBookFileDeferAggregates). Even then the recompute runs if
// Duration, FileSize or BookID moved, so a mislabelled caller cannot leave an
// aggregate stale.
func (s *PebbleStore) updateBookFile(id string, file *BookFile, merge bookFileMerge, recomputeAggregates bool, stillMatches func(old *BookFile) bool) error {
	unlock := s.lockBookFile(id)
	notify := false
	// Deferred, so a panic in the merge (a reflection walk over every field)
	// still releases the stripe: a stripe left held would block every later
	// write to the ~1/256 of files that hash to it. The recompute runs after
	// the unlock: it writes the BOOK under lockBook, and no book_file stripe is
	// held while a book stripe is taken.
	defer func() {
		unlock()
		if notify {
			s.notifyBookFileChange(file.BookID)
		}
	}()
	var err error
	notify, err = s.updateBookFileLocked(id, file, merge, recomputeAggregates, stillMatches)
	// Applied includes a batch whose fsync failed (ErrBookFileDurabilityUnknown):
	// its row is visible, so the book's aggregates must follow it
	// (bookFileApplied's contract). Gating on err == nil left the book stale.
	notify = notify && bookFileApplied(err)
	return err
}

// updateBookFileLocked is updateBookFile's body; the caller holds
// lockBookFile(id) across it. It reports whether the book's aggregates need a
// recompute, which the caller runs after releasing the stripe.
//
// The row it merges against is read here, but the file stripe does not
// serialise it against the writers that take no file stripe (batch upserts,
// the PID transfer inside a create, the fingerprint sweeps), so the commit
// compares the stored bytes with the bytes read (commitBookFileBatch). When
// they differ the write is re-staged from a fresh read: file is restored to
// the caller's row, merged against the row as it is now, and indexes are
// maintained from that fresh row. After maxStageRetries lost races it returns
// a *BookFileConflictError and writes nothing. On success file holds the row
// as written; on failure it is left as the caller passed it.
//
// stillMatches, when non-nil, is asked about the row as each attempt re-reads
// it; false returns errBookFileMatchStale with nothing written. An upsert
// chooses its row by PID, path or ID BEFORE this runs, so a retry that simply
// re-read that row would write the upsert over a row the match no longer
// describes (see UpsertBookFile).
func (s *PebbleStore) updateBookFileLocked(id string, file *BookFile, merge bookFileMerge, recomputeAggregates bool, stillMatches func(old *BookFile) bool) (bool, error) {
	// Every attempt starts from this copy: the merge below mutates file, and a
	// retry that began from the previous attempt's merge would keep fields it
	// restored from a row that has since changed (a fingerprint a concurrent
	// writer cleared, say) instead of restoring them from the fresh one.
	intent := *file
	bookID := file.BookID
	notify, err := rmwBookFile(&bookID, id, func() (bool, error) {
		*file = intent
		// We need the bookID to build the primary key; it must be set on file.
		old, raw, err := s.readBookFileRow(file.BookID, id)
		if err != nil {
			return false, err
		}
		if old == nil {
			return false, fmt.Errorf("book file not found: %s", id)
		}
		if stillMatches != nil && !stillMatches(old) {
			return false, errBookFileMatchStale
		}
		return s.updateBookFileOver(old, raw, file, merge, recomputeAggregates, nil)
	})
	if !bookFileApplied(err) {
		*file = intent
	}
	return notify, err
}

// updateBookFileOver is one attempt of updateBookFileLocked: file replaces the
// stored row old, which was read as raw. It returns an error wrapping
// errBookFileRowVanished when the commit found the row gone or no longer equal
// to raw; nothing was written then, and the caller re-reads and retries.
//
// verify, when non-nil, is commitBookFileBatchVerified's hook: it runs with the
// owner stripes and the single-owner index mutex held, immediately before the
// apply, and an error from it writes nothing and is returned as is
// (ModifyBookFileUnlessPathHeld's path check).
func (s *PebbleStore) updateBookFileOver(old *BookFile, raw []byte, file *BookFile, merge bookFileMerge, recomputeAggregates bool, verify func() error) (bool, error) {
	id := old.ID
	var err error
	// CONS-18: normalise to the stored standard — Duration is SECONDS. This was the
	// last write path that did not, while CreateBookFile, UpsertBookFile and
	// BatchUpsertBookFiles all did, which meant an update could reintroduce the
	// millisecond corruption those three exist to prevent. Every write now agrees on
	// the unit, so the invariant holds at the store rather than at each caller.
	//
	// It runs here, in the one attempt every row-rewriting path commits through
	// (updateBookFileLocked, modifyBookFile, SetBookFileHash, UpdateBookFileHashes),
	// so a retry normalises its own fresh copy and no caller does it twice. It is
	// before the merge, which never touches Duration.
	//
	// Safe to apply unconditionally: DurationLooksLikeMillis only fires when reading
	// the value as seconds implies an impossible sub-4 kbps file AND dividing by 1000
	// lands back in a plausible audio band, so a correct row is never touched and a
	// corrected row is never divided twice.
	normalizeBookFileDuration(file)
	file.ID = id
	file.CreatedAt = old.CreatedAt
	file.UpdatedAt = time.Now()

	// Preserve the memdb-stripped raw fingerprint on a slim round-trip.
	// stripBookFileForMemdb nils AcoustIDFingerprint (~230 KB/file, expensive to
	// recompute) in the memdb projection returned by GetAllBookFiles. A whole-library
	// maintenance job that reads a slim BookFile, tweaks an unrelated field (path,
	// track number, …), and writes the struct back here would otherwise blank the
	// stored fingerprint — silent mass data-loss (recompute_itunes_paths /
	// enrich_book_files / fix_book_file_paths / repair_missing_files). Restore from the
	// stored row whenever the incoming value is empty. The fingerprint WRITE path
	// (internal/plugins/acoustid/backfill.go) always supplies a fresh non-empty value,
	// so this never blocks a real update.
	//
	// NOTE: unlike UpsertBookFile / BatchUpsertBookFiles, we deliberately do NOT guard
	// the diagnostic fields (FingerprintFailureReason / Detail / DiagnosticJSON) here —
	// backfill.go clears them to nil on a successful (re)fingerprint *via this method*,
	// and a preserve-on-nil guard would strand a stale failure reason forever. Those 3
	// fields are still wiped for failed-fp books touched by the slim-round-trip jobs
	// above; FingerprintFailedAt (which drives backfill's skip logic) is memdb-KEPT so
	// correctness is unaffected, and the structural fix is those callers moving to a
	// field-scoped update under the GetAllBookFiles->BookFileCore retype (STOREFID W3).
	//
	// Both guards are now entries in bookFileFieldClasses (bfPreserveAlways) and
	// are applied by the shared merge rule below — the same function the upsert
	// paths use, in its full-row mode, which restores ONLY those two fields so
	// every intentional clear written through this method still lands.
	mode := bookFileWriteReplace
	switch merge {
	case bookFileMergeUpsert:
		mode = bookFileWriteUpsert
	case bookFileMergeNewAudio:
		mode = bookFileWriteNewAudio
	}
	mergeBookFileFromStored(file, old, mode, presenceNotScanned)

	// Preserve the memdb-stripped raw intro transcript on a slim round-trip, for
	// exactly the same reason as AcoustIDFingerprint above: stripBookFileForMemdb
	// nils IntroTranscription, so any whole-library job that reads a slim BookFile,
	// edits an unrelated field, and writes the struct back here would blank a
	// transcript that costs a Whisper run to regenerate.
	//
	// Unlike the fingerprint DIAGNOSTIC fields (which are deliberately NOT guarded
	// — see the note below — because backfill.go legitimately clears them to nil
	// through this method), there is no write path that legitimately clears a
	// transcript: a re-transcription always supplies a fresh non-empty value, and a
	// FAILED attempt writes TranscribeStatus/TranscribeError while deliberately
	// leaving the last good transcript in place (reparse_only depends on it). So
	// preserve-on-nil can never strand stale state here, and there is intentionally
	// no escape hatch — genuinely erasing a transcript would require a deliberate
	// field-scoped op, which does not exist today.
	//
	// Only IntroTranscription needs this guard. The other seven per-file
	// transcription fields survive the strip (they are on BookFileCore), so a slim
	// round-trip carries their real values and writing them back is a no-op.
	// (Restored by the mergeBookFileFromStored call above.)

	// T020: drop AcoustIDSeg0..6 from the stored value via a copy.
	data, err := marshalBookFileDropSegs(file)
	if err != nil {
		return false, err
	}

	batch := s.db.NewIndexedBatch()

	// Remove stale secondary indexes before writing new ones.
	if err := s.deleteBookFileSecondaryIndexes(batch, old); err != nil {
		batch.Close()
		return false, err
	}

	key := []byte(fmt.Sprintf("book_file:%s:%s", file.BookID, file.ID))
	if err := batch.Set(key, data, nil); err != nil {
		batch.Close()
		return false, err
	}

	if err := s.writeBookFileSecondaryIndexesFor(batch, file); err != nil {
		batch.Close()
		return false, err
	}

	// An in-place rewrite of the row read above: under the book's owner
	// stripe, and only if the row is still committed AND still holds the bytes
	// read, so a concurrent DeleteBookFile + DeleteBook cannot let this write
	// recreate the row under a deleted book, and a writer that takes no file
	// stripe cannot have its change reverted (book_delete_owns_files.go).
	durErr := s.commitBookFileBatchVerified(batch, []string{file.BookID}, nil, []bookFileRewrite{bookFileUnchanged(key, raw)}, verify)
	if !bookFileApplied(durErr) {
		return false, durErr
	}
	if retiredHashRelevantChange(old, file) {
		// The rewrite changed what a retired row answers to; see retiredHashCache.
		s.retiredHash.noteRetiredRowsChanged()
	}
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "update_book_file")
	s.UpsertBookFileToMemDB(file)
	// Recompute book-level Duration/FileSize aggregates now that a file was updated.
	// Best-effort: the file write already committed; don't fail on aggregate errors.
	// direct: change detection compares the raw stored values (by value, not pointer).
	return recomputeAggregates || !durationPtrEqual(old.Duration, file.Duration) || old.FileSize != file.FileSize || old.BookID != file.BookID, durErr
}

// GetBookFiles returns the BookFile records of the given bookID by iterating
// the prefix book_file:<bookID>:, EXCLUDING retired rows (BookFile.Retired):
// a retired row is keyed under its holder but is not a file of the holder.
// GetBookFilesIncludingRetired and GetRetiredBookFiles are the readers that
// see them.
func (s *PebbleStore) GetBookFiles(bookID string) ([]BookFile, error) {
	return s.bookFilesForBook(bookID, bookFilesLive)
}

// bookFileRetiredFilter selects which side of the Retired flag a book_file
// read returns.
type bookFileRetiredFilter uint8

const (
	// bookFilesLive is every row that is not retired: what GetBookFiles has
	// always meant.
	bookFilesLive bookFileRetiredFilter = iota
	// bookFilesAll is every row under the key prefix, retired or not.
	bookFilesAll
	// bookFilesRetiredOnly is the retired rows only.
	bookFilesRetiredOnly
)

// keeps reports whether a row with the given Retired flag passes the filter.
func (f bookFileRetiredFilter) keeps(retired bool) bool {
	switch f {
	case bookFilesAll:
		return true
	case bookFilesRetiredOnly:
		return retired
	default:
		return !retired
	}
}

// bookFilesForBook is the one body of GetBookFiles,
// GetBookFilesIncludingRetired and GetRetiredBookFiles: the same
// book_file:<bookID>: range and the same disc, track, file_path order.
func (s *PebbleStore) bookFilesForBook(bookID string, filter bookFileRetiredFilter) ([]BookFile, error) {
	prefix := []byte(fmt.Sprintf("book_file:%s:", bookID))
	var files []BookFile
	if err := forEachKeyInRange(s.db, prefix, append(append([]byte(nil), prefix...), 0xFF), func(_, value []byte) error {
		var f BookFile
		if err := unmarshalBookFile(value, &f); err != nil {
			return err
		}
		if !filter.keeps(f.Retired) {
			return nil
		}
		files = append(files, f)
		return nil
	}); err != nil {
		return nil, err
	}
	// Play order: disc, track, then path as people read it. A plain string
	// compare put "Chapter 10" before "Chapter 2" for files with no track number,
	// and the write-back then numbered them in that order.
	SortBookFilesForPlay(files)
	return files, nil
}

// GetBookFilesForIDsCore returns book files grouped by bookID, as the
// BookFileCore projection. When memdb is published, uses the memdb book_id
// index — O(sum of files per ID), not O(all 308K book_files) like the
// Pebble full-scan fallback. For a 500-book page query, this drops the call
// from ~15s to <5ms; for a 20-book query, from ~15s to <1ms. The Pebble
// full-scan was the actual killer behind 500-per-page taking 3m51s pre-fix.
//
// Pebble full-scan retained as fallback for cold-start (before memdb
// publishes) and tests with no memdb.
//
// Core-typed (STOREFID): the return type is BookFileCore, not BookFile, so
// the missing heavy fingerprint fields (FingerprintFailureReason/Detail/
// DiagnosticJSON, AcoustIDFingerprint, AcoustIDSeg0..6) are compiler-enforced
// rather than silently nil'd. A caller that needs any of those MUST fetch via
// GetBookFiles(bookID) (full Pebble). See
// docs/specs/2026-07-05-store-getter-fidelity-unification.md.
func (s *PebbleStore) GetBookFilesForIDsCore(bookIDs []string) (map[string][]BookFileCore, error) {
	if mem := s.memOrFallback("GetBookFilesForIDsCore"); mem != nil {
		return mem.GetBookFilesForIDsCore(bookIDs)
	}
	return s.getBookFilesForIDsPebbleScan(bookIDs)
}

// perBookRangeMaxIDs is the largest id set the Pebble fallback of
// GetBookFilesForIDsCore reads with one book_file:<id>: range per book
// instead of one scan of every book_file row. A per-book range costs that
// book's rows; the full scan costs all of them (~742k on production) however
// few books were asked for, so a caller batching a few hundred books at a time
// before memdb publishes paid a full scan per batch.
const perBookRangeMaxIDs = 4096

// getBookFilesForIDsPebbleScan is the Pebble arm of GetBookFilesForIDsCore.
// Its callers get BookFileCore, which has no AcoustIDFingerprint or segment
// fields, so every row is decoded straight into BookFileCore (decodeBookFileCore)
// instead of into a BookFile that is then projected: encoding/json skips the
// fields Core lacks without materialising them. The base64 AcoustIDFingerprint
// blob is the heavy one -- decoding it for rows whose fingerprint was thrown
// away one line later cost about 2.4GB of base64 output on the authors warmer's
// scan of the whole library before memdb published.
func (s *PebbleStore) getBookFilesForIDsPebbleScan(bookIDs []string) (map[string][]BookFileCore, error) {
	result := make(map[string][]BookFileCore)
	if len(bookIDs) == 0 {
		return result, nil
	}
	if len(bookIDs) <= perBookRangeMaxIDs {
		for _, id := range bookIDs {
			if _, done := result[id]; done || id == "" {
				continue
			}
			cores, err := s.getBookFilesCoreForBook(id)
			if err != nil {
				return nil, err
			}
			if len(cores) == 0 {
				continue
			}
			result[id] = cores
		}
		return result, nil
	}
	idSet := make(map[string]bool)
	for _, id := range bookIDs {
		idSet[id] = true
	}
	if err := forEachKeyInRange(s.db, []byte("book_file:"), []byte("book_file;"), func(_, value []byte) error {
		f, err := decodeBookFileCore(value)
		if err != nil {
			return err
		}
		if idSet[f.BookID] && !f.Retired {
			result[f.BookID] = append(result[f.BookID], f)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return result, nil
}

// decodeBookFileCore decodes one stored book_file row into its BookFileCore
// projection without ever decoding the fields Core omits. The result equals
// BookFile.Core() of the same row only because every BookFileCore field has
// BookFile's json tag and Go type: TestBookFileCoreIsBookFileMinusHeavyFields
// pins that for every field. TestDecodeBookFileCoreMatchesCore is a spot check
// on one populated fixture, not proof of equivalence for a field it leaves unset.
func decodeBookFileCore(value []byte) (BookFileCore, error) {
	var c BookFileCore
	if err := json.Unmarshal(value, &c); err != nil {
		return BookFileCore{}, err
	}
	normalizeDecodedDuration(&c.Duration)
	return c, nil
}

// getBookFilesCoreForBook is GetBookFiles(bookID) projected to BookFileCore
// with the narrow decode: the same book_file:<id>: range, the same retired-row
// exclusion and the same disc, track, file_path order, minus the fingerprint
// decode.
func (s *PebbleStore) getBookFilesCoreForBook(bookID string) ([]BookFileCore, error) {
	prefix := []byte(fmt.Sprintf("book_file:%s:", bookID))
	var files []BookFileCore
	if err := forEachKeyInRange(s.db, prefix, append(append([]byte(nil), prefix...), 0xFF), func(_, value []byte) error {
		f, err := decodeBookFileCore(value)
		if err != nil {
			return err
		}
		if f.Retired {
			return nil
		}
		files = append(files, f)
		return nil
	}); err != nil {
		return nil, err
	}
	// Sort: disc ASC, track ASC, then natural path -- the order GetBookFiles uses.
	sortBookFileCoresForPlay(files)
	return files, nil
}

// GetAllBookFilesCore returns the BookFileCore projection of every BookFile
// in the database. When memdb is published, iterates the in-memory
// book_files table — a pointer walk over ~308K rows — instead of a Pebble
// prefix scan with per-row JSON unmarshal. Mirrors the GetBookFilesForIDsCore
// fastpath from PR #1153.
//
// Pebble full-scan retained as fallback for cold-start (before memdb
// publishes) and tests with no memdb; rows are projected via .Core() so the
// return type is identical (slim) regardless of path.
//
// SLIM: BookFileCore drops the heavy fields nil'd by the memdb strip —
// FingerprintFailureReason/Detail/DiagnosticJSON, AcoustIDFingerprint,
// AcoustIDSeg0..6 (FingerprintFailedAt and AcoustIDFingerprintDurationSec are
// kept on Core). A caller that needs any of those MUST fetch via
// GetBookFiles(bookID) (full Pebble). See
// docs/specs/2026-07-05-store-getter-fidelity-unification.md.
func (s *PebbleStore) GetAllBookFilesCore() ([]BookFileCore, error) {
	if mem := s.memOrFallback("GetAllBookFilesCore"); mem != nil {
		return mem.GetAllBookFilesCore()
	}
	full, err := s.getAllBookFilesPebbleScan()
	if err != nil {
		return nil, err
	}
	out := make([]BookFileCore, len(full))
	for i := range full {
		out[i] = full[i].Core()
	}
	return out, nil
}

// bookFilesCompleteLog reports GetAllBookFilesCoreComplete's fall-through.
var bookFilesCompleteLog = logger.New("database.bookfiles-complete")

// GetAllBookFilesCoreComplete is GetAllBookFilesCore that never answers from
// a memdb known to be missing book_file rows: it falls through to the
// authoritative Pebble scan instead (as GetAllBooksCoreComplete does for
// books). Any other memdb error is returned unchanged.
func (s *PebbleStore) GetAllBookFilesCoreComplete() ([]BookFileCore, error) {
	if m := s.memOrFallback("GetAllBookFilesCoreComplete"); m != nil {
		cores, err := m.GetAllBookFilesCoreComplete()
		if err == nil {
			return cores, nil
		}
		if !errors.Is(err, ErrMemdbIncomplete) {
			return nil, err
		}
		bookFilesCompleteLog.Error("all book files (whole-library re-check): memdb is missing rows and will stay short until restart; falling through to the authoritative Pebble scan: %v (lost rows %v)",
			err, m.LostRows())
	}
	full, err := s.getAllBookFilesPebbleScan()
	if err != nil {
		return nil, err
	}
	out := make([]BookFileCore, len(full))
	for i := range full {
		out[i] = full[i].Core()
	}
	return out, nil
}

// VisitBookFiles calls fn for every book_file row without building a slice of
// copies. With memdb on it walks the in-memory table directly; fn receives the
// stored row and must neither retain nor mutate it. Added for the library
// runtime index (audiobooks/runtime_index.go), which needs a handful of fields
// from every row: GetAllBookFilesCore would copy ~742k 624-byte structs
// (~460 MB transient on prod) to read them.
func (s *PebbleStore) VisitBookFiles(fn func(*BookFileCore)) error {
	if mem := s.memOrFallback("VisitBookFiles"); mem != nil {
		return mem.VisitBookFiles(fn)
	}
	return s.visitBookFilesPebble(fn)
}

// VisitBookFilesComplete is VisitBookFiles under GetAllBookFilesCoreComplete's
// rule: a memdb known to be missing book_file rows is never walked, the Pebble
// rows are. An error can come after fn has seen some rows, so a caller must drop
// what it gathered.
func (s *PebbleStore) VisitBookFilesComplete(fn func(*BookFileCore)) error {
	if m := s.memOrFallback("VisitBookFilesComplete"); m != nil {
		err := m.VisitBookFilesComplete(fn)
		if !errors.Is(err, ErrMemdbIncomplete) {
			return err
		}
		bookFilesCompleteLog.Error("all book files (whole-library visit): memdb is missing rows and will stay short until restart; falling through to the authoritative Pebble scan: %v (lost rows %v)",
			err, m.LostRows())
	}
	return s.visitBookFilesPebble(fn)
}

// visitBookFilesPebble calls fn for every non-retired stored row, one decoded
// row in memory at a time and its fingerprint skipped.
func (s *PebbleStore) visitBookFilesPebble(fn func(*BookFileCore)) error {
	return forEachKeyInRange(s.db, []byte("book_file:"), []byte("book_file;"), func(k, value []byte) error {
		if bytes.Count(k, []byte(":")) != 2 {
			return nil // not a book_file:<book>:<file> row
		}
		row, err := decodeBookFileCore(value)
		if err != nil {
			return err
		}
		if !row.Retired {
			fn(&row)
		}
		return nil
	})
}

// getAllBookFilesPebbleScan is every non-retired book_file row, read straight
// from Pebble. getAllBookFilesPebbleScanFiltered is its body.
func (s *PebbleStore) getAllBookFilesPebbleScan() ([]BookFile, error) {
	return s.getAllBookFilesPebbleScanFiltered(bookFilesLive)
}

func (s *PebbleStore) getAllBookFilesPebbleScanFiltered(filter bookFileRetiredFilter) ([]BookFile, error) {
	var files []BookFile
	// ';' is one past ':' in ASCII, so this is exactly the book_file: prefix.
	if err := forEachKeyInRange(s.db, []byte("book_file:"), []byte("book_file;"), func(k, value []byte) error {
		key := string(k)
		// Skip secondary index entries (book_file_pid:, book_file_path:, book_file_acoustid:).
		if !strings.HasPrefix(key, "book_file:") {
			return nil
		}
		// Primary keys look like book_file:<bookID>:<fileID> — must have exactly 2 colons
		// after the prefix, meaning the full key has 3 colon-separated segments.
		parts := strings.SplitN(key, ":", 4)
		if len(parts) != 3 {
			return nil
		}
		var f BookFile
		if err := unmarshalBookFile(value, &f); err != nil {
			return err
		}
		if !filter.keeps(f.Retired) {
			return nil
		}
		files = append(files, f)
		return nil
	}); err != nil {
		return nil, err
	}
	return files, nil
}

// getAllBooksPebbleScan returns every non-deleted Book by scanning Pebble directly,
// bypassing memdb. Mirrors the Pebble branch of GetAllBooks (skips ":path:" index
// keys and MarkedForDeletion rows). Used by callers — like GetAcoustIDStats — that
// must not depend on the async memdb warmup having published.
func (s *PebbleStore) getAllBooksPebbleScan() ([]Book, error) {

	var books []Book
	if err := forEachBookRow(s.db, func(rowID string, rowValue []byte) error {
		var book Book
		if err := json.Unmarshal(rowValue, &book); err != nil {
			return err
		}
		if bookIsSoftDeleted(&book) {
			return nil
		}
		books = append(books, book)
		return nil
	}); err != nil {
		return nil, err
	}
	return books, nil
}

// GetBookFilesNeedingDelugeImportCore returns book_files that have a
// non-empty deluge_hash but have not yet been imported
// (imported_from_deluge_at IS NULL). Core-typed (STOREFID W6) — see the
// interface doc comment.
//
// When memdb is published, walks the sparse deluge_hash index — only rows
// where DelugeHash is non-empty are indexed — and post-filters on the
// ImportedFromDelugeAt nil check. Drops the deluge discovery handler +
// centralization plugin from a 308K full BookFile scan to walking just the
// (much smaller) deluge-touched subset (H2 + H8). Pebble full-scan retained
// as the cold-start fallback.
func (s *PebbleStore) GetBookFilesNeedingDelugeImportCore() ([]BookFileCore, error) {
	if mem := s.memOrFallback("GetBookFilesNeedingDelugeImportCore"); mem != nil {
		return mem.GetBookFilesNeedingDelugeImportCore()
	}
	all, err := s.getAllBookFilesPebbleScan()
	if err != nil {
		return nil, err
	}
	var out []BookFileCore
	for _, f := range all {
		if f.DelugeHash != "" && f.ImportedFromDelugeAt == nil {
			out = append(out, f.Core())
		}
	}
	return out, nil
}

// GetBookFileByPID looks up the LIVE BookFile that carries an iTunes persistent
// ID, using the book_file_pid:<pid> secondary index. A PID held only by a
// retired row (a version held by another book) answers (nil, nil): the retired
// row keeps the index key only while no live row carries the PID, and it is not
// a file of the book it is keyed under. GetBookFileByPIDIncludingRetired
// returns it.
func (s *PebbleStore) GetBookFileByPID(itunesPID string) (*BookFile, error) {
	f, _, err := s.lookupBookFileByPID(itunesPID, false)
	if err != nil || f == nil || f.Retired {
		return nil, err
	}
	return f, nil
}

// getBookFileByPIDAny is GetBookFileByPID without the retired filter, for the
// store's own write paths that make their own decision about a retired row.
func (s *PebbleStore) getBookFileByPIDAny(itunesPID string) (*BookFile, error) {
	f, _, err := s.lookupBookFileByPID(itunesPID, false)
	return f, err
}

// getBookFileByPIDRaw is getBookFileByPIDAny plus the stored bytes of the row it
// returns, for a writer that rewrites that row and compares them at commit.
func (s *PebbleStore) getBookFileByPIDRaw(itunesPID string) (*BookFile, []byte, error) {
	return s.lookupBookFileByPID(itunesPID, true)
}

// lookupBookFileByPID resolves a PID through its index, retired rows included;
// copyRaw is loadBookFileRowAt's.
func (s *PebbleStore) lookupBookFileByPID(itunesPID string, copyRaw bool) (*BookFile, []byte, error) {
	if itunesPID == "" {
		return nil, nil, nil
	}
	pidKey := []byte(fmt.Sprintf("book_file_pid:%s", itunesPID))
	value, closer, err := s.db.Get(pidKey)
	if err == pebble.ErrNotFound {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	ref := string(value)
	closer.Close()

	parts := strings.SplitN(ref, ":", 2)
	if len(parts) != 2 {
		return nil, nil, fmt.Errorf("corrupt book_file_pid index value: %q", ref)
	}
	return s.loadBookFileRowAt(bookFileKey(parts[0], parts[1]), copyRaw)
}

// GetBookFileByPath looks up the LIVE BookFile at a file path using the
// book_file_path:<crc32hex> secondary index. A path held only by a retired row
// answers (nil, nil), for the same reason as GetBookFileByPID; BookFilesAtPath
// returns every row at a path, retired ones included.
func (s *PebbleStore) GetBookFileByPath(filePath string) (*BookFile, error) {
	f, _, err := s.lookupBookFileByPath(filePath, false)
	if err != nil || f == nil || f.Retired {
		return nil, err
	}
	return f, nil
}

// getBookFileByPathAny is GetBookFileByPath without the retired filter (the
// complete BookFilesAtPath lookup and the store's own upsert paths need to see
// the retired row).
func (s *PebbleStore) getBookFileByPathAny(filePath string) (*BookFile, error) {
	f, _, err := s.lookupBookFileByPath(filePath, false)
	return f, err
}

// getBookFileByPathRaw is getBookFileByPathAny plus the stored bytes of the row
// it returns, for a writer that rewrites that row and compares them at commit.
func (s *PebbleStore) getBookFileByPathRaw(filePath string) (*BookFile, []byte, error) {
	return s.lookupBookFileByPath(filePath, true)
}

// lookupBookFileByPath resolves a path through its index, retired rows
// included; copyRaw is loadBookFileRowAt's.
func (s *PebbleStore) lookupBookFileByPath(filePath string, copyRaw bool) (*BookFile, []byte, error) {
	if filePath == "" {
		return nil, nil, nil
	}
	pathKey := []byte(fmt.Sprintf("book_file_path:%s", bookFilePathCRC(filePath)))
	value, closer, err := s.db.Get(pathKey)
	if err == pebble.ErrNotFound {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	ref := string(value)
	closer.Close()

	parts := strings.SplitN(ref, ":", 2)
	if len(parts) != 2 {
		return nil, nil, fmt.Errorf("corrupt book_file_path index value: %q", ref)
	}
	f, raw, err := s.loadBookFileRowAt(bookFileKey(parts[0], parts[1]), copyRaw)
	if err != nil {
		return nil, nil, err
	}
	// Verify the stored path matches (CRC collision guard).
	if f != nil && f.FilePath != filePath {
		return nil, nil, nil
	}
	return f, raw, nil
}

// GetBookFileByAcoustID looks up the LIVE BookFile with an exact AcoustID
// fingerprint using the book_file_acoustid: secondary index. A fingerprint held
// only by a retired row answers (nil, nil): the exact lookup must not name the
// holder as the owner of a print it does not carry, the same rule the fuzzy
// lookup applies.
func (s *PebbleStore) GetBookFileByAcoustID(fp string) (*BookFile, error) {
	if fp == "" {
		return nil, nil
	}
	key := []byte(fmt.Sprintf("book_file_acoustid:%s", fp))
	value, closer, err := s.db.Get(key)
	if err == pebble.ErrNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ref := string(value)
	closer.Close()

	parts := strings.SplitN(ref, ":", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("corrupt book_file_acoustid index: %q", ref)
	}
	f, err := s.getBookFileByID(parts[0], parts[1])
	if err != nil || f == nil || f.Retired {
		return nil, err
	}
	return f, nil
}

// GetBookFileByAcoustIDFuzzy scans all book_file records and returns the first
// whose AcoustID fingerprint similarity to fp is >= minSimilarity.
// O(n) over fingerprinted files — only called when exact match misses.
//
// While memdb serves reads this answers (nil, nil), "no match", without looking:
// memdb rows hold no Seg0..6, so walking them could never match, and a Pebble
// scan of every row per call is what the callers must not pay. That has been
// the answer since the segments left memdb; only the pointless walk is gone.
func (s *PebbleStore) GetBookFileByAcoustIDFuzzy(fp string, minSimilarity float64) (*BookFile, error) {
	if s.memOrFallback("GetBookFileByAcoustIDFuzzy") != nil {
		return nil, nil
	}

	prefix := []byte("book_file:")
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: append(append([]byte{}, prefix...), 0xff),
	})
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	for iter.First(); iter.Valid(); iter.Next() {
		var f BookFile
		if err := unmarshalBookFile(iter.Value(), &f); err != nil {
			continue
		}
		// A retired row is not a file of the book it is keyed under; matching
		// it would name the holder as the owner of a print it does not carry.
		if f.Retired {
			continue
		}
		// Check all 7 fingerprint segments for a fuzzy match.
		segs := [7]string{f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2, f.AcoustIDSeg3,
			f.AcoustIDSeg4, f.AcoustIDSeg5, f.AcoustIDSeg6}
		matched := false
		for _, seg := range segs {
			// Legacy-era rows: Seg0 may be DeriveSeg0 of misdecoded
			// bytes — missing evidence for a FUZZY match (exact
			// lookups use the book_file_acoustid: index instead).
			if seg == "" || !f.HasCurrentPrint() {
				continue
			}
			sim, err := fingerprint.HammingSimilarity(fp, seg)
			if err != nil {
				continue
			}
			if sim >= minSimilarity {
				matched = true
				break
			}
		}
		if matched {
			return &f, nil
		}
	}
	return nil, iter.Error()
}

// lookupBookFileByIDIndex resolves a BookFile from the book_file_id index in two
// point lookups. Returns nil when the index entry or the row it points at is
// missing, so the caller can fall back to a scan rather than treat a stale index
// as "already deleted" — a dangling index entry must never make a live row
// invisible to deletion.
func (s *PebbleStore) lookupBookFileByIDIndex(id string) *BookFile {
	idxVal, idxCloser, err := s.bookFileIDGet([]byte("book_file_id:" + id))
	if err != nil {
		return nil // ErrNotFound for pre-index rows; fall back to the scan
	}
	primaryKey := append([]byte(nil), idxVal...) // copy: valid only until Close
	idxCloser.Close()

	val, closer, err := s.db.Get(primaryKey)
	if err != nil {
		return nil
	}
	defer closer.Close()
	var f BookFile
	if err := unmarshalBookFile(val, &f); err != nil {
		return nil
	}
	return &f
}

// scanForBookFileByID is the pre-index fallback: a full iteration of book_file:
// keys matching on the <fileID> suffix. O(N) over every book_file row — only
// reached for rows written before writeBookFileSecondaryIndexes existed.
//
// A read error is returned, not reported as "no such row": both callers treat
// nil as "already gone", so a scan that stopped early would turn a delete into
// a silent no-op.
func (s *PebbleStore) scanForBookFileByID(id string) (*BookFile, error) {
	f, _, err := s.scanForBookFileRowByID(id)
	return f, err
}

// scanForBookFileRowByID is scanForBookFileByID plus the primary key the row was
// found at.
func (s *PebbleStore) scanForBookFileRowByID(id string) (*BookFile, []byte, error) {
	s.bookFileIDScans.Add(1)
	var found *BookFile
	var at []byte
	err := forEachKeyInRange(s.db, []byte("book_file:"), []byte("book_file;"), func(key, value []byte) error {
		// Key format: book_file:<bookID>:<fileID>
		parts := strings.SplitN(string(key), ":", 3)
		if len(parts) != 3 || parts[2] != id {
			return nil
		}
		var f BookFile
		if jsonErr := unmarshalBookFile(value, &f); jsonErr == nil {
			found, at = &f, append([]byte(nil), key...)
		}
		return errStopScan
	})
	if err != nil {
		return nil, nil, fmt.Errorf("scan for book_file %s: %w", id, err)
	}
	return found, at, nil
}

// DeleteBookFile removes the BookFile with the given ID (and its secondary
// indexes) from the store.
//
// Resolution goes through the book_file_id index rather than a scan. The primary
// key is book_file:<bookID>:<fileID>, so an ID-only caller cannot seek it directly
// — which is why this used to iterate every book_file: key looking for a suffix
// match, an O(N) walk **per deleted row**.
//
// The book_file_id:<fileID> → book_file:<bookID>:<fileID> index already existed
// for exactly this ("allows ID-only lookups", writeBookFileSecondaryIndexes) and
// is what UpdateBookFileHashes/SetBookFileHash use. This now uses it too.
//
// ⚠️ SCOPE OF THE WIN — measured, not assumed. At 8,000 rows the two paths are
// indistinguishable (9.196ms vs 9.144ms per delete): Pebble walks that many keys
// for free, and per-delete cost is dominated by fixed overhead (the Sync commit
// and the change notification), not by the lookup. Extrapolating the walk linearly
// to the production 316,453 rows puts the scan at roughly 0.36s per delete, so for
// dedupe-book-file-rows (~15 deletes/book) it accounts for perhaps 5s of a book
// that takes ~90s.
//
// So this removes a real O(N)-per-delete and is strictly better, but it is NOT the
// explanation for that op's runtime. That cost is still unattributed and wants a
// pprof run against production (make deploy-debug) rather than another guess.
//
// The scan survives ONLY as a fallback for rows written before the index existed;
// deleting such a row must still work, just slowly.
func (s *PebbleStore) DeleteBookFile(id string) error {
	found := s.lookupBookFileByIDIndex(id)
	if found == nil {
		var err error
		if found, err = s.scanForBookFileByID(id); err != nil {
			return err
		}
	}
	if found == nil {
		return nil // already gone
	}
	// A concurrent move can take the row to another book between the lookup
	// and the delete: the delete then removes the already vacated old key and
	// the row lives on under its new owner — a "successful" delete that
	// deleted nothing. So after each delete the id index is consulted again,
	// and a row that turns up under another book is deleted there too.
	// Bounded: each extra round needs another move to land in between.
	return s.deleteBookFileFrom(id, found)
}

// deleteBookFileFrom deletes row id starting from found, re-resolving it
// when a concurrent move took it elsewhere.
func (s *PebbleStore) deleteBookFileFrom(id string, found *BookFile) error {
	for range maxStageRetries {
		err := s.deleteBookFileAt(found)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errBookFileRowVanished) {
			return err
		}
		// The row left found's key before our commit: re-resolve it. A READ
		// ERROR here is returned, not read as "someone else deleted it" —
		// lookupBookFileByIDIndex folds every error into nil, which would
		// report a failed delete as a success.
		again, rerr := s.resolveBookFileByIDStrict(id)
		if rerr != nil {
			return fmt.Errorf("DeleteBookFile %s: re-resolve after a concurrent move: %w", id, rerr)
		}
		if again == nil {
			return nil // deleted by someone else
		}
		found = again
	}
	return fmt.Errorf("DeleteBookFile %s: the row kept moving or changing while being deleted: %w: %w", id, ErrBookFileConflict, errBookFileRowVanished)
}

// deleteBookFileAt deletes the book_file row at the location found names,
// with its secondary indexes and fingerprint-window cascade.
//
// found only names the key: commitBookFileDeletes reads the row again and
// derives its index deletes from THAT read.
func (s *PebbleStore) deleteBookFileAt(found *BookFile) error {
	rows, durErr := s.commitBookFileDeletes([]*BookFile{found})
	if !bookFileApplied(durErr) {
		return durErr
	}
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "delete_book_file")
	s.DeleteBookFileFromMemDB(rows[0].ID)
	// Recompute book-level Duration/FileSize aggregates now that a file was removed.
	// Best-effort: the file delete already committed; don't fail on aggregate errors.
	s.notifyBookFileChange(rows[0].BookID)
	return durErr
}

// commitBookFileDeletes deletes the book_file rows named by named (only their
// book and id are used), with their secondary indexes, id tombstones and
// fingerprint-window cascade, in ONE batch. It is the shared core of every
// book_file delete path.
//
// Each row is read again here, and its index deletes are derived from THAT
// read, whose stored bytes the commit then compares
// (commitDeleteWithWindowCascade). Deriving them from the caller's earlier,
// unlocked read would delete the keys of a value a concurrent batch upsert has
// since replaced and leave the keys of the new one behind, pointing at a row
// that is gone. A row that moved, vanished or changed since it was read returns
// errBookFileRowVanished with nothing applied (the caller re-resolves and tries
// again); a retired row returns ErrBookFileRetired. It returns the rows as
// deleted, valid when bookFileApplied(err).
func (s *PebbleStore) commitBookFileDeletes(named []*BookFile) ([]*BookFile, error) {
	rows := make([]*BookFile, 0, len(named))
	raws := make([][]byte, 0, len(named))
	for _, n := range named {
		row, raw, err := s.readBookFileRowAt(bookFileKey(n.BookID, n.ID))
		if err != nil {
			return nil, fmt.Errorf("delete book_file %s: read row: %w", n.ID, err)
		}
		if row == nil {
			// Moved or deleted since it was named, unless its stored bytes name
			// another book than its key does: then no re-resolution will ever
			// find it under the key its own fields spell, and calling that
			// "vanished" would send the caller round until it reports a busy row.
			if _, _, merr := s.locateBookFileRow(n.ID); merr != nil {
				return nil, fmt.Errorf("delete book_file %s: %w", n.ID, merr)
			}
			return nil, errBookFileRowVanished
		}
		if row.Retired {
			return nil, fmt.Errorf("delete book_file %s: %w", n.ID, ErrBookFileRetired)
		}
		rows, raws = append(rows, row), append(raws, raw)
	}
	batch := s.db.NewIndexedBatch()
	for _, f := range rows {
		// Delete the primary key, and tombstone the ID (bookFileGoneKey).
		if err := batch.Delete(bookFileKey(f.BookID, f.ID), nil); err != nil {
			batch.Close()
			return nil, err
		}
		if err := stageBookFileTombstone(batch, f.ID); err != nil {
			batch.Close()
			return nil, err
		}
		if err := s.deleteBookFileSecondaryIndexes(batch, f); err != nil {
			batch.Close()
			return nil, err
		}
	}
	// The window cascade joins the same batch, under the rows' window stripes
	// (held across stage and commit so a concurrent window write cannot land
	// between them and orphan itself), and the commit re-checks the rows under
	// their owner stripes, innermost.
	return rows, s.commitDeleteWithWindowCascade(batch, rows, raws)
}

// DeleteBookFilesForBook removes all BookFile records for a given bookID,
// including their secondary indexes.
//
// It refuses (ErrBookFileRetired, nothing deleted) a book that holds a retired
// row: those rows are held by a retired version and are never deleted, so a
// "delete every file of this book" that left them behind would not be that.
//
// The rows are read again under the commit's compare (commitBookFileDeletes): a
// row that moved or changed since the list was read re-lists and re-stages the
// whole delete (restageBookFileBatch), and after maxBatchStageRounds of that it
// gives up with an error wrapping ErrBookFileConflict, deleting nothing.
func (s *PebbleStore) DeleteBookFilesForBook(bookID string) error {
	var deleted []*BookFile
	err := restageBookFileBatch("DeleteBookFilesForBook "+bookID, func(_ *bookFileRowCache) error {
		files, err := s.bookFilesForBook(bookID, bookFilesAll)
		if err != nil {
			return err
		}
		for i := range files {
			if files[i].Retired {
				return fmt.Errorf("delete book_files of %s: %s: %w", bookID, files[i].ID, ErrBookFileRetired)
			}
		}
		named := make([]*BookFile, 0, len(files))
		for i := range files {
			named = append(named, &files[i])
		}
		deleted = nil
		if len(named) == 0 {
			return nil
		}
		var derr error
		deleted, derr = s.commitBookFileDeletes(named)
		return derr
	})
	if !bookFileApplied(err) {
		return err
	}
	if len(deleted) == 0 {
		return nil
	}
	// Derived state, mirroring DeleteBookFilesByIDs' pass 3 exactly. Until
	// 2026-08-14 this method skipped the memdb delete and the quick-query
	// dirty mark, so Pebble and memdb diverged after every call: the rows were
	// gone from disk while every memdb-backed read kept serving them until a
	// restart — a divergence that looks identical to the known
	// "corrected aggregates invisible until memdb refreshes" staleness and
	// would have been mis-diagnosed as it.
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "delete_book_files_for_book")
	fileIDs := make([]string, 0, len(deleted))
	for _, f := range deleted {
		fileIDs = append(fileIDs, f.ID)
	}
	s.DeleteBookFilesFromMemDB(fileIDs)
	// Recompute book-level aggregates after bulk-deleting all files for this book.
	//
	// This does NOT zero the book's Duration, despite there being nothing left to
	// sum. RecomputeBookAggregates' partial-data rule fires on exactly this input:
	// no file carries a duration and the book has a non-zero one, so the existing
	// value is preserved and a warning logged, deliberately, so that a transient
	// missing-file event cannot destroy hard-won duration data. Same for FileSize.
	//
	// Pinned by TestDeletingEveryFileKeepsTheBookDuration. This comment previously
	// claimed the book "likely has Duration=0 after deletion, which is correct" —
	// the opposite of what the code does, and believable enough to plan against.
	s.notifyBookFileChange(bookID)
	return err // nil, or only the fsync failed (ErrBookFileDurabilityUnknown)
}

// DeleteBookFilesByIDs removes many BookFile rows (and their secondary indexes)
// in ONE Pebble batch, ONE memdb transaction, and ONE aggregate recompute per
// affected book — regardless of how many rows are being deleted.
//
// ── WHY THIS EXISTS ───────────────────────────────────────────────────────────
//
// DeleteBookFile pays a large FIXED cost per row, and that cost is the whole
// problem. Measured against production, maintenance.dedupe-book-file-rows spent
// ~1.35s PER DELETED ROW with only ~7ms of that scaling with the book's remaining
// file count. Per-row deltas stayed flat (1.85/1.94/1.42/1.66/1.54s) while the
// book's total_files fell 65 → 34, which is what proves it is fixed overhead and
// not an O(R²) walk. Over the 2,901 redundant rows on prod that is ~1.3 hours of
// almost pure waste.
//
// Per deleted row, DeleteBookFile's notifyBookFileChange → RecomputeBookAggregates
// → UpdateBook chain pays:
//   - two pebble.Sync commits (the row delete, then the book write)
//   - one full copy-on-write book_ver:<id>:<nanos> snapshot, which marshals the
//     ENTIRE old Book just to record that a duration changed
//   - two go-memdb write transactions, each queueing on memdb's single global
//     writer mutex
//   - the book's file set read twice (RecomputeBookAggregates and the memdb
//     resync), both unmarshalling AcoustIDFingerprint blobs neither one wants
//
// None of that is per-row work in principle — it is per-BOOK work being run once
// per row. This method hoists it out of the loop. This is the same shape as the
// existing DeleteBookFilesForBook, which is the proven pattern here; the only
// difference is that the row set is given by ID instead of by owning book, so the
// grouping has to be derived rather than assumed.
//
// ── FAIL-CLOSED ON UNRESOLVABLE IDs ───────────────────────────────────────────
//
// Resolution happens in a first pass that mutates NOTHING. If any ID fails to
// resolve, this returns an error naming the offenders and deletes nothing at all.
//
// This deliberately DIVERGES from DeleteBookFile, which treats an unresolvable ID
// as "already gone" and returns nil. That is defensible for a single row — there
// is nothing else riding along, so the caller's intent is fully satisfied by doing
// nothing. It is not defensible for a batch: an ID that does not resolve means the
// caller's view of the store disagrees with the store, and a disagreement
// discovered midway through a DESTRUCTIVE operation is the worst possible moment
// to decide to press on with the other N-1 rows. This repo's dominant incident
// class is exactly that shape — write-backs that proceeded on a stale view and
// silently erased fields (see the AcoustIDFingerprint and Author/Series wipes).
//
// Skip-and-continue, by contrast, would normalise the disagreement into a silent
// counter nobody reads.
//
// ⚠️ HOW CHEAP FAIL-CLOSED IS DEPENDS ON WHERE THE CALLER GOT ITS IDs, and this is
// NOT uniform across the callers:
//
//   - dedupe-book-file-rows re-reads its row set from Pebble (GetBookFiles) on
//     every run, so an ID that no longer exists is never queued a second time. A
//     failed batch there costs one deferred run and nothing else. Genuinely
//     self-healing.
//   - the iTunes clone undo lists the clone book's rows from Pebble
//     (GetBookFiles) immediately before the delete and names only rows it found.
//     A failed batch leaves the clone in place for the next attempt.
//   - A caller whose IDs come from a cache, memdb for one (a derived copy that
//     can hold a row Pebble no longer has), would get an ID that never resolves
//     and abort the same batch every time. orphan-book-files-cleanup was such a
//     caller, with an explicit row-by-row DeleteBookFile fallback, until its
//     delete mode was removed; it no longer calls this method.
//
// The rule for new callers: fail-closed is the right default for a batch, but if
// your IDs come from a cache rather than from Pebble, you need a degraded path.
// Chunk large ID sets either way, so one stale ID cannot take the whole sweep
// with it.
//
// ── CHUNKING ──────────────────────────────────────────────────────────────────
//
// A call of more than deleteBookFilesChunk (64) rows commits in chunks of that
// size, one batch and one commit each, so the bytes it holds to compare at a
// commit stay bounded. Everything that can refuse the call (an id that does not
// resolve, a retired row, a row now under another book, an id listed under two
// books) is checked over ALL the rows before the first chunk commits, so a state
// that already holds at that point still deletes nothing. The check is not a
// lock: a row that is moved, retired or deleted AFTER it fails the chunk it falls
// in, which can be a later one. What chunking gives up is all-or-nothing for the
// COMMIT itself: a later chunk can still lose its compare-and-swap rounds (or
// find a row someone else deleted) after earlier chunks have committed. Then the
// rows of the chunks that did commit are returned WITH the error, the rest of the
// rows were not touched, and a caller that journals the delete must keep the
// journal of the returned rows and void only the others
// (journalAndDeleteBookFiles). A call that fits one chunk behaves exactly as
// before: any error other than ErrBookFileDurabilityUnknown means nothing was
// deleted.
//
// ── RESOLUTION PATH ───────────────────────────────────────────────────────────
//
// Both of DeleteBookFile's lookup paths are preserved: the book_file_id index
// first, then the legacy full scan. The scan fallback matters MORE under
// fail-closed than it did per-row — a row written before the index existed is
// still deletable today, and dropping the fallback would turn those rows from
// "slow" into "aborts the entire batch".
//
// Rows are resolved to full BookFile structs here rather than accepted from the
// caller on purpose: deleteBookFileSecondaryIndexes needs the AcoustID segment
// fields, and the projections callers tend to have on hand (BookFileCore, memdb
// rows) strip exactly those. An ID-only signature makes that mistake unavailable.
func (s *PebbleStore) DeleteBookFilesByIDs(refs []BookFileRef) ([]BookFile, error) {
	refs, err := uniqueBookFileRefs(refs)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > deleteBookFilesChunk {
		// Fail closed over the WHOLE call before the first chunk commits: an
		// unresolvable id, a retired row or a row now under another book anywhere
		// in refs refuses everything, as it does for a call that fits one chunk.
		// Nothing is held from this pass (each chunk resolves its own rows again).
		if _, err := s.resolveBookFilesToDelete(refs); err != nil {
			return nil, err
		}
	}

	// ── Passes 1 and 2, one chunk at a time. ──
	// Each chunk is one attempt that restageBookFileBatch re-runs, from a fresh
	// resolution, when pass 2's commit finds a row moved or changed since pass 1
	// read it (commitBookFileDeletes). A re-run that no longer resolves an id
	// (someone else deleted it meanwhile) fails closed like any unresolvable id,
	// deleting nothing of THAT chunk.
	var committed []*BookFile
	var runErr error
	for start := 0; start < len(refs); start += deleteBookFilesChunk {
		part := refs[start:min(start+deleteBookFilesChunk, len(refs))]
		var resolved []*BookFile
		err := restageBookFileBatch("DeleteBookFilesByIDs", func(_ *bookFileRowCache) error {
			resolved = nil
			rows, rerr := s.resolveBookFilesToDelete(part)
			if rerr != nil {
				return rerr
			}
			if len(rows) == 0 {
				return nil
			}
			var derr error
			resolved, derr = s.commitBookFileDeletes(rows)
			return derr
		})
		if bookFileApplied(err) {
			committed = append(committed, resolved...)
		}
		if err != nil {
			// Stop at the first chunk that fails or whose fsync failed. The chunks
			// before it stay deleted and are returned with the error; the rest of
			// refs were not touched.
			runErr = err
			break
		}
	}
	if len(committed) == 0 {
		return nil, runErr
	}
	deleted := make([]BookFile, 0, len(committed))
	resolvedIDs := make([]string, 0, len(committed))
	var affectedBooks []string
	// Affected books in first-seen order, so notification order is deterministic
	// and a test can assert on it.
	bookSeen := make(map[string]struct{})
	for _, f := range committed {
		deleted = append(deleted, *f)
		resolvedIDs = append(resolvedIDs, f.ID)
		if _, ok := bookSeen[f.BookID]; !ok {
			bookSeen[f.BookID] = struct{}{}
			affectedBooks = append(affectedBooks, f.BookID)
		}
	}

	// ── Pass 3: derived state. Everything below is best-effort by design. ──
	// The rows are committed and gone; a failure to refresh a cache or an
	// aggregate must not be reported as a failed delete, or a caller would retry
	// a delete that already succeeded. Same rule DeleteBookFile follows. It runs
	// once for every chunk that committed, including when a later chunk failed.
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "delete_book_files_by_ids")
	s.DeleteBookFilesFromMemDB(resolvedIDs)

	// ONE recompute per affected book, not one per row. This is the actual fix —
	// everything above is just what makes it safe to do.
	s.notifyBookFileChanges(affectedBooks)
	return deleted, runErr // nil, an fsync failure (ErrBookFileDurabilityUnknown), or the error that stopped a later chunk
}

// deleteBookFilesChunk caps how many rows one DeleteBookFilesByIDs commit
// deletes. A delete reads each row again and keeps its stored bytes to compare at
// the commit (commitBookFileDeletes), and a fingerprinted row can run to hundreds
// of kilobytes: 64 rows bound that copy at tens of megabytes where an unbounded
// call over 2,000 of them held about a gigabyte. The same figure as a sweep chunk
// (sweepChunkRows), for the same second reason: a commit holds the owner stripe of
// every book it touches, and 64 rows pin under a quarter of the 256 stripes.
const deleteBookFilesChunk = sweepChunkRows

// uniqueBookFileRefs drops empty ids and repeated refs (a duplicate would queue
// one key for deletion twice, and double-count the row) and refuses an id listed
// under two books: that is a caller that does not know which book it judged the
// row under, not a duplicate.
func uniqueBookFileRefs(refs []BookFileRef) ([]BookFileRef, error) {
	seen := make(map[string]string, len(refs))
	out := make([]BookFileRef, 0, len(refs))
	for _, ref := range refs {
		if ref.FileID == "" {
			continue
		}
		if was, dup := seen[ref.FileID]; dup {
			if was != ref.BookID {
				return nil, fmt.Errorf("DeleteBookFilesByIDs: %s is listed under both book %s and book %s: %w", ref.FileID, was, ref.BookID, ErrBookFileOwnerChanged)
			}
			continue
		}
		seen[ref.FileID] = ref.BookID
		out = append(out, ref)
	}
	return out, nil
}

// resolveBookFilesToDelete is pass 1 of DeleteBookFilesByIDs: it resolves every
// ref to its live row with point reads (the id index, then the legacy scan), and
// refuses the whole set, before any mutation, if one cannot be deleted as
// judged. refs must already be unique (uniqueBookFileRefs).
func (s *PebbleStore) resolveBookFilesToDelete(refs []BookFileRef) ([]*BookFile, error) {
	resolved := make([]*BookFile, 0, len(refs))
	var unresolved []string
	for _, ref := range refs {
		id := ref.FileID
		found := s.lookupBookFileByIDIndex(id)
		if found == nil {
			var err error
			if found, err = s.scanForBookFileByID(id); err != nil {
				return nil, fmt.Errorf("DeleteBookFilesByIDs: %w", err)
			}
		}
		if found == nil {
			unresolved = append(unresolved, id)
			continue
		}
		if found.Retired {
			// Fail closed before any mutation, like an unresolvable id: the
			// caller's view of this row is wrong.
			return nil, fmt.Errorf("DeleteBookFilesByIDs: %s: %w", id, ErrBookFileRetired)
		}
		if found.BookID != ref.BookID {
			// The row was moved to another book after the caller judged it
			// under ref.BookID (between the caller's read and this
			// resolution, or between a refused commit and the re-resolution
			// this attempt runs again). The caller's reason to delete it (a
			// duplicate within that book, a clone's copy of a source row) is
			// about the OLD book; under the new one the row may be the only
			// copy of its file. Not a busy row: nothing here will make a
			// retry delete it, so it is not ErrBookFileConflict, and the
			// batch is not re-staged.
			return nil, fmt.Errorf("DeleteBookFilesByIDs: %s now belongs to book %s, not %s: %w", id, found.BookID, ref.BookID, ErrBookFileOwnerChanged)
		}
		resolved = append(resolved, found)
	}
	if len(unresolved) > 0 {
		// Name the offenders, but cap the list — a caller that hands us 500 stale
		// IDs should not produce a 500-item error string in the op log.
		shown := unresolved
		suffix := ""
		if len(shown) > 10 {
			shown = shown[:10]
			suffix = fmt.Sprintf(" (+%d more)", len(unresolved)-10)
		}
		return nil, fmt.Errorf("DeleteBookFilesByIDs: %d of %d book_file id(s) did not resolve: %s%s",
			len(unresolved), len(refs), strings.Join(shown, ", "), suffix)
	}
	return resolved, nil
}

// UpsertBookFile creates or updates a BookFile. Lookup order:
//  1. If ITunesPersistentID is set, look up by PID.
//  2. Otherwise look up by FilePath.
//  3. If still not found, create a new record.
func (s *PebbleStore) UpsertBookFile(file *BookFile) error {
	normalizeBookFileDuration(file) // CONS-18: repair ms durations at the chokepoint

	// The match is made again whenever a retry finds the matched row is no longer
	// what the match saw (errBookFileMatchStale). Making it once, outside the
	// retry, let this sequence run: an upsert carrying PID P matches row A; a
	// concurrent create transfers P from A to B; the compare-and-swap loses; the
	// retry re-reads the fresh A (no PID), merges the incoming P onto it, and
	// points book_file_pid:P back at A, so two rows claim P. The batch path
	// re-matches on every pass and never could.
	//
	// updateBookFile leaves file as the caller passed it on failure, but the
	// match below sets ID and BookID, which the next match must not read as the
	// caller's: restore them each round.
	origID, origBookID := file.ID, file.BookID
	for range maxStageRetries {
		file.ID, file.BookID = origID, origBookID
		existing, err := s.matchUpsertBookFile(file)
		if err != nil {
			return err
		}
		if existing == nil {
			return s.CreateBookFile(file)
		}

		// Preserve the existing ID and bookID; update in place.
		file.ID = existing.ID
		file.BookID = existing.BookID

		// An upsert row may be PARTIAL (a memdb-sourced slim row, or a bare row the
		// scanner / iTunes sync built from what it observed). Every field the caller
		// does not own keeps its stored value when the incoming one is zero/nil — the
		// shared rule in bookfile_merge.go, identical to BatchUpsertBookFiles. Before
		// it, only the fingerprint fields and IntroTranscription were restored and a
		// rescan wiped 40 others (transcription state, Duration, media info, Missing,
		// SkipScan, provenance). An intentional clear goes through UpdateBookFile.
		// A changed FileHash drops the content-derived fields (see bookfile_merge.go).
		// Missing is never cleared here: this caller has not stat'd the file.
		//
		// The merge runs INSIDE updateBookFileLocked (bookFileMergeUpsert), against
		// the row as it is under the file stripe and again on every compare-and-swap
		// retry. Merging here, against the lookup above, would have written fields
		// restored from a row that a concurrent batch upsert may have changed since.
		// The guard re-checks, on that fresh row, what the match was made on that
		// a concurrent writer moves without taking this row's stripe: its iTunes
		// ID (a create claiming it) and its path (a batch upsert by ID renaming
		// it). Compared with the row the match returned, not with the incoming
		// one: a row whose PID or path the upsert itself is about to change
		// still matches.
		matched := *existing
		err = s.updateBookFile(existing.ID, file, bookFileMergeUpsert, true, func(old *BookFile) bool {
			return old.ITunesPersistentID == matched.ITunesPersistentID && old.FilePath == matched.FilePath
		})
		if !errors.Is(err, errBookFileMatchStale) {
			return err
		}
	}
	file.ID, file.BookID = origID, origBookID
	return &BookFileConflictError{BookID: origBookID, FileID: origID, Attempts: maxStageRetries}
}

// matchUpsertBookFile finds the stored row an upsert of file means: by iTunes
// ID, then path, and a caller-supplied ID's live row wins over both. nil when
// the upsert creates a new row. The row it returns is only a match;
// updateBookFile re-reads the row it writes.
func (s *PebbleStore) matchUpsertBookFile(file *BookFile) (*BookFile, error) {
	var existing *BookFile
	var err error

	// A retired row is never what an upsert by PID or path means: it is not a
	// file of the book it is keyed under, and rewriting it in place would put
	// the caller's file into the holder as another retired row. The lookup
	// treats it as no match, so the caller's row is created live (and claims the
	// key; see writeBookFileSecondaryIndexesFor). Matching by an explicit ID
	// below still reaches a retired row, which keeps Retired (bfStoredOwned).
	if file.ITunesPersistentID != "" {
		existing, err = s.getBookFileByPIDAny(file.ITunesPersistentID)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.Retired {
			existing = nil
		}
	}

	if existing == nil && file.FilePath != "" {
		existing, err = s.getBookFileByPathAny(file.FilePath)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.Retired {
			existing = nil
		}
	}

	// Same ID rule as the batch path (batchUpsertBookFilesAttempt): never
	// recreate a deleted row; a live ID is updated in place unless its PID is
	// held by a different live row.
	if file.ID != "" {
		live, gone, idErr := s.bookFileIDState(file.ID)
		if idErr != nil {
			return nil, idErr
		}
		switch {
		case gone:
			return nil, fmt.Errorf("UpsertBookFile %s: %w", file.ID, ErrBookFileRowDeleted)
		case live != nil:
			if existing != nil && existing.ID != live.ID && file.ITunesPersistentID != "" && existing.ITunesPersistentID == file.ITunesPersistentID {
				return nil, fmt.Errorf("UpsertBookFile %s: iTunes PID %s is held by live row %s: %w", file.ID, file.ITunesPersistentID, existing.ID, ErrBookFilePIDConflict)
			}
			existing = live
		}
	}

	return existing, nil
}

// BatchUpsertBookFiles upserts a slice of BookFile records using a single
// PebbleDB batch for all writes. Each file is matched by iTunes persistent ID
// (if set) or by file path, first against the rows already staged in this same
// batch and then against committed state. This amortises the per-Commit overhead
// across all records in the slice.
//
// The result is defined to equal what the same rows would produce through
// sequential UpsertBookFile calls: two rows sharing a FilePath (or a PID) become
// ONE stored row, with identity (ID, BookID, CreatedAt) from the first and
// content from the last. See the stagedByPath/stagedByPID comment inside for why
// the committed lookups alone cannot do this, and for why this merges where
// BatchCreateBookFiles refuses.
//
// MUTATES THE CALLER'S ROWS. It already did — a matched row has its ID, BookID
// and CreatedAt overwritten so the caller can read the stored identity back. The
// merge extends that to the LOSING element of a duplicate pair: it is overwritten
// with the row that superseded it, so every element of a duplicate group ends up
// carrying the winning ID. Content-wise the guarantee is narrower and stated
// exactly: the STORED row and the LAST element of the group agree, while an
// intermediate element of a 3+ group holds its immediate successor's copy rather
// than the final one. That is sufficient only because the post-commit memdb
// refresh below iterates `files` in slice order, so the last element publishes
// last — do not reorder that loop.
func (s *PebbleStore) BatchUpsertBookFiles(files []*BookFile) error {
	return s.batchUpsertBookFiles(files, nil, bookFileUpsertOpts{})
}

// BatchUpsertBookFilesKeepPaths is BatchUpsertBookFiles for a caller that
// reports where an EXTERNAL system thinks a file lives (the iTunes sync) rather
// than where the library keeps it. A row that matches an existing book_file —
// by iTunes PID, by path, by ID, or by a row staged earlier in the same batch —
// keeps that row's stored FilePath and Format whatever the incoming row
// carries; every other field merges exactly as in BatchUpsertBookFiles, so the
// caller still fills metadata and records its own location in ITunesPath. A row
// that matches nothing is created with the incoming FilePath, as before.
//
// Why: owner decision 2026-10-07, "Sync never moves files." FilePath is
// bfUpsertOwned, so through BatchUpsertBookFiles a sync that matched an
// organized row by PID wrote the iTunes location over it and pointed the book
// back at its old iTunes file.
func (s *PebbleStore) BatchUpsertBookFilesKeepPaths(files []*BookFile) error {
	return s.batchUpsertBookFiles(files, nil, bookFileUpsertOpts{keepStoredPath: true})
}

// bookFileUpsertOpts are per-caller rules for batchUpsertBookFiles.
type bookFileUpsertOpts struct {
	// keepStoredPath: a matched row keeps its stored FilePath and Format
	// (BatchUpsertBookFilesKeepPaths).
	keepStoredPath bool
}

// BatchUpsertScannedBookFiles is BatchUpsertBookFiles for the library scanner:
// a row whose Present flag is true (the scanner's own stat of its path
// succeeded) is written with Missing=false, in the same pebble batch as the rest
// of the row, so a file that comes back is visible again after one rescan. Rows
// with Present=false keep a stored Missing=true, exactly as BatchUpsertBookFiles
// does for every row.
func (s *PebbleStore) BatchUpsertScannedBookFiles(rows []ScannedBookFile) error {
	if len(rows) == 0 {
		return nil
	}
	files := make([]*BookFile, len(rows))
	present := make([]bool, len(rows))
	for i, r := range rows {
		files[i] = r.File
		present[i] = r.Present
	}
	return s.batchUpsertBookFiles(files, present, bookFileUpsertOpts{})
}

// batchUpsertBookFiles is the shared body. present is nil (no row observed on
// disk) or parallel to files.
func (s *PebbleStore) batchUpsertBookFiles(files []*BookFile, present []bool, opts bookFileUpsertOpts) error {
	if present != nil && len(present) != len(files) {
		return fmt.Errorf("batchUpsertBookFiles: %d presence flags for %d rows", len(present), len(files))
	}
	return s.partitionedBookFileWrite(files, present, func(fs []*BookFile, p []bool) (*stagedBookFileRows, error) {
		return s.batchUpsertBookFilesAttempt(fs, p, opts)
	})
}

// batchUpsertBookFilesAttempt is one staging pass of batchUpsertBookFiles; it
// returns the rows it staged as NEW, grouped by owner book (see
// partitionedBookFileWrite).
//
// It holds the file stripe of every row it rewrites from the first match
// lookup to the commit, like the retired-version writers and every single-row
// writer (UpdateBookFile, ModifyBookFile, PatchBookFileFields): without it a
// RetireBookFiles that read a row, and a scan that rewrote the same row, raced
// to commit and the retire wrote the row back as it had read it, losing the
// scan's update (and a field another writer had patched between this method's
// read and its commit was reverted the same way).
//
// The set of rows to lock is not known until the match lookups have run, and
// they must run under the stripes. So the attempt guesses it from a lock-free
// pre-lookup (upsertCandidateRowIDs), locks it, stages, and when staging
// matches a row outside the locked set (the pre-lookup went stale) it throws
// the stage away, adds that row, restores the caller's structs from a pristine
// deep copy (cloneBookFile) and stages again. That retry is inside the attempt on purpose:
// reporting it as a *staleStageError would make partitionedBookFileWrite count
// it as churn on the rows.
//
// LOCK ORDER: file stripes (ascending, de-duplicated) then the owner stripes
// taken by commitBookFileBatch; they are released right after the commit and
// BEFORE the memdb refresh and notifyBookFileChanges, which take book stripes.
// The stripes are not re-entrant: nothing called under them may take a file
// stripe (a ModifyBookFile callback must not write a book_file, and none does).
func (s *PebbleStore) batchUpsertBookFilesAttempt(files []*BookFile, present []bool, opts bookFileUpsertOpts) (*stagedBookFileRows, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if present != nil && len(present) != len(files) {
		return nil, fmt.Errorf("batchUpsertBookFiles: %d presence flags for %d rows", len(present), len(files))
	}

	// DEEP copies: the restore below must put back exactly what the caller
	// handed in. A shallow `*f` copy shares every pointer and slice with the
	// caller's struct, so a staging step that wrote through one would have
	// survived the restore. pristine is itself never handed out: each restore
	// takes a fresh clone, so a second retry also starts from the original.
	pristine := make([]BookFile, len(files))
	for i, f := range files {
		if f != nil {
			pristine[i] = cloneBookFile(f)
		}
	}
	held := s.upsertCandidateRowIDs(files)
	if batchUpsertAfterCandidatesHook != nil {
		batchUpsertAfterCandidatesHook()
	}
	for round := 0; ; round++ {
		unlock := s.lockBookFiles(slices.Sorted(maps.Keys(held)))
		var once sync.Once
		release := func() { once.Do(unlock) }
		staged, need, err := s.batchUpsertBookFilesStaged(files, present, opts, held, release)
		release()
		if len(need) == 0 {
			return staged, err
		}
		if round >= maxStageRetries {
			return nil, fmt.Errorf("batchUpsertBookFiles: the set of rows to lock kept growing: %w", errBookFileRowVanished)
		}
		for _, id := range need {
			held[id] = struct{}{}
		}
		for i, f := range files {
			if f != nil {
				*f = cloneBookFile(&pristine[i])
			}
		}
	}
}

// batchUpsertAfterCandidatesHook, when non-nil, runs in every
// batchUpsertBookFilesAttempt between the lock-free candidate lookup and the
// first stripe acquisition: the window in which the candidate set can go stale.
// Test-only.
var batchUpsertAfterCandidatesHook func()

// upsertCandidateRowIDs returns the IDs of the committed rows an upsert of files
// may rewrite, read without any lock: the row each file names by ID, by iTunes
// PID and by path. It is a guess; the staging pass re-derives the matches under
// the stripes and reports any row it did not guess (see
// batchUpsertBookFilesAttempt). A lookup error is ignored here because the
// staging pass hits the same error and reports it properly.
func (s *PebbleStore) upsertCandidateRowIDs(files []*BookFile) map[string]struct{} {
	ids := map[string]struct{}{}
	for _, f := range files {
		if f == nil {
			continue
		}
		if f.ID != "" {
			if live, _, err := s.bookFileIDState(f.ID); err == nil && live != nil {
				ids[live.ID] = struct{}{}
			}
		}
		if f.ITunesPersistentID != "" {
			if r, err := s.getBookFileByPIDAny(f.ITunesPersistentID); err == nil && r != nil {
				ids[r.ID] = struct{}{}
			}
		}
		if f.FilePath != "" {
			if r, err := s.getBookFileByPathAny(f.FilePath); err == nil && r != nil {
				ids[r.ID] = struct{}{}
			}
		}
	}
	return ids
}

// batchUpsertBookFilesStaged is one staging pass over files with the file
// stripes of held locked by the caller. It matches rows exactly as
// UpsertBookFile does. A matched committed row whose ID is not in held is
// collected and returned as need (nothing is committed then, release is not
// called and the caller adds those rows and starts over). Otherwise it commits,
// calls release as soon as the commit returns (before any step that takes a
// book stripe), and returns the rows it staged.
func (s *PebbleStore) batchUpsertBookFilesStaged(files []*BookFile, present []bool, opts bookFileUpsertOpts, held map[string]struct{}, release func()) (*stagedBookFileRows, []string, error) {
	needSet := map[string]struct{}{}
	batch := s.db.NewIndexedBatch()

	// Books whose aggregates this batch invalidates, in first-touched order.
	// Collected DURING the loop rather than derived from the caller's slice
	// because the match branch below can retarget a row: when an existing row is
	// found by PID or path, file.BookID is overwritten with that row's owner, so
	// the book this write actually affects is not always the one the caller named.
	// Recorded after that branch for exactly this reason.
	affectedBooks := make([]string, 0, len(files))
	seenBooks := make(map[string]struct{}, len(files))
	var newOwners []string
	var rewriteKeys []bookFileRewrite
	newRowsByOwner := map[string][]*BookFile{}
	rewriteFor := map[string]*BookFile{}
	// touchedRetired is set when a matched row is retired (before or after the
	// merge) and the rewrite changes what it answers to: a hash, its holder or
	// version, or its retired flag (retiredHashRelevantChange, retiredHashCache).
	touchedRetired := false
	refusals := map[*BookFile]string{}

	// Rows already staged in THIS batch, indexed the same two ways the committed
	// lookups below index them. Both lookups read s.db.Get, i.e. COMMITTED state,
	// so neither can see a row sitting in the still-uncommitted pebble.Batch: two
	// rows of one batch sharing a FilePath (or a PID) both missed, both took a
	// fresh ULID and both landed under distinct book_file:<bookID>:<id> keys. The
	// aggregate recompute at the bottom of this method then summed the duplicate
	// into Book.Duration and Book.FileSize, so a 600-second file read as 1200.
	// Measured and written up in TODO.md, "Two rows with the same FilePath in one
	// batch now corrupt Book.Duration".
	//
	// Keyed on the raw FilePath, not bookFilePathCRC: GetBookFileByPath CRCs to
	// find a candidate and then compares the stored path for exact equality, so
	// exact-string keying is what actually matches its semantics.
	//
	// WHY THIS MERGES WHERE BatchCreateBookFiles REFUSES. Its seenPIDs check
	// (BatchCreateBookFiles, above) returns an error on a within-batch PID
	// collision, because two CREATES of one PID is a caller bug with no defensible
	// resolution. This method is an UPSERT: handing it the same row twice must
	// produce exactly what two sequential UpsertBookFile calls produce, and that is
	// one row, not an error. Do not "harmonise" the two — the difference is the
	// semantics of the verb. TODO.md's Fix paragraph asks for this shape by name:
	// "merge a later row into the earlier one instead of writing a second key".
	//
	// Entries are never removed. A staged row stays reachable under every path and
	// PID it has carried during this batch, so a third row naming any of them
	// funnels into that same single row rather than escaping to a committed lookup
	// that would resolve to a row this batch has already retargeted.
	stagedByPath := make(map[string]*BookFile, len(files))
	stagedByPID := make(map[string]*BookFile, len(files))

	now := time.Now()
	for fileIdx, file := range files {
		if file == nil {
			continue
		}
		normalizeBookFileDuration(file) // CONS-18: repair ms durations at the chokepoint

		var existing *BookFile
		// existingRaw is the stored bytes existing was decoded from (nil for a
		// row staged earlier in this batch, which is not committed): the commit
		// compares them with the stored value (bookFileUnchanged).
		var existingRaw []byte
		var lookupErr error

		// BOTH staged maps are consulted before EITHER committed lookup, and the
		// order between them mirrors the committed order (PID, then path).
		// Interleaving the two — staged-PID, committed-PID, staged-path — reopens
		// the hole: a row whose PID is held by a different COMMITTED row would
		// retarget onto that row and slip past the path already staged here,
		// putting two rows back on one path.
		var mergeTarget *BookFile
		if file.ITunesPersistentID != "" {
			mergeTarget = stagedByPID[file.ITunesPersistentID]
		}
		if mergeTarget == nil && file.FilePath != "" {
			mergeTarget = stagedByPath[file.FilePath]
		}

		if mergeTarget != nil {
			// Same row, seen twice in one batch. Treat the staged row exactly as a
			// committed match is treated below: it supplies identity, the incoming
			// row supplies content.
			existing = mergeTarget
		} else {
			// A retired row is never an upsert's match by PID or path (see
			// UpsertBookFile): the caller's row is created live instead.
			if file.ITunesPersistentID != "" {
				existing, existingRaw, lookupErr = s.getBookFileByPIDRaw(file.ITunesPersistentID)
			}
			if lookupErr != nil {
				batch.Close()
				return nil, nil, lookupErr
			}
			if existing != nil && existing.Retired {
				existing, existingRaw = nil, nil
			}
			if existing == nil && file.FilePath != "" {
				existing, existingRaw, lookupErr = s.getBookFileByPathRaw(file.FilePath)
				if lookupErr != nil {
					batch.Close()
					return nil, nil, lookupErr
				}
				if existing != nil && existing.Retired {
					existing, existingRaw = nil, nil
				}
			}

			// A row that names the ID of a DELETED row must not bring it back.
			// Callers that hold rows across a long run (tag/duration backfill)
			// can be handed a row that a dedupe or DeleteBookFile removed
			// meanwhile; without this, the upsert found no match and wrote the
			// deleted row back under the same ID. So:
			//   - the ID is tombstoned (deleted): refuse the row, with a reason;
			//   - the ID names a LIVE row: update THAT row, even when another
			//     row shares its path (production still has duplicate-path
			//     rows; refusing would repeat on every backfill). The one
			//     exception is a real PID conflict: the incoming PID resolved
			//     to a different live row, which the PID-uniqueness rule owns;
			//   - the ID is unknown and not tombstoned: a fresh ID (the
			//     scanner pre-assigns ULIDs to new rows), so the path/PID
			//     matching above decides, as it always has.
			//
			// Chosen over row versions: IDs are ULIDs and never reused, so a
			// per-ID deletion tombstone answers "was this row deleted?" with
			// one point read and no field every writer must stamp.
			if file.ID != "" {
				live, liveRaw, gone, idErr := s.bookFileIDStateRaw(file.ID)
				if idErr != nil {
					batch.Close()
					return nil, nil, idErr
				}
				switch {
				case gone:
					refusals[file] = "row " + file.ID + " was deleted after it was read; an upsert never recreates a deleted row"
					continue
				case live != nil:
					if existing != nil && existing.ID != live.ID && file.ITunesPersistentID != "" && existing.ITunesPersistentID == file.ITunesPersistentID {
						refusals[file] = "row " + file.ID + " carries iTunes PID " + file.ITunesPersistentID + ", which live row " + existing.ID + " holds"
						continue
					}
					existing, existingRaw = live, liveRaw
				}
			}
		}

		if existing != nil {
			// A committed row this pass rewrites must be one whose stripe is held
			// (batchUpsertBookFilesAttempt). A row matched from THIS batch is staged,
			// not committed, and its stripe is already accounted for.
			if mergeTarget == nil {
				if _, ok := held[existing.ID]; !ok {
					needSet[existing.ID] = struct{}{}
				}
			}
			// Preserve identity fields; remove stale secondary indexes.
			file.ID = existing.ID
			file.BookID = existing.BookID
			file.CreatedAt = existing.CreatedAt
			file.UpdatedAt = now

			// The incoming row may be PARTIAL: the library scanner
			// (createBookFilesForBookWithAudio) and the iTunes sync hand this method bare
			// rows carrying only what they observed, and memdb-sourced rows lack
			// the stripped heavy fields (raw chromaprint, IntroTranscription).
			// Every field the caller does not own keeps its stored value when the
			// incoming one is zero/nil — the shared rule in bookfile_merge.go,
			// identical to UpsertBookFile. Before it, only the fingerprint fields
			// and IntroTranscription were restored and every rescan wiped 40
			// others (transcription state, Duration, media info, Missing,
			// SkipScan, provenance, scan cache). This method writes straight into
			// the batch rather than delegating to UpdateBookFile, so THIS is the
			// only merge on the batch path. An intentional clear goes through
			// UpdateBookFile, whose full-row mode lets zero values land.
			//
			// Two further rules, both in the same table: a row the scanner has
			// just stat'd (present[fileIdx]) writes Missing=false, and a row whose
			// FileHash differs from the stored one drops the content-derived
			// fields (duration, media info, tags, fingerprint, transcript) so the
			// backfills recompute them for the new bytes.
			mergeBookFileFromStored(file, existing, bookFileWriteUpsert, scanPresenceOf(present, fileIdx))
			if retiredHashRelevantChange(existing, file) {
				touchedRetired = true
			}
			if opts.keepStoredPath {
				keepStoredBookFilePath(file, existing)
			}

			if err := s.deleteBookFileSecondaryIndexes(batch, existing); err != nil {
				batch.Close()
				return nil, nil, err
			}

			if mergeTarget != nil {
				// The two structs now describe one row under one primary key, so the
				// batch.Set below OVERWRITES the staged row rather than adding a
				// second. Collapsing them here also settles the post-commit memdb
				// refresh, which iterates the caller's `files` slice: without this the
				// earlier element would still hold the losing copy and re-publish it
				// over the winner, with the same ID, purely on slice order. It is the
				// one place this method mutates a row OTHER than the one it is
				// currently processing — noted in the doc comment.
				//
				// The delete above ran first, so it dropped the index keys staged for
				// the pre-merge row (a changed FileHash or FilePath would otherwise
				// leave a dangling book_file_hash:/book_file_path: ref). Its LSH arm
				// resolves subprints from the COMMITTED fpidx_meta row, so LSH keys
				// staged moments ago by the earlier row survive it — inert in practice
				// because writeFingerprintLSHIndexes no-ops on an empty fingerprint and
				// every caller of this method leaves AcoustIDFingerprint empty (the
				// preserve-on-empty guard above then gives both rows the same restored
				// bytes, hence the same keys). A batch carrying two DIFFERENT non-empty
				// fingerprints for one path would strand the first row's fpidx rows;
				// no caller does that today.
				*mergeTarget = *file
			}
		} else {
			if err := refuseRetiredInsert(file); err != nil {
				batch.Close()
				return nil, nil, err
			}
			if file.ID == "" {
				id, err := newULID()
				if err != nil {
					batch.Close()
					return nil, nil, err
				}
				file.ID = id
			}
			if file.CreatedAt.IsZero() {
				file.CreatedAt = now
			}
			file.UpdatedAt = now
		}
		// Owner guard inputs (book_delete_owns_files.go): a new row needs its
		// book to exist at commit; a matched row is rewritten in place and
		// must still be committed at commit. A row matched from THIS batch
		// (mergeTarget) is neither — it is staged, not committed.
		if existing == nil {
			newOwners = append(newOwners, file.BookID)
			newRowsByOwner[file.BookID] = append(newRowsByOwner[file.BookID], file)
		} else if mergeTarget == nil {
			rk := []byte(fmt.Sprintf("book_file:%s:%s", existing.BookID, existing.ID))
			rewriteKeys = append(rewriteKeys, bookFileUnchanged(rk, existingRaw))
			rewriteFor[string(rk)] = file
		}

		if _, ok := seenBooks[file.BookID]; !ok && file.BookID != "" {
			seenBooks[file.BookID] = struct{}{}
			affectedBooks = append(affectedBooks, file.BookID)
		}

		// T020: drop AcoustIDSeg0..6 from the stored value via a copy.
		data, err := marshalBookFileDropSegs(file)
		if err != nil {
			batch.Close()
			return nil, nil, err
		}

		key := []byte(fmt.Sprintf("book_file:%s:%s", file.BookID, file.ID))
		if err := batch.Set(key, data, nil); err != nil {
			batch.Close()
			return nil, nil, err
		}

		if err := s.writeBookFileSecondaryIndexesFor(batch, file); err != nil {
			batch.Close()
			return nil, nil, err
		}

		// Record AFTER staging, so a row that failed to stage is never offered as a
		// merge target. Both keys are registered even on a merge: the winning struct
		// becomes reachable under its own path/PID as well as under the earlier
		// row's, which is what keeps a third duplicate funnelling into it.
		if file.FilePath != "" {
			stagedByPath[file.FilePath] = file
		}
		if file.ITunesPersistentID != "" {
			stagedByPID[file.ITunesPersistentID] = file
		}
	}

	if len(needSet) > 0 {
		// A matched row was not in the locked set: nothing is committed, and the
		// caller locks these rows too and stages again (batchUpsertBookFilesAttempt).
		batch.Close()
		return nil, slices.Sorted(maps.Keys(needSet)), nil
	}

	durErr := s.commitBookFileBatch(batch, affectedBooks, newOwners, rewriteKeys)
	// The file stripes are released here, BEFORE the memdb refresh and the
	// aggregate recompute below: the recompute writes the book under lockBook,
	// and no file stripe may be held while a book stripe is taken.
	release()
	if !bookFileApplied(durErr) {
		return &stagedBookFileRows{byOwner: newRowsByOwner, byRewriteKey: rewriteFor, refusals: refusals}, nil, durErr
	}
	if touchedRetired {
		s.retiredHash.noteRetiredRowsChanged()
	}
	// Refresh memdb for every upserted file. UpdateBookFile does this per row;
	// BatchUpsertBookFiles historically did not, so after a batch write the memdb
	// view (what GetAllBookFiles / the UI read) stayed stale until the next warmup.
	// That made whole-library batch backfills (e.g. maintenance.tag-backfill) look
	// like they did nothing on re-read and forced redundant re-runs. Keep memdb in
	// sync here so batch writes are immediately visible.
	for _, file := range files {
		if file != nil {
			s.UpsertBookFileToMemDB(file)
		}
	}
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "batch_upsert_book_files")

	// ONE recompute per affected book, not one per row — the same shape
	// DeleteBookFilesByIDs uses, and for the same reason.
	//
	// This method previously did NOT recompute at all. Every other BookFile
	// mutator reaches RecomputeBookAggregates through notifyBookFileChange; this
	// one skipped it, so a batch write left Book.Duration and Book.FileSize at
	// whatever the last single-row write (or the original import) had set. The
	// failure was silent: the rows themselves were correct, only the parent
	// book's summed fields were stale, and nothing on the write path reported it.
	// A whole-library batch backfill could therefore correct every file's duration
	// and leave every book still displaying the wrong total.
	//
	// Ordered after the memdb refresh above to match DeleteBookFilesByIDs. The
	// ordering is not load-bearing for the sum itself — RecomputeBookAggregates
	// reads via GetBookFiles, which iterates Pebble directly rather than memdb, so
	// it sees the rows committed above regardless — but keeping the two plural
	// paths in the same order means a future change to either has one shape to
	// reason about, not two.
	//
	// Best-effort, like every other caller: the rows are committed, and a failure
	// to refresh a derived aggregate must not be reported as a failed write.
	s.notifyBookFileChanges(affectedBooks)
	return &stagedBookFileRows{byOwner: newRowsByOwner, byRewriteKey: rewriteFor, refusals: refusals}, nil, durErr
}

// GetBookFileByID returns a single BookFile by bookID and fileID.
func (s *PebbleStore) GetBookFileByID(bookID, fileID string) (*BookFile, error) {
	return s.getBookFileByID(bookID, fileID)
}

// MoveBookFilesToBook reassigns BookFile records from sourceBookID to targetBookID.
//
// BOTH books' aggregates are recomputed, and the moved rows are refreshed in
// memdb. This method previously did NEITHER, and it is the only BookFile mutator
// that changes which book a row belongs to — so it is also the only one where
// recomputing a single book is not enough. Duration and FileSize moved between
// two books while both books' cached totals kept their pre-move values: the
// source still counted runtime it no longer owned, and the target did not count
// runtime it had just gained. Nothing re-derived either total afterwards
// (maintenance.recompute-book-aggregates is one-shot and refuses to run once its
// sentinel is set), so the wrong numbers were permanent.
//
// This is the merge path. All seven production callers are dedup/merge/regroup
// flows — internal/merge/service.go, internal/dedup/split_book_merge.go,
// internal/plugins/maintenance/{itunes_regroup,fs_regroup_xml}.go and the version
// split/create handlers — so every merge of two duplicate books left the survivor
// displaying a runtime that predated the merge.
//
// A fully drained source keeps its old totals rather than dropping to zero: that
// is RecomputeBookAggregates' partial-data rule (no files carry a Duration, so it
// declines to overwrite a populated value with a less-complete sum) and it is
// deliberate. In the merge flow the drained source is deleted immediately after,
// so the retained value is discarded with it.
func (s *PebbleStore) MoveBookFilesToBook(fileIDs []string, sourceBookID, targetBookID string) error {
	return s.MoveBookFilesToBookBulk([]BookFileMove{{FileIDs: fileIDs, SourceBookID: sourceBookID}}, targetBookID)
}

// BookFileMove names one source book and the rows to take from it.
type BookFileMove struct {
	// FileIDs are book_file row IDs that currently belong to SourceBookID.
	FileIDs []string
	// SourceBookID is the book those rows are moving away from.
	SourceBookID string
}

// MoveBookFilesToBookBulk moves rows from MANY source books into one target in a
// single atomic batch, recomputing each distinct book's aggregates exactly ONCE.
//
// WHY THIS EXISTS: the three regroup/merge callers move files in a loop — and two
// of them move ONE FILE PER CALL. Once MoveBookFilesToBook started recomputing
// both books (which it must, or the totals are simply wrong), a regroup moving
// 2,000 files would pay 4,000 recomputes, each re-reading the target's entire and
// steadily growing file set. That is the same O(N^2) shape that took
// dedup.full-scan silent for 3+ hours on 2026-07-05. Coalescing here keeps the
// correctness fix from buying itself a performance regression.
//
// Semantics are otherwise identical to calling MoveBookFilesToBook once per move:
// every row must currently exist under its stated source, and any miss fails the
// whole batch without writing anything.
func (s *PebbleStore) MoveBookFilesToBookBulk(moves []BookFileMove, targetBookID string) error {
	// Re-read and re-stage when a source row changed after it was read; the
	// re-read then reports a row that is gone as "file not found".
	return restageBookFileBatch("MoveBookFilesToBookBulk", func(rows *bookFileRowCache) error {
		return s.moveBookFilesToBookBulkAttempt(rows, moves, targetBookID)
	})
}

func (s *PebbleStore) moveBookFilesToBookBulkAttempt(rows *bookFileRowCache, moves []BookFileMove, targetBookID string) error {
	if len(moves) == 0 {
		return nil
	}

	batch := s.db.NewIndexedBatch()

	// Retained so the post-commit memdb refresh can replay exactly the rows that
	// were written, rather than re-reading them under their new keys.
	moved := make([]*BookFile, 0, len(moves))
	var oldKeys []bookFileRewrite

	// Distinct books touched, in first-seen order. The target is seeded first so
	// it is recomputed even when every move turns out to be a self-move.
	affected := []string{targetBookID}
	seen := map[string]struct{}{targetBookID: {}}

	for _, mv := range moves {
		for _, fid := range mv.FileIDs {
			f, raw, err := rows.read(s, bookFileKey(mv.SourceBookID, fid))
			if err != nil {
				batch.Close()
				return fmt.Errorf("file not found: %s: %w", fid, err)
			}
			if f == nil {
				batch.Close()
				return fmt.Errorf("file not found: %s", fid)
			}
			// A retired row belongs to its retired version, not to a book: only
			// UnretireBookFiles and RehomeRetiredVersion move it.
			if f.Retired {
				batch.Close()
				return fmt.Errorf("move book_file %s: %w", fid, ErrBookFileRetired)
			}

			// Delete old primary key
			oldKey := []byte(fmt.Sprintf("book_file:%s:%s", mv.SourceBookID, fid))
			oldKeys = append(oldKeys, bookFileUnchanged(oldKey, raw))
			if err := batch.Delete(oldKey, nil); err != nil {
				batch.Close()
				return err
			}

			// Delete old secondary indexes
			if err := s.deleteBookFileSecondaryIndexes(batch, f); err != nil {
				batch.Close()
				return err
			}

			// Update book ID and write under new primary key
			f.BookID = targetBookID
			f.stampUpdatedAt(time.Now())

			// Stored form (T020), like every other row write: the secondary
			// indexes below are derived from it (bookFileStoredForm), so a row
			// that kept the legacy segments here would keep them with no
			// book_file_acoustid: key.
			data, err := marshalBookFileDropSegs(f)
			if err != nil {
				batch.Close()
				return err
			}
			newKey := []byte(fmt.Sprintf("book_file:%s:%s", targetBookID, fid))
			if err := batch.Set(newKey, data, nil); err != nil {
				batch.Close()
				return err
			}

			// Re-create secondary indexes with updated bookID
			if err := writeBookFileSecondaryIndexes(batch, f); err != nil {
				batch.Close()
				return err
			}

			moved = append(moved, f)
		}

		if _, ok := seen[mv.SourceBookID]; !ok && mv.SourceBookID != "" {
			seen[mv.SourceBookID] = struct{}{}
			affected = append(affected, mv.SourceBookID)
		}
	}

	// The target must still exist when the rows land on it, checked under its
	// owner stripe, so a concurrent DeleteBook of the target either sees these
	// rows (and refuses) or has already committed (and this move refuses).
	//
	// The source rows were read before the stripes were taken, so each one's
	// old key is re-checked under them: a row deleted meanwhile must not be
	// recreated under the target, a row a concurrent move already took
	// must not end up under two books, and a row a writer without the file
	// stripe rewrote in place must not be moved from its stale read (the
	// move would delete the fresh row and write the stale content under the
	// new key).
	durErr := s.commitBookFileBatch(batch, affected, []string{targetBookID}, oldKeys)
	if !bookFileApplied(durErr) {
		return durErr
	}

	// Post-commit derived-state refresh. Every other BookFile mutator runs these
	// four steps (see CreateBookFile and UpdateBookFile); this one ran none of
	// them, so a move updated Pebble and left every cache reading the old world.
	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "move_book_files_to_book")

	// memdb is keyed by file ID, so re-inserting the moved row replaces it in
	// place with the new BookID — no delete-then-insert is needed. memdb is what
	// GetAllBookFilesCore and the UI read, and before this fix it kept the OLD
	// BookID, so the move was invisible to every memdb reader until the next
	// warmup. Measured: with all four post-commit steps removed, memdb still
	// reports the pre-move owner.
	//
	// This loop is deliberately NOT the only thing that re-syncs memdb — the
	// recompute below reaches GetBookFiles for both books and re-syncs them as a
	// side effect, so removing this loop alone does not currently break the
	// visible behaviour (measured). Keep it anyway: notifyBookFileChanges is
	// best-effort and swallows its errors, so on a failed recompute that side
	// effect does not happen and memdb would silently keep the old owner. This is
	// the step that makes memdb correctness independent of a best-effort call,
	// and it is what every other BookFile mutator does.
	for _, f := range moved {
		s.UpsertBookFileToMemDB(f)
	}

	// Every distinct book touched, in ONE call. Passing them together rather than
	// as per-book notifyBookFileChange calls means a failure on any of them is
	// reported by the same aggregated Error, and a self-move (source == target,
	// which the regroup callers can produce) is deduped by `seen` into a single
	// recompute rather than two.
	s.notifyBookFileChanges(affected)
	return durErr
}

// UpdateBookFileHashes records the hashes of a tag write on a BookFile row.
//
//   - originalHash is filehash.BookFileHash (sampled, the same kind as
//     file_hash) of the bytes BEFORE the write. It fills original_file_hash
//     only when the stored value is not already a frozen sampled digest, and
//     marks it FileHashKindSampled. It must never be a whole-file SHA-256:
//     that differs from the sampled digest of the same bytes for any large
//     file, and the integrity check would report the pair as an outside change.
//   - postMetadataHash is the whole-file SHA-256 after the write (unchanged).
//   - fileHash is filehash.BookFileHash of the bytes just written; when
//     non-empty it replaces file_hash. Without it a tag write left file_hash
//     describing the OLD bytes, so the next rescan saw a different hash for
//     the same audio and treated the file as replaced.
//   - fileSize is the length of the bytes fileHash describes; when positive it
//     replaces file_size, and the book's aggregates are recomputed if it moved.
//     It is written only together with fileHash: the scanner's cheap change
//     check compares the stored size with the file's, so a new size beside an
//     old hash would hide the stale hash from every later scan.
func (s *PebbleStore) UpdateBookFileHashes(id, originalHash, postMetadataHash, fileHash string, fileSize int64) error {
	// The read and the write are one step under the row's stripe. The write
	// puts back the whole row as read, so without the stripe a field another
	// writer committed in between (a TranscribeStatus from a whole-row update,
	// a SkipScan patch) was reverted by a write meant to change only hashes.
	// Every single-row book_file writer takes the same stripe.
	unlock := s.lockBookFile(id)
	var (
		bookID string
		notify hashNotify
	)
	// Deferred for the same reason as in updateBookFile: a panic must not
	// leave the stripe held.
	defer func() {
		unlock()
		if notify != hashNotifyNone {
			s.notifyBookFileChangeKeeping(bookID, notify == hashNotifySize)
		}
	}()
	var err error
	bookID, notify, err = s.updateBookFileHashesLocked(id, originalHash, postMetadataHash, fileHash, fileSize)
	if !bookFileApplied(err) { // see updateBookFile
		notify = hashNotifyNone
	}
	return err
}

// updateBookFileHashesReadHook, when set, runs between UpdateBookFileHashes'
// read of the row and its write, with the stripe held. A seam for the
// concurrent-writer test; nil in production.
var updateBookFileHashesReadHook func()

func (s *PebbleStore) updateBookFileHashesLocked(id, originalHash, postMetadataHash, fileHash string, fileSize int64) (string, hashNotify, error) {
	// Find the file across all books via the secondary id index. Each attempt
	// reads the row afresh and re-applies the hashes to it: the file stripe does
	// not serialise this read against writers that take none (batch upserts, a
	// create claiming an iTunes ID, the fingerprint sweeps), so the commit
	// compares the stored bytes with these (commitBookFileBatch), and a row
	// that changed gets the hashes on top of the change, not the other way round.
	bookID := ""
	notify := hashNotifyNone
	_, err := rmwBookFile(&bookID, id, func() (bool, error) {
		old, raw, err := s.readBookFileRowByIDIndex(id, "UpdateBookFileHashes")
		if err != nil {
			return false, err
		}
		bookID = old.BookID
		if updateBookFileHashesReadHook != nil {
			updateBookFileHashesReadHook()
		}

		bf := *old
		if originalHash != "" && !originalHashFrozen(&bf) {
			bf.OriginalFileHash = originalHash
			bf.OriginalFileHashKind = FileHashKindSampled
		}
		if postMetadataHash != "" {
			bf.PostMetadataHash = postMetadataHash
		}
		if fileHash != "" {
			bf.FileHash = fileHash
			if fileSize > 0 {
				bf.FileSize = fileSize
			}
		}

		// Through updateBookFileOver, not a raw Set. FileHash and
		// OriginalFileHash are secondary-indexed (book_file_hash:), and the memdb
		// projection must see the new hash too; the raw Set this replaced refreshed
		// neither. The row is the stored row, so the replace-mode merge inside
		// restores nothing it needs.
		notify, err = s.writeHashesOver(old, raw, &bf)
		return notify != hashNotifyNone, err
	})
	return bookID, notify, err
}

// SetBookFileHash sets file_hash on a BookFile record in PebbleDB, and also
// sets original_file_hash if it is currently empty, matching scanner behaviour.
func (s *PebbleStore) SetBookFileHash(id, hash string) error {
	unlock := s.lockBookFile(id)
	var (
		bookID string
		notify hashNotify
	)
	defer func() {
		unlock()
		if notify != hashNotifyNone {
			s.notifyBookFileChangeKeeping(bookID, notify == hashNotifySize)
		}
	}()
	// Each attempt reads the row afresh and sets the hash on it; the commit
	// compares the stored bytes with that read (commitBookFileBatch). A row
	// that a writer without the file stripe changed in between — the scanner's
	// batch upsert, a create claiming its iTunes ID, a fingerprint sweep —
	// keeps that change, and the hash lands on top of it. After
	// maxStageRetries lost races it returns a *BookFileConflictError
	// (errors.Is ErrBookFileConflict) and writes nothing.
	var uerr error
	_, uerr = rmwBookFile(&bookID, id, func() (bool, error) {
		old, raw, err := s.readBookFileRowByIDIndex(id, "SetBookFileHash")
		if err != nil {
			return false, err
		}
		bookID = old.BookID

		bf := *old
		bf.FileHash = hash
		if bf.OriginalFileHash == "" {
			// Both callers (backfill-file-hashes, extract-wav-clips) pass
			// filehash.BookFileHash, the digest file_hash always holds.
			bf.OriginalFileHash = hash
			bf.OriginalFileHashKind = FileHashKindSampled
		}
		bf.stampUpdatedAt(time.Now())

		// Through updateBookFileOver, as in UpdateBookFileHashes, not a raw Set:
		// file_hash and original_file_hash are secondary-indexed (book_file_hash:,
		// book_file_orig_hash:) and the memdb projection must see them. The raw
		// Set this replaced refreshed neither, so GetBookBySegmentFileHash missed
		// every hash extract-wav-clips recorded.
		notify, err = s.writeHashesOver(old, raw, &bf)
		return notify != hashNotifyNone, err
	})
	if !bookFileApplied(uerr) { // see updateBookFile
		notify = hashNotifyNone
	}
	return uerr
}

// hashNotify is what a hash write asks of its book's aggregates.
type hashNotify int

const (
	hashNotifyNone hashNotify = iota
	hashNotifySize            // the size moved, no file's length did
	hashNotifyAll             // which rows count may have changed
)

// writeHashesOver commits a hash-and-size rewrite of old (read as raw) and reports
// which of the book's aggregates need a recompute. The generic recompute is off
// (updateBookFileOver's recomputeAggregates false): a hash write that changes
// FileSize still triggers it there, but a hash alone does so only when it can
// change an equality between two of the book's rows, which
// hashWriteMovesAggregate decides. Fresh, unrelated hashes at an unchanged size
// therefore cost no recompute; a new size recomputes the size alone; and a hash
// that makes a missing row the repoint duplicate of a present one (or breaks
// that pairing) leaves Book.Duration correct.
func (s *PebbleStore) writeHashesOver(old *BookFile, raw []byte, bf *BookFile) (hashNotify, error) {
	moved, err := s.updateBookFileOver(old, raw, bf, bookFileMergeReplace, false, nil)
	switch {
	case bookFileApplied(err) && s.hashWriteMovesAggregate(old, bf):
		return hashNotifyAll, err
	case moved:
		return hashNotifySize, err
	}
	return hashNotifyNone, err
}

// ClearAllAcoustIDFingerprints wipes AcoustIDSeg0..6 on every BookFile and
// drops the matching book_file_acoustid:<seg> secondary index entries in
// batched Pebble commits — one fsync per batchSize records instead of one
// per UpdateBookFile call. The progress callback is invoked roughly every
// 5000 records with (processed, cleared, total).
//
// Returns (cleared, total, err). cleared counts only files that actually had
// at least one non-empty segment.
func (s *PebbleStore) ClearAllAcoustIDFingerprints(ctx context.Context, batchSize int, progress func(processed, cleared, total int)) (int, int, error) {
	if batchSize <= 0 {
		batchSize = 2000
	}

	// First pass: collect primary keys so we don't hold an iterator open while
	// we mutate Pebble underneath it. 308K keys at ~50 bytes each ≈ 15MB — fine.
	prefix := []byte("book_file:")
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: []byte("book_file;"),
	})
	if err != nil {
		return 0, 0, err
	}
	type ref struct {
		key  []byte
		data []byte
	}
	var refs []ref
	for iter.First(); iter.Valid(); iter.Next() {
		key := iter.Key()
		if !strings.HasPrefix(string(key), "book_file:") {
			continue
		}
		// Skip secondary indexes — only primary book_file:<bookID>:<fileID>.
		if c := strings.Count(string(key), ":"); c != 2 {
			continue
		}
		kc := make([]byte, len(key))
		copy(kc, key)
		vc := make([]byte, len(iter.Value()))
		copy(vc, iter.Value())
		refs = append(refs, ref{key: kc, data: vc})
	}
	if err := iter.Close(); err != nil {
		return 0, 0, err
	}

	total := len(refs)
	cleared := 0
	processed := 0
	chunkRows := min(batchSize, sweepChunkRows)
	var chunk, busy []sweepRowRef

	// Pre-check needles: a row whose JSON contains none of these is
	// guaranteed to have no fingerprint data and can be skipped without
	// the (now-expensive) json.Unmarshal/Marshal round-trip. The
	// AcoustIDFingerprint []byte field can be 230 KB–1 MB of base64 per
	// row, so unmarshaling all 308 K rows just to check emptiness costs
	// ~10 minutes at ~33 rows/sec. With these needles the skip path is
	// ~5000 rows/sec and the slow path runs only for rows that actually
	// need clearing.
	//
	// Why two needles per seg: omitempty-tagged fields can either be
	// absent (no key) or present-but-empty (`"":""`). Either way the
	// fingerprint is empty. Same logic for the raw fp.
	var (
		fpNeedle   = []byte(`"acoustid_fingerprint":"`)
		seg0Needle = []byte(`"acoustid_seg0":"`)
		seg1Needle = []byte(`"acoustid_seg1":"`)
		seg2Needle = []byte(`"acoustid_seg2":"`)
		seg3Needle = []byte(`"acoustid_seg3":"`)
		seg4Needle = []byte(`"acoustid_seg4":"`)
		seg5Needle = []byte(`"acoustid_seg5":"`)
		seg6Needle = []byte(`"acoustid_seg6":"`)
		emptyStr   = []byte(`""`)
	)
	// hasNonEmpty returns true if the needle appears and is not
	// immediately followed by `""` (i.e. the field exists with a value).
	hasNonEmpty := func(data, needle []byte) bool {
		idx := bytes.Index(data, needle)
		if idx < 0 {
			return false
		}
		after := idx + len(needle)
		// needle ends with `:"` — the byte after that is the first char
		// of the value. If it's a closing quote, the value is empty.
		if after-1 >= 0 && after-1 < len(data) && data[after-1] == '"' {
			// Check immediately past the needle: if it's the closing
			// quote of an empty string we have `"":""` — empty value.
			if after < len(data) && data[after] == '"' {
				return false
			}
		}
		_ = emptyStr // referenced for documentation; bytes.Equal not needed
		return true
	}

	hasFingerprintBytes := func(data []byte) bool {
		return hasNonEmpty(data, fpNeedle) ||
			hasNonEmpty(data, seg0Needle) ||
			hasNonEmpty(data, seg1Needle) ||
			hasNonEmpty(data, seg2Needle) ||
			hasNonEmpty(data, seg3Needle) ||
			hasNonEmpty(data, seg4Needle) ||
			hasNonEmpty(data, seg5Needle) ||
			hasNonEmpty(data, seg6Needle)
	}

	// stage decides from the bytes it is given — the bytes the row held when the
	// sweep read it, or, on a compare-and-swap retry, when it was re-read — so a
	// row that a concurrent writer changed (or already cleared) is judged on its
	// current state, not on the snapshot taken at the start of the sweep.
	stage := func(b *GatedBatch, r sweepRowRef) (func(), bool, error) {
		// Fast skip: raw bytes don't carry any of the fp/seg fields with
		// a non-empty value. Saves the json.Unmarshal cost — which has
		// to decode AcoustIDFingerprint's multi-KB base64 even when we
		// only care about it being empty.
		if !hasFingerprintBytes(r.raw) {
			return nil, false, nil
		}

		var f BookFile
		if err := unmarshalBookFile(r.raw, &f); err != nil {
			return nil, false, nil
		}

		if f.AcoustIDSeg0 == "" && f.AcoustIDSeg1 == "" && f.AcoustIDSeg2 == "" &&
			f.AcoustIDSeg3 == "" && f.AcoustIDSeg4 == "" && f.AcoustIDSeg5 == "" &&
			f.AcoustIDSeg6 == "" && len(f.AcoustIDFingerprint) == 0 {
			return nil, false, nil
		}

		// Delete each acoustid secondary index entry.
		for _, seg := range [7]string{f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2,
			f.AcoustIDSeg3, f.AcoustIDSeg4, f.AcoustIDSeg5, f.AcoustIDSeg6} {
			if seg == "" {
				continue
			}
			if err := b.Delete([]byte("book_file_acoustid:"+seg), nil); err != nil {
				return nil, false, err
			}
		}

		f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2 = "", "", ""
		f.AcoustIDSeg3, f.AcoustIDSeg4, f.AcoustIDSeg5, f.AcoustIDSeg6 = "", "", "", ""
		// Whole-file fp + duration are part of "fingerprint state" — clearing
		// segs without clearing these would leave reset-all in a broken
		// half-cleared state and the LSH index orphaned.
		f.AcoustIDFingerprint = nil
		f.AcoustIDFingerprintDurationSec = 0
		f.AcoustIDFPVersion = 0
		f.FingerprintedAt = nil
		f.UpdatedAt = time.Now()

		data, err := json.Marshal(&f)
		if err != nil {
			return nil, false, nil
		}
		if err := b.Set(r.key, data, nil); err != nil {
			return nil, false, err
		}
		return func() {
			cleared++
			// Keep memdb in lock-step with Pebble so subsequent in-RAM lookups
			// don't return stale seg values.
			if s.UseMemDB {
				s.UpsertBookFileToMemDB(&f)
			}
		}, true, nil
	}
	flush := func() error {
		b, err := s.commitBookFileSweepChunk(chunk, stage)
		busy = append(busy, b...)
		chunk = chunk[:0]
		return err
	}

	for _, r := range refs {
		select {
		case <-ctx.Done():
			return cleared, total, ctx.Err()
		default:
		}

		processed++

		// Rows with no fingerprint data are not queued: they are skipped by the
		// same needle check the stager applies, without a batch slot.
		if progress != nil && processed%5000 == 0 {
			progress(processed, cleared, total)
		}
		if !hasFingerprintBytes(r.data) {
			continue
		}
		chunk = append(chunk, sweepRowRef{key: r.key, raw: r.data})
		if len(chunk) >= chunkRows {
			if err := flush(); err != nil {
				return cleared, total, err
			}
			if progress != nil {
				progress(processed, cleared, total)
			}
		}
	}
	if err := flush(); err != nil {
		return cleared, total, err
	}
	// Rows other writers kept changing get one more full budget now that the
	// rest of the library is done (the writers have often moved on).
	busy, err = s.retrySweepRows(busy, stage)
	if err != nil {
		return cleared, total, err
	}
	if len(busy) > 0 {
		// The LSH index is wiped below as if every fingerprint were gone. A row
		// that kept changing under the sweep still carries its fingerprint, so
		// wiping now would orphan it from the index. The wipe runs only when no
		// row is left unswept; the caller reports the busy rows, and re-running
		// the reset clears them and then wipes the index.
		return cleared, total, &BookFileSweepConflictError{Op: "ClearAllAcoustIDFingerprints", Rows: len(busy)}
	}

	// Wipe the LSH index in one prefix-delete pass — every per-row meta
	// entry is gone anyway since we just cleared every fingerprint, so we
	// don't need to look up individual subprints. RangeDelete is much
	// cheaper than 308K × 64 individual Deletes.
	wipeBatch := s.db.NewBatch()
	if err := wipeBatch.DeleteRange([]byte(lshKeyPrefix), []byte("fpidx;"), nil); err != nil {
		_ = wipeBatch.Close()
		return cleared, total, err
	}
	if err := wipeBatch.DeleteRange([]byte(lshMetaKeyPrefix), []byte("fpidx_meta;"), nil); err != nil {
		_ = wipeBatch.Close()
		return cleared, total, err
	}
	if err := wipeBatch.Commit(pebble.Sync); err != nil {
		return cleared, total, err
	}

	if progress != nil {
		progress(processed, cleared, total)
	}

	s.InvalidateLibraryStats()
	s.MarkQuickQueryDirty("no_fingerprints", "clear_all_acoustid_fingerprints")
	return cleared, total, nil
}

// SweepBookFileSegDrop iterates all primary book_file: rows in Pebble and
// rewrites any row that still carries AcoustIDSeg0..6 values, removing those
// fields from the stored JSON and deleting the corresponding
// book_file_acoustid: secondary index entries.
//
// T020 background sweep. Design notes:
//   - Reads raw Pebble bytes to avoid the memdb route (which has already
//     stripped segs in memory, T019).  This is the same pattern used by
//     ClearAllAcoustIDFingerprints (line ~10616 in this file).
//   - Uses byte-needle fast-skip to avoid json.Unmarshal on already-clean rows.
//   - If dryRun is true the method scans and counts but writes nothing.
//   - Resumable: re-running after a partial apply produces the same result —
//     rows already rewritten have no seg needles and are fast-skipped.
//   - batchSize controls how many rewrites are committed per Pebble sync
//     (0 → default 1000).
//   - progress is called roughly every batchSize rewrites with (rewrite, total).
func (s *PebbleStore) SweepBookFileSegDrop(
	ctx context.Context,
	dryRun bool,
	batchSize int,
	progress func(rewrite, total int),
) (SweepBookFileSegDropResult, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}
	var result SweepBookFileSegDropResult

	// Pass 1: collect primary keys + raw values so we don't hold an iterator
	// open while mutating Pebble.
	prefix := []byte("book_file:")
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: []byte("book_file;"),
	})
	if err != nil {
		return result, err
	}
	type ref struct {
		key  []byte
		data []byte
	}
	var refs []ref
	for iter.First(); iter.Valid(); iter.Next() {
		key := iter.Key()
		if !strings.HasPrefix(string(key), "book_file:") {
			continue
		}
		// Primary keys are book_file:<bookID>:<fileID> — exactly 2 colons.
		if strings.Count(string(key), ":") != 2 {
			continue
		}
		kc := make([]byte, len(key))
		copy(kc, key)
		vc := make([]byte, len(iter.Value()))
		copy(vc, iter.Value())
		refs = append(refs, ref{key: kc, data: vc})
	}
	if err := iter.Close(); err != nil {
		return result, err
	}
	result.Total = len(refs)

	// seg needles (omitempty — field is absent when empty, so any occurrence
	// means the value is non-empty).
	seg0N := []byte(`"acoustid_seg0":"`)
	seg1N := []byte(`"acoustid_seg1":"`)
	seg2N := []byte(`"acoustid_seg2":"`)
	seg3N := []byte(`"acoustid_seg3":"`)
	seg4N := []byte(`"acoustid_seg4":"`)
	seg5N := []byte(`"acoustid_seg5":"`)
	seg6N := []byte(`"acoustid_seg6":"`)

	hasSegNeedle := func(data []byte) bool {
		return bytes.Contains(data, seg0N) ||
			bytes.Contains(data, seg1N) ||
			bytes.Contains(data, seg2N) ||
			bytes.Contains(data, seg3N) ||
			bytes.Contains(data, seg4N) ||
			bytes.Contains(data, seg5N) ||
			bytes.Contains(data, seg6N)
	}

	if dryRun {
		for _, r := range refs {
			select {
			case <-ctx.Done():
				return result, ctx.Err()
			default:
			}
			if !hasSegNeedle(r.data) {
				result.Skipped++
				continue
			}
			result.Rewrite++
		}
		return result, nil
	}

	// Pass 2: rewrite rows that carry seg needles, in small chunks committed
	// under the owner stripes and compared with the bytes read (a row a
	// concurrent writer changed is re-read and re-judged, never overwritten from
	// the snapshot taken in pass 1; see commitBookFileSweepChunk).
	var chunk []sweepRowRef
	chunkRows := min(batchSize, sweepChunkRows)
	stage := func(b *GatedBatch, r sweepRowRef) (func(), bool, error) {
		if !hasSegNeedle(r.raw) {
			// Only rows that carried segs when read are queued, so this is a row
			// re-read after a refused commit that no longer needs a rewrite.
			// Counted, so Rewrite+Skipped+Errors+Conflicts adds up to Total.
			return func() { result.Skipped++ }, false, nil
		}
		var f BookFile
		if err := unmarshalBookFile(r.raw, &f); err != nil {
			slog.Warn("SweepBookFileSegDrop: unmarshal error; skipping row",
				"key", string(r.key), "error", err)
			return func() { result.Errors++ }, false, nil
		}

		// Delete book_file_acoustid: secondary index entries for the segs
		// that are present on this row (they'll be absent after the rewrite).
		for _, seg := range [7]string{f.AcoustIDSeg0, f.AcoustIDSeg1, f.AcoustIDSeg2,
			f.AcoustIDSeg3, f.AcoustIDSeg4, f.AcoustIDSeg5, f.AcoustIDSeg6} {
			if seg == "" {
				continue
			}
			if delErr := b.Delete([]byte("book_file_acoustid:"+seg), nil); delErr != nil {
				return nil, false, delErr
			}
		}

		// Rewrite the row without segs.
		newData, marshalErr := marshalBookFileDropSegs(&f)
		if marshalErr != nil {
			slog.Warn("SweepBookFileSegDrop: marshal error; skipping row",
				"key", string(r.key), "error", marshalErr)
			return func() { result.Errors++ }, false, nil
		}
		if setErr := b.Set(r.key, newData, nil); setErr != nil {
			return nil, false, setErr
		}
		return func() { result.Rewrite++ }, true, nil
	}
	var busy []sweepRowRef
	flush := func() error {
		b, err := s.commitBookFileSweepChunk(chunk, stage)
		busy = append(busy, b...)
		chunk = chunk[:0]
		return err
	}

	for _, r := range refs {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		if !hasSegNeedle(r.data) {
			result.Skipped++
			continue
		}
		chunk = append(chunk, sweepRowRef{key: r.key, raw: r.data})
		if len(chunk) >= chunkRows {
			if err := flush(); err != nil {
				return result, err
			}
			if progress != nil {
				progress(result.Rewrite, result.Total)
			}
		}
	}

	// Commit any remaining work.
	if err := flush(); err != nil {
		return result, err
	}
	// Rows other writers kept changing get one more full budget now that the
	// rest of the library is done.
	busy, err = s.retrySweepRows(busy, stage)
	result.Conflicts = len(busy)
	if err != nil {
		return result, err
	}

	if progress != nil {
		progress(result.Rewrite, result.Total)
	}
	return result, nil
}

// bookFileIDGetHook, when non-nil, can fail the book_file id-index reads
// (bookFileIDGet). Test-only.
var bookFileIDGetHook func(key []byte) error

// bookFileIDGet is db.Get for the book_file_id index, with a test hook.
func (s *PebbleStore) bookFileIDGet(key []byte) ([]byte, io.Closer, error) {
	if bookFileIDGetHook != nil {
		if err := bookFileIDGetHook(key); err != nil {
			return nil, nil, err
		}
	}
	return s.db.Get(key)
}

// resolveBookFileByIDStrict is lookupBookFileByIDIndex with errors kept: a
// missing index entry or a stale one (its row gone) falls back to the
// authoritative scan, and any other read or decode error is returned.
func (s *PebbleStore) resolveBookFileByIDStrict(id string) (*BookFile, error) {
	idxVal, idxCloser, err := s.bookFileIDGet([]byte("book_file_id:" + id))
	if errors.Is(err, pebble.ErrNotFound) {
		return s.scanForBookFileByID(id)
	}
	if err != nil {
		return nil, fmt.Errorf("book_file_id index for %s: %w", id, err)
	}
	primaryKey := append([]byte(nil), idxVal...)
	_ = idxCloser.Close()
	val, closer, err := s.db.Get(primaryKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return s.scanForBookFileByID(id)
	}
	if err != nil {
		return nil, fmt.Errorf("book_file row %s: %w", primaryKey, err)
	}
	defer closer.Close()
	var f BookFile
	if err := unmarshalBookFile(val, &f); err != nil {
		return nil, fmt.Errorf("decode book_file row %s: %w", primaryKey, err)
	}
	return &f, nil
}

// keepStoredBookFilePath puts the stored row's location back on a matched
// incoming row (BatchUpsertBookFilesKeepPaths). Format is restored with it
// because callers derive it from the path they carry, so an incoming Format
// describes the external file, not the one FilePath now names. A stored row
// with no Format gets the one its own path implies.
func keepStoredBookFilePath(file, existing *BookFile) {
	if existing.FilePath == "" {
		return
	}
	file.FilePath = existing.FilePath
	if existing.Format != "" {
		file.Format = existing.Format
	} else {
		file.Format = strings.ToLower(strings.TrimPrefix(filepath.Ext(existing.FilePath), "."))
	}
}
