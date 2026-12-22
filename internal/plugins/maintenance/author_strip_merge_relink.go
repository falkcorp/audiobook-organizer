// file: internal/plugins/maintenance/author_strip_merge_relink.go
// guid: 771dc90a-8f91-40e6-93bc-60611ebe58b5

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/metastate"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// --- author-strip-merge: title-as-author relink ---
//
// 🔴 WHY. A title-as-author row ("Arcane Chef 2", and its numbered twin
// "01 Arcane Chef 2") is a book title the importer stored as the credit. The
// delete path removes the bogus credit and leaves the book with no author at
// all. The owner's decision (2026-09-26) is that such a book should instead
// be credited to its REAL author (T.J. Ward, for Arcane Chef), found from
// evidence the library already holds. Nothing is fetched and nothing is
// guessed:
//
//   - provider: the book's stored provider value for author_name (the
//     metadata field state's FetchedValue);
//   - version: the primary author of another book in the same version group;
//   - file-tag: an artist / album-artist tag on the book's own files;
//   - series: the primary author of another book in the same series.
//
// Every source's answer must pass the same gates: the author creation gate
// (dedup.CleanAuthorNameForCreation and database.CheckAuthorNameForCreation),
// not a placeholder or track artifact, not the junk name, not the book's own
// title (bookTitleNamesAuthor, the title-as-author test itself), not the
// book's narrator (audiobook artist tags often carry the reader), not a
// multi-name credit string, and, for rows found by ID, not itself one of the
// run's junk rows. Answers are compared by dedup.NormalizeAuthorName.
//
// Exactly one distinct answer relinks the book (the junk credit is replaced
// in the junction and, when it named the junk row, the primary AuthorID;
// relinkBookCredit), resolving the author by name and creating it through
// the creation gate when no row exists. No answer, or two different answers,
// leaves the book alone and reports it. A book under books/itunes/** or in
// Doctor Who / Big Finish / Torchwood is never touched.
//
// Opt-in: relink_title_as_author=true. With apply=false (the default) that
// is the preview: one log line per book (book, junk author, chosen author,
// the sources that named it, outcome) and no write. Writes need apply=true
// as well.
//
// 🔴 JOURNAL FIRST (owner decision 2026-09-26). Every write is preceded by an
// OperationChange row that holds what is needed to put the book back:
//
//   - ChangeTypeTitleRelinkAuthorCreate, before an author row is created:
//     the name, and the book whose relink needed it;
//   - ChangeTypeTitleRelinkCredits, before a book's credit is moved:
//     OldValue is the book's full credit list IN ORDER (co-authors, roles,
//     positions) plus its primary AuthorID, read immediately before the
//     write; NewValue names the junk row and the real author.
//
// A journal write that fails skips that book: nothing is written that the
// journal cannot undo. The row is written BEFORE the change it describes, so
// a failure between the two leaves a journal row for a change that did not
// happen; replaying it restores credits the book still has, a no-op.
// The normal undo path restores both (internal/undo and
// audiobooks.RevertService): credits and primary back to the journaled value
// under a compare-and-set, and a created author deleted only once nothing
// credits it.
//
// Sequential on purpose: the population is the books credited to
// title-as-author rows (tens to hundreds on this library, not the library),
// and each is a few point reads.

const (
	titleRelinkSourceProvider = "provider"
	titleRelinkSourceVersion  = "version"
	titleRelinkSourceFileTag  = "file-tag"
	titleRelinkSourceSeries   = "series"
)

const (
	titleRelinkOutcomeRelink      = "relink"
	titleRelinkOutcomeNoCandidate = "no-candidate"
	titleRelinkOutcomeConflict    = "conflict"
	titleRelinkOutcomeITunes      = "skipped-itunes"
	titleRelinkOutcomeOwnerManual = "skipped-owner-manual"
	// titleRelinkOutcomeUserLocked: the user locked the book's author
	// (author_name); the book keeps its credits and primary author.
	titleRelinkOutcomeUserLocked = "skipped-user-locked"
	titleRelinkOutcomeFailed     = "failed"
	// titleRelinkOutcomeAmbiguous: the one answer names two or more existing
	// author rows (duplicate rows normalize to one name). Picking one would
	// be a guess, the same reason the op reports an ambiguous merge.
	titleRelinkOutcomeAmbiguous = "ambiguous"
	// titleRelinkOutcomeDeferred: a relink past the run's limit; left for a
	// later run.
	titleRelinkOutcomeDeferred = "deferred-limit"
)

// Journal change types (see the file comment). Defined in internal/undo,
// which also restores them.
const (
	ChangeTypeTitleRelinkCredits      = undo.ChangeTypeTitleRelinkCredits
	ChangeTypeTitleRelinkAuthorCreate = undo.ChangeTypeTitleRelinkAuthorCreate
)

// titleRelinkFileTagKeys are the raw tag keys, lower-cased, that name a
// file's artist or album artist across the tag readers (normalized names,
// ID3 frames, MP4 atoms).
var titleRelinkFileTagKeys = map[string]bool{
	"artist": true, "album_artist": true, "albumartist": true, "album artist": true,
	"tpe1": true, "tpe2": true, "©art": true, "aart": true,
}

// titleAuthorRelink is one book's relink decision.
type titleAuthorRelink struct {
	BookID string
	Title  string
	Junk   database.Author
	// Chosen is the real author's name; ChosenID its row, 0 when a report-only
	// run would create it.
	Chosen   string
	ChosenID int
	Sources  []string
	// Candidates lists every distinct answer, "name [sources]", when they
	// conflict.
	Candidates []string
	Outcome    string
}

// titleRelinkIndex is the in-memory evidence the planner reads without a
// store call: siblings by version group and by series, and author rows by ID.
type titleRelinkIndex struct {
	byVersionGroup map[string][]database.BookCore
	bySeries       map[int][]database.BookCore
	authorsByID    map[int]database.Author
	seriesByID     map[int]database.Series
	// byName is the op's own author index, keyed by dedup.NormalizeAuthorName,
	// with every row of a duplicated name.
	byName map[string][]database.Author
	// junk are rows that are never an answer: this run's title-as-author rows
	// and their numbered twins.
	junk map[int]bool
}

func newTitleRelinkIndex(books []database.BookCore, authors []database.Author, byName map[string][]database.Author, seriesByID map[int]database.Series, junk map[int]bool) titleRelinkIndex {
	idx := titleRelinkIndex{
		byName:         byName,
		byVersionGroup: map[string][]database.BookCore{},
		bySeries:       map[int][]database.BookCore{},
		authorsByID:    make(map[int]database.Author, len(authors)),
		seriesByID:     seriesByID,
		junk:           junk,
	}
	for i := range books {
		if books[i].IsSoftDeleted() {
			continue
		}
		if g := books[i].VersionGroupID; g != nil && *g != "" {
			idx.byVersionGroup[*g] = append(idx.byVersionGroup[*g], books[i])
		}
		if s := books[i].SeriesID; s != nil {
			idx.bySeries[*s] = append(idx.bySeries[*s], books[i])
		}
	}
	for _, a := range authors {
		idx.authorsByID[a.ID] = a
	}
	return idx
}

// titleRelinkCandidates collects distinct answers for one book.
type titleRelinkCandidates struct {
	book  database.BookCore
	junk  database.Author
	idx   *titleRelinkIndex
	order []string
	byKey map[string]*titleRelinkCandidate
}

type titleRelinkCandidate struct {
	name    string
	sources map[string]bool
}

func (c *titleRelinkCandidates) add(name, source string) {
	name = strings.TrimSpace(name)
	if !acceptableRelinkName(name, c.book, c.junk, c.idx.seriesByID) {
		return
	}
	key := dedup.NormalizeAuthorName(name)
	cand, ok := c.byKey[key]
	if !ok {
		cand = &titleRelinkCandidate{name: name, sources: map[string]bool{}}
		c.byKey[key] = cand
		c.order = append(c.order, key)
	}
	cand.sources[source] = true
}

// addSiblings adds the primary author of every other live book in sibs whose
// author row is real (not one of the run's junk rows).
func (c *titleRelinkCandidates) addSiblings(sibs []database.BookCore, source string) {
	for i := range sibs {
		if sibs[i].ID == c.book.ID || sibs[i].AuthorID == nil || c.idx.junk[*sibs[i].AuthorID] {
			continue
		}
		if a, ok := c.idx.authorsByID[*sibs[i].AuthorID]; ok {
			c.add(a.Name, source)
		}
	}
}

// acceptableRelinkName is the gate every source's answer must pass (see the
// file comment).
func acceptableRelinkName(name string, book database.BookCore, junk database.Author, seriesByID map[int]database.Series) bool {
	if name == "" {
		return false
	}
	lower := strings.ToLower(name)
	if strings.ContainsAny(name, ";&/") || strings.Contains(name, ", ") || strings.Contains(lower, " and ") {
		return false // a credit list, not one author
	}
	if _, ok := dedup.CleanAuthorNameForCreation(name); !ok {
		return false
	}
	if database.CheckAuthorNameForCreation(name) != nil {
		return false
	}
	if isPlaceholderAuthorName(name) || isTrackOrTimecodeArtifact(name) {
		return false
	}
	key := dedup.NormalizeAuthorName(name)
	if key == dedup.NormalizeAuthorName(junk.Name) {
		return false
	}
	if bookTitleNamesAuthor(name, book, seriesByID) {
		return false
	}
	if book.Narrator != nil && dedup.NormalizeAuthorName(*book.Narrator) == key {
		return false
	}
	return true
}

// titleRelinkStore is the store surface the relink reads and writes.
type titleRelinkStore interface {
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	// The field-state read for the candidate names, and the user's locks.
	database.MetadataFieldStateReader
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	// ModifyBookCredits is the one write the relink makes to a book: its credits
	// and primary author in one commit (relinkBookCredit).
	database.BookCreditsRowModifier
	GetBookByID(id string) (*database.Book, error)
	CreateOperationChange(change *database.OperationChange) error
}

// titleRelinkJournal writes the journal rows for one run.
type titleRelinkJournal struct {
	store titleRelinkStore
	opID  string
	rows  int
}

// write records one journal row BEFORE the change it describes and returns the
// function that voids it when that change does not happen (authormerge.Step), so
// a row that stands always describes a write that landed. A row that was
// voided no longer counts in rows.
func (j *titleRelinkJournal) write(bookID, changeType, field, oldValue, newValue string) (void func() error, err error) {
	row := &database.OperationChange{
		BookID:     bookID,
		ChangeType: changeType,
		FieldName:  field,
		OldValue:   oldValue,
		NewValue:   newValue,
	}
	voidRow, err := authormerge.Step(j.store, j.opID, row)
	if err != nil {
		return nil, err
	}
	j.rows++
	return func() error {
		if verr := voidRow(); verr != nil {
			return verr
		}
		j.rows--
		return nil
	}, nil
}

// journalCredits records book's current credits (junction in order, and the
// primary) before its credit moves from `from` to `into`, and returns the
// function that voids the row. A book the move did not change (held by a lock,
// or a write that failed) voids it: a revert of a row that stands reads no field
// lock and would write the junk credit back over whatever the user has since
// set.
func (j *titleRelinkJournal) journalCredits(bookID string, from, into int) (void func() error, err error) {
	credits, err := j.store.GetBookAuthors(bookID)
	if err != nil {
		return nil, fmt.Errorf("read credits for journal: %w", err)
	}
	full, err := j.store.GetBookByID(bookID)
	if err != nil {
		return nil, fmt.Errorf("read book for journal: %w", err)
	}
	if full == nil {
		return nil, fmt.Errorf("read book for journal: %s not found", bookID)
	}
	snap := undo.TitleRelinkCreditsSnapshot{AuthorID: full.AuthorID, Credits: credits}
	oldJSON, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	newJSON, err := json.Marshal(undo.TitleRelinkCreditsMove{FromAuthorID: from, IntoAuthorID: into})
	if err != nil {
		return nil, err
	}
	return j.write(bookID, ChangeTypeTitleRelinkCredits, "book_authors", string(oldJSON), string(newJSON))
}

// titleRelinkResult is the relink step's outcome for the whole run.
type titleRelinkResult struct {
	Relinks []titleAuthorRelink
	// AllRelinked holds the junk rows every one of whose live books got a
	// relink decision (at least one book): nothing is left for their delete
	// to strand.
	AllRelinked map[int]bool
	// RelinkedBooks are the books with a relink decision.
	RelinkedBooks map[string]bool
	// NewAuthors are the distinct author rows the relink created (apply) or
	// would create (report-only).
	NewAuthors []authorPathLinkCreatedAuthor
	// JournalRows counts the journal rows written.
	JournalRows int
}

// relinkTitleAsAuthorBooks decides, and with write set performs, the relink
// of every live book credited to a row in junkRows. limit > 0 caps the
// relinks (decided, and with write set, written) at the first limit books in
// junk-row-ID then book-ID order, so a limited preview lists exactly the
// prefix a limited apply writes; the rest are reported as deferred.
//
// mo is the whole-book owner-manual check's readers (series, credits, tags);
// each book's Files reader is replaced by the rows relinkOneTitleBook already
// read.
func relinkTitleAsAuthorBooks(ctx context.Context, store titleRelinkStore, mo applygate.ManualOnlyReaders, creator *authorPathLinkCreator, junkRows []database.Author, idx *titleRelinkIndex, write bool, limit int, opID string, log *slog.Logger) (titleRelinkResult, error) {
	res := titleRelinkResult{AllRelinked: map[int]bool{}, RelinkedBooks: map[string]bool{}}
	journal := &titleRelinkJournal{store: store, opID: opID}
	defer func() { res.JournalRows = journal.rows }()
	junkRows = append([]database.Author{}, junkRows...)
	sort.Slice(junkRows, func(i, j int) bool { return junkRows[i].ID < junkRows[j].ID })
	decided := 0
	for _, junk := range junkRows {
		books, err := store.GetBooksByAuthorIDForRelinkCore(junk.ID)
		if err != nil {
			log.Warn("author-strip-merge relink: cannot read credits; leaving the row's books",
				"author_id", junk.ID, "err", err)
			continue
		}
		sort.Slice(books, func(i, j int) bool { return books[i].ID < books[j].ID })
		live, relinked := 0, 0
		for i := range books {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if books[i].IsSoftDeleted() {
				continue // the delete path unlinks trashed books; nothing to credit
			}
			live++
			bookWrite, over := write, limit > 0 && decided >= limit
			if over {
				bookWrite = false
			}
			var r titleAuthorRelink
			if bookWrite {
				// The write is made with the book held (internal/booklock) and
				// decided on the book as read under that hold; a book deleted
				// since the listing is skipped, not counted.
				release, lerr := booklock.Hold(ctx, books[i].ID)
				if lerr != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					log.Warn("author-strip-merge relink: cannot lock the book; leaving it",
						"book_id", books[i].ID, "author_id", junk.ID, "err", lerr)
					res.Relinks = append(res.Relinks, titleAuthorRelink{BookID: books[i].ID, Title: books[i].Title, Junk: junk, Outcome: titleRelinkOutcomeFailed})
					continue
				}
				fresh, ferr := store.GetBookByID(books[i].ID)
				if ferr == nil && (fresh == nil || fresh.IsSoftDeleted()) {
					release()
					live--
					continue
				}
				if ferr == nil {
					books[i] = fresh.Core()
				}
				r = relinkOneTitleBook(store, mo, creator, journal, books[i], junk, idx, bookWrite, !over, log)
				release()
			} else {
				r = relinkOneTitleBook(store, mo, creator, journal, books[i], junk, idx, bookWrite, !over, log)
			}
			if r.Outcome == titleRelinkOutcomeRelink {
				if over {
					r.Outcome = titleRelinkOutcomeDeferred
				} else {
					decided++
				}
			}
			res.Relinks = append(res.Relinks, r)
			if r.Outcome == titleRelinkOutcomeRelink {
				relinked++
				res.RelinkedBooks[r.BookID] = true
			}
		}
		if live > 0 && relinked == live {
			res.AllRelinked[junk.ID] = true
		}
	}
	res.NewAuthors = creator.created()
	res.JournalRows = journal.rows
	return res, nil
}

// write performs the relink; allowCreate lets the creator mint (or, in a
// preview, count) a missing author row. A book past the limit has neither.
func relinkOneTitleBook(store titleRelinkStore, mo applygate.ManualOnlyReaders, creator *authorPathLinkCreator, journal *titleRelinkJournal, book database.BookCore, junk database.Author, idx *titleRelinkIndex, write, allowCreate bool, log *slog.Logger) titleAuthorRelink {
	r := titleAuthorRelink{BookID: book.ID, Title: book.Title, Junk: junk}
	defer func() {
		log.Info("author-strip-merge relink",
			"book_id", r.BookID, "title", r.Title,
			"junk_author_id", r.Junk.ID, "junk_author", r.Junk.Name,
			"chosen_author", r.Chosen, "chosen_author_id", r.ChosenID,
			"sources", strings.Join(r.Sources, ","), "candidates", strings.Join(r.Candidates, "; "),
			"outcome", r.Outcome, "write", write)
	}()

	files, err := store.GetBookFiles(book.ID)
	if err != nil {
		r.Outcome = titleRelinkOutcomeFailed
		log.Warn("author-strip-merge relink: GetBookFiles failed", "book_id", book.ID, "err", err)
		return r
	}
	// book.file_path can be stale, so the file rows are checked too.
	paths := []string{book.FilePath}
	for i := range files {
		paths = append(paths, files[i].FilePath)
	}
	if slices.ContainsFunc(paths, pathutil.UnderFrozenITunesTree) {
		r.Outcome = titleRelinkOutcomeITunes
		return r
	}
	// The whole-book owner-manual check (owner decision 2026-10-05): the row
	// and every file path as before, plus the series row, the author
	// credits, the franchise: tags and the files' transcribed fields. A read
	// failure fails the book (nothing written), not owner-manual.
	mo.Files = applygate.ManualOnlyFilesByBook{book.ID: files}
	full := book.ToBook()
	if held, _, err := applygate.BookManualOnly(mo, &full); err != nil {
		r.Outcome = titleRelinkOutcomeFailed
		log.Warn("author-strip-merge relink: owner-manual check failed", "book_id", book.ID, "err", err)
		return r
	} else if held {
		r.Outcome = titleRelinkOutcomeOwnerManual
		return r
	}

	// The user's lock on the author comes before anything is created or
	// journaled for this book: a held book writes nothing. A lock set that cannot
	// be read fails the book, never reads as "not locked". relinkBookCredit asks
	// again at the write, under the book's write lock.
	locks, err := database.LoadFieldLocks(store, book.ID)
	if err != nil {
		r.Outcome = titleRelinkOutcomeFailed
		log.Warn("author-strip-merge relink: the book's field locks cannot be read; book skipped", "book_id", book.ID, "err", err)
		return r
	}
	if locks.Locked(database.FieldKeyAuthorName) {
		r.Outcome = titleRelinkOutcomeUserLocked
		return r
	}

	states, err := store.GetMetadataFieldStates(book.ID)
	if err != nil {
		r.Outcome = titleRelinkOutcomeFailed
		log.Warn("author-strip-merge relink: GetMetadataFieldStates failed", "book_id", book.ID, "err", err)
		return r
	}

	cands := &titleRelinkCandidates{book: book, junk: junk, idx: idx, byKey: map[string]*titleRelinkCandidate{}}
	for i := range states {
		if states[i].Field != "author_name" {
			continue
		}
		if v, ok := metastate.Decode(states[i].FetchedValue).(string); ok {
			cands.add(v, titleRelinkSourceProvider)
		}
	}
	if g := book.VersionGroupID; g != nil && *g != "" {
		cands.addSiblings(idx.byVersionGroup[*g], titleRelinkSourceVersion)
	}
	for i := range files {
		for k, v := range files[i].RawTags.All() {
			if titleRelinkFileTagKeys[strings.ToLower(k)] {
				cands.add(v, titleRelinkSourceFileTag)
			}
		}
	}
	if book.SeriesID != nil {
		cands.addSiblings(idx.bySeries[*book.SeriesID], titleRelinkSourceSeries)
	}

	switch len(cands.order) {
	case 0:
		r.Outcome = titleRelinkOutcomeNoCandidate
		return r
	case 1:
	default:
		for _, k := range cands.order {
			c := cands.byKey[k]
			r.Candidates = append(r.Candidates, c.name+" ["+strings.Join(sortedKeys(c.sources), ",")+"]")
		}
		r.Outcome = titleRelinkOutcomeConflict
		return r
	}
	chosen := cands.byKey[cands.order[0]]
	r.Chosen = chosen.name
	r.Sources = sortedKeys(chosen.sources)

	// Resolve against the op's own name index first: it keeps every row of a
	// duplicated name, where GetAuthorByName would silently pick one.
	var author database.Author
	switch rows := idx.byName[dedup.NormalizeAuthorName(chosen.name)]; {
	case len(rows) > 1:
		for _, a := range rows {
			r.Candidates = append(r.Candidates, fmt.Sprintf("%s [id %d]", a.Name, a.ID))
		}
		r.Outcome = titleRelinkOutcomeAmbiguous
		return r
	case len(rows) == 1:
		author = rows[0]
	default:
		// No row yet: resolve-or-create through the creation gate. The
		// creator is in dry-run mode for a preview (and for a book past the
		// limit): a missing row is counted as would-create and returns ID 0.
		// For a write, look first WITHOUT creating, so the creation can be
		// journaled before it happens.
		a, _, err := creator.resolveOrCreate(chosen.name, allowCreate && !write)
		if err == nil && a.ID <= 0 && write && allowCreate {
			voidCreate, jErr := journal.write(book.ID, ChangeTypeTitleRelinkAuthorCreate, "author_name", "", chosen.name)
			if jErr != nil {
				r.Outcome = titleRelinkOutcomeFailed
				log.Warn("author-strip-merge relink: journal write failed; author not created, book skipped",
					"book_id", book.ID, "name", chosen.name, "err", jErr)
				return r
			}
			a, _, err = creator.resolveOrCreate(chosen.name, true)
			if err != nil || a.ID <= 0 {
				// No author was created, so the row describes nothing. A row
				// whose author WAS created stands even if the book is held
				// afterwards: the author exists, and the undo removes it.
				voidJournalRow(log, voidCreate, book.ID, ChangeTypeTitleRelinkAuthorCreate)
			}
		}
		if err != nil {
			r.Outcome = titleRelinkOutcomeFailed
			log.Warn("author-strip-merge relink: resolve author failed", "book_id", book.ID, "name", chosen.name, "err", err)
			return r
		}
		author = a
	}
	if author.ID > 0 && idx.junk[author.ID] {
		// The name resolves to one of this run's junk rows: not an answer.
		r.Outcome = titleRelinkOutcomeNoCandidate
		return r
	}
	if author.ID <= 0 && write {
		// The creation gate refused the name after all.
		r.Outcome = titleRelinkOutcomeNoCandidate
		return r
	}
	r.ChosenID = author.ID
	r.Outcome = titleRelinkOutcomeRelink
	if !write {
		return r
	}
	voidCredits, jErr := journal.journalCredits(book.ID, junk.ID, author.ID)
	if jErr != nil {
		r.Outcome = titleRelinkOutcomeFailed
		log.Warn("author-strip-merge relink: journal write failed; book skipped",
			"book_id", book.ID, "from_id", junk.ID, "into_id", author.ID, "err", jErr)
		return r
	}
	held, err := relinkBookCredit(store, book, junk, author)
	if err != nil || held {
		// Nothing was written for this book (one commit, or none), so the
		// journal row describes a move that did not happen: void it.
		voidJournalRow(log, voidCredits, book.ID, ChangeTypeTitleRelinkCredits)
	}
	if err == nil && held {
		// A lock saved after the check above: the commit did not run and the
		// book is counted as held, not relinked.
		r.Outcome = titleRelinkOutcomeUserLocked
		return r
	}
	if err != nil {
		r.Outcome = titleRelinkOutcomeFailed
		log.Warn("author-strip-merge relink: write failed", "book_id", book.ID, "from_id", junk.ID, "into_id", author.ID, "err", err)
	}
	return r
}

// voidJournalRow voids a journal row whose write did not happen. A row that
// cannot be voided is logged: it stands, and a revert of it is guarded only by
// the revert's own current-state check.
func voidJournalRow(log *slog.Logger, void func() error, bookID, changeType string) {
	if void == nil {
		return
	}
	if err := void(); err != nil {
		log.Warn("author-strip-merge relink: journal row could not be voided",
			"book_id", bookID, "change_type", changeType, "err", err)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
