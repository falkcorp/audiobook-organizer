// file: internal/plugins/maintenance/relink_pre_fix_imports_fixer.go
// guid: a5cfbf11-cb27-4747-a0e3-d1536081ba52

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/versions"
)

// relinkPreFixFixerID is the Repairs-lane id of the pre-fix import relink.
const relinkPreFixFixerID = "maintenance.relink-pre-fix-imports"

// Classes of a relink row. Every row carries one in Row.Class, so the plan
// counts each (PlanResult.ByClass) and the rows endpoint lists each; a row
// apply never writes carries the same string in Row.Skipped.
//
// The two link classes below are the DECISION (pfrDecision.class). A link row
// whose evidence checks disagree is listed under a finer Row.Class
// (pfrRowClass: the decision class plus "_review_<check>"), so the lane's
// class chips count and filter each check; see pfrRowClass.
const (
	// pfrClassLink: the book has exactly one live (active or alt) version
	// no row names, carrying the row's torrent hash (both empty for a manual
	// import); apply adopts it through versions.CreateIngestVersion.
	pfrClassLink = "would_link"
	// pfrClassSameBook: the row's torrent is held by a live version of
	// this same book that another of its rows already names (the todo's
	// "linked elsewhere" multi-row case, decided by comparing the holder's
	// BookID with the book); apply links the row to that version.
	pfrClassSameBook = "same_book_version"
	// pfrClassLinked: the row already names a version of its own book.
	pfrClassLinked = "already_linked"
	// pfrClassHeldOther: a live version of ANOTHER book holds the row's
	// torrent. Refused: linking would move the one-to-one torrent index.
	pfrClassHeldOther = "held_by_other_book"
	// pfrClassForeign: the row names another book's version (a merge moved
	// the row and kept the absorbed book's VersionID). Reported, never
	// changed: the owner decides.
	pfrClassForeign = "foreign_version_id"
	// pfrClassDangling: the row names a version that does not exist.
	// Reported, never changed.
	pfrClassDangling = "dangling_version_id"
	// pfrClassNoCandidate: the book has versions, but none the row can be
	// linked to (every one is named by a row, or not live).
	pfrClassNoCandidate = "no_candidate"
	// pfrClassHashMismatch: the book has an unnamed live version, but it
	// carries a different torrent hash than the row (or the row carries one
	// and the version none). Not inferred: linking would make the row claim a
	// torrent it was not recorded from.
	pfrClassHashMismatch = "hash_mismatch"
	// pfrClassAmbiguous: more than one way to link the row (several
	// unnamed versions with its hash, another version of the book holding
	// the torrent, or several hashless rows for one hashless version).
	pfrClassAmbiguous = "ambiguous"
	// pfrClassPathNotAllowed: the row's path is outside the library root,
	// the import paths and the default prefixes, which
	// versions.CreateIngestVersion refuses (fileops.ValidateUserPath).
	pfrClassPathNotAllowed = "path_not_allowed"
	// pfrClassBookDeleted: the row's book is soft-deleted.
	pfrClassBookDeleted = "book_deleted"
	// pfrClassDeletedHolder: the row carries a torrent hash, its own book has
	// no version for it, and the torrent index names a version of a DELETED
	// book -- in practice a pre-fix import that a merge moved onto this book,
	// because a merge moves book_file rows but not versions. Reported, never
	// changed: linking the row to a version of a retired book, or moving the
	// version, is the owner's call.
	pfrClassDeletedHolder = "torrent_on_deleted_book"
	// pfrClassGone: the row no longer exists on the planned book (Replan
	// only: it was moved or the book was removed).
	pfrClassGone = "gone"
	// pfrClassError: a read failed; the row was not classified.
	pfrClassError = "error"
)

// relinkPreFixFixer links the book_file rows imported before the
// IMPORT-ORPHANED-VERSIONS fix (2026-10-10) to the versions those imports
// recorded. Until then importer.ImportFile created the version BEFORE the
// book_file row, so the version found nothing to link: every import left an
// active version no row names and a row with no VersionID (and, until the hash
// backfill reached it, no FileHash).
//
// What the link changes, read from the code that reads VersionID (database,
// importer, versions and this fixer; exact-duplicate matching keys on
// FileHash, not VersionID):
//   - versions.filesForVersion: a version swap moves the rows linked to each
//     version. An unlinked row matches BOTH versions and moves with either.
//   - versions.PurgeVersion: purging a version runs os.Remove on every row
//     linked to it. Before the link, purging one of these versions deleted no
//     audio; after it, purging deletes the linked file -- for these rows
//     usually a file in an import or Deluge download folder. "Purge now"
//     (handlePurgeVersion) does that at once, but only for a version that is
//     already in the trash. Trashing a linked version does it at the first
//     daily trash cleanup (06:00) after the version has been in the trash for
//     14 days: CleanupTrashedVersions counts its 14 days from TrashedAt, the
//     moment the version was trashed, not from when it was created. So a
//     trash can be undone (restore) for the whole 14 days. This is the model
//     every post-fix import already has; the trial output says so.
//   - MarkFileImportedFromDeluge matching: the store method had no caller (its
//     one dormant caller, the deluge plugin's importToLibrary, was deleted in
//     10-PR2) and was removed from the store with it.
//
// Nearly every pre-fix row in prod is hashless: until 2026-10-10 the importer
// passed no TorrentHash, so the version and the row both carry none and the
// would_link decision rests on "one unnamed live version, one unlinked row".
// Each link row therefore carries evidence (pfrLinkEvidence) comparing the
// version with the row on what one import would have made agree -- dates,
// format, location, presence -- and is Review risk when any disagrees. The
// plan logs how many link rows each check flags (pfrEvidenceSummary) to the
// repairs.plan op log, so the owner can size each group before applying, and
// lists each row under its primary failing check (pfrRowClass), so the Repairs
// lane's class chips show a clickable count per check.
//
// PLAN (read-only; repairs.plan is the dry run). One bulk read of every
// book_file row finds the books worth looking at; each book is then
// classified on its own (versions, rows, torrent holder) on a bounded
// registry.RunItems pool. A book with no version, no row naming one and no
// unlinked row carrying a torrent hash is not listed: that is every scanned
// book, and none of them has anything to link. (A book with such a hashed row
// is listed even without a version: a merge moves rows but not versions, so a
// merged pre-fix import lands on a keeper that has none.)
// Every row of a listed book is classified into one of the pfrClass*
// outcomes, with its book, path, proposed version and reason.
//
// APPLY writes only would_link and same_book_version rows. Per row: the
// file's identity hash is computed first, outside every lock, when the row
// has none (filehash.BookFileHash, the algorithm the importer and the
// backfill-file-hashes job use: the whole file up to 100 MB, 10 MB from each
// end above it). Then, under the merge lock (a merge moving the row cannot
// interleave) and versions.LockTorrent(hash) (an import of the same torrent
// cannot interleave), the row is re-planned and refused as changed when its
// decision moved; the link is journaled (undo.ChangeTypeBookFileVersionLink,
// record-only) and written. Both write paths are a compare-and-set on the
// current row (ModifyBookFile) that sets only the link fields -- VersionID,
// and FileHash when the row still has none -- and is refused when the row's
// VersionID, path or torrent hash moved: would_link through
// versions.CreateIngestVersion in adopt-only mode (it never creates a version,
// never reads the file, and re-reads the version inside the write),
// same_book_version through pfrSameBook. A concurrent writer's change to any
// other field of the row survives. Nothing is ever deleted, and no version is
// created or changed.
//
// THE RESIDUAL TRASH RACE. Each write re-reads the target version inside its
// compare-and-set and refuses one no longer live, but the version trash
// handler takes no lock this pass can hold, so a trash committed in the same
// instant as the link can still win. The row is then linked to a trashed
// version, and its file is deleted at the first daily cleanup after the version
// has been in the trash for 14 days (see PurgeVersion above), unless it is
// restored first.
//
// CONCURRENCY. Rows are book_file rows and BookIDs is the one book, so the
// engine's union-find runs every row of a book in one partition, in order: no
// two workers touch one book. Two books sharing a torrent are serialized by
// LockTorrent. The merge lock is process-wide, so the locked section is kept
// to point reads and one point write; the only file read (the identity hash)
// happens before it, and nothing under it reads a file.
//
// THE REVERSE RACE belongs to other writers. One that reads a row whole
// before the link and writes it back whole after (UpdateBookFile replace mode:
// mark-missing-files, the file-edit handlers, the acoustid backfill) writes
// VersionID "" back and silently unlinks the row while its journal row still
// says linked. A re-plan lists the row as would_link again.
type relinkPreFixFixer struct{ p *Plugin }

func newRelinkPreFixFixer(p *Plugin) *relinkPreFixFixer { return &relinkPreFixFixer{p: p} }

var _ repairs.Fixer = (*relinkPreFixFixer)(nil)

// pfrLog logs through internal/logger, which sanitizes each line. The pass runs
// on user-controlled paths and torrent-derived IDs, so it never calls log/slog
// directly (internal/logger TestGuard_NoDirectSlogCalls).
var pfrLog = logger.New("maintenance")

func (f *relinkPreFixFixer) ID() string    { return relinkPreFixFixerID }
func (f *relinkPreFixFixer) Title() string { return "Relink old imports to their versions" }
func (f *relinkPreFixFixer) Description() string {
	return "Files imported before 2026-10-10 were recorded with a version (where the copy came from and which " +
		"torrent it belongs to) that no file points at. Apply links each selected file to its own book's version " +
		"and fills the file's checksum when it has none; it changes nothing else on the file record, never creates " +
		"or deletes a version or a file record, and never changes a version. Once a file is linked, purging that " +
		"version DELETES the file from disk, usually a file in an import or download folder; before the link, " +
		"purging deleted no audio. 'Purge now' (which works only on a version already in the trash) deletes it at " +
		"once. Trashing the version deletes it at the first daily cleanup (06:00) after the version has been in " +
		"the trash for 14 days; until then it can be restored. A trash in the same instant as the link can " +
		"still win the race. Rows marked review need a look before applying; each row's " +
		"evidence says why (the version and the file disagree on date, format, location or presence). The " +
		"trial groups them by the first check they fail (missing, then location, format, dates), one group per " +
		"check with its count, and a row's evidence names any other check it fails; the trial's operation log " +
		"counts every row each check flags."
}

// Meta implements repairs.Fixer.
func (f *relinkPreFixFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupVersions,
		Rank:    3,
		Summary: "Links files imported before Oct 10 to their version. After linking, purging that version deletes the file.",
	}
}

// pfrStores returns the fixer's two store views.
func (f *relinkPreFixFixer) pfrStoresVia(st FixerStores) (OpsStore, versions.IngestStore, error) {
	store, vs := st.OpsStore(), st.IngestVersionStore()
	if store == nil || vs == nil {
		return nil, nil, fmt.Errorf("database not initialized")
	}
	return store, vs, nil
}

// pfrWorkers bounds the plan's per-book pool: each book is a handful of
// point reads, so this is I/O-bound, not CPU-bound.
func pfrWorkers() int { return titleRepairWorkers() }

// pfrDecision is one row's classification, carried from Replan to Apply
// in Row.Detail.
type pfrDecision struct {
	class  string
	reason string
	book   *database.Book
	file   database.BookFile
	// target is the version a link class links the row to.
	target *database.BookVersion
	// holder is the torrent's live holder, when the row carries a hash.
	holder   *database.BookVersion
	evidence []string
	// disagree names the link evidence checks (pfrLinkEvidence) on which the
	// target version and the row disagree; any makes the row Review risk.
	disagree []string
	// action is what the fingerprint hashes beside the row's own state:
	// "link:<version>" for both link classes (so a sibling's adoption, which
	// turns would_link into same_book_version, does not change it), the
	// class and its decisive ids otherwise.
	action string
}

func (d *pfrDecision) links() bool {
	return d.class == pfrClassLink || d.class == pfrClassSameBook
}

// Plan lists every book_file row of every live book that has a version or a
// row naming one, classified.
func (f *relinkPreFixFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	store, vs, err := f.pfrStoresVia(f.p.fixerStores(ctx))
	if err != nil {
		return nil, err
	}
	cores, err := store.GetAllBookFilesCoreComplete()
	if err != nil {
		return nil, fmt.Errorf("list book files: %w", err)
	}
	named := map[string]bool{}
	// hashed: books with an unlinked row carrying a torrent hash. Such a book
	// is listed even with no version of its own: a merge moves rows, not
	// versions, so a merged pre-fix import sits on a keeper with no version.
	hashed := map[string]bool{}
	var books []string
	seen := map[string]bool{}
	for i := range cores {
		id := cores[i].BookID
		if id == "" {
			continue
		}
		if !seen[id] {
			seen[id] = true
			books = append(books, id)
		}
		if cores[i].VersionID != "" {
			named[id] = true
		} else if cores[i].DelugeHash != "" {
			hashed[id] = true
		}
	}
	sort.Strings(books)
	env, err := f.pfrEnv(vs)
	if err != nil {
		return nil, err
	}
	perBook := make([][]repairs.Row, len(books))
	var done atomic.Int64
	// Each worker writes only perBook[i] for its own book: one item per book,
	// so no two workers read-and-classify the same book.
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(books)), func(_ context.Context, i int) error {
		defer done.Add(1)
		id := books[i]
		if !named[id] && !hashed[id] {
			vers, verr := vs.GetBookVersionsByBookID(id)
			if verr == nil && len(vers) == 0 {
				return nil
			}
		}
		decs, cerr := classifyPreFixBook(vs, id, env)
		if cerr != nil {
			perBook[i] = pfrErrorRows(id, cores, cerr)
			return nil
		}
		rows := make([]repairs.Row, 0, len(decs))
		for _, d := range decs {
			rows = append(rows, pfrRow(d))
		}
		perBook[i] = rows
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: pfrWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Pre-fix import relink %d/%d", done.Load(), total) },
	})
	if runErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var out []repairs.Row
	for _, rows := range perBook {
		out = append(out, rows...)
	}
	if rep != nil {
		_ = rep.Log(slog.LevelInfo, pfrEvidenceSummary(out))
	}
	return out, nil
}

// pfrEvidenceSummary counts, over the plan's link rows (would_link and
// same_book_version), how many each evidence check flags, plus how many are
// low risk, so the owner can size each Review group before applying: a
// check that flags nearly every row (dates for every import before
// 2026-08-25, location for an unregistered download folder) carries little
// signal. The checks overlap (one row may fail several), so they do not sum
// to the Review total; same_book_version rows are Review by class. Counted
// before the framework guards, which may still skip a row. Logged to the
// repairs.plan op log: the lane's class chips (pfrRowClass) count each row once,
// under its primary check, so this overlapping per-check total is only here.
func pfrEvidenceSummary(rows []repairs.Row) string {
	byCheck := map[string]int{}
	var links, low, sameBook int
	for i := range rows {
		d, ok := rows[i].Detail.(*pfrDecision)
		if !ok || d == nil || !d.links() {
			continue
		}
		links++
		if d.class == pfrClassSameBook {
			sameBook++
		}
		if rows[i].Risk == repairs.RiskLow {
			low++
		}
		for _, c := range d.disagree {
			byCheck[c]++
		}
	}
	return fmt.Sprintf("%s evidence over %d link rows (%d %s, %d %s): low risk %d, review %d; "+
		"rows each check flags (a row can fail several): %s %d, %s %d, %s %d, %s %d",
		relinkPreFixFixerID, links, links-sameBook, pfrClassLink, sameBook, pfrClassSameBook, low, links-low,
		pfrCheckDates, byCheck[pfrCheckDates], pfrCheckFormat, byCheck[pfrCheckFormat],
		pfrCheckLocation, byCheck[pfrCheckLocation], pfrCheckMissing, byCheck[pfrCheckMissing])
}

// pfrErrorRows reports every row of bookID as unclassified.
func pfrErrorRows(bookID string, cores []database.BookFileCore, cause error) []repairs.Row {
	var rows []repairs.Row
	for i := range cores {
		if cores[i].BookID != bookID {
			continue
		}
		d := &pfrDecision{class: pfrClassError, reason: cause.Error(),
			file:   database.BookFile{ID: cores[i].ID, BookID: bookID, FilePath: cores[i].FilePath},
			action: pfrClassError}
		rows = append(rows, pfrRow(d))
	}
	return rows
}

// Replan re-classifies the planned row's book now and returns the row.
func (f *relinkPreFixFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	_, vs, err := f.pfrStoresVia(f.p.fixerStores(ctx))
	if err != nil {
		return repairs.Row{}, err
	}
	if len(planned.BookIDs) < 1 || len(planned.BookIDs) > 2 {
		return repairs.Row{}, fmt.Errorf("relink row %s: want a source and optional target, got %d", planned.RowID, len(planned.BookIDs))
	}
	bookID := planned.BookIDs[0]
	env, err := f.pfrEnv(vs)
	if err != nil {
		return repairs.Row{}, err
	}
	decs, err := classifyPreFixBook(vs, bookID, env)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("classify book %s: %w", bookID, err)
	}
	for _, d := range decs {
		if d.file.ID == planned.RowID {
			return pfrRow(d), nil
		}
	}
	d := &pfrDecision{class: pfrClassGone, reason: "the file record is no longer on this book",
		file: database.BookFile{ID: planned.RowID, BookID: bookID}, action: pfrClassGone}
	return pfrRow(d), nil
}

// pfrEnvironment is what classification reads besides the book: the allow-list
// (import paths) and the library root, for the path checks and the location
// evidence.
type pfrEnvironment struct {
	importPaths []roots.ImportRoot
	rootDir     string
}

func (f *relinkPreFixFixer) pfrEnv(vs versions.IngestStore) (pfrEnvironment, error) {
	importPaths, err := roots.Installed().List(context.Background())
	if err != nil {
		return pfrEnvironment{}, fmt.Errorf("list import paths: %w", err)
	}
	return pfrEnvironment{importPaths: importPaths, rootDir: f.p.deps.RootDir()}, nil
}

// classifyPreFixBook reads one book, its versions and its rows, and decides
// every row. A read error fails the whole book (it is reported, not guessed).
func classifyPreFixBook(vs versions.IngestStore, bookID string, env pfrEnvironment) ([]*pfrDecision, error) {
	book, err := vs.GetBookByID(bookID)
	if err != nil {
		return nil, fmt.Errorf("read book: %w", err)
	}
	files, err := vs.GetBookFiles(bookID)
	if err != nil {
		return nil, fmt.Errorf("read book files: %w", err)
	}
	if len(files) == 0 {
		return nil, nil
	}
	vers, err := vs.GetBookVersionsByBookID(bookID)
	if err != nil {
		return nil, fmt.Errorf("read versions: %w", err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ID < files[j].ID })
	own := make(map[string]*database.BookVersion, len(vers))
	for i := range vers {
		own[vers[i].ID] = &vers[i]
	}
	referenced := map[string]string{} // version id -> the first row naming it
	for _, fl := range files {
		if fl.VersionID != "" {
			if _, ok := referenced[fl.VersionID]; !ok {
				referenced[fl.VersionID] = fl.ID
			}
		}
	}
	// peers counts this book's unlinked rows per torrent hash.
	peers := map[string]int{}
	for _, fl := range files {
		if fl.VersionID == "" {
			peers[fl.DelugeHash]++
		}
	}
	holders := map[string]*database.BookVersion{}
	holderOf := func(hash string) (*database.BookVersion, error) {
		if h, ok := holders[hash]; ok {
			return h, nil
		}
		h, herr := versions.LiveTorrentHolder(vs, hash)
		if herr != nil {
			return nil, herr
		}
		holders[hash] = h
		return h, nil
	}

	out := make([]*pfrDecision, 0, len(files))
	for _, fl := range files {
		d := &pfrDecision{book: book, file: fl}
		out = append(out, d)
		if book == nil || book.IsSoftDeleted() {
			d.class, d.action = pfrClassBookDeleted, pfrClassBookDeleted
			d.reason = "the book is deleted"
			continue
		}
		if fl.VersionID != "" {
			decidePreFixNamedRow(vs, d, own)
			continue
		}
		decidePreFixUnlinkedRow(vs, d, vers, referenced, peers[fl.DelugeHash], holderOf, env)
		if d.links() {
			d.disagree = pfrLinkEvidence(d, env)
		}
	}
	return out, nil
}

// decidePreFixNamedRow classifies a row that already names a version.
func decidePreFixNamedRow(vs versions.IngestStore, d *pfrDecision, own map[string]*database.BookVersion) {
	vid := d.file.VersionID
	if v, ok := own[vid]; ok {
		d.class, d.action = pfrClassLinked, pfrClassLinked+":"+vid
		d.target = v
		d.reason = "the file is linked to version " + vid + " of its book"
		return
	}
	v, err := vs.GetBookVersion(vid)
	switch {
	case err != nil:
		d.class, d.action = pfrClassError, pfrClassError
		d.reason = fmt.Sprintf("read version %s: %v", vid, err)
	case v == nil:
		d.class, d.action = pfrClassDangling, pfrClassDangling+":"+vid
		d.reason = "the file names version " + vid + ", which does not exist; left for the owner"
	default:
		d.class, d.action = pfrClassForeign, pfrClassForeign+":"+vid+":"+v.BookID+":"+v.Status
		d.reason = "the file names version " + vid + " of another book (" + v.BookID +
			"), usually left behind when a merge moved the file; left for the owner"
		d.evidence = append(d.evidence, "version "+vid+" belongs to book "+v.BookID+", status "+v.Status)
		if v.TorrentHash != "" {
			d.evidence = append(d.evidence, "that version holds torrent "+v.TorrentHash)
		}
	}
}

// decidePreFixUnlinkedRow classifies a row that names no version.
func decidePreFixUnlinkedRow(vs versions.IngestStore, d *pfrDecision, vers []database.BookVersion, referenced map[string]string,
	peers int, holderOf func(string) (*database.BookVersion, error), env pfrEnvironment) {
	fl := d.file
	hash := fl.DelugeHash
	set := func(class, action, reason string) {
		d.class, d.action, d.reason = class, action, reason
	}
	if abs, err := filepath.Abs(fl.FilePath); err != nil || fl.FilePath == "" || !roots.Installed().IsAllowed(abs) {
		set(pfrClassPathNotAllowed, pfrClassPathNotAllowed,
			"the file's path is outside the library root, the import paths and the allowed prefixes, or leads outside them through a link; linking reads the file there")
		return
	}
	var stranded, otherHash []*database.BookVersion
	for i := range vers {
		v := &vers[i]
		if !pfrAdoptable(v) {
			continue
		}
		if _, named := referenced[v.ID]; named {
			continue
		}
		if v.TorrentHash == hash {
			stranded = append(stranded, v)
		} else {
			otherHash = append(otherHash, v)
		}
	}
	var holder *database.BookVersion
	if hash != "" {
		h, err := holderOf(hash)
		if err != nil {
			set(pfrClassError, pfrClassError, fmt.Sprintf("read the torrent index for %s: %v", hash, err))
			return
		}
		holder = h
		d.holder = h
		if h == nil {
			d.evidence = append(d.evidence, "torrent "+hash+": no live version holds it in the torrent index")
		} else {
			d.evidence = append(d.evidence, "torrent "+hash+" is held by version "+h.ID+" of book "+h.BookID)
		}
	}
	if holder != nil && holder.BookID != fl.BookID {
		set(pfrClassHeldOther, pfrClassHeldOther+":"+holder.ID,
			"torrent "+hash+" is held by version "+holder.ID+" of another book ("+holder.BookID+
				"); linking would take it from that book")
		return
	}
	switch {
	case len(stranded) > 1:
		ids := make([]string, len(stranded))
		for i, v := range stranded {
			ids[i] = v.ID
		}
		set(pfrClassAmbiguous, pfrClassAmbiguous+":"+strings.Join(ids, ","),
			fmt.Sprintf("the book has %d unlinked live versions with this file's torrent hash (%s); which one is the file's is a guess",
				len(stranded), strings.Join(ids, ", ")))
	case len(stranded) == 1:
		v := stranded[0]
		switch {
		case holder != nil && holder.ID != v.ID:
			set(pfrClassAmbiguous, pfrClassAmbiguous+":"+v.ID+":"+holder.ID,
				"the book's unlinked version "+v.ID+" carries the torrent, but its version "+holder.ID+" holds it in the torrent index")
		case hash == "" && peers > 1:
			set(pfrClassAmbiguous, pfrClassAmbiguous+":"+v.ID+":hashless",
				fmt.Sprintf("%d files of this book carry no torrent hash and the book has one unlinked version without one (%s); "+
					"which file that import recorded is a guess", peers, v.ID))
		default:
			d.target = v
			d.class, d.action = pfrClassLink, pfrLinkAction(v)
			d.reason = "the book's one unlinked " + v.Status + " version " + v.ID + " carries this file's torrent hash" +
				pfrHashWords(hash) + "; an import before 2026-10-10 recorded it without linking the file"
		}
	case holder != nil && pfrAdoptable(holder):
		// The holder is a version of this book (the other-book case returned
		// above) and is not unlinked (it would be in stranded), so another row
		// of the book names it: the todo's same-book "linked elsewhere" case.
		d.target = holder
		d.class, d.action = pfrClassSameBook, pfrLinkAction(holder)
		d.reason = "torrent " + hash + " is held by version " + holder.ID + " of this same book, already linked to file " +
			referenced[holder.ID] + "; this file carries the same torrent, so it is linked to that version too"
	case holder != nil:
		set(pfrClassNoCandidate, pfrClassNoCandidate+":"+holder.ID+":"+holder.Status,
			"torrent "+hash+" is held by version "+holder.ID+" of this book in status "+holder.Status+", which is not linked to files")
	case hash != "" && holder == nil && pfrDeletedHolder(vs, d, hash):
		// Classified (or failed) inside pfrDeletedHolder.
	case len(otherHash) > 0:
		hashes := make([]string, len(otherHash))
		for i, v := range otherHash {
			hashes[i] = v.ID + "=" + pfrHashLabel(v.TorrentHash)
		}
		set(pfrClassHashMismatch, pfrClassHashMismatch+":"+strings.Join(hashes, ","),
			"the book's unlinked versions carry a different torrent hash than the file ("+pfrHashLabel(hash)+" vs "+
				strings.Join(hashes, ", ")+"); not inferred")
	default:
		if v := pfrLinkedSameTorrent(vers, referenced, hash); v != nil {
			set(pfrClassNoCandidate, pfrClassNoCandidate+":"+v.ID,
				"version "+v.ID+" of this book carries this file's torrent and is already linked to file "+referenced[v.ID]+
					", but the torrent index does not name it; not inferred")
			return
		}
		set(pfrClassNoCandidate, pfrClassNoCandidate,
			"every live version of the book is already linked to a file, or none is live")
	}
}

// pfrLinkedSameTorrent returns a live version of the book carrying hash that
// another row already names, or nil (always nil for an empty hash). It only
// words a no_candidate reason: a multi-file torrent book whose version does
// not hold the torrent index, where one row linked it and the next found
// nothing unnamed left.
func pfrLinkedSameTorrent(vers []database.BookVersion, referenced map[string]string, hash string) *database.BookVersion {
	if hash == "" {
		return nil
	}
	for i := range vers {
		v := &vers[i]
		if _, named := referenced[v.ID]; named && v.TorrentHash == hash && pfrAdoptable(v) {
			return v
		}
	}
	return nil
}

// pfrSameImportWindow is how far apart a version's ingest date and its row's
// creation may be for the two to read as one import. The importer wrote them
// seconds apart (one media header probe between them). A row created later --
// by the 2026-08-25 ensureSingleFileBookFile backfill for imports before then,
// by a scan, or by a fixer -- is hours or days off.
const pfrSameImportWindow = 10 * time.Minute

// Link evidence checks (pfrDecision.disagree).
const (
	pfrCheckDates    = "dates"
	pfrCheckFormat   = "format"
	pfrCheckLocation = "location"
	pfrCheckMissing  = "missing"
)

// pfrReviewClassInfix joins a link decision class and its primary failing
// check in Row.Class: would_link_review_dates, same_book_version_review_missing.
const pfrReviewClassInfix = "_review_"

// pfrCheckPriority orders the evidence checks for a row that fails several:
// the row is listed under the FIRST of these it fails (pfrPrimaryCheck), and
// its evidence names the others. Most telling first: a file marked missing or
// sitting in the library says the row may not be this import's file at all;
// a format mismatch says the pair is wrong; the dates check goes last because
// it is the noisiest (every import before the 2026-08-25 single-file backfill
// fails it, because its row was created later by a scan), so it classes a row
// only when nothing else is wrong with it. This is not the order the checks
// run or are logged in (pfrLinkEvidence, pfrEvidenceSummary).
var pfrCheckPriority = []string{pfrCheckMissing, pfrCheckLocation, pfrCheckFormat, pfrCheckDates}

// pfrPrimaryCheck returns the highest-priority check in disagree (""
// when empty). A check not in pfrCheckPriority ranks last, in input order, so
// a future check still gets a deterministic class.
func pfrPrimaryCheck(disagree []string) string {
	for _, c := range pfrCheckPriority {
		if slices.Contains(disagree, c) {
			return c
		}
	}
	if len(disagree) > 0 {
		return disagree[0]
	}
	return ""
}

// pfrRowClass is the Row.Class of d. A non-link decision keeps its class. A
// link decision (would_link or same_book_version) whose checks all agree keeps
// it too; one with disagreeing checks is split by its primary check
// (pfrPrimaryCheck) into "<class>_review_<check>", so the Repairs lane shows
// one chip per check with the count of rows listed under it and the chip opens
// exactly those rows. A row failing several checks is counted once, under its
// primary check; the chip counts therefore sum to the link rows and are not
// "rows flagged by this check" -- that overlapping count stays in the
// repairs.plan op log (pfrEvidenceSummary), and each row's evidence names
// every check it fails. The fingerprint (pfrRow) covers the decision's action
// and its disagreeing checks, not this class: a row whose action or failing
// checks change after planning is refused at apply, but a sibling's adoption
// that turns would_link into same_book_version is applied. Do not add the
// class to the fingerprint.
func pfrRowClass(d *pfrDecision) string {
	if !d.links() || len(d.disagree) == 0 {
		return d.class
	}
	return d.class + pfrReviewClassInfix + pfrPrimaryCheck(d.disagree)
}

// pfrLinkEvidence compares d's target version with its row on what one
// import would have made agree, appends one evidence line per check, and
// returns the checks that disagree, in a fixed order (empty: all agree). A
// value it cannot read (a zero date; a row with neither a format nor a file
// extension) counts as disagreeing: the row then needs a look. The version's
// format is the exception: no import has ever recorded one (the importer
// passes Book.Format, which it never sets), so an empty version format is
// neutral and the row's format is compared with its file extension instead.
// It reads only the version and the row, so a row's checks do not change when
// a sibling's adoption turns its would_link into same_book_version (the target
// is the same version).
func pfrLinkEvidence(d *pfrDecision, env pfrEnvironment) []string {
	v, fl := d.target, d.file
	var disagree []string
	add := func(check string, ok bool, line string) {
		if ok {
			d.evidence = append(d.evidence, "agrees ("+check+"): "+line)
			return
		}
		d.evidence = append(d.evidence, "REVIEW ("+check+"): "+line)
		disagree = append(disagree, check)
	}

	verDate := v.IngestDate
	if verDate.IsZero() {
		verDate = v.CreatedAt
	}
	switch {
	case verDate.IsZero() || fl.CreatedAt.IsZero():
		add(pfrCheckDates, false, "the version's ingest date or the file record's creation date is not recorded")
	default:
		gap := fl.CreatedAt.Sub(verDate)
		if gap < 0 {
			gap = -gap
		}
		add(pfrCheckDates, gap <= pfrSameImportWindow, fmt.Sprintf(
			"version ingested %s, file record created %s (%s apart; one import writes both within %s)",
			verDate.UTC().Format(time.RFC3339), fl.CreatedAt.UTC().Format(time.RFC3339), gap.Round(time.Second), pfrSameImportWindow))
	}

	vf, rf := pfrFormat(v.Format), pfrFormat(fl.Format)
	ext := pfrFormat(filepath.Ext(fl.FilePath))
	verWords := "version format " + vf
	if vf == "" {
		verWords = "version format not recorded (imports never set it; not compared)"
	}
	add(pfrCheckFormat, pfrFormatsAgree(vf, rf, ext), fmt.Sprintf("%s, file record format %s, file extension %s",
		verWords, pfrHashLabel(rf), pfrHashLabel(ext)))

	where, underImport := pfrLocation(fl.FilePath, env)
	add(pfrCheckLocation, underImport, where)

	add(pfrCheckMissing, !fl.Missing, map[bool]string{
		true:  "the file record is marked missing; nothing on disk confirms which file it is",
		false: "the file record is not marked missing",
	}[fl.Missing])

	if len(disagree) > 0 {
		primary := pfrPrimaryCheck(disagree)
		line := "listed under " + d.class + pfrReviewClassInfix + primary + ": " + primary +
			" is the first failing check in the order " + strings.Join(pfrCheckPriority, ", ")
		var others []string
		for _, c := range pfrCheckPriority {
			if c == primary {
				continue
			}
			for _, got := range disagree {
				if got == c {
					others = append(others, c)
				}
			}
		}
		if len(others) > 0 {
			line += "; also fails: " + strings.Join(others, ", ")
		}
		d.evidence = append(d.evidence, line)
	}
	return disagree
}

// pfrFormatsAgree: the row's format and its file extension (at least one
// known) agree with each other and, when the version records a format (vf not
// empty; no import has set one), with that too. All three are normalized
// (pfrFormat).
func pfrFormatsAgree(vf, rf, ext string) bool {
	if rf == "" && ext == "" {
		return false
	}
	known := make([]string, 0, 3)
	for _, f := range []string{vf, rf, ext} {
		if f != "" {
			known = append(known, f)
		}
	}
	for _, f := range known[1:] {
		if f != known[0] {
			return false
		}
	}
	return true
}

// pfrFormat normalizes a format or extension for comparison ("M4B", ".m4b"
// and "m4b" are one format).
func pfrFormat(s string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "."))
}

// pfrLocation says where path sits and whether that is a registered import
// path. The library root is checked first, so a file under the root counts as
// a library file even when an import path also contains it (an import path
// may contain the root). A file there needs a look, not a refusal: organize
// on import moves a legitimate import's file into the library, but so does a
// repoint, which can leave a row naming a library file another book uses.
func pfrLocation(path string, env pfrEnvironment) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "the file's path cannot be resolved", false
	}
	under := func(prefix string) bool {
		prefix = strings.TrimRight(prefix, string(filepath.Separator))
		return prefix != "" && (abs == prefix || strings.HasPrefix(abs, prefix+string(filepath.Separator)))
	}
	if env.rootDir != "" && under(env.rootDir) {
		return "the file is under the library root " + env.rootDir +
			", not an import folder (organize on import puts a file there, but so does a repoint; check it is this import's file)", false
	}
	for _, ip := range env.importPaths {
		if ip.Path != "" && under(ip.Path) {
			return "the file is under the import path " + ip.Path, true
		}
	}
	return "the file is under no registered import path and not under the library root", false
}

func pfrLinkAction(v *database.BookVersion) string {
	return "link:" + v.ID + ":" + v.BookID + ":" + v.Status + ":" + v.TorrentHash
}

// pfrAdoptable: the statuses a file is linked to (the ones
// versions.CreateIngestVersion adopts).
func pfrAdoptable(v *database.BookVersion) bool {
	return v.Status == database.BookVersionStatusActive || v.Status == database.BookVersionStatusAlt
}

func pfrHashLabel(h string) string {
	if h == "" {
		return "(none)"
	}
	return h
}

func pfrHashWords(h string) string {
	if h == "" {
		return " (none: a manual import)"
	}
	return " (" + h + ")"
}

// pfrRow builds the plan row for d.
func pfrRow(d *pfrDecision) repairs.Row {
	fl := d.file
	r := repairs.Row{RowID: fl.ID, BookIDs: []string{fl.BookID}, Class: pfrRowClass(d), Reason: d.reason,
		Risk: repairs.RiskLow, Evidence: d.evidence, Detail: d}
	if d.links() && d.target != nil && d.target.BookID != "" && d.target.BookID != fl.BookID {
		r.BookIDs = append(r.BookIDs, d.target.BookID)
	}
	if d.book != nil {
		r.Title = d.book.Title
		if d.book.Author != nil {
			r.Author = d.book.Author.Name
		}
	}
	fileHash := "present"
	if fl.FileHash == "" {
		fileHash = "missing"
	}
	r.Current = map[string]string{
		"file":       fl.FilePath,
		"version_id": pfrHashLabel(fl.VersionID),
		"torrent":    pfrHashLabel(fl.DelugeHash),
		"file_hash":  fileHash,
	}
	if d.links() {
		r.Proposed = map[string]string{"version_id": d.target.ID, "version_status": d.target.Status,
			"version_source": d.target.Source}
		if fl.FileHash == "" {
			// Read at apply, before the locks; a file that cannot be read is
			// linked without one (backfill-file-hashes fills it later).
			r.Proposed["file_hash"] = "filled if the file can be read"
		}
		if d.class == pfrClassSameBook || len(d.disagree) > 0 {
			r.Risk = repairs.RiskReview
		}
	} else {
		r.Skipped, r.SkipReason = d.class, d.reason
	}
	// The disagreeing checks are fingerprinted: a row whose risk, or the
	// evidence class it is listed under (pfrRowClass, a function of d.class and
	// d.disagree), would change between the plan the owner reviewed and the
	// apply is refused.
	sum := sha256.Sum256([]byte(strings.Join([]string{fl.ID, fl.BookID, fl.VersionID, fl.DelugeHash, fl.FilePath, d.action,
		strings.Join(d.disagree, ",")}, "\n")))
	r.Fingerprint = hex.EncodeToString(sum[:])[:32]
	return r
}

// Writes implements repairs.Fixer: JournalStep (operations), and through its store the book_file rows it
// relinks (ModifyBookFile: book_files) and the version it adopts them into
// (CreateBookVersion, the book's).
func (f *relinkPreFixFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Operations}
}

// Apply links one fresh would_link or same_book_version row (see the type
// comment for the order of the hash, the locks and the write).
func (f *relinkPreFixFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	_, vs, err := f.pfrStoresVia(f.p.fixerStores(ctx))
	if err != nil {
		return err
	}
	d, ok := fresh.Detail.(*pfrDecision)
	if !ok || d == nil || !d.links() {
		return fmt.Errorf("%w: row %s is not a link", repairs.ErrChangedSincePlan, fresh.RowID)
	}
	bookID, fileID := d.file.BookID, d.file.ID

	// The identity hash, read before any lock: a bounded file read that must
	// not hold the process-wide merge lock. A failure leaves the hash to the
	// backfill-file-hashes job; the link does not depend on it.
	hash := ""
	if d.file.FileHash == "" {
		hash = pfrIdentityHash(vs, d.file)
	}

	// The process-wide merge lock first, then the torrent's: a merge moving
	// the row between books, or an import of the same torrent, cannot run
	// between the re-check below and the write. The importer takes torrent
	// locks and never the merge lock; this fixer takes both, always merge
	// first. So no holder of a torrent lock waits on the merge lock, and this
	// order cannot deadlock.
	//
	// Both are taken through LockWaiting: the importer holds a torrent lock
	// across a media probe, and while this waits it holds the process-wide
	// merge lock, so the wait must keep the stand-down lease and watch ctx.
	// A hashless row (nearly every pre-fix import) takes no torrent lock.
	if err := w.LockWaiting(ctx, "the merge lock", merge.LockMergeRMW, merge.UnlockMergeRMW); err != nil {
		return err
	}
	defer merge.UnlockMergeRMW()
	if torrent := d.file.DelugeHash; torrent != "" {
		// Written by LockWaiting's goroutine; read only after LockWaiting
		// returned nil (its channel hand-off orders the two), or by that
		// goroutine itself.
		var unlockTorrent func()
		if err := w.LockWaiting(ctx, "the torrent lock",
			func() { unlockTorrent = versions.LockTorrent(torrent) },
			func() { unlockTorrent() }); err != nil {
			return err
		}
		defer unlockTorrent()
	}

	locked, err := f.Replan(ctx, nil, fresh, nil)
	if err != nil {
		return err
	}
	if locked.Fingerprint != fresh.Fingerprint || !locked.Applicable() {
		why := locked.Reason
		if !locked.Applicable() {
			why = locked.SkipReason
		}
		return fmt.Errorf("%w: under the merge and torrent locks: %s", repairs.ErrChangedSincePlan, why)
	}
	ld, ok := locked.Detail.(*pfrDecision)
	if !ok || ld == nil || !ld.links() {
		return fmt.Errorf("%w: row %s is not a link under the locks", repairs.ErrChangedSincePlan, fileID)
	}
	if err := repairs.BeatBooks(w, "version link of file "+fileID, bookID, ld.target.BookID); err != nil {
		return err
	}
	target := ld.target
	entry := repairs.UndoEntry{ChangeType: undo.ChangeTypeBookFileVersionLink, Field: "book_file:" + fileID, Old: "", New: target.ID}
	return w.JournalStep(bookID, entry, func() error {
		if ld.class == pfrClassSameBook {
			return pfrSameBook(vs, ld, hash)
		}
		return pfrAdopt(vs, ld, hash)
	})
}

// errPreFixRowMoved: the row's compare-and-set found it changed.
var errPreFixRowMoved = errors.New("the file record changed before the link was written")

// pfrAdopt links the row to its stranded version through
// versions.CreateIngestVersion in adopt-only mode, whose link write is a
// compare-and-set on the current row that sets only VersionID (DelugeHash is
// rewritten with the value the row already carries) and, when the row still
// has none, FileHash from hash -- computed before the locks; NoFileRead keeps
// CreateIngestVersion from reading the file under them. Returns an error only
// when the link was not written; a refusal because the row or the version
// moved is ErrChangedSincePlan.
func pfrAdopt(vs versions.IngestStore, d *pfrDecision, hash string) error {
	fl := d.file
	ver, linked, err := versions.CreateIngestVersion(vs, versions.IngestVersionParams{
		BookID: fl.BookID, BookFileID: fl.ID, FilePath: fl.FilePath, Format: fl.Format,
		TorrentHash: fl.DelugeHash, AdoptVersionID: d.target.ID,
		FileHash: hash, NoFileRead: true,
	})
	switch {
	case errors.Is(err, versions.ErrBookFileChanged):
		return fmt.Errorf("%w: the file record changed since the trial: adopt version %s for file %s: %w",
			repairs.ErrChangedSincePlan, d.target.ID, fl.ID, err)
	case errors.Is(err, versions.ErrVersionNotAdoptable):
		return fmt.Errorf("%w: the version changed since the trial: adopt version %s for file %s: %w",
			repairs.ErrChangedSincePlan, d.target.ID, fl.ID, err)
	case err != nil:
		return fmt.Errorf("adopt version %s for file %s: %w", d.target.ID, fl.ID, err)
	case ver == nil || ver.ID != d.target.ID:
		got := "none"
		if ver != nil {
			got = ver.ID
		}
		return fmt.Errorf("%w: file %s is linked to version %s, not %s", repairs.ErrChangedSincePlan, fl.ID, got, d.target.ID)
	case !linked:
		return fmt.Errorf("adopt version %s for file %s: the link write failed (logged by versions)", d.target.ID, fl.ID)
	}
	return nil
}

// pfrSameBook links the row to the version of its own book that holds its
// torrent, in one compare-and-set: the row must still name no version, still
// belong to the book and still carry the planned torrent hash and path, and
// the version, re-read inside the write, must still be a live version of the
// book carrying that torrent (versions.WhyNotLinkable: the trash handler takes
// no lock, and once linked, purging the version deletes this file too). The
// identity hash computed before the locks is stored in the same write when
// the row still has none. Both reads are on the IngestStore view, which
// carries ModifyBookFile and GetBookVersion; OpsStore has no version reads.
func pfrSameBook(vs versions.IngestStore, d *pfrDecision, hash string) error {
	fl := d.file
	moved, versionWhy := false, ""
	row, err := vs.ModifyBookFile(fl.BookID, fl.ID, func(r *database.BookFile) error {
		if r.VersionID != "" || r.DelugeHash != fl.DelugeHash || r.FilePath != fl.FilePath {
			moved = true
			return database.ErrSkipBookFileWrite
		}
		cur, gerr := vs.GetBookVersion(d.target.ID)
		if gerr != nil {
			return fmt.Errorf("re-read version %s: %w", d.target.ID, gerr)
		}
		if versionWhy = versions.WhyNotLinkable(cur, fl.BookID, fl.DelugeHash); versionWhy != "" {
			return database.ErrSkipBookFileWrite
		}
		r.VersionID = d.target.ID
		if r.FileHash == "" && hash != "" {
			r.FileHash = hash
		}
		return nil
	})
	if err != nil && !errors.Is(err, database.ErrBookFileDurabilityUnknown) {
		return fmt.Errorf("link file %s to version %s: %w", fl.ID, d.target.ID, err)
	}
	if row == nil && err == nil {
		return fmt.Errorf("%w: file %s is gone", repairs.ErrChangedSincePlan, fl.ID)
	}
	if moved {
		return fmt.Errorf("%w: %w", repairs.ErrChangedSincePlan, errPreFixRowMoved)
	}
	if versionWhy != "" {
		return fmt.Errorf("%w: version %s: %s", repairs.ErrChangedSincePlan, d.target.ID, versionWhy)
	}
	return nil
}

// pfrIdentityHash computes the row's identity hash (filehash.BookFileHash)
// on the allow-listed path, or "" when the file cannot be read.
func pfrIdentityHash(vs versions.IngestStore, fl database.BookFile) string {
	path, err := roots.Installed().AllowedPath(fl.FilePath)
	if err != nil {
		pfrLog.Warn("relink-pre-fix-imports: identity hash not computed for %s (book %s, book_file %s), path refused; left for backfill-file-hashes: %s",
			logger.SanitizeLogValue(fl.FilePath), logger.SanitizeLogValue(fl.BookID), logger.SanitizeLogValue(fl.ID),
			logger.SanitizeLogValue(err.Error()))
		return ""
	}
	h, err := filehash.BookFileHash(path)
	if err != nil {
		pfrLog.Warn("relink-pre-fix-imports: identity hash failed for %s (book %s, book_file %s); left for backfill-file-hashes: %s",
			logger.SanitizeLogValue(fl.FilePath), logger.SanitizeLogValue(fl.BookID), logger.SanitizeLogValue(fl.ID),
			logger.SanitizeLogValue(err.Error()))
		return ""
	}
	return h
}

// pfrDeletedHolder classifies d as pfrClassDeletedHolder when the torrent
// index names a version of a deleted book other than d's (LiveTorrentHolder
// reports no holder for it), and reports whether it classified d. A read
// error classifies d as pfrClassError.
func pfrDeletedHolder(vs versions.IngestStore, d *pfrDecision, hash string) bool {
	v, err := vs.GetBookVersionByTorrentHash(hash)
	if err != nil {
		d.class, d.action = pfrClassError, pfrClassError
		d.reason = fmt.Sprintf("read the torrent index for %s: %v", hash, err)
		return true
	}
	if v == nil || v.BookID == d.file.BookID {
		return false
	}
	b, err := vs.GetBookByID(v.BookID)
	if err != nil {
		d.class, d.action = pfrClassError, pfrClassError
		d.reason = fmt.Sprintf("read book %s: %v", v.BookID, err)
		return true
	}
	if b != nil && !b.IsSoftDeleted() {
		return false
	}
	merged := ""
	if b != nil && b.MergedIntoBookID != nil {
		merged = *b.MergedIntoBookID
	}
	d.class, d.action = pfrClassDeletedHolder, pfrClassDeletedHolder+":"+v.ID+":"+v.BookID+":"+merged
	d.reason = "torrent " + hash + " belongs to version " + v.ID + " of deleted book " + v.BookID +
		"; this book has no version for it (a merge moves files, not versions); left for the owner"
	d.evidence = append(d.evidence, "version "+v.ID+" (status "+v.Status+") is on deleted book "+v.BookID)
	if merged != "" {
		d.evidence = append(d.evidence, "book "+v.BookID+" was merged into "+merged)
	}
	return true
}
