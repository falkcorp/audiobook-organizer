// file: internal/audiobooks/service_mutation.go
// guid: e7b1f6a5-b8c9-0d12-ce3f-4a5b6c7d8e9f

package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/langnorm"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// errAlreadySoftDeleted is returned by DeleteAudiobook's soft-delete when the
// row, as re-read under its write stripe, is already deleted.
var errAlreadySoftDeleted = errors.New("audiobook already soft deleted")

// ErrInvalidAudiobookUpdate marks an UpdateAudiobook request that asks for
// something the endpoint does not do. Nothing is written for it; the handler
// answers 400 with the error text.
var ErrInvalidAudiobookUpdate = errors.New("invalid audiobook update")

// authorOverrideClears reports whether an author_name override asks for the
// author to be removed: a value that is JSON null or trims to "".
func authorOverrideClears(o OverridePayload) bool {
	if o.Clear || len(o.Value) == 0 {
		return false
	}
	switch v := decodeRawValue(o.Value).(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	}
	return false
}

// UpdateAudiobook updates an audiobook with new metadata and handles overrides.
//
// "Sent" means the client named the field: req.Sent(key), from the request's
// raw payload keys and its overrides. It is the only test of that anywhere
// below. req.Updates carries the parsed values and nothing else; until
// 2026-10-03 it was pre-filled from the stored row, so a field the client
// never sent looked sent whenever the book had a value, and a title-only PUT
// rewrote the narrator junction, collapsed co-authors and rewrote the raw
// series position.
//
// Nothing but the book row and its credits is written until they commit:
// override history follows the successful ModifyBookCredits, which writes the
// row, the book_authors join and the book_narrators junction as one, so a
// refused or failed edit leaves no trace.
func (svc *AudiobookService) UpdateAudiobook(ctx context.Context, id string, req *UpdateAudiobookRequest) (*database.Book, error) {
	return svc.updateAudiobook(ctx, id, req, nil)
}

// UpdateAudiobookWithWarnings is UpdateAudiobook that also returns the
// warnings of an edit that committed only in part: the book row was written,
// and its credit lists were written with it, but its field locks and
// overrides or its change history were not. Each is logged as well. The edit has landed, so these are not
// errors (a 500 would make the user retry an edit that then changes nothing);
// the PUT handler returns them beside the book, so the user is told the
// partial save happened instead of seeing a plain success.
func (svc *AudiobookService) UpdateAudiobookWithWarnings(ctx context.Context, id string, req *UpdateAudiobookRequest) (*database.Book, []string, error) {
	var warnings []string
	book, err := svc.updateAudiobook(ctx, id, req, &warnings)
	if err != nil {
		return nil, nil, err
	}
	return book, warnings, nil
}

// updateAudiobook is UpdateAudiobook's body. Each partial-save warning is
// appended to *warnings when warnings is non-nil.
func (svc *AudiobookService) updateAudiobook(ctx context.Context, id string, req *UpdateAudiobookRequest, warnings *[]string) (*database.Book, error) {
	by := auth.ActorFromContext(ctx)
	warn := func(msg string) {
		if warnings != nil {
			*warnings = append(*warnings, msg)
		}
	}
	if svc.store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	// The store keeps one spelling of a language (langnorm.Name). Normalize the
	// edit up front so its field lock and history row record what GET will
	// show ("fr" is stored and shown as "French"); a placeholder ("XXX")
	// is a clear.
	if req != nil && req.Updates != nil && req.Updates.Language != nil {
		req.Updates.Language = new(langnorm.Name(*req.Updates.Language))
	}
	// The store must be able to write a book and its credits together. Checked
	// before anything is resolved or created: the narrator cast below creates
	// narrator records, and a store that then cannot commit the edit would
	// leave them behind.
	modifier, ok := database.AsCapability[database.BookCreditsModifier](svc.store)
	if !ok {
		return nil, fmt.Errorf("this store cannot write a book and its credits together (ModifyBookCredits)")
	}

	currentBook, err := svc.store.GetBookByID(id)
	if err != nil {
		return nil, err
	}
	if currentBook == nil {
		return nil, fmt.Errorf("audiobook not found")
	}
	// before is the row as read. Everything below edits currentBook (with
	// author/series/narrator resolution and an os.Stat in between); the save
	// then merges only the fields that changed relative to before onto the row
	// re-read under the book's write lock, so a concurrent metadata apply's
	// fields survive this save.
	before, err := database.SnapshotBook(currentBook)
	if err != nil {
		return nil, err
	}
	// beforeAuthor/beforeSeries: the names a GET shows for the book as read
	// (the author by database.ShownCreditName, as the GET builds it).
	// authorLinked: the book has an author link (AuthorID or join rows).
	beforeAuthor, authorLinked := svc.shownAuthorName(before)
	_, beforeSeries := resolveAuthorAndSeriesNames(svc.store, before)

	// A book's author cannot be removed from this endpoint (see the
	// author_name resolution below). An author_name override of "" -- the
	// web editor's form of a clear -- used to lock the field at "" and record
	// a history row while the author stayed, so the lock claimed a change
	// that never happened. Refuse it before anything is written, when the
	// book shows an author to clear. On a book that shows none (the user
	// typed in the empty box and deleted it again, or an AuthorID with no
	// author row behind it) it changes nothing the user could see, so it is
	// dropped: no lock, no history.
	skipOverride := map[string]bool{}
	if o, ok := req.Updates.Overrides[database.FieldKeyAuthorName]; ok && authorOverrideClears(o) {
		if beforeAuthor != "" {
			return nil, fmt.Errorf("%w: the author cannot be cleared; set a different author", ErrInvalidAudiobookUpdate)
		}
		skipOverride[database.FieldKeyAuthorName] = true
	}

	// overrideRecorded: history fields the override bookkeeping below
	// recorded a row for ("override", "user_edit"); the column diff after the
	// save skips them so one edit is not listed twice.
	overrideRecorded := map[string]bool{}
	noteOverride := func(lockKey string) {
		if lockKey == database.FieldKeySeriesName {
			overrideRecorded[database.HistoryFieldSeries] = true
			return
		}
		overrideRecorded[lockKey] = true
	}
	// pendingHistory: override history rows, written only after the book
	// commits (a row for an edit that then failed would tell a queued apply
	// the user changed a field they did not).
	type overrideRow struct {
		field    string
		old, new any
	}
	var pendingHistory []overrideRow
	recordOverride := func(field string, old, new any) {
		if fmt.Sprintf("%v", old) != fmt.Sprintf("%v", new) {
			pendingHistory = append(pendingHistory, overrideRow{field: field, old: old, new: new})
		}
	}

	now := time.Now()
	sent := req.Sent
	sentString := func(key string, v *string) bool { return v != nil && sent(key) }

	// Apply updates from req.Updates to currentBook first
	// This ensures extractors can read the updated fields
	if req.Updates.Title != "" {
		currentBook.Title = req.Updates.Title
	}
	if req.Updates.Format != "" {
		currentBook.Format = req.Updates.Format
	}
	if req.Updates.FilePath != "" && req.Updates.FilePath != currentBook.FilePath {
		// Validate the new path is inside an allowed directory before accepting
		// the change (go/path-injection), then confirm it exists.
		absNewPath, err := filepath.Abs(req.Updates.FilePath)
		if err != nil {
			return nil, fmt.Errorf("invalid new path: %w", err)
		}
		// The new file must exist. It is stat'ed through its root's confined
		// filesystem (roots' StatAllowed), never os.Stat on the request's path,
		// so a path under no root is refused before anything touches the disk.
		cleanPath, _, statErr := roots.Installed().StatAllowed(absNewPath)
		switch {
		case errors.Is(statErr, roots.ErrPathNotAllowed):
			return nil, fmt.Errorf("new path is not in an allowed directory")
		case statErr != nil:
			return nil, fmt.Errorf("file does not exist at new path: %s", absNewPath)
		}
		absNewPath = cleanPath
		slog.Info("audiobook_service FilePath changed for →", "id", id, "currentBook", currentBook.FilePath, "value2", absNewPath)
		currentBook.FilePath = absNewPath
	}
	// A top-level "" for a field that is already empty (nil or "") is not an
	// edit. The web editor sends description, publisher, language and
	// narrator as "" on EVERY save, whatever the user changed; applying that
	// turned nil into "" (a history row for nothing) and the extractor loop
	// below then locked the field at "", which stops every later metadata
	// fetch from filling it. Such a field is skipped entirely: no apply, no
	// lock, no history. blankNoop holds their lock keys.
	blankNoop := map[string]bool{}
	skipBlank := func(lockKey string, v, current *string) bool {
		if v == nil || strings.TrimSpace(*v) != "" || (current != nil && *current != "") {
			return false
		}
		blankNoop[lockKey] = true
		return true
	}
	if sentString("narrator", req.Updates.Narrator) {
		currentBook.Narrator = req.Updates.Narrator
	}
	if sentString("publisher", req.Updates.Publisher) && !skipBlank(database.FieldKeyPublisher, req.Updates.Publisher, currentBook.Publisher) {
		currentBook.Publisher = req.Updates.Publisher
	}
	if sentString("language", req.Updates.Language) && !skipBlank(database.FieldKeyLanguage, req.Updates.Language, currentBook.Language) {
		currentBook.Language = req.Updates.Language
	}
	if req.Updates.AudiobookReleaseYear != nil && sent("audiobook_release_year") {
		currentBook.AudiobookReleaseYear = req.Updates.AudiobookReleaseYear
	}
	// print_year: nil is a sent clear (parsePrintYear). It has no lock: a
	// metadata apply only ever fills an empty print year. Read off the raw
	// payload, not sent(): that is also true for an override, whose value is
	// not parsed here and would read as a clear.
	if _, ok := req.RawPayload["print_year"]; ok {
		currentBook.PrintYear = req.Updates.PrintYear
	}
	if sentString("isbn10", req.Updates.ISBN10) && !skipBlank(database.FieldKeyISBN10, req.Updates.ISBN10, currentBook.ISBN10) {
		currentBook.ISBN10 = req.Updates.ISBN10
	}
	if sentString("isbn13", req.Updates.ISBN13) && !skipBlank(database.FieldKeyISBN13, req.Updates.ISBN13, currentBook.ISBN13) {
		currentBook.ISBN13 = req.Updates.ISBN13
	}
	// Description, genre, ASIN and series_position were parsed from the
	// top-level payload keys but never copied onto currentBook, so a PUT of
	// any of them -- a set or a clear -- changed nothing, and the extractor
	// below then locked the field at its OLD value. They only worked through
	// "overrides", which ApplyOverrideToPayload writes onto currentBook.
	if sentString("description", req.Updates.Description) && !skipBlank(database.FieldKeyDescription, req.Updates.Description, currentBook.Description) {
		currentBook.Description = req.Updates.Description
	}
	if sentString("genre", req.Updates.Genre) && !skipBlank(database.FieldKeyGenre, req.Updates.Genre, currentBook.Genre) {
		currentBook.Genre = req.Updates.Genre
	}
	if sentString("asin", req.Updates.ASIN) && !skipBlank(database.FieldKeyASIN, req.Updates.ASIN, currentBook.ASIN) {
		currentBook.ASIN = req.Updates.ASIN
	}
	// series_position as sent, raw and int together (an override, applied
	// below, wins). The value is read from the raw payload, not a parsed int:
	// "2.5" keeps its decimal in SeriesPositionRaw, which readers that order
	// or gate by position prefer, and null clears the position.
	if raw, ok := req.RawPayload[database.FieldKeySeriesPosition]; ok {
		applySeriesPosition(currentBook, decodeRawValue(raw))
	}
	if req.Updates.AuthorID != nil && sent("author_id") {
		currentBook.AuthorID = req.Updates.AuthorID
	}
	if req.Updates.SeriesID != nil && sent("series_id") {
		currentBook.SeriesID = req.Updates.SeriesID
	}

	payload := &AudiobookUpdate{
		Book: currentBook,
	}

	// Load and process metadata state
	state, err := svc.loadMetadataState(id)
	if err != nil {
		slog.Info("[ERROR] UpdateAudiobook failed to load metadata state", "err", err)
		return nil, fmt.Errorf("failed to load metadata state")
	}
	if state == nil {
		state = map[string]metadataFieldState{}
	}
	// loadedState is the state as read; the save applies only what this edit
	// changed relative to it, onto the rows as they stand under the book's
	// field-state stripe (saveEditedMetadataState).
	loadedState := copyMetadataState(state)

	// The series outcome (planSeriesEdit), from the effective sent name.
	seriesValue := effectiveString(overrideString(req.Updates.Overrides[database.FieldKeySeriesName]), req.Updates.SeriesName)
	seriesNameSent := seriesValue != nil && sent(database.FieldKeySeriesName)
	seriesName := ""
	if seriesNameSent {
		seriesName = strings.TrimSpace(*seriesValue)
	}
	seriesPlan := svc.planSeriesEdit(id, before, beforeSeries, seriesName, sent("series_id"))
	// The series_name field state before this edit, restored if a planned
	// rename fails after the commit.
	seriesStateBefore, seriesStateExisted := state[database.FieldKeySeriesName]

	// Overrides, phase 1: an override's VALUE is applied to the edit here,
	// like a top-level key (it wins over one). Its lock and its history row
	// are NOT written here: they are finalized in phase 2, after author and
	// series resolution, from the value the book will actually show. Writing
	// them here recorded the value as sent, and resolution can change it (the
	// author row's spelling, a shared series' name, a rename that fails), so
	// the lock and history claimed a value the book did not have.
	// overrideLock: fields whose override carries a value, with the lock it
	// asks for; overrideSent: that value as sent.
	// overrideLockOnly: lock-only overrides ({"locked": ...}, no value) on a
	// field an extractor covers; they too are finalized in phase 2, so the
	// value stored with the lock is the one the book shows.
	overrideLock := map[string]bool{}
	overrideSent := map[string]any{}
	overrideLockOnly := map[string]bool{}
	extractorKeys := userEditFieldExtractors(payload, "", "")
	for field, override := range req.Updates.Overrides {
		if skipOverride[field] {
			continue
		}
		entry, existed := state[field]
		touched := false
		switch {
		case override.Clear:
			old := entry.OverrideValue
			entry.OverrideValue = nil
			entry.OverrideLocked = false
			entry.LockSource = "" // a person touched it: no repair's lock any more
			entry.UpdatedAt = now
			recordOverride(field, old, nil)
			touched = true
		case len(override.Value) > 0:
			val := decodeRawValue(override.Value)
			ApplyOverrideToPayload(payload, field, val)
			overrideLock[field] = override.Locked == nil || *override.Locked
			overrideSent[field] = val
		case override.Locked != nil:
			if _, covered := extractorKeys[field]; covered {
				overrideLock[field] = *override.Locked
				overrideLockOnly[field] = true
				break
			}
			if *override.Locked {
				entry.OverrideLocked = true
				entry.UpdatedAt = now
			} else {
				entry = unlockedField(entry, now)
			}
			touched = true
		}
		if !override.Clear && len(override.FetchedValue) > 0 {
			entry.FetchedValue = decodeRawValue(override.FetchedValue)
			if entry.UpdatedAt.IsZero() {
				entry.UpdatedAt = now
			}
			touched = true
		}
		// A value-carrying override writes no state here (phase 2 decides),
		// so it cannot leave an empty state row behind.
		if touched || existed {
			state[field] = entry
		}
	}

	// Narrator, as sent (top-level or override). narratorClear: a narrator
	// "" that has something to clear -- the column, or the book_narrators
	// junction alone. GET fills the narrator from the junction when the
	// column is empty, so the editor shows those names and sends "" when the
	// user deletes them. A "" with nothing to clear is a blankNoop.
	narratorSent := sent(database.FieldKeyNarrator) && payload.Narrator != nil
	narratorClear := false
	if narratorSent && strings.TrimSpace(*payload.Narrator) == "" {
		hasCredit := before.Narrator != nil && *before.Narrator != ""
		if !hasCredit {
			junction, jErr := svc.store.GetBookNarrators(id)
			// An unreadable junction counts as non-empty: clearing an empty
			// junction is harmless, keeping a cleared cast is not.
			hasCredit = jErr != nil || len(junction) > 0
		}
		if hasCredit {
			narratorClear = true
		} else {
			payload.Narrator = before.Narrator
			blankNoop[database.FieldKeyNarrator] = true
		}
	} else if narratorSent && (before.Narrator == nil || *before.Narrator == "") {
		// GET shows a junction-only cast as the narrator ("A & B", the
		// junction names joined), and the editor re-sends that on every save.
		// The same text back is not an edit: no column write, no lock, no
		// junction rewrite. (blankNoop is the set of sent-but-not-edited
		// fields.)
		if shown := svc.junctionNarratorText(id); shown != "" && strings.TrimSpace(*payload.Narrator) == shown {
			payload.Narrator = before.Narrator
			blankNoop[database.FieldKeyNarrator] = true
		}
	}

	// Resolve author by name or ID — auto-split on " & " for multiple authors
	//
	// An author_name that trims to "" is ignored, as if it were not sent: a
	// book's author is not cleared from this endpoint. The web editor sends
	// author_name on EVERY save ("" for a book with no author), so "" cannot
	// be read as a deliberate clear, and it used to half-clear: author_id went
	// nil while the book_authors join (which the organizer trusts) and the
	// embedded Author (which reads prefer) kept the old author.
	//
	// The join rows are resolved here and written after the book commits.
	var resolvedAuthorName string
	var pendingAuthors []database.BookAuthor
	//
	// The value is the effective one: an override's (ApplyOverrideToPayload
	// put it on payload.AuthorName), else the top-level key. Reading only the
	// top-level key locked an override-only author that was never applied.
	authorName := ""
	if v := effectiveString(payload.AuthorName, req.Updates.AuthorName); v != nil && sent(database.FieldKeyAuthorName) && !skipOverride[database.FieldKeyAuthorName] {
		authorName = strings.TrimSpace(*v)
	}
	// The name the book already shows is not an author edit (the editor
	// re-sends it on every save). Re-resolving it would rewrite the join from
	// that one name, collapsing a co-authored book to its primary author, or
	// relink a join-only "A & B" book to a new author named "A & B". Only
	// while the book has an author link (AuthorID or join rows): a name shown
	// from a stale embedded object alone still goes through the lookup, which
	// relinks it.
	authorUnchanged := authorName != "" && authorName == beforeAuthor && authorLinked && !sent("author_id")
	if authorUnchanged {
		resolvedAuthorName = beforeAuthor
	}
	if authorName != "" && !authorUnchanged {
		// Split on " & " to support multiple authors
		authorNames := splitMultipleNames(authorName)
		var bookAuthors []database.BookAuthor
		var primaryAuthorID int
		var rowNames []string
		seenAuthor := map[int]bool{}
		for _, aName := range authorNames {
			aName = strings.TrimSpace(aName)
			if aName == "" {
				continue
			}
			// Creation gate. This is a direct user edit, so a rejected name
			// is reported rather than silently dropped -- see the error
			// returned below when nothing usable survives.
			normalizedName, nameOK := dedup.CleanAuthorNameForCreation(aName)
			if !nameOK {
				singleLog.Warn("UpdateAudiobook %s: author name %q rejected as unusable",
					logger.SanitizeLogValue(id), logger.SanitizeLogValue(aName))
				continue
			}
			// The shared resolver (authorcredit.Resolve): a piece the
			// credit splitter above left whole that still names several
			// people is split only into existing authors, and one whose
			// pieces are all different existing authors is refused
			// (ErrCombinedCredit) rather than created as one combined
			// author row.
			resolved, err := authorcredit.ResolveBook(svc.store, id, normalizedName, authorcredit.CleanGate)
			if errors.Is(err, authorcredit.ErrCombinedCredit) {
				singleLog.Warn("UpdateAudiobook %s: author name %q joins existing authors and will not be created as one author",
					logger.SanitizeLogValue(id), logger.SanitizeLogValue(aName))
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("failed to resolve author")
			}
			for _, author := range resolved {
				if seenAuthor[author.ID] {
					continue
				}
				seenAuthor[author.ID] = true
				pos := len(bookAuthors)
				role := "author"
				if pos > 0 {
					role = "co-author"
				}
				rowNames = append(rowNames, author.Name)
				bookAuthors = append(bookAuthors, database.BookAuthor{
					BookID: id, AuthorID: author.ID, Role: role, Position: pos,
				})
				if pos == 0 {
					primaryAuthorID = author.ID
				}
			}
		}
		// Every part was rejected by the gate. Say so instead of writing
		// AuthorID = 0: that is not "no author", it is a reference to an
		// id no row has, and the caller asked for a specific change that
		// did not happen.
		if len(bookAuthors) == 0 {
			return nil, fmt.Errorf("no usable author name in %q", authorName)
		}
		// Set primary author on the book for backward compat
		payload.AuthorID = &primaryAuthorID
		// The names of the author rows the book is linked to, not the text as
		// typed: the lookup ignores case, so "Alice Able" resolves to a row
		// named "alice able", and stamping the typed spelling on the embedded
		// Author left it disagreeing with the row (todo.d
		// EDIT-AUTHOR-CASE-RENAME tracks renaming a sole-credited row).
		resolvedAuthorName = strings.Join(rowNames, " & ")
		pendingAuthors = bookAuthors
	} else if payload.AuthorID != nil {
		if author, err := svc.store.GetAuthorByID(*payload.AuthorID); err == nil && author != nil {
			resolvedAuthorName = author.Name
			// Keep the book_authors join in step with an ID-based author change.
			// The name path above writes BOTH the scalar and the join; this
			// branch historically wrote only the scalar, leaving the join stale
			// -- and the organizer now trusts the join over the scalar (see
			// organizer.authorNameFromJoin), so a stale join would misfile the
			// book under the old author on the next organize. An ID-based set is
			// single-author by definition (same as typing one name), so the join
			// becomes exactly that one author at Position 0.
			//
			// Only when the client SENT author_id with a real positive id: this
			// branch also runs for every edit of a book that has an author, and
			// rewriting the join there collapsed co-authors on a title-only
			// save. Id 0 is the dangling-reference shape the read side already
			// treats as "no author", so it is never written into the join.
			if sent("author_id") && req.Updates.AuthorID != nil && *req.Updates.AuthorID > 0 {
				pendingAuthors = []database.BookAuthor{
					{BookID: id, AuthorID: *req.Updates.AuthorID, Role: "author", Position: 0},
				}
			}
		}
	}

	// Resolve series by name or ID
	//
	// series_name "" (or series_id null) removes the series: the link, the
	// embedded Series display object, and the position, which means nothing
	// without a series. Until 2026-10-03 only SeriesID was nilled; the stale
	// embedded Series survived the save (and the store's preserve-on-nil
	// guard), and every read prefers that object, so the book still showed
	// its series after a 200.
	var resolvedSeriesName string
	clearSeries := seriesName == "" && (req.Updates.ClearSeries || seriesNameSent)
	// hadSeries: the book showed a series name on GET (same resolver). Only
	// a clear of a series the user could see is a user edit: it wipes the
	// position and is locked below. A SeriesID whose series row is gone shows
	// no name, so the editor sends "" for it like for any series-less book;
	// that link is dropped, but nothing is locked and the position stays.
	// Books hit by the old clear bug (nil SeriesID, stale embedded Series)
	// show the stale name, so a repeat clear repairs them.
	hadSeries := beforeSeries != ""
	seriesUnchanged := seriesPlan.sameRow && seriesPlan.name == beforeSeries
	switch {
	case seriesPlan.sameRow:
		// The book's current series row (planSeriesEdit): the link is kept and
		// the name is the plan's -- the sent spelling only when a rename of a
		// sole-member row is planned (it runs after the commit).
		resolvedSeriesName = seriesPlan.name
	case seriesName != "":
		series, err := svc.store.GetSeriesByName(seriesName, payload.AuthorID)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve series")
		}
		// Scoped by the book's author on purpose: an author-less series of
		// the same name ("Collected Stories") may be another author's work,
		// and linking this book into it is a wrong link, while a second row
		// of that name for this author is only a duplicate.
		if series == nil {
			series, err = svc.store.CreateSeries(seriesName, payload.AuthorID)
			if err != nil {
				return nil, fmt.Errorf("failed to create series")
			}
		}
		payload.SeriesID = &series.ID
		resolvedSeriesName = series.Name
	case clearSeries:
		// The embedded Series object goes with the link in the store, which
		// keeps Series consistent with SeriesID on every write
		// (PebbleStore.updateBookLockedMode).
		payload.SeriesID = nil
		if hadSeries {
			payload.SeriesSequence = nil
			payload.SeriesPositionRaw = nil
		}
	case payload.SeriesID != nil:
		if series, err := svc.store.GetSeriesByID(*payload.SeriesID); err == nil && series != nil {
			resolvedSeriesName = series.Name
		}
	}

	// A move to a DIFFERENT series with no position sent drops the stored
	// position: a number from the old series is wrong in the new one, and
	// leaving it (with the new series locked) kept fetches from fixing it.
	// A position override left from an earlier edit is dropped (value and
	// lock flag) for the same reason.
	//
	// "Moved" is judged against what GET showed: the book showed a series,
	// the edit resolved to a different row than the one shown (its SeriesID,
	// or a stale embedded object's ID when the link is nil), and it is not
	// the current row in another spelling. A dangling SeriesID shows no
	// series, so relinking it by name keeps the position.
	shownRowID := before.SeriesID
	if shownRowID == nil && before.Series != nil {
		shownRowID = &before.Series.ID
	}
	seriesMoved := beforeSeries != "" && !seriesPlan.sameRow && payload.SeriesID != nil &&
		(shownRowID == nil || *payload.SeriesID != *shownRowID)
	if seriesMoved && !sent(database.FieldKeySeriesPosition) {
		payload.SeriesSequence = nil
		payload.SeriesPositionRaw = nil
		if entry, ok := state[database.FieldKeySeriesPosition]; ok && (entry.OverrideLocked || entry.OverrideValue != nil) {
			entry.OverrideValue = nil
			entry.OverrideLocked = false
			entry.UpdatedAt = now
			state[database.FieldKeySeriesPosition] = entry
		}
	}

	// Locks and history, phase 2: for every field the client sent (top-level
	// or as an override carrying a value), from the RESOLVED value -- what
	// the book will show. Every key written here is a lock key: the
	// extractors are the WRITER side of database.UserLockableFields.
	//
	// Only a field the edit CHANGED is locked and recorded: the editor sends
	// every field on every save, and locking each one at its current value
	// froze the whole book against metadata fetches after any edit. This
	// holds for overrides too: an override whose resolved value is what the
	// book already showed is dropped (no lock, no history) -- unless it is an
	// explicit lock request on the shown value (a lock-only override, or the
	// current value with locked:true), which locks at the shown value, or a
	// locked:false, which clears the lock flag. An empty value and no value
	// count as the same. An author_name of "" is ignored (see above),
	// so it locks nothing either, even though the author_id fallback resolved
	// the current author's name.
	lockAuthorName := resolvedAuthorName
	if authorName == "" {
		lockAuthorName = ""
	}
	fieldExtractors := userEditFieldExtractors(payload, lockAuthorName, resolvedSeriesName)
	// The "before" side is what GET showed: for a narrator that lives only in
	// the junction, the junction names (database.ShownCreditName).
	beforeShown := *before
	if beforeShown.Narrator == nil || *beforeShown.Narrator == "" {
		if shown := svc.junctionNarratorText(id); shown != "" {
			beforeShown.Narrator = &shown
		}
	}
	beforeExtractors := userEditFieldExtractors(&AudiobookUpdate{Book: &beforeShown}, beforeAuthor, beforeSeries)

	for field, extractor := range fieldExtractors {
		lockReq, overridden := overrideLock[field]
		if !overridden {
			if !sent(field) {
				continue
			}
			if _, hasOverride := req.Updates.Overrides[field]; hasOverride {
				continue // a clear override handled it in phase 1
			}
		}
		if overrideLockOnly[field] && !sent(field) {
			// A lock-only override on a field the edit did not send: lock it
			// at the value GET will show after the edit. That is the shown
			// value from before (junction-aware for the narrator), except an
			// author moved by author_id (its resolved name) and fields the
			// edit itself changed (series by series_id, position by a series
			// move), which the edited payload carries. No history row: the
			// field's value did not change.
			shown := extractor
			switch field {
			case database.FieldKeyAuthorName:
				shown = beforeExtractors[field]
				if sent("author_id") && resolvedAuthorName != "" {
					moved := resolvedAuthorName
					shown = func() (any, bool) { return moved, true }
				}
			case database.FieldKeyNarrator:
				shown = beforeExtractors[field]
			}
			svc.setLockAtShown(state, field, shown, lockReq, now, func(string, any, any) {})
			continue
		}
		if blankNoop[field] || skipOverride[field] {
			if overridden && overrideLockOnly[field] {
				// A lock-only override on a field whose sent value was not an
				// edit: the lock request still applies, at the shown value.
				svc.setLockAtShown(state, field, beforeExtractors[field], lockReq, now, recordOverride)
			}
			continue
		}
		value, ok := extractor()
		if !ok {
			if overridden {
				// Nothing to show for the field: a lock holds no value, and
				// locked:false clears the lock flag.
				// No value is stored either way: a stored value is itself a
				// user override for the lock guards, so locked:false must not
				// leave the old one behind.
				entry := state[field]
				old := entry.OverrideValue
				entry.OverrideValue = nil
				if lockReq {
					recordOverride(field, old, nil)
				}
				entry.OverrideLocked = lockReq
				entry.UpdatedAt = now
				state[field] = entry
			}
			continue
		}
		old, oldOK := beforeExtractors[field]()
		if sameShownValue(field, old, oldOK, value) {
			// Unchanged: not an edit of this field. An explicit lock request
			// -- a lock-only override, or an override whose value as SENT is
			// the shown value -- locks it at the value the book shows, and
			// locked:false clears the lock flag. An override whose sent value
			// differed but resolved back to the shown one (a shared series in
			// other casing) asked to lock a value the book does not get, so it
			// is dropped, like a top-level key alone.
			explicit := overrideLockOnly[field] ||
				(overridden && sameShownValue(field, old, oldOK, overrideSent[field]))
			if overridden && (explicit || !lockReq) {
				svc.setLockAtShown(state, field, func() (any, bool) { return value, true }, lockReq, now, recordOverride)
			}
			continue
		}
		entry := state[field]
		oldValue := entry.OverrideValue
		if overridden && !lockReq {
			// A changed field sent with locked:false: recorded, not locked. No
			// override value is stored either, since a stored value is itself
			// treated as a user override by the lock guards.
			entry.OverrideValue = nil
			entry.OverrideLocked = false
		} else {
			entry.OverrideValue = value
			entry.OverrideLocked = true
		}
		entry.UpdatedAt = now
		state[field] = entry
		recordOverride(field, oldValue, value)
	}
	// An override for a key no extractor covers is not projected onto the
	// row (ApplyOverrideToPayload ignores it), so it is stored as sent.
	for field, lockReq := range overrideLock {
		if _, covered := fieldExtractors[field]; covered {
			continue
		}
		entry := state[field]
		oldValue := entry.OverrideValue
		entry.OverrideValue = overrideSent[field]
		entry.OverrideLocked = lockReq
		entry.UpdatedAt = now
		state[field] = entry
		recordOverride(field, oldValue, overrideSent[field])
	}

	// Lock a series clear the way a set is locked, so a rescan or a queued
	// metadata apply cannot put the series back. The extractor above skips
	// series_name when it resolves to nothing, so the clear is handled here.
	// Only when the book showed a series: the web editor sends series_name ""
	// on every save, and locking every series-less book it saves would block
	// a later fetch from ever adding one. No override history row here: the
	// column diff after the save records the one "series" row (old name ->
	// ""), and the series_sequence row with it.
	//
	// series_position gets no lock of its own: a locked series_name already
	// protects and blanks the position (lockedColumns, StripLockedFields),
	// and a position lock would outlive a later re-set of the series, so a
	// fetch could never fill the new series' number. A position override
	// left from an earlier edit is dropped (value and lock flag) instead, so its
	// stale number is not re-projected onto the book.
	//
	// With a series_name override (the editor's clear), its own lock flag is
	// used and its override row is the one history row for the clear.
	if clearSeries && hadSeries {
		entry := state[database.FieldKeySeriesName]
		oldValue := entry.OverrideValue
		entry.OverrideValue = ""
		entry.OverrideLocked = true
		if lockReq, overridden := overrideLock[database.FieldKeySeriesName]; overridden {
			entry.OverrideLocked = lockReq
			if !lockReq {
				// Not locked: no value is stored (a stored value would itself
				// count as a user override for the lock guards).
				entry.OverrideValue = nil
			}
			recordOverride(database.FieldKeySeriesName, oldValue, "")
		}
		entry.UpdatedAt = now
		state[database.FieldKeySeriesName] = entry
		if _, hasOverride := req.Updates.Overrides[database.FieldKeySeriesPosition]; !hasOverride {
			if entry, ok := state[database.FieldKeySeriesPosition]; ok && (entry.OverrideLocked || entry.OverrideValue != nil) {
				entry.OverrideValue = nil
				entry.OverrideLocked = false
				entry.UpdatedAt = now
				state[database.FieldKeySeriesPosition] = entry
			}
		}
	}

	for _, field := range req.Updates.UnlockOverrides {
		state[field] = unlockedField(state[field], now)
	}

	// Sync the denormalized Author/Series display objects to the resolved IDs
	// BEFORE persisting. Read paths prefer the embedded object when non-nil and
	// only fall back to a GetAuthorByID/GetSeriesByID lookup when it is nil
	// (see resolveAuthorAndSeriesNames in helpers.go and
	// EnrichAudiobooksWithNames in service_query.go). currentBook — and thus
	// payload.Book — carries the *old* Author/Series struct loaded by
	// GetBookByID above; changing AuthorID/SeriesID here (via the direct
	// author_id/series_id fields at the top, or the name-resolution branches)
	// without refreshing the embedded object would persist a stale name.
	// UpdateBook's preserve-on-nil guard cannot fix this (the stale object is
	// non-nil), so the write side must honor its documented contract of setting
	// BOTH the ID and a fresh object. This mirrors the response-enrichment block
	// below, but must run before UpdateBook so the stored blob is correct too.
	//
	// Only when this request names an author or a series, and the link or the
	// name actually moved. An edit that leaves them alone must not rewrite
	// their stored objects: a link and a stored name can already disagree (an
	// author_id on a junk author row, say), and a path-only save that settled
	// it for the link made the book show the junk name (issue #5708). A
	// title-only save also used to stamp the series object with the book's
	// author_id.
	authorSent := authorName != "" || (sent("author_id") && req.Updates.AuthorID != nil)
	seriesSent := seriesName != "" || (sent("series_id") && req.Updates.SeriesID != nil)
	if authorSent && !authorUnchanged && payload.AuthorID != nil && resolvedAuthorName != "" &&
		(!sameIntPtr(payload.AuthorID, before.AuthorID) || before.Author == nil || before.Author.Name != resolvedAuthorName) {
		payload.Book.Author = &database.Author{ID: *payload.AuthorID, Name: resolvedAuthorName}
	}
	if seriesSent && !seriesUnchanged && payload.SeriesID != nil && resolvedSeriesName != "" &&
		(!sameIntPtr(payload.SeriesID, before.SeriesID) || before.Series == nil || before.Series.Name != resolvedSeriesName) {
		if before.Series != nil && before.Series.ID == *payload.SeriesID {
			// Same row, new spelling: keep the row's own fields (its author).
			renamed := *before.Series
			renamed.Name = resolvedSeriesName
			payload.Book.Series = &renamed
		} else {
			payload.Book.Series = &database.Series{ID: *payload.SeriesID, Name: resolvedSeriesName, AuthorID: payload.AuthorID}
		}
	}

	// The narrator cast is resolved BEFORE the commit and decided inside it:
	// resolving creates narrator records, which takes the narrator name-index
	// and ID-counter locks and so cannot run under the book's stripe.
	var narratorPlan *editedNarrators
	if narratorSent && !blankNoop[database.FieldKeyNarrator] {
		// A cast that cannot be resolved fails the edit: the Narrator column
		// is written by the same save, and a join that disagrees with it is
		// what the one-commit write exists to prevent.
		var planErr error
		narratorPlan, planErr = svc.planEditedNarrators(id, before, payload.Book, pendingAuthors, narratorClear)
		if planErr != nil {
			return nil, planErr
		}
	}

	// Save to database: this edit's changed fields only, onto the fresh row,
	// together with the book_authors and book_narrators joins it changes --
	// ONE write under the book's write stripe and both credit stripes
	// (ModifyBookCredits), in one batch, so the row and the joins this edit
	// writes cannot disagree after a crash. A join that cannot be written
	// fails the edit; there is no second, post-commit write path. (Other
	// writers of the same book, such as the metadata apply, still write the
	// row and then the narrator junction as separate steps; see the decision
	// doc's follow-ups.) An edit that changes no credit list writes the row
	// alone through ModifyBook.
	// pre is the stored row this save merged onto, taken under the stripe, so
	// the history below credits this edit only with what it changed -- not
	// with a concurrent apply's fields.
	var pre *database.Book
	mergeEdit := func(fresh *database.Book) error {
		snap, sErr := database.SnapshotBook(fresh)
		if sErr != nil {
			return sErr
		}
		pre = snap
		_, mErr := database.MergeBookChanges(fresh, before, payload.Book)
		if mErr == nil {
			database.MarkTagChanges(pre, fresh, false)
		}
		return mErr
	}
	var updatedBook *database.Book
	var credits *database.EditCredits
	if pendingAuthors == nil && narratorPlan == nil {
		// No credit list is part of this edit (a title-only save, say): write
		// the row alone. ModifyBookCredits reads and decodes both lists to
		// hand them to the callback, so one unreadable book_authors or
		// book_narrators value would otherwise block every edit of the book.
		updatedBook, err = svc.store.ModifyBook(id, mergeEdit)
	} else {
		var listsBefore database.BookCreditsEdit
		var listsAfter database.BookCreditsEdit
		updatedBook, listsAfter, err = modifier.ModifyBookCredits(id, func(fresh *database.Book, credits *database.BookCreditsEdit) error {
			listsBefore = database.BookCreditsEdit{Authors: slices.Clone(credits.Authors), Narrators: slices.Clone(credits.Narrators)}
			if mErr := mergeEdit(fresh); mErr != nil {
				return mErr
			}
			// The book_authors join resolved above.
			if pendingAuthors != nil {
				credits.Authors = append([]database.BookAuthor(nil), pendingAuthors...)
				database.MarkTagChanges(pre, fresh, true)
			}
			if narratorPlan != nil {
				if rows, write := narratorPlan.rowsFor(pre, fresh, id); write {
					credits.Narrators = rows
					database.MarkTagChanges(pre, fresh, true)
				}
			}
			return nil
		})
		if err == nil {
			credits = &database.EditCredits{Before: listsBefore, After: listsAfter}
		}
	}
	if err != nil {
		return nil, err
	}
	if updatedBook == nil {
		return nil, fmt.Errorf("audiobook not found")
	}

	// The edit has committed, joins included. Everything below is written
	// only now, and a failure in it is logged, not returned: the edit itself
	// landed.

	// The planned case-only series rename, now that the book has committed
	// (a failed commit must not leave the series renamed with no history).
	// If it fails, the book's embedded Series name is put back to the row's
	// actual name, and the series_name lock and history this edit queued are
	// withdrawn, so neither claims a name the book does not show.
	seriesRenamed := false
	if seriesPlan.renameFrom != "" {
		if rerr := svc.store.RenameSeriesIf(*before.SeriesID, seriesPlan.renameFrom, seriesPlan.name); rerr == nil {
			seriesRenamed = true
		} else {
			singleLog.Warn("UpdateAudiobook %s: case-only rename of series %d to %q failed; the book keeps the series' name: %v",
				logger.SanitizeLogValue(id), *before.SeriesID, logger.SanitizeLogValue(seriesPlan.name), rerr)
			actual := seriesPlan.renameFrom
			if row, gErr := svc.store.GetSeriesByID(*before.SeriesID); gErr == nil && row != nil {
				actual = row.Name
			}
			seriesID := *before.SeriesID
			restore := func(fresh *database.Book) error {
				if fresh.Series != nil && fresh.Series.ID == seriesID {
					fresh.Series.Name = actual
				}
				return nil
			}
			// One retry: the book would otherwise keep a series name its row
			// does not have, until the next write of the book.
			fixed, mErr := svc.store.ModifyBook(id, restore)
			if mErr != nil {
				fixed, mErr = svc.store.ModifyBook(id, restore)
			}
			if mErr != nil {
				editHistoryLog.Error("UpdateAudiobook %s: series %d was not renamed, and the book's embedded series name "+
					"could not be put back to %q: %v", logger.SanitizeLogValue(id), seriesID, logger.SanitizeLogValue(actual), mErr)
			} else if fixed != nil {
				updatedBook = fixed
			}
			resolvedSeriesName = actual
			seriesUnchanged = actual == beforeSeries
			if seriesStateExisted {
				state[database.FieldKeySeriesName] = seriesStateBefore
			} else {
				delete(state, database.FieldKeySeriesName)
			}
			// The rollback withdraws only this edit's new value; a lock-flag
			// clear the same request asked for (locked:false, or
			// unlock_overrides) still applies.
			seriesLockReq, seriesOverridden := overrideLock[database.FieldKeySeriesName]
			unlockRequested := slices.Contains(req.Updates.UnlockOverrides, database.FieldKeySeriesName) ||
				(seriesOverridden && !seriesLockReq)
			if entry, exists := state[database.FieldKeySeriesName]; exists && entry.HasUserOverride() && unlockRequested {
				state[database.FieldKeySeriesName] = unlockedField(entry, now)
			}
			kept := pendingHistory[:0]
			for _, r := range pendingHistory {
				if r.field != database.FieldKeySeriesName {
					kept = append(kept, r)
				}
			}
			pendingHistory = kept
		}
	}

	// Save metadata state -- this edit's changes only, merged sub-field by
	// sub-field onto the rows as they stand under the book's field-state
	// stripe (saveEditedMetadataState) -- BEFORE any history row that
	// describes it: a history row is never written for a lock or override
	// that did not land. The book edit has committed, so a failure here is
	// logged, not returned (a 500 for a landed edit would make the user
	// retry an edit that then changes nothing). Its override rows are then
	// dropped, and the column diff below records those columns as "manual"
	// rows instead, so a queued metadata apply still sees the edit.
	stateBefore, stateErr := svc.saveEditedMetadataState(id, loadedState, state)
	if stateErr != nil {
		editHistoryLog.Error("UpdateAudiobook %s: the edit was saved but its field locks and overrides were not "+
			"(a later fetch may overwrite the edited fields): %v", logger.SanitizeLogValue(id), stateErr)
		warn("the edit was saved but its field locks and overrides were not (a later metadata fetch may overwrite " +
			"the edited fields): " + stateErr.Error())
		pendingHistory = nil
	}

	// Override history rows, before the column diff so they are never newer
	// than the "manual" rows that follow. The previous value is the override
	// the save replaced under the stripe, not the one the unlocked read saw;
	// a row whose previous value is now the new one records nothing.
	if len(pendingHistory) > 0 {
		mss := newMetadataStateSvc(svc.store)
		mss.by = by
		for _, r := range pendingHistory {
			// A changed column gets the "manual" row below instead: that row
			// holds the value the book had, which this one does not know (an
			// undo from it would blank the field), and it is what tells a clear
			// from a blank nobody typed (metafetch clearedByHand).
			if columnChanged(pre, updatedBook, r.field) ||
				(r.field == database.FieldKeyAuthorName && credits.AuthorsChanged()) {
				continue
			}
			old := stateBefore[r.field].OverrideValue
			if fmt.Sprintf("%v", old) == fmt.Sprintf("%v", r.new) {
				continue
			}
			if mss.recordChange(id, r.field, "override", "user_edit", old, r.new) == nil {
				noteOverride(r.field)
			}
		}
	}

	// A "manual" history row for EVERY field this edit changed, clears
	// included (database.RecordBookEditHistory). A queued metadata apply reads
	// this history to refuse overwriting a user's later edit; a changed field
	// with no row would be overwritten silently.
	//
	// Stamped AFTER the write commits (not with `now`, taken before it): a
	// queued apply's mark read between the two would otherwise sort after
	// these rows and miss this edit.
	//
	// The edit HAS committed, so a history failure does not abort the rest:
	// the metadata state, cache invalidation and the handler's file write-back
	// still run, and the request succeeds (a 500 for a landed edit would make
	// the user retry an edit that then changes, and records, nothing). The
	// failure is logged at Error, as batch.UpdateAudiobooks reports it.
	if pre != nil {
		if _, herr := database.RecordBookEditHistory(svc.store, pre, updatedBook,
			database.ChangeTypeManual, "manual", time.Now(), overrideRecorded, &database.EditOrigin{By: by, Credits: credits}); herr != nil {
			editHistoryLog.Error("UpdateAudiobook %s: the edit was saved but its change history was not fully recorded "+
				"(a queued metadata apply may not see it): %v", logger.SanitizeLogValue(id), herr)
			warn("the edit was saved but its change history was not fully recorded (a queued metadata apply may not " +
				"see it): " + herr.Error())
		}
	}

	// The case-only series rename, which the column diff above cannot see
	// (series_id did not change). One row per rename: skipped when the
	// series_name override/lock row above already recorded it.
	if seriesRenamed && !overrideRecorded[database.HistoryFieldSeries] {
		mss := newMetadataStateSvc(svc.store)
		mss.by = by
		if rerr := mss.recordChange(id, database.HistoryFieldSeries,
			database.ChangeTypeManual, "manual", seriesPlan.renameFrom, seriesPlan.name); rerr != nil {
			warn("the edit was saved but its series rename was not recorded in the change history (a queued " +
				"metadata apply may not see it): " + rerr.Error())
		}
	}

	svc.InvalidateListCache()

	// Enrich response with resolved names (not for an unchanged name: the
	// stored objects stand, and the shown name may be a join "A & B" that is
	// no author's name). An edit that sent no author or series only fills in a
	// missing object: the response must show the name the book still has.
	if (authorSent || updatedBook.Author == nil) && !authorUnchanged && resolvedAuthorName != "" && updatedBook.AuthorID != nil {
		updatedBook.Author = &database.Author{ID: *updatedBook.AuthorID, Name: resolvedAuthorName}
	}
	if (seriesSent || updatedBook.Series == nil) && !seriesUnchanged && resolvedSeriesName != "" && updatedBook.SeriesID != nil {
		updatedBook.Series = &database.Series{ID: *updatedBook.SeriesID, Name: resolvedSeriesName, AuthorID: payload.AuthorID}
	}

	return updatedBook, nil
}

// columnChanged reports whether the edit from before to after changed the
// column behind a lock-vocabulary field, i.e. whether the column diff records
// the change with the value the book had.
func columnChanged(before, after *database.Book, field string) bool {
	if before == nil || after == nil {
		return false
	}
	if j, ok := database.HistoryFieldToJSON[field]; ok {
		field = j
	}
	if field == database.FieldKeySeriesName {
		field = "series_id"
	}
	old, err := database.RenderBookField(before, field)
	if err != nil {
		return false
	}
	now, err := database.RenderBookField(after, field)
	return err == nil && now != old
}

// editedNarrators is a narrator edit's cast, resolved before the commit.
//
//   - cleared: the edit empties the junction (the store's own sync runs only
//     for a non-empty credit, and ABS prefers the junction).
//   - otherwise rows is the cast util.CleanNarratorCredit reads from credit,
//     the same cast the store's sync writes ("Narrated by" stripped, the
//     book's own authors dropped when a real narrator remains). A credit
//     naming only the book's authors is a self-read: those names go in as
//     narrators. A credit that is not a list of people leaves rows empty, so
//     the old cast does not outlive the edit.
type editedNarrators struct {
	cleared bool
	credit  string
	rows    []database.BookNarrator
}

func narratorCredit(b *database.Book) string {
	if b == nil || b.Narrator == nil {
		return ""
	}
	return *b.Narrator
}

// rowsFor decides, under the book's stripes, whether the junction is written:
// pre is the row the edit merged onto, written the row it will write. A clear
// empties the junction. An unchanged credit leaves it alone: re-sending the
// same narrator (the editor does it on every save) used to rewrite the
// junction from a raw split, undoing the store's cleaned cast and creating
// junk narrators such as "Narrated by X". A credit that is not the one the
// cast was resolved for (a concurrent writer's) is not this edit's to sync.
func (n *editedNarrators) rowsFor(pre, written *database.Book, bookID string) ([]database.BookNarrator, bool) {
	if n.cleared {
		return nil, true
	}
	credit := narratorCredit(written)
	if credit == narratorCredit(pre) || credit != n.credit {
		return nil, false
	}
	rows := make([]database.BookNarrator, len(n.rows))
	for i, r := range n.rows {
		r.BookID = bookID
		rows[i] = r
	}
	return rows, true
}

// editAuthorView is the book_authors join as the edit will leave it: the
// pending rows when the edit replaces the join, the stored ones otherwise.
type editAuthorView struct {
	audiobookStore
	bookID string
	rows   []database.BookAuthor
}

func (v editAuthorView) GetBookAuthors(bookID string) ([]database.BookAuthor, error) {
	if v.rows != nil && bookID == v.bookID {
		return v.rows, nil
	}
	return v.audiobookStore.GetBookAuthors(bookID)
}

// planEditedNarrators resolves the cast of a narrator edit (see
// editedNarrators). before is the row the edit read, written the row it will
// write, pendingAuthors the join rows it replaces (nil: the join is kept).
// Narrator records are created here, outside any stripe, and only for names
// that go into the junction; one created for an edit that then fails to
// commit stays behind (an unreferenced narrator, as maintenance
// purge-empty-narrators removes).
//
// Any failure to resolve the cast is an error and the edit is refused: the
// edit writes the Narrator column and the junction in one commit, so a cast
// that is resolved only in part (the authors unreadable, a name whose record
// could not be created) would save a column the junction does not match.
// A nil plan with a nil error means the credit is unchanged and the junction
// is left alone.
func (svc *AudiobookService) planEditedNarrators(id string, before, written *database.Book, pendingAuthors []database.BookAuthor, cleared bool) (*editedNarrators, error) {
	if cleared {
		return &editedNarrators{cleared: true}, nil
	}
	credit := narratorCredit(written)
	if credit == narratorCredit(before) {
		return nil, nil
	}
	plan := &editedNarrators{credit: credit}
	view := editAuthorView{audiobookStore: svc.store, bookID: id, rows: pendingAuthors}
	authors, aErr := database.LiveBookAuthorNames(view, &database.Book{ID: id, AuthorID: written.AuthorID})
	if aErr != nil {
		singleLog.Warn("UpdateAudiobook %s: narrator edit refused, book authors unreadable: %v",
			logger.SanitizeLogValue(id), aErr)
		return nil, fmt.Errorf("the narrator edit was not saved: the book's authors could not be read: %w", aErr)
	}
	var names []string
	people, verdict := util.CleanNarratorCredit(credit, authors)
	switch verdict {
	case util.NarratorCreditPeople:
		names = people
	case util.NarratorCreditAllAuthors:
		// A self-read. The same cleaning with no authors to drop keeps
		// the author names and still strips "Narrated by" and the like,
		// so no junk narrator is created from the raw credit.
		names, _ = util.CleanNarratorCredit(credit, nil)
	}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		narrator, err := svc.store.GetNarratorByName(name)
		if err != nil || narrator == nil {
			narrator, err = svc.store.CreateNarrator(name)
			if err != nil || narrator == nil {
				if err == nil {
					err = errors.New("the narrator was not created")
				}
				singleLog.Warn("UpdateAudiobook %s: narrator edit refused, narrator %q not created: %v",
					logger.SanitizeLogValue(id), logger.SanitizeLogValue(name), err)
				return nil, fmt.Errorf("the narrator edit was not saved: narrator %q could not be created: %w", name, err)
			}
		}
		role := "narrator"
		if len(plan.rows) > 0 {
			role = "co-narrator"
		}
		plan.rows = append(plan.rows, database.BookNarrator{BookID: id, NarratorID: narrator.ID, Role: role, Position: len(plan.rows)})
	}
	return plan, nil
}

// seriesEditPlan is UpdateAudiobook's decision for a sent series name,
// taken before anything is written.
type seriesEditPlan struct {
	// sameRow: the sent name is the book's current series row; the link is
	// kept and no row is looked up or created.
	sameRow bool
	// name: the series name the book will show.
	name string
	// renameFrom: when set, the row (named renameFrom) is to be renamed to
	// name after the book commits.
	renameFrom string
}

// planSeriesEdit decides what a sent series name does to a book linked to a
// series.
//
// The sent name is the book's CURRENT series when it matches the series
// row's name, or the name the book shows, the way the name lookup compares
// (util.NormalizeAuthor: case and whitespace insensitive). Then the link is
// kept and no row is ever created: looking the name up again could resolve
// -- or create -- a different row, because the lookup is scoped by the
// book's author (a case-only edit of a series stored without an author used
// to mint a second "The Saga" under the book's author and move the book onto
// it).
//
//   - Re-sent exactly as shown: unchanged.
//   - Spelled differently (case or spacing) and this book is the row's only
//     member, counted in ANY state, trashed and non-primary versions
//     included (database.SeriesRefCounts): a rename of the row to the sent
//     spelling is planned. It runs after the commit, through the store's
//     guarded rename (RenameSeriesIf: only if still named as read, and only
//     if no other series of that author answers to the name).
//   - Shared with other books, or the count cannot be read (fail closed): the
//     row keeps its name; one book's edit does not rename it for everyone.
//
// Not the current row: when the book has no series link, the sent name is a
// different series, the client also sent series_id, or the linked series row
// no longer exists (a dangling SeriesID goes through the normal lookup, which
// relinks the book). A read error of the row keeps the shown name when the
// sent name matches it.
//
// The count and the rename are not atomic: another book can join the series
// between them, and the row is then renamed for it too. The window is the
// length of one edit request, and RenameSeriesIf still refuses a rename onto
// a name another row answers to.
func (svc *AudiobookService) planSeriesEdit(bookID string, before *database.Book, shown, sentName string, seriesIDSent bool) seriesEditPlan {
	if sentName == "" || before.SeriesID == nil || seriesIDSent {
		return seriesEditPlan{}
	}
	norm := util.NormalizeAuthor(sentName)
	row, err := svc.store.GetSeriesByID(*before.SeriesID)
	if err != nil {
		if shown != "" && norm == util.NormalizeAuthor(shown) {
			singleLog.Warn("UpdateAudiobook %s: series %d unreadable; the book keeps its series name: %v",
				logger.SanitizeLogValue(bookID), *before.SeriesID, err)
			return seriesEditPlan{sameRow: true, name: shown}
		}
		return seriesEditPlan{}
	}
	if row == nil {
		return seriesEditPlan{}
	}
	if norm != util.NormalizeAuthor(row.Name) && (shown == "" || norm != util.NormalizeAuthor(shown)) {
		return seriesEditPlan{}
	}
	switch {
	case sentName == shown:
		return seriesEditPlan{sameRow: true, name: shown}
	case sentName == row.Name:
		return seriesEditPlan{sameRow: true, name: row.Name}
	case norm != util.NormalizeAuthor(row.Name):
		// Matches only a stale shown name (the row was renamed since the book
		// was written): keep the link and show the row's name. The response
		// has no field to tell the user, so it is logged (todo.d
		// EDIT-STALE-SERIES-NOTE).
		singleLog.Info("UpdateAudiobook %s: sent series %q matched the book's stale series name %q; series %d is named %q, which the book now shows",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(sentName), logger.SanitizeLogValue(shown), row.ID, logger.SanitizeLogValue(row.Name))
		return seriesEditPlan{sameRow: true, name: row.Name}
	}
	counts, err := database.SeriesRefCounts(svc.store)
	if err != nil {
		singleLog.Warn("UpdateAudiobook %s: series %d member count unavailable; its name is left as is: %v",
			logger.SanitizeLogValue(bookID), row.ID, err)
		return seriesEditPlan{sameRow: true, name: row.Name}
	}
	if counts[row.ID] != 1 {
		return seriesEditPlan{sameRow: true, name: row.Name}
	}
	return seriesEditPlan{sameRow: true, name: sentName, renameFrom: row.Name}
}

// overrideString is a string override's value, or nil when the override is
// absent, clears, carries no value, or is not a string.
func overrideString(o OverridePayload) *string {
	if o.Clear || len(o.Value) == 0 {
		return nil
	}
	if v, ok := decodeRawValue(o.Value).(string); ok {
		return &v
	}
	return nil
}

// junctionNarratorText is the narrator a GET shows for a book whose
// Narrator column is empty: its book_narrators names joined with " & "
// (enrichBookForResponse). "" when the junction is empty or unreadable.
func (svc *AudiobookService) junctionNarratorText(id string) string {
	rows, err := svc.store.GetBookNarrators(id)
	if err != nil {
		return ""
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		// A row whose narrator is gone is skipped, as the GET skips it.
		if n, nErr := svc.store.GetNarratorByID(r.NarratorID); nErr == nil && n != nil {
			names = append(names, n.Name)
		}
	}
	return database.ShownCreditName("", names)
}

// shownAuthorName is the author a GET shows for book (database.
// ShownCreditName over the resolved primary author and the book_authors
// names, the way enrichBookForResponse builds it), and whether the book has
// an author link at all (an AuthorID, dangling or not, or join rows).
func (svc *AudiobookService) shownAuthorName(book *database.Book) (string, bool) {
	primary, _ := resolveAuthorAndSeriesNames(svc.store, book)
	linked := book.AuthorID != nil
	rows, err := svc.store.GetBookAuthors(book.ID)
	if err != nil {
		return primary, linked
	}
	linked = linked || len(rows) > 0
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		// A row whose author is gone is skipped, as the GET skips it.
		if a, aErr := svc.store.GetAuthorByID(r.AuthorID); aErr == nil && a != nil {
			names = append(names, a.Name)
		}
	}
	return database.ShownCreditName(primary, names), linked
}

// unlockedField is a field's state once a person unlocks it: no lock and no override
// value. The value has to go with the flag, because every lock guard reads a stored
// override value as the person's own (HasUserOverride); kept, it left an "unlocked"
// field closed to fetches for good. The book keeps showing what it showed: an override
// is always applied to the book row when it is set.
func unlockedField(entry metadataFieldState, now time.Time) metadataFieldState {
	entry.OverrideValue = nil
	entry.OverrideLocked = false
	entry.LockSource = ""
	entry.UpdatedAt = now
	return entry
}

// setLockAtShown applies an explicit lock request to a field whose value the
// edit did not change: locked:true stores the value the book shows (shown)
// with the lock, locked:false hands the field back (unlockedField).
func (svc *AudiobookService) setLockAtShown(state map[string]metadataFieldState, field string, shown func() (any, bool),
	lockReq bool, now time.Time, record func(field string, old, new any)) {
	entry, existed := state[field]
	if !lockReq {
		if existed && entry.HasUserOverride() {
			state[field] = unlockedField(entry, now)
		}
		return
	}
	value, ok := shown()
	var v any
	if ok {
		v = value
	}
	old := entry.OverrideValue
	entry.OverrideValue = v
	entry.OverrideLocked = true
	entry.UpdatedAt = now
	state[field] = entry
	record(field, old, v)
}

// sameShownValue reports whether an edit left a field as GET showed it.
// Values compare as text (shownValue); a series position compares as a
// number when both sides parse ("2.0" and 2 are the same position).
func sameShownValue(field string, old any, oldOK bool, value any) bool {
	a, b := shownValue(old, oldOK), shownValue(value, true)
	if a == b {
		return true
	}
	if field == database.FieldKeySeriesPosition {
		fa, errA := strconv.ParseFloat(strings.TrimSpace(a), 64)
		fb, errB := strconv.ParseFloat(strings.TrimSpace(b), 64)
		return errA == nil && errB == nil && fa == fb
	}
	return false
}

// shownValue is how a field's value compares for "did the edit change it":
// its text, with no value and an empty one alike.
func shownValue(v any, ok bool) string {
	if !ok || v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

// effectiveString is an edit's value for a field the request can carry both
// at top level and as an override: the override's when there is one (it is
// applied after the top-level keys, as for every field), else the top-level
// value. nil when neither is present.
func effectiveString(override, topLevel *string) *string {
	if override != nil {
		return override
	}
	return topLevel
}

// applySeriesPosition sets a book's series position from a value as a client
// sent it: a JSON number (2 or 2.5), a numeric string ("2.5"), or null / ""
// to clear it. SeriesPositionRaw keeps the value as sent, decimal included;
// SeriesSequence gets its whole part. Anything else (a non-numeric string) is
// ignored. It reports whether the value was applied.
func applySeriesPosition(b *database.Book, value any) bool {
	var f float64
	var raw string
	switch v := value.(type) {
	case nil:
		b.SeriesSequence, b.SeriesPositionRaw = nil, nil
		return true
	case float64:
		f, raw = v, strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		f, raw = float64(v), strconv.Itoa(v)
	case string:
		raw = strings.TrimSpace(v)
		if raw == "" {
			b.SeriesSequence, b.SeriesPositionRaw = nil, nil
			return true
		}
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return false
		}
		f = parsed
	default:
		return false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return false
	}
	seq := int(math.Floor(f))
	b.SeriesSequence, b.SeriesPositionRaw = &seq, &raw
	return true
}

// DeleteAudiobook deletes an audiobook (soft or hard delete)
func (svc *AudiobookService) DeleteAudiobook(ctx context.Context, id string, opts *DeleteAudiobookOptions) (map[string]any, error) {
	if svc.store == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	if opts == nil {
		opts = &DeleteAudiobookOptions{}
	}

	// Get the book first to access its hash.
	// PebbleStore returns nil, nil for a not-found book; check both.
	book, err := svc.store.GetBookByID(id)
	if err != nil || book == nil {
		return nil, fmt.Errorf("audiobook not found")
	}

	// If soft delete requested, mark for deletion instead of hard delete
	if opts.SoftDelete {
		if book.IsSoftDeleted() ||
			(book.LibraryState != nil && strings.EqualFold(*book.LibraryState, "deleted")) {
			return nil, fmt.Errorf("audiobook already soft deleted")
		}

		// Set the three deletion columns on the row as it stands under the
		// book's write stripe, re-checking "already deleted" there, so a
		// concurrent writer's change is not reverted by a whole-struct replace
		// of the read above.
		now := time.Now()
		updated, err := svc.store.ModifyBook(id, func(row *database.Book) error {
			if row.IsSoftDeleted() ||
				(row.LibraryState != nil && strings.EqualFold(*row.LibraryState, "deleted")) {
				return errAlreadySoftDeleted
			}
			row.MarkedForDeletion = new(true)
			row.MarkedForDeletionAt = &now
			// The label overwrites the state; remember it for a restore.
			database.RememberLibraryStateBeforeTrash(row)
			row.LibraryState = new("deleted")
			return nil
		})
		if err != nil {
			return nil, err
		}
		if updated == nil {
			return nil, fmt.Errorf("audiobook not found")
		}
		book = updated
		// A soft-deleted primary hands its group's flag on.
		svc.handOffPrimary(updated)

		// Optionally block the hash (not while a live book holds the file).
		blocked := false
		var warnings []string
		if opts.BlockHash && book.FileHash != nil && *book.FileHash != "" {
			var warn string
			blocked, warn = svc.blockHashUnlessShared(book, "User deleted - soft delete")
			if warn != "" {
				warnings = append(warnings, warn)
			}
		}

		svc.InvalidateListCache()
		res := map[string]any{
			"message":     "audiobook soft deleted",
			"blocked":     blocked,
			"soft_delete": true,
		}
		if len(warnings) > 0 {
			res["warnings"] = warnings
		}
		return res, nil
	}

	// Hard delete path.
	//
	// Every hard delete runs under the merge lock (the purge's per-book hold,
	// the listening-state carry), which a running combine holds for its whole
	// run: take it with a bound and answer merge.ErrMergeBusy promptly instead
	// of hanging the request. The lock is KEPT and the delete runs under that
	// one hold (purgeNowLocked, merge.HardDeleteKeepingUserStateLocked), so a
	// combine that starts after the wait cannot make the request hang either.
	//
	// A book in the trash is purged with files per the setting, and the library
	// root is checked BEFORE the lock (a check samples files and stats them, and
	// the lock is global); the purge under the lock reuses that answer.
	//
	// A book that is not in the trash is refused BEFORE the lock if it still
	// owns book_file rows (retired ones included: the question DeleteBook asks,
	// and it fails closed) or is a retire shell, so a refused book never waits
	// for the lock. The same two checks run again under the lock, right before
	// the carry moves any listening state, inside merge.HardDeleteLiveBookLocked:
	// a file a merge moved onto the book after this read is caught there, not
	// after the state has already moved to another copy.
	var mode purgeFileMode
	if database.IsInTrash(book) {
		var rootErr error
		if mode, rootErr = svc.preLockRoot(); rootErr != nil {
			return nil, fmt.Errorf("purge %s refused, nothing deleted: %w", id, rootErr)
		}
	} else {
		if err := database.CheckBookOwnsNoFiles(svc.store, id, "hard delete"); err != nil {
			return nil, err
		}
		if err := database.RefuseRetiredShell(svc.store, id, "hard delete"); err != nil {
			return nil, err
		}
	}
	unlock, err := merge.TryLockMergeRMWWithin(merge.InteractiveMergeLockWait)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// The book read at the top came from before the lock: a restore or a
	// merge revert (both take it) may have moved it in or out of the trash
	// since, and which delete runs below depends on that. Branch on the row as
	// it is now.
	book, err = svc.store.GetBookByID(id)
	if err != nil {
		return nil, fmt.Errorf("read audiobook %s: %w", id, err)
	}
	if book == nil {
		return nil, fmt.Errorf("audiobook not found")
	}

	// A book in the trash goes through the nightly purge's own path
	// (purgeNowLocked): the trash page's "Purge now" must behave like the nightly
	// purge (owner decision 2026-10-05).
	if database.IsInTrash(book) {
		// Decide the hash block BEFORE the purge, on the indexes as the user
		// saw them: DeleteBook removes this book's own hash index rows (never
		// another book's: each is deleted only while it still names this
		// book), so deciding afterwards would read a state the delete changed.
		var blockHashOK bool
		var blockWarn string
		if opts.BlockHash && book.FileHash != nil && *book.FileHash != "" {
			blockHashOK, blockWarn = svc.planHashBlock(book)
		}
		res, err := svc.purgeNowLocked(book, mode)
		if err != nil {
			return nil, err
		}
		// block_hash is honoured as before, once the book is really gone.
		if opts.BlockHash && book.FileHash != nil && *book.FileHash != "" {
			blocked, warn := false, blockWarn
			if blockHashOK {
				blocked, warn = svc.blockHash(book, "User deleted - prevent reimport")
			}
			if blocked {
				res["blocked"] = true
			}
			if warn != "" {
				singleLog.Warn("purge %s: %s", logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(warn))
				res["warnings"] = append(stringsOf(res["warnings"]), warn)
			}
		}
		return res, nil
	}

	// The live book is then deleted only after its users' listening state is
	// carried to another version Audiobookshelf lists, or refused; and a
	// deleted primary hands its group's flag on. The batch hard delete runs the
	// same function (merge.HardDeleteLiveBookLocked), so the two cannot drift.
	// The hash block runs inside the delete, so a refusal leaves none behind.
	blocked := false
	var blockWarning string
	del := func() error {
		// Optionally block the hash right before deleting (not while a live
		// book holds the file). A hash that cannot be blocked never stops the
		// delete.
		if opts.BlockHash && book.FileHash != nil && *book.FileHash != "" {
			blocked, blockWarning = svc.blockHashUnlessShared(book, "User deleted - prevent reimport")
		}
		return svc.store.DeleteBook(id)
	}
	carriedTo, err := merge.HardDeleteLiveBookLocked(svc.store, book, libroot.Dir(), del)
	if err != nil {
		if err.Error() == "book not found" {
			return nil, fmt.Errorf("audiobook not found")
		}
		if errors.Is(err, merge.ErrBookHasListeningState) {
			return nil, fmt.Errorf("hard delete %s: %w. Soft-delete it first (its version group's primary flag then passes on), then purge it from the trash: the purge moves the progress to the copy Audiobookshelf lists, or offers Discard progress and purge", id, ErrBookHasProgress)
		}
		if errors.Is(err, merge.ErrStateMovedBookKept) {
			// The state WAS moved (to carriedTo) and the delete then failed,
			// for instance on a file row a non-merge writer added after the
			// precheck: the book is kept without it. Its text already says so;
			// the handler tells it from "nothing was deleted".
			return nil, err
		}
		if errors.Is(err, database.ErrBookOwnsFiles) || errors.Is(err, database.ErrBookIsRetiredShell) {
			// Refused with nothing moved, no hash blocked: the check's own
			// words, as the handler maps them (OWNS_FILES, RETIRED_SHELL).
			return nil, err
		}
		if errors.Is(err, merge.ErrStoreCannotCarryState) {
			// Already worded "hard delete <id>: ...".
			return nil, err
		}
		return nil, fmt.Errorf("hard delete %s: %w", id, err)
	}

	svc.InvalidateListCache()
	res := map[string]any{
		"message": "audiobook deleted",
		"blocked": blocked,
	}
	if carriedTo != "" {
		res["progress_moved_to"] = carriedTo
	}
	if blockWarning != "" {
		res["warnings"] = []string{blockWarning}
	}
	return res, nil
}

// stringsOf reads a result's "warnings" value back as a slice.
func stringsOf(v any) []string {
	s, _ := v.([]string)
	return s
}

// userEditFieldExtractors is the WRITER side of the field-lock vocabulary. Each
// key here becomes a MetadataFieldState row with OverrideLocked=true when the
// user edits that field directly (UpdateAudiobook), and that row is what every
// guard -- the scanner's rescan overlay, every metafetch apply path, the bulk
// fetch handler -- consults through database.LockedUserFields. The keys are the
// database.FieldKey* constants so the writer and the readers cannot drift: for
// two weeks in 2026-08 the scanner guarded "author"/"series"/"series_sequence"
// while this map wrote author_name/series_name/series_position, and every
// curated author, series and position was clobbered on rescan.
//
// TestUserEditFieldExtractorsAreInTheLockVocabulary pins that every key here is
// in database.UserLockableFields.
func userEditFieldExtractors(payload *AudiobookUpdate, resolvedAuthorName, resolvedSeriesName string) map[string]func() (any, bool) {
	return map[string]func() (any, bool){
		database.FieldKeyTitle: func() (any, bool) {
			return payload.Title, true
		},
		database.FieldKeyAuthorName: func() (any, bool) {
			if resolvedAuthorName == "" {
				return nil, false
			}
			return resolvedAuthorName, true
		},
		database.FieldKeySeriesName: func() (any, bool) {
			if resolvedSeriesName == "" {
				return nil, false
			}
			return resolvedSeriesName, true
		},
		database.FieldKeyNarrator: func() (any, bool) {
			if payload.Narrator == nil {
				return nil, false
			}
			return *payload.Narrator, true
		},
		database.FieldKeyPublisher: func() (any, bool) {
			if payload.Publisher == nil {
				return nil, false
			}
			return *payload.Publisher, true
		},
		database.FieldKeyLanguage: func() (any, bool) {
			if payload.Language == nil {
				return nil, false
			}
			return *payload.Language, true
		},
		database.FieldKeyAudiobookReleaseYear: func() (any, bool) {
			if payload.AudiobookReleaseYear == nil {
				return nil, false
			}
			return *payload.AudiobookReleaseYear, true
		},
		database.FieldKeyISBN10: func() (any, bool) {
			if payload.ISBN10 == nil {
				return nil, false
			}
			return *payload.ISBN10, true
		},
		database.FieldKeyISBN13: func() (any, bool) {
			if payload.ISBN13 == nil {
				return nil, false
			}
			return *payload.ISBN13, true
		},
		database.FieldKeyASIN: func() (any, bool) {
			if payload.ASIN == nil {
				return nil, false
			}
			return *payload.ASIN, true
		},
		database.FieldKeyGenre: func() (any, bool) {
			if payload.Genre == nil {
				return nil, false
			}
			return *payload.Genre, true
		},
		database.FieldKeyDescription: func() (any, bool) {
			if payload.Description == nil {
				return nil, false
			}
			return *payload.Description, true
		},
		database.FieldKeySeriesPosition: func() (any, bool) {
			// The raw position when it carries a decimal the int drops, so
			// the lock holds the value as entered ("2.5", not 2).
			if payload.SeriesPositionRaw != nil {
				if raw := strings.TrimSpace(*payload.SeriesPositionRaw); raw != "" {
					if _, err := strconv.Atoi(raw); err != nil {
						return raw, true
					}
				}
			}
			if payload.SeriesSequence == nil {
				return nil, false
			}
			return *payload.SeriesSequence, true
		},
	}
}

// ApplyOverrideToPayload applies an override value to the update payload. The
// field names are the lock vocabulary (database.FieldKey*); a key this switch
// does not handle is stored as state but not projected onto the row.
func ApplyOverrideToPayload(payload *AudiobookUpdate, field string, value any) {
	switch field {
	case database.FieldKeyTitle:
		if v, ok := value.(string); ok {
			payload.Title = v
		}
	case database.FieldKeyAuthorName:
		if v, ok := value.(string); ok {
			payload.AuthorName = &v
		}
	case database.FieldKeySeriesName:
		if v, ok := value.(string); ok {
			payload.SeriesName = &v
		}
	case database.FieldKeyNarrator:
		if v, ok := value.(string); ok {
			payload.Narrator = new(v)
		}
	case database.FieldKeyPublisher:
		if v, ok := value.(string); ok {
			payload.Publisher = new(v)
		}
	case database.FieldKeyLanguage:
		if v, ok := value.(string); ok {
			// The stored spelling (langnorm.Name), so the lock and history
			// finalized from this payload match what GET shows.
			payload.Language = new(langnorm.Name(v))
		}
	case database.FieldKeyAudiobookReleaseYear:
		switch v := value.(type) {
		case float64:
			year := int(v)
			payload.AudiobookReleaseYear = &year
		case int:
			year := v
			payload.AudiobookReleaseYear = &year
		case nil:
			payload.AudiobookReleaseYear = nil // an emptied Year box
		}
	case database.FieldKeyISBN10:
		if v, ok := value.(string); ok {
			payload.ISBN10 = new(v)
		}
	case database.FieldKeyISBN13:
		if v, ok := value.(string); ok {
			payload.ISBN13 = new(v)
		}
	case database.FieldKeyASIN:
		if v, ok := value.(string); ok {
			payload.ASIN = new(v)
		}
	case database.FieldKeyGenre:
		if v, ok := value.(string); ok {
			payload.Genre = new(v)
		}
	case database.FieldKeyDescription:
		if v, ok := value.(string); ok {
			payload.Description = new(v)
		}
	case database.FieldKeySeriesPosition:
		// JSON numbers decode as float64; the UI also sends the position as
		// a string ("3", "2.5"). Both the raw position (decimal kept) and the
		// int are set; null or "" clears both (applySeriesPosition).
		applySeriesPosition(payload.Book, value)
	}
}

// editHistoryLog reports a user edit whose change history was not recorded.
var editHistoryLog = logger.New("audiobooks.edit-history")
