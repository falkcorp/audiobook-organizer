// file: internal/metafetch/service_apply.go
// guid: 6ca469ca-7d2e-4738-b6f1-ae09449ed9e4

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// renderableCoverURL decides what cover_url to persist during an apply.
//
// applied is what ApplyMetadataToBook just wrote; when the candidate carried a
// cover that is the candidate's REMOTE url. The UI serves covers through
// /api/v1/covers/proxy, which rejects hosts outside its allow-list, so a remote
// url renders as NOTHING. Return the previous (local, working) cover instead and
// let the background download repoint it once the image is on disk.
//
// If the applied value is anything other than that remote url — a local path, or
// unchanged because the candidate had no cover — keep it.
func renderableCoverURL(previous, applied *string, candidateRemote string) *string {
	if candidateRemote == "" || applied == nil {
		return applied
	}
	if *applied == candidateRemote {
		return previous
	}
	return applied
}

// ApplyMetadataToBook applies fetched metadata to an in-memory book, honoring
// the user's field locks. It returns the lock keys that were skipped because
// the user has spoken for them (database.UserLockableFields), or an error if the
// locks could not be read -- in which case NOTHING is applied. Callers that
// persist the book afterwards must check the error; a lock-read failure is not
// "nothing locked".
//
// History recording is the caller's job (see guardedApply for the path that
// records it); every other apply behavior lives in applyMetadataUnguarded.
func (mfs *Service) ApplyMetadataToBook(book *database.Book, meta metadata.BookMetadata) ([]string, error) {
	_, skipped, _, err := mfs.guardedApply(book, meta, "")
	return skipped, err
}

// applyMetadataUnguarded is the field-by-field apply body. It trusts that meta
// has ALREADY had locked fields stripped (StripLockedFields) -- never call it
// from outside guardedApply.
//
// The candidate's author is ADDED to the book_authors join, never replacing it
// (see applyAuthorCredit). It returns an error only when the author join could
// not be read or written; the book struct may then be partly mutated and the
// caller must not persist it.
// The returned credits are the author join applyAuthorCredit read and wrote
// under the store's lock, nil when no author was applied.
//
// A non-nil pick lets the author step replace credits (applyAuthorCredit).
func (mfs *Service) applyMetadataUnguarded(book *database.Book, meta metadata.BookMetadata, pick *ownerPick) (*AuthorCredits, error) {
	var credits *AuthorCredits
	originalTitle := book.Title
	// junk is what an owner pick judges existing credits against, taken
	// before the body changes the title or series.
	var junk *authorReplace
	if pick != nil {
		junk = &authorReplace{JunkContext: junkContext(book, meta, mfs.seriesName(book.SeriesID)), drop: pick.dropAuthors}
	}
	if meta.Title != "" && meta.Title != "Untitled" && IsBetterValue(book.Title, meta.Title) {
		// Don't replace a real title with something shorter/worse
		if book.Title != "" && !IsGarbageValue(book.Title) && len(meta.Title) < 3 {
			// Skip very short replacement titles
		} else {
			book.Title = meta.Title
		}
	}
	// Final safety: never leave title empty if it was set before
	if book.Title == "" && originalTitle != "" {
		book.Title = originalTitle
		slog.Warn("applyMetadataToBook prevented title from being cleared for book", "id", book.ID)
	}
	if meta.Publisher != "" && IsBetterStringPtr(book.Publisher, meta.Publisher) {
		book.Publisher = new(meta.Publisher)
	}
	if meta.Language != "" && IsBetterStringPtr(book.Language, meta.Language) {
		book.Language = new(meta.Language)
	}
	// Route the year by its source KIND. meta.PublishYear is OVERLOADED:
	// Audible/Audnexus report the audiobook RELEASE year, while Open Library /
	// Google Books / Hardcover / Wikipedia report the original PRINT/work year
	// (often decades earlier). This used to write PublishYear into
	// AudiobookReleaseYear unconditionally, so a print-year candidate clobbered a
	// correct Audible release year — which then propagated to the file `year` tag
	// via service_writeback.go. Now: release → AudiobookReleaseYear (unchanged
	// behavior), print → PrintYear (only when empty). The `!= 0` gate means a
	// present year is never overwritten with 0, and the two fields never
	// cross-contaminate.
	if meta.PublishYear != 0 {
		if meta.PublishYearIsAudiobookRelease {
			book.AudiobookReleaseYear = new(meta.PublishYear)
		} else if book.PrintYear == nil || *book.PrintYear == 0 {
			book.PrintYear = new(meta.PublishYear)
		}
	}
	if meta.CoverURL != "" {
		book.CoverURL = new(meta.CoverURL)
	}
	if meta.Narrator != "" && !IsGarbageValue(meta.Narrator) && IsBetterStringPtr(book.Narrator, meta.Narrator) {
		book.Narrator = new(meta.Narrator)
	}

	// Apply author: resolve the name to an AuthorID and ADD it to the
	// book_authors join (applyAuthorCredit). An apply never removes a credit.
	extractedAuthor := meta.Author
	if extractedAuthor != "" && !IsGarbageValue(extractedAuthor) {
		// Guard: if extracted artist matches the book's narrator (not the author),
		// the tag has narrator in the artist field — keep the DB author.
		// An owner replacing the author chose the match's over it.
		if book.AuthorID != nil && book.Narrator != nil && (junk == nil || len(junk.drop) == 0) {
			if existingAuthor, aErr := mfs.db.GetAuthorByID(*book.AuthorID); aErr == nil && existingAuthor != nil {
				if strings.EqualFold(extractedAuthor, *book.Narrator) && !strings.EqualFold(extractedAuthor, existingAuthor.Name) {
					slog.Info("applyMetadataToBook extracted artist matches narrator but not author for book — skipping author update", "extracted_author", logger.SanitizeLogValue(extractedAuthor), "narrator", logger.SanitizeLogValue(*book.Narrator), "name", existingAuthor.Name, "id", book.ID)
					extractedAuthor = ""
				} else if !strings.EqualFold(extractedAuthor, existingAuthor.Name) && !strings.EqualFold(extractedAuthor, *book.Narrator) {
					// Extracted artist doesn't match either stored author or narrator — log mismatch for review
					slog.Warn("applyMetadataToBook extracted artist matches neither author nor narrator for book", "extracted_author", logger.SanitizeLogValue(extractedAuthor), "name", existingAuthor.Name, "narrator", logger.SanitizeLogValue(*book.Narrator), "id", book.ID)
				}
			}
		}
	}
	// listed: the provider gave one entry per person; the gate below then
	// runs per name (resolveListedAuthors), not on the joined string.
	// One listed author with an Audible author ASIN goes this way too, so the
	// ASIN is matched before the name (resolveListedAuthors).
	listed := (len(meta.Authors) > 1 || (len(meta.Authors) == 1 && meta.AuthorASINs[meta.Authors[0]] != "")) &&
		extractedAuthor != "" && !IsGarbageValue(extractedAuthor)
	// The shared creation gate runs BEFORE the lookup: IsGarbageValue is a
	// 15-word list, and a provider returning "Epigraph" (ASIN B0BYTJ23J7,
	// 2026-09-15) must neither mint that row nor link an existing one. A junk
	// name is no author; the book keeps whatever credit it already had.
	if !listed && extractedAuthor != "" && !IsGarbageValue(extractedAuthor) {
		if cleaned, why := personname.PrepareAuthorNameForCreation(extractedAuthor); why != "" {
			logger.New("metafetch").Info("applyMetadataToBook: book %s: provider author %q is not a plausible name (%s); not crediting it",
				book.ID, logger.SanitizeLogValue(extractedAuthor), why)
			extractedAuthor = ""
		} else {
			extractedAuthor = cleaned
		}
	}
	// A provider credit naming several people ("J.N. Chaney, Jonathan P.
	// Brazee") credits each of them when every one is an existing author
	// (authorcredit.Resolve); otherwise the whole string is looked up and
	// created as before 2026-10-04, when that minted combined author rows
	// appended beside the separate authors. A combined credit whose pieces are
	// all different existing authors credits no one (ErrCombinedCredit), the
	// same as a junk name. A store error resolving the author is logged and
	// the book keeps its credits, as before.
	//
	// A provider that lists its authors one per entry (meta.Authors: Audible,
	// Audnexus, Google Books, Open Library, Hardcover) has already split the
	// credit, so each person is resolved on their own and nothing is
	// re-split: re-splitting "J.N. Chaney, Terry Maggert" refused to create
	// Terry Maggert from a split, and stored the pair as one combined author
	// (691 books on prod, 2026-12-16).
	if listed {
		authors := mfs.resolveListedAuthors(book.ID, meta.Authors, meta.AuthorASINs)
		if len(authors) > 0 {
			c, aerr := mfs.applyAuthorCredit(book, authors, junk)
			if aerr != nil {
				return nil, aerr
			}
			credits = c
		}
	} else if extractedAuthor != "" && !IsGarbageValue(extractedAuthor) {
		authors, err := authorcredit.ResolveBook(mfs.db, book.ID, extractedAuthor, authorcredit.PrepareGate)
		switch {
		case errors.Is(err, authorcredit.ErrCombinedCredit):
			logger.New("metafetch").Info("applyMetadataToBook: book %s: provider author %q joins existing authors the splitter will not split; not crediting it",
				book.ID, logger.SanitizeLogValue(extractedAuthor))
		case err != nil:
			logger.New("metafetch").Warn("applyMetadataToBook: book %s: could not resolve provider author %q: %v",
				book.ID, logger.SanitizeLogValue(extractedAuthor), err)
		case len(authors) > 0:
			c, aerr := mfs.applyAuthorCredit(book, authors, junk)
			if aerr != nil {
				return nil, aerr
			}
			credits = c
		}
	}

	// Apply ISBN/ASIN. Providers now populate ISBN10/ISBN13 separately; fall back
	// to the single ISBN (length-split) for any provider/path that set only that,
	// so both identifier columns can be filled instead of just one.
	if isbn13 := firstNonEmpty(meta.ISBN13, isbnOfLen(meta.ISBN, 13)); isbn13 != "" {
		book.ISBN13 = &isbn13
	}
	if isbn10 := firstNonEmpty(meta.ISBN10, isbnOfLen(meta.ISBN, 10)); isbn10 != "" {
		book.ISBN10 = &isbn10
	}
	if meta.ASIN != "" {
		book.ASIN = new(meta.ASIN)
	}
	if meta.Description != "" {
		book.Description = new(meta.Description)
	}
	if meta.Genre != "" {
		book.Genre = new(meta.Genre)
	}

	// Content-matcher SIGNAL fields (see the Book struct): captured from provider
	// data previously dropped, used to identify/match — not authoritative served
	// values. Set when the provider reported them.
	if meta.Abridged != nil {
		abridged := *meta.Abridged
		book.Abridged = &abridged
	}
	// The provider's explicit flag fills Book.Explicit, but never over the
	// owner's own choice (internal/audience): a fetch that could un-mark a
	// book the owner marked explicit would show it to every user.
	if meta.Explicit != nil && book.ExplicitSetBy != database.ExplicitSetByOwner {
		explicit := *meta.Explicit
		book.Explicit = &explicit
	}
	if meta.Subtitle != "" {
		subtitle := meta.Subtitle
		book.Subtitle = &subtitle
	}
	if meta.PageCount > 0 {
		pageCount := meta.PageCount
		book.PageCount = &pageCount
	}
	if meta.SeriesSecondary != "" && !IsGarbageValue(meta.SeriesSecondary) {
		secondary := meta.SeriesSecondary
		book.SeriesSecondary = &secondary
		if meta.SeriesSecondaryPosition != "" {
			secondaryPos := meta.SeriesSecondaryPosition
			book.SeriesSecondaryPosition = &secondaryPos
		}
	}

	// Persist Audible runtime so the scan-duration-mismatch endpoint can
	// compare it offline without live API calls.
	if meta.DurationSec > 0 {
		runtimeMin := meta.DurationSec / 60
		book.AudibleRuntimeMin = &runtimeMin
	}

	// Apply series info if available
	if meta.Series != "" && !IsGarbageValue(meta.Series) {
		series, err := mfs.db.GetSeriesByName(meta.Series, book.AuthorID)
		if err == nil && series == nil {
			series, err = mfs.db.CreateSeries(meta.Series, book.AuthorID)
		}
		if err == nil && series != nil {
			book.SeriesID = &series.ID
		}
	}

	// Series position. Applied with a valid series name, OR on its own when the
	// candidate carries no series name and the book already has a series -- the
	// "series_position" apply field selected without "series". It used to sit
	// inside the series-name block, so a lone series_position selection wrote
	// nothing. A garbage series name still suppresses it: a position that came
	// with a series we refused is not trusted on its own.
	validSeries := meta.Series != "" && !IsGarbageValue(meta.Series)
	positionOnly := meta.Series == "" && book.SeriesID != nil
	if meta.SeriesPosition != "" && (validSeries || positionOnly) {
		// Preserve the raw position (incl. decimals like "1.5") as a SIGNAL —
		// the served *int SeriesSequence below cannot hold it. Set
		// unconditionally so a fractional position is captured even though the
		// Atoi best-effort below drops it.
		raw := meta.SeriesPosition
		book.SeriesPositionRaw = &raw
		if pos, err := strconv.Atoi(meta.SeriesPosition); err == nil {
			book.SeriesSequence = &pos
		}
	}
	return credits, nil
}

// applyAuthorCredit puts the candidate's resolved author onto the book.
//
// A candidate carries ONE author string. Until 2026-09-14 every apply wrote it
// as a one-row join, replacing the credits: a book credited to [A, B] that got
// a candidate naming A came out credited to [A] alone, from auto-fetch, the
// batch applies and the hand-picked single apply alike, and nothing logged it.
//
// Author apply is ADD-ONLY (owner decision 2026-09-14); removing an author is a
// manual edit, never a side effect of an apply. Existing links are never
// removed. The candidate's author is appended at the next position if it is
// not already credited; book.AuthorID is set only when empty, so the primary
// author is not repointed.
//
// One exception (owner decision 2026-12-16, "Fix the junk main author"): when
// the OWNER picked this match for this book (junk non-nil) and an existing
// author credit is junk (authorcredit.JunkCredits: a narrator, the title,
// series or folder name, a URL piece, a bracketed label), the match's authors
// become the first credits with authors[0] as the primary, the junk credits
// are dropped, and real people stay after them. A dropped credit naming the
// candidate's narrator fills an empty narrator. On 2026-12-16 nineteen
// owner-picked applies kept "Roy Dotrice", "https:", "TheEdgeofWorlds" and
// the like in front of the right author, and the folder stayed under them.
//
// The owner can also name credits to replace (junk.drop, chosen on the review
// card): they are dropped the same way, whoever they are.
//
// A read or write failure is returned, never discarded: the merge cannot tell
// what it would drop without the current join, so it fails closed.
//
// It returns the join it read and the join it left, both under the lock, for
// history: undo removes what this call added and puts back what it dropped.
func (mfs *Service) applyAuthorCredit(book *database.Book, authors []database.Author, junk *authorReplace) (*AuthorCredits, error) {
	// The read-merge-write runs inside ModifyBookAuthors, under the store's
	// book_authors stripe: two concurrent applies to one book each adding a
	// different author both land. A caller-side Get -> merge -> Set lost one
	// of them (TestApplyMetadataToBook_ConcurrentFillOnlyAppliesKeepBothAuthors).
	// Every author of a multi-author credit is added in this one call, so one
	// history pair describes the whole apply.
	if len(authors) == 0 {
		return nil, nil
	}
	primary := book.AuthorID
	// The callback must stay pure (no store reads under the stripe), so the
	// junk verdicts are taken from a read just before it. A credit the read
	// did not see is not in junkIDs and so is kept: the rule fails toward
	// add-only.
	var junkIDs map[int]bool
	var junkNames map[int]string
	if junk != nil {
		junkIDs, junkNames = mfs.junkCreditIDs(book, &junk.JunkContext)
		for _, id := range junk.drop {
			// Someone the match credits is never replaced by the match.
			if n := junkNames[id]; n != "" && !authorcredit.AgreesWithMatch(n, junk.MatchAuthors) {
				junkIDs[id] = true
			}
		}
	}
	added, kept := false, 0
	var before []database.BookAuthor
	var removed []int
	after, err := mfs.db.ModifyBookAuthors(book.ID, func(existing []database.BookAuthor) ([]database.BookAuthor, error) {
		before = append([]database.BookAuthor(nil), existing...)
		// A book whose primary author lives only in the author_id column (no
		// join rows) keeps it as a credit: the append must not orphan it.
		next, rm, changed := authorcredit.ReplaceJunkCredits(existing, book.ID, primary, authors, junkIDs)
		if !changed {
			return nil, database.ErrSkipBookAuthorsWrite
		}
		added, kept, removed = true, len(existing), rm
		return next, nil
	})
	if err != nil {
		return nil, fmt.Errorf("apply author credit: %w", err)
	}
	switch {
	case len(removed) > 0:
		names := make([]string, 0, len(removed))
		for _, id := range removed {
			names = append(names, junkNames[id])
		}
		applyAuthorLog.Info("owner-picked apply on book %s replaced author credit(s) %s with the match's author(s)",
			logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(strings.Join(names, " | ")))
		id := authors[0].ID
		book.AuthorID = &id
		if book.Narrator == nil || strings.TrimSpace(*book.Narrator) == "" {
			for _, rid := range removed {
				if n := junkNames[rid]; narratorNamed(n, junk.Narrators) {
					book.Narrator = new(n)
					break
				}
			}
		}
		return &AuthorCredits{Before: before, After: after}, nil
	case added && kept > 0:
		applyAuthorLog.Info("fill-only apply added %d author(s) to book %s alongside %d existing credit(s)",
			len(authors), logger.SanitizeLogValue(book.ID), kept)
	}
	if book.AuthorID == nil {
		id := authors[0].ID
		book.AuthorID = &id
	}
	return &AuthorCredits{Before: before, After: after}, nil
}

// narratorNamed reports a name equal (LettersKey) to one of the narrators.
func narratorNamed(name string, narrators []string) bool {
	key := authorcredit.LettersKey(name)
	if key == "" {
		return false
	}
	for _, n := range narrators {
		for _, one := range authorcredit.SplitNarrators(n) {
			if authorcredit.LettersKey(one) == key {
				return true
			}
		}
	}
	return false
}

// authorReplace is what an owner-picked apply may drop from the author credits:
// what the context calls junk, and the credits the owner chose to replace.
type authorReplace struct {
	authorcredit.JunkContext
	drop []int
}

// junkContext is what an owner-picked apply judges the book's existing author
// credits against, read before the apply body changes the book. series is the
// book's current series name.
func junkContext(book *database.Book, meta metadata.BookMetadata, series string) authorcredit.JunkContext {
	var ctx authorcredit.JunkContext
	if len(meta.Authors) > 0 {
		ctx.MatchAuthors = append(ctx.MatchAuthors, meta.Authors...)
	} else if meta.Author != "" {
		ctx.MatchAuthors = append(ctx.MatchAuthors, meta.Author)
	}
	if book.Narrator != nil {
		ctx.Narrators = append(ctx.Narrators, *book.Narrator)
	}
	if meta.Narrator != "" {
		ctx.Narrators = append(ctx.Narrators, meta.Narrator)
	}
	ctx.Names = append(ctx.Names, book.Title, meta.Title, meta.Series, series)
	// The book's own folder (or file) name, never an ancestor: the folder
	// above is usually named after the real author.
	if fp := strings.TrimSpace(book.FilePath); fp != "" {
		base := filepath.Base(fp)
		if ext := filepath.Ext(base); ext != "" && len(ext) <= 5 {
			ctx.Names = append(ctx.Names, filepath.Base(filepath.Dir(fp)), strings.TrimSuffix(base, ext))
		} else {
			ctx.Names = append(ctx.Names, base)
		}
	}
	return ctx
}

// junkCreditIDs reads the book's author credits and judges them
// (authorcredit.JunkCredits). It returns the junk ids and every judged
// credit's name, never nil maps. A read failure judges nothing junk, so the
// apply stays add-only.
func (mfs *Service) junkCreditIDs(book *database.Book, ctx *authorcredit.JunkContext) (map[int]bool, map[int]string) {
	out, names := map[int]bool{}, map[int]string{}
	credits, err := readAuthorCredits(mfs.db, book)
	if err != nil {
		applyAuthorLog.Warn("owner-picked apply on book %s: could not read author credits to judge junk (%v); adding only",
			logger.SanitizeLogValue(book.ID), err)
		return out, names
	}
	judged := make([]string, len(credits))
	for i, c := range credits {
		judged[i], names[c.ID] = c.Name, c.Name
	}
	for i, isJunk := range authorcredit.JunkCredits(judged, *ctx) {
		if isJunk {
			out[credits[i].ID] = true
		}
	}
	return out, names
}

// resolveListedAuthors resolves a provider's per-person author list
// (BookMetadata.Authors) to authors, in order and without repeats. A name the
// provider gave an Audible author ASIN for (asins, BookMetadata.AuthorASINs)
// is first looked up by it: the author holding that ASIN is credited, whatever
// name it is stored under (a pen name, a spelling variant). Otherwise, and
// when no author holds the ASIN, each name passes the same creation gate as a
// single credit and is resolved on its own (authorcredit.ResolveBook), so an
// existing author or alias is linked and a new person is created. A name that
// fails the gate, names several people itself, or cannot be resolved is logged
// and left out; the others are still credited.
//
// The ASIN is only read here, never attached: an author found by name is not
// given the credit's ASIN, because a name shared by two people would hand one
// of them the other's id. ASINs are attached by the backfill, from evidence.
func (mfs *Service) resolveListedAuthors(bookID string, names []string, asins map[string]string) []database.Author {
	log := logger.New("metafetch")
	seen := map[int]bool{}
	var out []database.Author
	for _, raw := range names {
		if asin := asins[raw]; asin != "" {
			a, err := authorcredit.FindByASIN(mfs.db, asin)
			if err != nil {
				log.Info("applyMetadataToBook: book %s: %v; matching %q by name",
					bookID, err, logger.SanitizeLogValue(raw))
			} else if a != nil {
				if !seen[a.ID] {
					seen[a.ID] = true
					out = append(out, *a)
				}
				continue
			}
		}
		if IsGarbageValue(raw) {
			continue
		}
		name, why := personname.PrepareAuthorNameForCreation(raw)
		if why != "" {
			log.Info("applyMetadataToBook: book %s: provider author %q is not a plausible name (%s); not crediting it",
				bookID, logger.SanitizeLogValue(raw), why)
			continue
		}
		authors, err := authorcredit.ResolveBook(mfs.db, bookID, name, authorcredit.PrepareGate)
		if err != nil {
			log.Info("applyMetadataToBook: book %s: could not resolve provider author %q: %v",
				bookID, logger.SanitizeLogValue(name), err)
			continue
		}
		for _, a := range authors {
			if !seen[a.ID] {
				seen[a.ID] = true
				out = append(out, a)
			}
		}
	}
	return out
}

// applyAuthorLog is applyAuthorCredit's logger.New printf-style logger.
var applyAuthorLog = logger.New("metafetch.apply-authors")

// isbnOfLen returns s only when it is exactly n characters long, else "". Used to
// length-classify a single ISBN into its ISBN-10 / ISBN-13 column.
func isbnOfLen(s string, n int) string {
	if len(s) == n {
		return s
	}
	return ""
}

// CandidateISBNs is the ISBN-10 and ISBN-13 an apply of c writes, as the
// apply body maps them: ISBN10 / ISBN13 when the provider set them, else the
// single ISBN classified by length.
func CandidateISBNs(c MetadataCandidate) (isbn10, isbn13 string) {
	return firstNonEmpty(c.ISBN10, isbnOfLen(c.ISBN, 10)), firstNonEmpty(c.ISBN13, isbnOfLen(c.ISBN, 13))
}

// firstNonEmpty returns the first non-empty argument, or "".
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// displayOrNone renders a value for a human-readable activity summary. An empty
// old value would otherwise leave a dangling arrow ("Applied narrator:  → Bob"),
// which reads as a rendering bug rather than as "there was no previous value".
func displayOrNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// applyMarkerLog replaces direct slog calls in this file (logger.New
// printf-style is the repo's logging API).
var applyMarkerLog = logger.New("metafetch.apply")

// audioConfirmedMarker decides the apply's audio_confirmed marker.
//
// With nobody reviewing (ownerReviewed false: auto-fetch, metadata.upgrade,
// an unpinned batch apply, a manual apply) it is the marker's rule on
// origin/main before 2026-09-13 (legacyAudioConfirmedMarker) AND the shared
// matcher, so it never marks a pair main did not. On an owner-reviewed row
// apply the shared matcher alone may annotate it: a human has looked at the
// book, and the marker then records that the audio agrees with their choice.
func audioConfirmedMarker(candidate MetadataCandidate, th transcriptionHints, ownerReviewed bool) bool {
	if th.empty() || th.title == "" {
		return false
	}
	shared := util.TitleAgrees(candidate.Title, candidate.SeriesPosition, th.title) &&
		util.AuthorAgrees(candidate.Author, th.author)
	if ownerReviewed {
		return shared
	}
	return shared && legacyAudioConfirmedMarker(candidate, th)
}

// legacyAudioConfirmedMarker is the audio_confirmed rule as it stood on
// origin/main: normalized title equality, then a transcribed author of more
// than three characters as a case-insensitive substring of the candidate's.
func legacyAudioConfirmedMarker(candidate MetadataCandidate, th transcriptionHints) bool {
	if util.NormalizeTitle(th.title) != util.NormalizeTitle(candidate.Title) {
		return false
	}
	return th.author == "" || len(th.author) <= 3 || containsCI(candidate.Author, th.author)
}

// libraryCopyLog is the subsystem logger for a library copy whose sync failed.
var libraryCopyLog = logger.New("metafetch.library-copy")

// syncMetadataToLibraryCopy copies metadata fields from the original book to
// the library copy so that both DB records stay in sync. This is needed because
// ApplyMetadataCandidate only updates the original book's DB record, leaving
// the library copy with stale metadata.
//
// FIELD LOCKS. The library copy is a SEPARATE book row with its own id, so it
// carries its OWN lock rows -- a user who edited the copy locked the copy, not
// the original. Copying the original's columns over it wholesale is a write to
// the copy like any other and goes through the same chokepoint. Without this,
// a fetch that the original's locks correctly refused could still land on the
// copy by the back door, and the two rows would then disagree about a field
// the user had locked.
//
// Fails closed: an unreadable lock set skips the whole sync rather than
// overwriting the copy blind. The copy stays stale, which the next successful
// apply fixes; an overwritten user edit is not recoverable.
//
// The copy is written with ModifyBook: the original's columns are laid onto
// the copy's row as it stands under its write stripe, not onto the caller's
// earlier read of it, so a concurrent write to a column this sync does not
// own is kept. The lock rows are read inside the callback; that is a Pebble
// read of lock keys, not a book write, so it is safe under the stripe.
//
// A copy that is retired (trashed or merged away) when its row is read under
// that stripe is refused: nothing is written to it, and the error wraps
// errFileTargetChanged so the caller stops before writing tags to its files.
// The decision is made twice, each time on the row read under the copy's own
// stripe: once for the columns, and again in a second locked pass for the
// author and narrator joins (the stripe is released between the two, and a
// trash or merge can land in that gap). So no write THIS FUNCTION makes lands
// on a copy after the pass that read it retired. Two things stay outside that:
//
//   - The store's own narrator junction sync. When the column pass changes the
//     Narrator column, ModifyBook calls database.syncNarratorJunctionAfterWrite
//     AFTER releasing the stripe (narrator_credit_sync.go); that sync resolves
//     the credit, re-takes the stripe and writes book_narrators if the column
//     still holds the credit it resolved. It checks the column, not the retired
//     flag, so a copy trashed or merged in that gap can still get its narrator
//     junction rewritten by the store. That is the store's behaviour for every
//     ModifyBook caller, not something this function can lock out; the second
//     locked pass below does not cover it either.
//   - File I/O. A copy that retires after the join pass commits still has its
//     files tagged by the caller, because that is file I/O and cannot run under
//     a store lock; writeBackForBook states the same residual.
//
// Every other failure is logged and returned too (unreadable locks, a refused
// write, a vanished copy), so the caller decides how loudly to say so: a
// write-back that would tag the copy from stale columns fails, the side-effect
// copy made during an apply logs it at error level and goes on. Only the
// retired refusals wrap errFileTargetChanged.
func (mfs *Service) syncMetadataToLibraryCopy(original, libCopy *database.Book) error {
	var restored []string
	var lockErr error
	retired := false
	updated, err := mfs.db.ModifyBook(libCopy.ID, func(row *database.Book) error {
		// The row as it stands under its write stripe. The lookup that picked
		// this copy leaves trashed rows out and fileWorkTarget re-read it, but
		// a trash or merge can land after either: writing the original's
		// columns onto a retired copy would revive stale metadata on it.
		if row.IsRetired() {
			retired = true
			return database.ErrSkipBookWrite
		}
		restored, lockErr = database.ApplyRespectingLocks(mfs.db, row, func(b *database.Book) {
			mfs.copyMetadataColumns(original, b)
			// The original can name a series that was deleted (older builds left
			// such links, and the library-copy sync used to spread them). A book
			// write refuses a series that does not exist, which would refuse this
			// whole sync and leave the copy's other columns stale, so the copy
			// gets no series rather than a refused write. Dropped here, inside
			// the mutation, so a locked series_id is still restored by the lock
			// guard afterwards.
			database.DropDanglingSeriesRef(mfs.db, b, "metafetch.library-copy-sync")
		})
		return lockErr
	})
	if retired {
		// Nothing was written. The joins and the caller's tag write are
		// skipped with it: errFileTargetChanged is the file job's "the copy
		// is not the one it locked" refusal.
		return fmt.Errorf("library copy %s is retired (trashed or merged away), so nothing was synced to it: %w",
			libCopy.ID, errFileTargetChanged)
	}
	if lockErr != nil {
		slog.Warn("not syncing metadata to the library copy: its field locks are unreadable",
			"libCopyID", libCopy.ID, "error", lockErr)
		return fmt.Errorf("library copy %s: field locks unreadable: %w", libCopy.ID, lockErr)
	}
	switch {
	case err != nil:
		slog.Warn("failed to sync metadata to library copy", "id", libCopy.ID, "error", err)
		return fmt.Errorf("library copy %s: metadata sync refused: %w", libCopy.ID, err)
	case updated == nil:
		logger.New("metafetch-library-copy").Warn("library copy %s vanished before the metadata sync", logger.SanitizeLogValue(libCopy.ID))
		return fmt.Errorf("library copy %s vanished before the metadata sync", libCopy.ID)
	default:
		// Keep the caller's struct in step with what was written, as the
		// in-place mutation did before.
		*libCopy = *updated
		slog.Info("synced metadata from to library copy", "originalID", original.ID, "libCopyID", libCopy.ID)
	}
	lockedOnCopy := map[string]bool{}
	for _, key := range restored {
		lockedOnCopy[key] = true
	}
	if len(restored) > 0 {
		slog.Info("library-copy sync left the copy's user-locked fields alone",
			"libCopyID", libCopy.ID, "fields", restored)
	}

	// Author/narrator associations are the join-table spelling of the
	// author_name / narrator columns, so the same lock governs them. Copying
	// the original's rows over a locked copy would undo through the join table
	// exactly what the guard above just preserved on the column.
	//
	// The original's rows are read here, outside any lock; only the writes to
	// the copy need its row lock.
	var newAuthors []database.BookAuthor
	if !lockedOnCopy[database.FieldKeyAuthorName] {
		if authors, err := mfs.db.GetBookAuthors(original.ID); err == nil {
			for _, ba := range authors {
				newAuthors = append(newAuthors, database.BookAuthor{
					BookID: libCopy.ID, AuthorID: ba.AuthorID, Role: ba.Role, Position: ba.Position,
				})
			}
		}
	}
	var newNarrators []database.BookNarrator
	if !lockedOnCopy[database.FieldKeyNarrator] {
		if narrators, err := mfs.db.GetBookNarrators(original.ID); err == nil {
			for _, bn := range narrators {
				newNarrators = append(newNarrators, database.BookNarrator{
					BookID: libCopy.ID, NarratorID: bn.NarratorID, Role: bn.Role, Position: bn.Position,
				})
			}
		}
	}
	if len(newAuthors) == 0 && len(newNarrators) == 0 {
		return nil
	}

	// SECOND LOCKED PASS. The column pass above released the copy's write
	// stripe, and a trash or merge can land after it. The joins are written
	// inside a second ModifyBook that rechecks the row under the stripe and
	// refuses a retired one, with the join writes nested in the callback (the
	// shape the iTunes enrichment join uses: the nested writes take only the
	// book_authors / book_narrators edge of the stripe order the book already
	// holds). The callback never rewrites the row itself, so it returns
	// ErrSkipBookWrite either way. A join write that fails is dropped, as
	// before; the copy keeps its old credits until the next apply.
	retiredAtJoin := false
	_, _ = mfs.db.ModifyBook(libCopy.ID, func(row *database.Book) error {
		if row.IsRetired() {
			retiredAtJoin = true
			return database.ErrSkipBookWrite
		}
		if len(newAuthors) > 0 {
			_ = mfs.db.SetBookAuthors(libCopy.ID, newAuthors)
		}
		if len(newNarrators) > 0 {
			_ = mfs.db.SetBookNarrators(libCopy.ID, newNarrators)
		}
		return database.ErrSkipBookWrite
	})
	if retiredAtJoin {
		return fmt.Errorf("library copy %s was retired (trashed or merged away) after its columns were synced, so its credits were not synced: %w",
			libCopy.ID, errFileTargetChanged)
	}
	return nil
}

// copyMetadataColumns is the field list syncMetadataToLibraryCopy copies. Split
// out so the whole copy can be handed to the lock guard as one mutation.
// Preserves the library copy's own file/path/version fields by omitting them.
func (mfs *Service) copyMetadataColumns(original, libCopy *database.Book) {
	libCopy.Title = original.Title
	libCopy.AuthorID = original.AuthorID
	libCopy.Narrator = original.Narrator
	libCopy.SeriesID = original.SeriesID
	libCopy.SeriesSequence = original.SeriesSequence
	libCopy.Publisher = original.Publisher
	libCopy.Language = original.Language
	libCopy.Description = original.Description
	libCopy.AudiobookReleaseYear = original.AudiobookReleaseYear
	libCopy.PrintYear = original.PrintYear
	libCopy.ISBN10 = original.ISBN10
	libCopy.ISBN13 = original.ISBN13
	libCopy.ASIN = original.ASIN
	libCopy.Edition = original.Edition
	libCopy.Genre = original.Genre
	libCopy.OpenLibraryID = original.OpenLibraryID
	libCopy.HardcoverID = original.HardcoverID
	libCopy.GoogleBooksID = original.GoogleBooksID
	libCopy.CoverURL = original.CoverURL
	libCopy.MetadataReviewStatus = original.MetadataReviewStatus

	// Work identity, ratings and the collection fields. These are NOT
	// decoration: UserRating* is what the user typed and exists nowhere
	// else, and WorkID is what joins this book to its other editions.
	// Until 2026-09-02 ensureLibraryCopy built the library copy with a full
	// struct copy (newBook := *book), so they came along for free; it now
	// builds it through organizer.CreateOrganizedVersion, whose explicit
	// field list omits them. They are carried here rather than there
	// because CreateOrganizedVersion's omissions are a wider, pre-existing
	// gap on the main organize path -- widening its list is a change to
	// every organized version, not to this one caller.
	//
	// THEY GO IN THIS FUNCTION, NOT IN syncMetadataToLibraryCopy. #3054 made
	// this field list the body handed to database.ApplyRespectingLocks, so an
	// assignment here is refused when the user has locked that column and an
	// assignment in the caller is not. Today that is a distinction without a
	// difference for these thirteen: UserLockableFields has no key for a
	// rating, WorkID, Quantity or VersionNotes, so no lock can refuse them and
	// either placement behaves identically -- do NOT read a passing test as
	// proof the placement is load-bearing, because no test can currently tell
	// the two apart. It is still the right home: the guard covers this list by
	// construction, so the day a rating becomes lockable it is protected
	// without anyone remembering this block exists. Splitting the list in two
	// is how that day goes wrong.
	libCopy.WorkID = original.WorkID
	libCopy.AudibleRatingOverall = original.AudibleRatingOverall
	libCopy.AudibleRatingPerformance = original.AudibleRatingPerformance
	libCopy.AudibleRatingStory = original.AudibleRatingStory
	libCopy.AudibleRatingCount = original.AudibleRatingCount
	libCopy.GoogleRatingAverage = original.GoogleRatingAverage
	libCopy.GoogleRatingCount = original.GoogleRatingCount
	libCopy.UserRatingOverall = original.UserRatingOverall
	libCopy.UserRatingStory = original.UserRatingStory
	libCopy.UserRatingPerformance = original.UserRatingPerformance
	libCopy.UserRatingNotes = original.UserRatingNotes
	libCopy.Quantity = original.Quantity
	libCopy.VersionNotes = original.VersionNotes
}

// ensureLibraryCopy makes the library copy of a book in a protected path
// (iTunes/import) that has none: it organizes (hard-links) the file(s) to the
// library and creates a new version record. Its one caller, lockLibraryCopy,
// has already looked for a copy under the version-group key and found none.
//
// The copy is made by the organize service's OrganizeOneBook +
// CreateOrganizedVersion — the same path "Organize Library" and the post-scan
// hook use — not by a private re-implementation. Until 2026-09-02 this
// function carried its own: it called OrganizeBookDirectory / OrganizeBook
// directly, so it never saw Landing.Created and could not remove the copies it
// had just written when its own row writes failed; it created the book_file
// rows one CreateBookFile at a time with each error only logged; and it then
// demoted the ORIGINAL to non-primary unconditionally, so a failed row write
// produced a version group whose primary owned no audio while the row that
// still had the files was marked superseded. CreateOrganizedVersion writes the
// rows atomically, rolls back the row and the created files on any failure,
// and leaves the original untouched unless everything landed.
//
// Returned records carry the display metadata the caller most recently
// applied: syncMetadataToLibraryCopy runs on a freshly created copy here, so
// a caller that forgets to run it (three of the four do) gets Description,
// Genre and MetadataReviewStatus on the new copy rather than the narrower
// field set CreateOrganizedVersion clones.
//
// VERSION-GROUP LOCK. The caller holds the book's version-group key
// (lockVersionGroup), passes the book as re-read under it, and keeps holding
// it until this returns: through the copy's book row, its book_file rows and
// the metadata sync below, so no lookup under the key ever finds a half-made
// copy. Two applies on different versions of one book hold different book
// locks, so until 2026-09-12 both could find no copy and both make one,
// leaving two library copies in one version group. The organizer's
// CreateOrganizedVersion takes the same key for its own versions; the organize
// service used here (libraryOrganizeService) has no locker, because the key is
// already held and the lock table is not reentrant.
func (mfs *Service) ensureLibraryCopy(book *database.Book) *database.Book {
	if mfs.libraryCopyMaker != nil {
		return mfs.libraryCopyMaker(book)
	}

	log := logger.New("metafetch-library-copy")
	orgSvc := mfs.libraryOrganizeService()
	org := organizer.NewOrganizer(&config.AppConfig)

	// OrganizeOneBook owns the directory / single-file decision (it reads the
	// book_file rows and stats FilePath), so this function no longer has a
	// copy of it that can disagree with the one CreateOrganizedVersion
	// validates against.
	landing, err := orgSvc.OrganizeOneBook(org, book, log)
	if err != nil {
		slog.Warn("failed to create library copy for protected book", "id", book.ID, "error", err)
		return nil
	}
	if landing.InPlace {
		// Unreachable by construction — an in-place landing is only produced
		// for a book already under RootDir, and those returned above. If it
		// ever happens there is no copy to hand back, and versioning an
		// in-place landing is exactly what CreateOrganizedVersion refuses.
		slog.Error("library copy: protected book landed in place; refusing to version it", "id", book.ID, "path", landing.Path)
		return nil
	}

	// No operation id: this copy is a side effect of a metadata apply or
	// write-back, not an organize operation the user can undo as such.
	created, err := orgSvc.CreateOrganizedVersion(book, landing, "", log)
	if err != nil {
		// CreateOrganizedVersion has already removed the files it wrote and
		// the row it created, and has NOT demoted the original.
		slog.Warn("failed to create library book record for protected book", "id", book.ID, "error", err)
		return nil
	}

	if err := mfs.syncMetadataToLibraryCopy(book, created); err != nil {
		if errors.Is(err, errFileTargetChanged) {
			// The copy was retired between its creation and the sync (a merge or
			// trash landed in that window): hand back no copy, so no file work
			// follows onto it.
			logger.New("metafetch-library-copy").Warn("not using the library copy just made for %s: %s",
				logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(err.Error()))
			return nil
		}
		// The copy exists and is live, and the file steps work on it, so the
		// apply goes on; but its columns did not follow the original, and that
		// is not a debug line: it stays stale until the next apply that syncs.
		libraryCopyLog.Error("library copy %s of %s created but its metadata is stale: the sync from the original failed: %v",
			logger.SanitizeLogValue(created.ID), logger.SanitizeLogValue(book.ID), err)
	}

	slog.Info("created library copy for protected book", "path", created.FilePath, "newBookID", created.ID, "originalBookID", book.ID)
	return created
}

// libraryOrganizeService is the organize service ensureLibraryCopy routes
// through, built once from this service's own store. It is constructed here
// rather than injected because every metafetch store already satisfies
// organizer.Store (Store embeds it), and a second wiring path would be one more
// place for the two to disagree. ApplyOrganizedFileMetadata and
// ComputeITunesPath match what the audiobooks organize service installs on the
// production organize service, so a copy made here is indistinguishable from
// one made by "Organize Library". It has no VersionGroupLocker:
// ensureLibraryCopy calls CreateOrganizedVersion already holding the
// version-group key, and the lock table is not reentrant.
func (mfs *Service) libraryOrganizeService() *organizer.Service {
	mfs.organizeOnce.Do(func() {
		svc := organizer.NewService(mfs.db)
		svc.ApplyOrganizedFileMetadata = scanner.ApplyOrganizedFileMetadata
		svc.ComputeITunesPath = ComputeITunesPath
		mfs.organizeSvc = svc
	})
	return mfs.organizeSvc
}

// persistFetchedMetadata records "what the provider said" as the fetched_value
// of each field-state row. The rows come from ApplyFields, the same list the
// apply allowlist uses, so every field an apply can write gets provenance.
// It used to be a hand-written list of eight fields that had drifted from the
// apply: narrator, series, description, genre, subtitle, runtime and the rest
// were written to the book with no fetched_value recorded.
func (mfs *Service) persistFetchedMetadata(bookID string, meta metadata.BookMetadata) {
	fetchedValues := FetchedProvenance(meta)
	if len(fetchedValues) > 0 {
		if err := mfs.updateFetchedMetadataState(bookID, fetchedValues); err != nil {
			slog.Error("FetchMetadataForBook failed to persist fetched metadata state", "error", err)
		}
	}
}

// ApplyMetadataCandidate applies a user-selected metadata candidate to a book.
// If fields is non-empty, only the listed fields are applied. It is the
// hand-picked apply and may overwrite filled fields; batch and automatic
// callers use ApplyMetadataCandidateWithOptions with FillOnly.
func (mfs *Service) ApplyMetadataCandidate(id string, candidate MetadataCandidate, fields []string) (*FetchMetadataResponse, error) {
	// The single-book dialog: a person picking this candidate for this book,
	// even a retired one.
	return mfs.ApplyMetadataCandidateWithOptions(id, candidate, fields, ApplyOptions{AllowRetired: true})
}

// ApplyMetadataCandidateWithOptions is ApplyMetadataCandidate with opts
// deciding how the apply is recorded and, with FillOnly, that it only fills
// empty descriptive fields (see ApplyOptions).
func (mfs *Service) ApplyMetadataCandidateWithOptions(id string, candidate MetadataCandidate, fields []string, opts ApplyOptions) (*FetchMetadataResponse, error) {
	book, err := mfs.db.GetBookByID(id)
	if err != nil || book == nil {
		return nil, fmt.Errorf("audiobook not found")
	}
	// before is the row as read. The apply below mutates book (and resolves or
	// creates author/series rows on the way), then only the fields it changed
	// relative to before are merged onto the row re-read under the book's write
	// lock -- see the ModifyBook call.
	before, err := database.SnapshotBook(book)
	if err != nil {
		return nil, err
	}

	// Policy check: policy:no-metadata tag skips automated metadata application.
	if tags, tagErr := mfs.db.GetBookTags(id); tagErr == nil {
		if policy.EvaluatePolicy(tags).NoMetadataFetch {
			return nil, fmt.Errorf("metadata application disabled by policy:no-metadata tag")
		}
	}

	// The owner marked this book "no match". An automatic apply (FillOnly:
	// nobody picked this candidate) must not write onto it; this is the one
	// choke point every bulk apply shares (batch-apply-candidates, the cached
	// batch apply, metadata upgrade, auto-match-transcribed). A person-picked
	// apply is the owner overriding their own mark and goes through; it records
	// the match below, which replaces the no_match status. An overwriting
	// apply of a candidate nobody was shown (UnseenCandidate) is still
	// automatic here: opts.automatic(), not FillOnly.
	if opts.automatic() && IsMarkedNoMatch(book.MetadataReviewStatus) {
		return nil, fmt.Errorf("book %s: %w", id, ErrMarkedNoMatch)
	}

	// A retired book (in the trash, or absorbed into another book) is not
	// one anybody is picking metadata for. Same choke point, one rule: no apply
	// writes onto it unless the caller says a person picked this book
	// (opts.AllowRetired: a single review row, the single-book dialog), however
	// the options otherwise overwrite (re-checked at commit, below).
	if !opts.AllowRetired && book.IsRetired() {
		return nil, fmt.Errorf("book %s: %w", id, ErrBookRetired)
	}

	// The caller's Guard runs once here, on the row as read, before the apply
	// body: the body resolves or creates a Series row (applyMetadataUnguarded)
	// before the commit, so a guard that refuses only under the write lock
	// would leave a Series row created for nothing. A guard that already
	// refuses the row as read refuses here, before anything is written. It
	// runs again under the write lock (commitGuard below) on the fresh row,
	// which is the check that counts; only a change landing between this
	// read and that commit can still leave such a Series row behind (the
	// maintenance series cleanup deletes orphan series). The author credits
	// the body writes are taken back on such a refusal (commitApply).
	if opts.Guard != nil {
		if gErr := opts.Guard(book); gErr != nil {
			return nil, gErr
		}
	}

	// The owner's rejections: a candidate the owner rejected for this book is
	// never applied, by any caller and with any options (no pin, no
	// hand-pick lifts it; the owner un-rejects it first). Every candidate
	// apply comes through here -- the cached and op-result bulk applies, the
	// nightly upgrade, the version-twin fixer, the transcription auto-match,
	// the single-book dialog, apply-when-scanned -- so this is the backstop
	// behind each caller's own check (which reports the refusal its own
	// way: it runs after the caller's Guard, here and at the commit), and it
	// covers any caller added later. It reads the list now,
	// and again under the book's write stripe (rejectionGuard, below), the
	// stripe RecordRejection writes under, so a rejection made after the
	// caller planned its apply still wins. An unreadable list refuses the
	// apply (ErrOwnerRejectionCheckFailed). The candidate is checked as
	// given, before FilterApplyFields or the fill-only strip zero its
	// identifiers.
	candidateIDs := candidateIdentifiers(&candidate)
	rejectionGuard := func(*database.Book) error {
		if rErr := mfs.refuseOwnerRejected(id, candidate.Source, candidate.Title, candidateIDs); rErr != nil {
			return fmt.Errorf("book %s: %w", id, rErr)
		}
		return nil
	}
	if rErr := rejectionGuard(book); rErr != nil {
		return nil, rErr
	}

	// Warn when the candidate runtime diverges significantly from the local
	// file duration — this suggests a wrong Audible match or an abridged copy.
	const durationMismatchThresholdSec = 600
	if candidate.DurationDeltaSec > durationMismatchThresholdSec {
		bookDurSec := mfs.bookRuntimeSec(book)
		slog.Warn("duration-mismatch apply book title candidate deltas (books audibles) wrong match or abridged version", "bookID", logger.SanitizeLogValue(id), "bookTitle", book.Title, "candidateTitle", logger.SanitizeLogValue(candidate.Title), "durationDeltaSec", logger.SanitizeLogValue(strconv.Itoa(candidate.DurationDeltaSec)), "bookDurationSec", bookDurSec, "candidateDurationSec", logger.SanitizeLogValue(strconv.Itoa(candidate.DurationSec)))
	}

	// candidateMetadata (apply_preview.go) is shared with the dry-run preview.
	meta := CandidateMetadata(candidate)

	// If fields is non-empty, zero out every field NOT in it. The allowlist is
	// ApplyFields (apply_fields.go) -- the same list provenance is recorded
	// from, and the list the web apply dialogs render -- so a field the UI can
	// deselect can never be written anyway. Until 2026-09-12 this was a
	// hand-written block that knew ten names: "series_position" (sent by the
	// UI) had no branch, unchecking "isbn" left ISBN10/ISBN13 to be written,
	// and subtitle/abridged/page count/secondary series/runtime were written
	// whatever the user selected.
	meta = FilterApplyFields(meta, fields)

	// Strip embedded "Series Name, Book N" before persisting — protects
	// against Audible/Audnexus candidates where the book number is baked
	// into the series name. Same normalization the auto-fetch paths run.
	NormalizeMetaSeries(&meta)

	// Remember the cover we are currently serving. ApplyMetadataToBook overwrites
	// book.CoverURL with the candidate's REMOTE url, which is not renderable by
	// the UI: it proxies covers through /api/v1/covers/proxy, which rejects hosts
	// outside its allow-list ("URL not from an allowed cover source", observed as
	// a 400 for m.media-amazon.com).
	//
	// That was harmless while the download ran inline, because the remote value
	// was replaced with the local path microseconds later and never observed.
	// Once the download moved to the background it became visible: the apply
	// response carried the remote url, the UI proxied it, got a 400, and the
	// cover went BLANK until the background download finished and a refresh
	// picked up the local path.
	previousCoverURL := book.CoverURL

	// guardedApply strips the user's locked fields, records change history for
	// what will actually change, and applies. fetched keeps the UNSTRIPPED
	// candidate so provenance below still records what the provider said, which
	// is exactly what the UI's "fetched vs override" panel exists to show.
	fetched := meta
	historySource := opts.historySource(candidate.Source)
	if opts.FillOnly {
		var kept []string
		meta, kept = StripFilledFields(book, meta)
		if len(kept) > 0 {
			applyMarkerLog.Info("fill-only apply kept filled fields book_id=%s source=%s kept=%v",
				logger.SanitizeLogValue(id), logger.SanitizeLogValue(candidate.Source), kept)
		}
	}
	// credits is the author join as read and written under the store's
	// book_authors lock, so undo removes exactly what this apply added. It
	// replaces a join read taken here, outside that lock, which could miss
	// another apply's credit and so let undo delete it.
	meta, skippedLocked, credits, claimedLocks, err := mfs.guardedApplyWith(book, meta, historySource, !opts.automatic(), opts.ownerPick())
	if err != nil {
		return nil, err
	}
	// Nothing survived the allowlist, the fill-only strip and the locks (or
	// the candidate had no value for what did). A change is a changed book
	// column OR a changed author credit list: applyAuthorCredit (inside
	// guardedApply, above) writes book_authors under the store's lock before
	// this point, and on a book that already has a primary author an added
	// co-author changes no column (AuthorID is only set when empty). Counting
	// only columns would save that credit and then report nothing to apply,
	// skipping the commit and its history, so undo could not remove it. With
	// neither changed, returning here writes nothing: no review status, no
	// version note, no source stamp.
	if opts.RefuseEmptyWrite {
		changed, diffErr := database.ChangedBookFields(before, book)
		if diffErr != nil {
			// Nothing is committed: take back the credits guardedApplyWith
			// wrote, as commitApply does on a refusal.
			mfs.revertAuthorCredits(id, credits, diffErr)
			return nil, diffErr
		}
		if len(changed) == 0 && !credits.Changed() {
			return nil, fmt.Errorf("book %s: %w", id, ErrNothingToApply)
		}
	}
	if opts.OwnerReviewed {
		appendOwnerReviewedNote(book, opts.overrideLabel(), time.Now())
	}

	// Keep serving the previous cover until the new one is actually on disk.
	// DownloadPendingCover repoints this at the local path when it completes.
	book.CoverURL = renderableCoverURL(previousCoverURL, book.CoverURL, meta.CoverURL)

	// Record the match (review status, provider, source hash). A person who
	// chose this candidate -- the single-book dialog (with any field
	// selection), or a review-lane approval, gate passed or lifted -- has
	// asserted the book IS its record, so the match is recorded whatever
	// title the book keeps: a deselected or locked title must not leave a
	// hand-picked book in the review lane forever. Those applies are exactly
	// the ones that are not opts.automatic(): FillOnly false and not
	// UnseenCandidate (see ApplyOptions.FillOnly).
	//
	// An automatic apply (FillOnly: nobody picked this candidate) records it
	// only when the book now holds the candidate's title. The status says the
	// book IS the candidate's record (audio_confirmed compares the CANDIDATE's
	// title to the transcript), so for an automatic apply it must describe
	// what the book holds after the allowlist, fill-only strip and locks, not
	// what the candidate offered. An automatic apply that kept a different
	// title (a title-less allowlist such as auto-match-transcribed filling
	// only an empty author, a locked title, or a candidate title
	// applyMetadataUnguarded declined: garbage, "Untitled", or under 3
	// characters over a real title) writes its fields and leaves all three
	// alone:
	//   - MetadataReviewStatus stays as it was, so the book stays in its
	//     review lane instead of reading as verified;
	//   - MetadataSource is read by maintenance title repair
	//     (title_repair.go) as "this book's title came from the provider" and
	//     vetoes the repair on it, which is false for a kept title;
	//   - MetadataSourceHash is the dedup key: checkMetadataSourceHashDuplicates
	//     flags and elects a primary among books sharing it, so stamping it on
	//     a book that does not hold the record is a false duplicate claim.
	// The fields that were written keep their own provenance: the change
	// history (historySource) and persistFetchedMetadata below.
	humanPicked := !opts.automatic()
	if humanPicked || util.NormalizeTitle(book.Title) == util.NormalizeTitle(candidate.Title) {
		matched := "matched"
		book.MetadataReviewStatus = &matched
		src := candidate.Source
		book.MetadataSource = &src
		th := hintsFromBook(book)
		if audioConfirmedMarker(candidate, th, opts.OwnerReviewed) {
			ac := "audio_confirmed"
			book.MetadataReviewStatus = &ac
			applyMarkerLog.Info("metadata apply: audio-confirmed match id=%s title=%s", logger.SanitizeLogValue(id), logger.SanitizeLogValue(candidate.Title))
			appendMetadataVersionNote(book, "audio_confirmed")
		}

		// Compute metadata_source_hash = sha256("{source}:{canonical_id}") so the
		// dedup engine can later detect books sharing the exact same external record.
		if h := CandidateSourceHash(candidate); h != "" {
			book.MetadataSourceHash = &h
		}
	} else {
		applyMarkerLog.Info("metadata apply: kept title differs from candidate, match not recorded id=%s candidate=%s",
			logger.SanitizeLogValue(id), logger.SanitizeLogValue(candidate.Title))
	}

	// Write only what this apply changed, onto the row as it stands under the
	// book's write lock, then record history from the committed row
	// (commitApply). A whole-struct UpdateBook(id, book) here replaced every
	// column with this apply's read, so a book-page save (or any other write)
	// that committed during the apply was silently reverted. A book with an
	// error means the write stands and its history did not land; commitApply
	// logged it at Error and undo refuses that apply.
	// The no_match and retired checks above read the row this apply loaded;
	// re-check the row as it stands under the write lock, so a "no match" the
	// owner set (or a merge or trash that landed) while this apply ran is not
	// overwritten. They key on different options: no_match on automatic()
	// (nobody picked this candidate), retired on AllowRetired (nobody picked
	// this BOOK).
	var rowStateGuard func(*database.Book) error
	if opts.automatic() || !opts.AllowRetired {
		rowStateGuard = func(fresh *database.Book) error {
			if opts.automatic() && IsMarkedNoMatch(fresh.MetadataReviewStatus) {
				return fmt.Errorf("book %s: %w", id, ErrMarkedNoMatch)
			}
			if !opts.AllowRetired && fresh.IsRetired() {
				return fmt.Errorf("book %s: %w", id, ErrBookRetired)
			}
			return nil
		}
	}
	// The caller's own under-lock check (ApplyOptions.Guard) runs after the
	// no_match one, on the same fresh row, inside the same ModifyBook; the
	// owner-rejection backstop runs last, so a caller that checks the
	// rejection itself reports the refusal its own way. When any of them
	// refuses, commitApply also takes back the author credits
	// guardedApplyWith wrote above (revertAuthorCredits).
	commitGuard := composeCommitGuards(rowStateGuard, opts.Guard, rejectionGuard)
	// A hand-picked apply that changed a repair-locked field makes the lock
	// the person's: reverting the repair later must not lift it and let a
	// rescan put the junk back over the person's choice. The claim runs INSIDE
	// the commit's hold of the book's field-state stripe (commitApplyUnderStripe),
	// not after it: with the stripe released in between, a revert of that repair
	// lifted the lock in the gap, the claim found no repair lock, and the
	// person's new value was left unlocked (CLAIM-LOCK-RACE). Held, the revert's
	// lift lands before the whole apply or after the claim; and a lift that
	// landed after guardedApplyWith read the locks but before the stripe was
	// taken is re-locked as the person by ClaimRepairLocksLocked.
	var claimStripe func(committed *database.Book)
	if len(claimedLocks) > 0 {
		claimStripe = func(committed *database.Book) {
			changedLocks := handPickedChangedLocks(claimedLocks, before, book, committed, credits)
			if cerr := database.ClaimRepairLocksLocked(mfs.db, id, changedLocks); cerr != nil {
				applyMarkerLog.Error("hand-picked apply: repair locks not claimed; reverting that repair may lift them id=%s fields=%v error=%s",
					logger.SanitizeLogValue(id), changedLocks, logger.SanitizeLogValue(cerr.Error()))
			}
		}
	}
	updatedBook, updateErr := mfs.commitApplyUnderStripe(id, before, book, credits, historySource, opts.BatchID, commitGuard, claimStripe)
	if updatedBook == nil {
		return nil, updateErr
	}
	// An owner-reviewed apply went through past legs the certainty gate
	// refused, and its change history is the only record to audit or revert
	// it from. When that history did not land, the error is returned with the
	// response (below) so the op reports and counts it. History is written
	// after the commit, so the write itself stands; the rest of this apply
	// still runs so the book is not left half-applied.
	// An owner replace (OwnerReplace) or a nightly rank upgrade (RankUpgrade)
	// overwrote filled fields, and its history
	// is likewise the only way to revert it, so it gets the same guarantee.
	var historyErr error
	if opts.requiresHistory() && updateErr != nil {
		historyErr = fmt.Errorf("%s apply of %s: change history not recorded: %w", opts.historyKind(), id, updateErr)
	}

	// Check whether any other book already carries the same hash — if so,
	// emit a dedup candidate so the user can review the potential duplicate.
	// The apply itself has already succeeded, so a failed duplicate check is
	// logged at Error level and does not fail the apply: the next apply of any
	// book in the cluster re-runs the election, and nothing was demoted here.
	if book.MetadataSourceHash != nil && !opts.SkipHashElection {
		if err := mfs.checkMetadataSourceHashDuplicates(id, *book.MetadataSourceHash); err != nil {
			slog.Error("MATCH-4 auto-merge skipped: primary election aborted on a read error; no book was demoted",
				"id", logger.SanitizeLogValue(id), "hash", *book.MetadataSourceHash, "error", logger.SanitizeLogValue(err.Error()))
		}
	}

	// Persist fetched values for provenance tracking. This is the full candidate,
	// including locked fields that were NOT applied: the state row's fetched_value
	// is "what the provider said", the override is what the user said, and the
	// UI shows both side by side.
	//
	// BookRowOnly: every write below this point is outside the change
	// history, so an apply that must be undone whole by its history batch
	// skips them all (see ApplyOptions.BookRowOnly).
	if opts.BookRowOnly {
		return &FetchMetadataResponse{
			Message:             "metadata candidate applied",
			Book:                updatedBook,
			Source:              candidate.Source,
			SkippedLockedFields: skippedLocked,
		}, historyErr
	}
	mfs.persistFetchedMetadata(id, fetched)

	// An Audible explicit mark covers the other copies of the same work.
	mfs.spreadExplicitToGroup(updatedBook)

	// Generate segment titles (fast, DB-only)
	if err := mfs.generateSegmentTitles(id, updatedBook.Title); err != nil {
		slog.Warn("generate segment titles failed for", "id", logger.SanitizeLogValue(id), "error", err)
	}

	// Cover art is downloaded in the BACKGROUND — see pendingCover below.
	//
	// It used to run inline, with a comment calling it a "fast network fetch".
	// Measured on production 2026-08-15, applying metadata to one book: the
	// request took 6.44s end to end and ~4s of that was this download. Everything
	// else the apply path does (tags, rename, write-back) was already backgrounded
	// through the file-IO pool, so this single call was the majority of the wait
	// a user sees after clicking Apply.
	//
	// The response no longer carries the final local cover_url. That is the
	// deliberate trade: the caller gets the book back immediately and the cover
	// appears a moment later. FetchMetadataResponse.PendingCoverURL has existed
	// (documented as "set by ApplyMetadataCandidate for background download")
	// since before this change but was never set or read by anything — the idea
	// predates the measurement; only the wiring was missing.
	pendingCover := ""
	if meta.CoverURL != "" && libroot.Dir() != "" {
		pendingCover = meta.CoverURL
	}

	// A book still missing an ASIN or ISBN goes to metafetch.asin-backfill
	// (Audible only); the apply itself never writes an ASIN from a search.
	// No nil check: the guard above already rejected a nil book, and this one
	// sitting AFTER an unguarded updatedBook.Title deref was what staticcheck
	// flagged (SA5011) -- it implied a nil was possible at a point that would
	// already have panicked.
	mfs.queueIdentifierBackfill(id, updatedBook)

	// Tag the book with metadata:source:* and metadata:language:*
	// as system-applied provenance tags. Uses the singleton
	// helpers so a no-op re-apply of the same source/language is
	// a true no-op at the tag layer (no wasted writes). Done after
	// UpdateBook so a failed update never leaves stale tags behind.
	mfs.ApplyMetadataSystemTags(id, candidate.Source, meta.Language)

	// Apply provider category tags (Audible category ladders, Google Books
	// categories). These are additive enrichment — they are not controlled by
	// the fields allowlist and do not fail the apply if a tag write errors. The
	// tag source names the provider: it was hard-coded "audible_category" when
	// Audible was the only source that populated CategoryTags.
	tagSource := metadata.CategoryTagSource(candidate.Source)
	for _, tag := range candidate.CategoryTags {
		if err := mfs.db.AddBookTagWithSource(id, tag, tagSource); err != nil {
			slog.Warn("failed to apply category tag to book", "value", logger.SanitizeLogValue(tag), "id", logger.SanitizeLogValue(id), "error", err)
		}
	}

	// Intentionally keep the metadata fetch cache after apply. The cached
	// API results are still valid — the TTL (MetadataFetchCacheTTLDays)
	// governs when re-fetches happen. Wiping here would force every
	// subsequent scan to hit the external API again.

	return &FetchMetadataResponse{
		Message:             "metadata candidate applied",
		Book:                updatedBook,
		Source:              candidate.Source,
		PendingCoverURL:     pendingCover,
		SkippedLockedFields: skippedLocked,
	}, historyErr
}

// DownloadPendingCover fetches a candidate's cover art and points the book at
// the local copy. Intended to run in the background off the request path — see
// the comment in ApplyMetadataCandidate for why.
//
// Safe to call with an empty URL (no-op) and safe to call concurrently for
// different books; the cover is written to a per-book path.
func (mfs *Service) DownloadPendingCover(bookID, coverURL string) {
	mfs.saveCover(bookID, coverURL, true)
}

// downloadAutoFetchCover is DownloadPendingCover for auto-fetch: a book that
// already has a local cover keeps it, and the fetched cover is downloaded only
// when there is none. That is auto-fetch's behaviour before 2026-09-12, when
// it called metadata.DownloadCoverArt (since deleted; it returned an
// existing file untouched); the apply-writes change had briefly routed it through the
// replace path too. Nobody picked a new cover on this path, so a provider's
// first result must not overwrite one the user chose. An explicit apply
// (DownloadPendingCover) still replaces.
func (mfs *Service) downloadAutoFetchCover(bookID, coverURL string) {
	mfs.saveCover(bookID, coverURL, false)
}

// saveCover is the body of DownloadPendingCover (replace) and
// downloadAutoFetchCover (!replace, which keeps an existing cover file).
func (mfs *Service) saveCover(bookID, coverURL string, replace bool) {
	if bookID == "" || coverURL == "" || libroot.Dir() == "" {
		return
	}

	coverPath := ""
	if !replace {
		coverPath = metadata.CoverPathForBook(libroot.Dir(), bookID)
	}
	if coverPath != "" {
		slog.Info("auto-fetch: book already has a local cover; kept it", "path", logger.SanitizeLogValue(coverPath), "id", logger.SanitizeLogValue(bookID))
	} else {
		// ReplaceCoverArt always fetches: the since-deleted DownloadCoverArt
		// returned an existing cover file untouched, so a book that already had
		// a cover kept the old image forever on an explicit apply.
		// ReplaceCoverArt writes a temp file and renames it over the old one only
		// once the new image is complete, so a failed download leaves the old
		// cover in place. (On the auto-fetch path no cover exists here.)
		download := metadata.ReplaceCoverArt
		if mfs.coverDownload != nil {
			download = mfs.coverDownload
		}
		var err error
		coverPath, err = download(coverURL, libroot.Dir(), bookID)
		if err != nil {
			slog.Warn("background cover art download failed", "id", logger.SanitizeLogValue(bookID), "error", logger.SanitizeLogValue(err.Error()))
			return
		}
		slog.Info("cover art saved to", "path", logger.SanitizeLogValue(coverPath), "id", logger.SanitizeLogValue(bookID))
	}

	// Set only cover_url, on the row as it stands under the book's write
	// stripe: the apply path and the background file-IO job both write this
	// row, and a whole-struct UpdateBook of an earlier read would silently
	// revert whatever landed in between. The download above runs before the
	// lock is taken.
	localCoverURL := "/api/v1/covers/local/" + filepath.Base(coverPath)
	updated, err := mfs.db.ModifyBook(bookID, func(row *database.Book) error {
		row.CoverURL = &localCoverURL
		return nil
	})
	if err != nil {
		slog.Warn("background cover art: failed to update cover_url", "id", logger.SanitizeLogValue(bookID), "error", logger.SanitizeLogValue(err.Error()))
		return
	}
	if updated == nil {
		slog.Warn("background cover art: book vanished before cover_url update", "id", logger.SanitizeLogValue(bookID))
	}
}

// appendOwnerReviewedNote records one owner-reviewed override on the book's
// version notes: "owner_reviewed <UTC time>: <overridden reasons>". Unlike
// appendMetadataVersionNote it never deduplicates: each override is a
// separate decision and must stay visible, not collapse into the first.
func appendOwnerReviewedNote(book *database.Book, overridden string, at time.Time) {
	line := "owner_reviewed " + at.UTC().Format(time.RFC3339) + ": " + overridden
	if book.VersionNotes == nil || strings.TrimSpace(*book.VersionNotes) == "" {
		book.VersionNotes = &line
		return
	}
	notes := strings.TrimSpace(*book.VersionNotes) + "\n" + line
	book.VersionNotes = &notes
}

func appendMetadataVersionNote(book *database.Book, marker string) {
	if book.VersionNotes != nil && strings.Contains(*book.VersionNotes, marker) {
		return
	}
	if book.VersionNotes == nil || strings.TrimSpace(*book.VersionNotes) == "" {
		book.VersionNotes = &marker
		return
	}
	notes := strings.TrimSpace(*book.VersionNotes) + "\n" + marker
	book.VersionNotes = &notes
}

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
// first: an eligible copy, then the better content tier. The final
// tie-break is the pre-2026-09-24 rule: most book_files, then the earliest
// created_at (nil last), then the lowest id so the answer is deterministic.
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
// Every read the election depends on is completed BEFORE any book is
// demoted, and a failure on any of them aborts the whole cluster with an
// error and no write. Until 2026-09-11 a GetBookFiles error was scored as
// zero files — the same score a book with no files gets — so a transient
// read error on the book that actually had the most files made it lose the
// election, and every other book in the cluster (itself included) was then
// demoted to a primary chosen on bad data, with no log line saying why.
func (mfs *Service) checkMetadataSourceHashDuplicates(bookID, hash string) error {
	matches, err := mfs.db.GetBooksByMetadataSourceHash(hash)
	if err != nil {
		return fmt.Errorf("MATCH-4 metadata-source-hash lookup for book %s: %w", bookID, err)
	}

	// Build the full set of non-merged books sharing this hash; ensure bookID is included.
	allMap := make(map[string]database.Book, len(matches)+1)
	for _, b := range matches {
		allMap[b.ID] = b
	}
	if _, ok := allMap[bookID]; !ok {
		self, err := mfs.db.GetBookByID(bookID)
		if err != nil {
			return fmt.Errorf("MATCH-4 load book %s for the primary election: %w", bookID, err)
		}
		if self != nil {
			allMap[bookID] = *self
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
	// Copied out before the sort below reorders cands.
	primaryID, survivorUnit := cands[best].book.ID, cands[best].unit

	sort.Slice(cands, func(i, j int) bool { return cands[i].book.ID < cands[j].book.ID })
	for i := range cands {
		c := &cands[i]
		if c.unit == survivorUnit {
			continue
		}
		id := c.book.ID
		if err := mfs.db.FlagMetadataHashDuplicate(primaryID, id); err != nil {
			match4Log.Warn("MATCH-4 failed to flag book %s as duplicate of %s: %s",
				logger.SanitizeLogValue(id), logger.SanitizeLogValue(primaryID), logger.SanitizeLogValue(err.Error()))
		} else {
			match4Log.Info("MATCH-4 auto-flagged book %s as merged into primary %s (hash %s)",
				logger.SanitizeLogValue(id), logger.SanitizeLogValue(primaryID), logger.SanitizeLogValue(hash))
		}
	}
	return nil
}

// ApplyMetadataSystemTags writes the metadata:source:* and
// metadata:language:* system tags for a book. Logs but doesn't
// propagate errors — tagging is provenance metadata, not part
// of the apply transaction, so a tag write failure shouldn't
// fail the apply itself.
func (mfs *Service) ApplyMetadataSystemTags(bookID, sourceName, language string) {
	sourceTag := MetadataSourceTag(sourceName)
	if sourceTag != "" {
		if err := database.EnsureSingletonBookTag(
			mfs.db, bookID, "metadata:source:", sourceTag, "system",
		); err != nil {
			slog.Warn("failed to tag book with", "id", logger.SanitizeLogValue(bookID), "value", logger.SanitizeLogValue(sourceTag), "error", err)
		}
	}
	langTag := MetadataLanguageTag(language)
	if langTag != "" {
		if err := database.EnsureSingletonBookTag(
			mfs.db, bookID, "metadata:language:", langTag, "system",
		); err != nil {
			slog.Warn("failed to tag book with", "id", logger.SanitizeLogValue(bookID), "value", logger.SanitizeLogValue(langTag), "error", err)
		}
	}
}

// MarkNoMatch marks a book as having no metadata match.
func (mfs *Service) MarkNoMatch(id string) error {
	// One field, set on the row under the book's write stripe, so a concurrent
	// writer's change is not reverted by a whole-struct replace.
	status := "no_match"
	updated, err := mfs.db.ModifyBook(id, func(row *database.Book) error {
		row.MetadataReviewStatus = &status
		return nil
	})
	if err != nil {
		return err
	}
	if updated == nil {
		return fmt.Errorf("audiobook not found")
	}
	return nil
}

// ExistingLibraryCopyOfFile is the single-book organize preview's and apply's
// resolver (organizer.LibraryCopyResolver). It never creates a copy. It is
// existingLibraryCopy -- the same RootDir / protected-path gates and the same
// clean-sibling rules the metadata apply uses -- with one more condition: the
// sibling must be a copy of THIS book's file (organizer.IsLibraryCopyOf).
//
// The apply accepts any clean sibling under root as the row to write, because
// it writes metadata. Organize moves files, and a version group can hold a
// different edition: resolving an iTunes m4b to the group's mp3 edition would
// rename the mp3 in place and never give the m4b its own copy. So a protected
// book whose only library sibling is another edition answers ok=false here,
// and organize copies the book itself, as it did before this resolver existed.
//
// Until 2026-09-30 organize always ran on the original, and its same-hash
// check reported the book's own library copy as a foreign duplicate
// ("duplicate file already organized at ...") and filed a dedup candidate
// pairing the two.
//
// retired is the third answer: a protected book whose only same-file library
// copy is retired (merged away; the lookup already omits trashed rows) has no
// LIVE copy, and the caller must not read that as "no copy yet, make one" --
// organizing the original would lay a second organized copy beside the merged
// one, whose own file is still on disk. ok is false and retired is the merged
// row, so organize can refuse and name it. It is nil whenever ok is true or
// there is no such row.
func (mfs *Service) ExistingLibraryCopyOfFile(book *database.Book) (libraryCopy *database.Book, ok bool, retired *database.Book) {
	if mfs == nil || book == nil {
		return book, true, nil
	}
	accept := func(sib *database.Book) bool { return organizer.IsLibraryCopyOf(book, sib) }
	r := mfs.readImportRoots()
	if cp, found := mfs.existingLibraryCopyMatchingIn(r, book, accept); found {
		return cp, true, nil
	}
	return nil, false, mfs.retiredLibrarySiblingMatchingIn(r, book, accept)
}

// existingLibraryCopy resolves the row file work may touch WITHOUT creating
// anything. ok=false means book is protected (iTunes/import) and has no usable
// library copy; ensureLibraryCopy then creates one, and the auto-fetch path
// (existingCopyOnly) skips the file work instead.
func (mfs *Service) existingLibraryCopy(book *database.Book) (*database.Book, bool) {
	return mfs.existingLibraryCopyMatching(book, nil)
}

// existingLibraryCopyMatching is existingLibraryCopy with an extra sibling
// filter; nil accepts every clean library sibling (the apply's rule).
func (mfs *Service) existingLibraryCopyMatching(book *database.Book, accept func(*database.Book) bool) (*database.Book, bool) {
	return mfs.existingLibraryCopyMatchingIn(mfs.readImportRoots(), book, accept)
}

// existingLibraryCopyMatchingIn is existingLibraryCopyMatching with every
// protected-path decision made from the import-path read r.
func (mfs *Service) existingLibraryCopyMatchingIn(r *importRootsRead, book *database.Book, accept func(*database.Book) bool) (*database.Book, bool) {
	root := libroot.Dir()
	if root == "" {
		return book, true // no library configured
	}
	if pathUnderRoot(book.FilePath, root) {
		return book, true // already in library
	}
	if !mfs.isProtectedPathIn(r, book.FilePath) {
		return book, true // not protected, safe to modify
	}
	if sib := mfs.librarySiblingMatchingIn(r, book, accept); sib != nil {
		slog.Info("using existing library copy for protected book", "siblingID", sib.ID, "bookID", book.ID)
		return sib, true
	}
	return nil, false
}

// librarySibling returns a version-group sibling that is a real library copy:
// its book path is under root_dir AND none of its present book_file rows point
// into a protected tree. The second check is new. A sibling whose book path
// was under the library while a file row still pointed into the iTunes tree
// used to be handed back as "the library copy", and the apply pipeline then
// renamed every one of its rows -- including the iTunes file.
func (mfs *Service) librarySibling(book *database.Book) *database.Book {
	return mfs.librarySiblingMatching(book, nil)
}

// librarySiblingMatching is librarySibling restricted to siblings accept
// admits (nil admits all). The filter runs before the protected-file-row
// check, so a rejected edition costs no book_file read.
func (mfs *Service) librarySiblingMatching(book *database.Book, accept func(*database.Book) bool) *database.Book {
	return mfs.librarySiblingMatchingIn(mfs.readImportRoots(), book, accept)
}

// librarySiblingMatchingIn is librarySiblingMatching with its protected-file-row
// check made from the import-path read r.
//
// A RETIRED sibling (merged away; GetBooksByVersionGroup already omits trashed
// rows) is never the library copy: file work on it is refused as retired, so
// handing it back made the job fail even when a live copy sat behind it. sortVersions
// puts the primary flag first, and a merged row keeps its flag, so a merged
// primary routinely sorts ahead of the live copy. The lookup skips it and goes
// on to the next sibling; retiredLibrarySiblingIn finds what it skipped, for the
// one caller that must not create a second copy beside it.
func (mfs *Service) librarySiblingMatchingIn(r *importRootsRead, book *database.Book, accept func(*database.Book) bool) *database.Book {
	return mfs.qualifyingLibrarySiblingIn(r, book, accept, false)
}

// retiredLibrarySiblingIn returns a RETIRED version sibling that would be
// book's library copy but for being retired: under root_dir with no protected
// file row. Nil when there is none. resolveLibraryCopy asks it when the lookup
// found no live copy, so it can refuse to make a second organized copy of a book
// whose copy was merged away.
func (mfs *Service) retiredLibrarySiblingIn(r *importRootsRead, book *database.Book) *database.Book {
	return mfs.retiredLibrarySiblingMatchingIn(r, book, nil)
}

// retiredLibrarySiblingMatchingIn is retiredLibrarySiblingIn restricted to the
// siblings accept admits (nil admits all), the filter the organize resolver
// narrows the live lookup with (a copy of THIS book's file).
func (mfs *Service) retiredLibrarySiblingMatchingIn(r *importRootsRead, book *database.Book, accept func(*database.Book) bool) *database.Book {
	return mfs.qualifyingLibrarySiblingIn(r, book, accept, true)
}

// qualifyingLibrarySiblingIn is the one scan behind both lookups: the first
// version-group sibling that is a library copy (under root_dir, accepted, no
// protected file row) and whose retired state is wantRetired.
func (mfs *Service) qualifyingLibrarySiblingIn(r *importRootsRead, book *database.Book, accept func(*database.Book) bool, wantRetired bool) *database.Book {
	if book.VersionGroupID == nil || *book.VersionGroupID == "" {
		return nil
	}
	siblings, ok := mfs.versionGroupSiblings(book, "library-copy lookup")
	if !ok {
		return nil
	}
	for i := range siblings {
		sib := &siblings[i]
		if sib.ID == book.ID || !pathUnderRoot(sib.FilePath, libroot.Dir()) {
			continue
		}
		if sib.IsRetired() != wantRetired {
			continue
		}
		if accept != nil && !accept(sib) {
			continue
		}
		if p := mfs.firstProtectedFileRowIn(r, sib.ID); p != "" {
			slog.Warn("version sibling under root_dir still has a file row under a protected path; not using it as the library copy",
				"siblingID", sib.ID, "bookID", book.ID, "protected_path", p)
			continue
		}
		return sib
	}
	return nil
}

// versionGroupSiblings lists book's version group for a caller that can carry
// on without it: write-back to sibling copies skips them, and the library-copy
// lookup returns no sibling (the apply then declines a protected book). A read
// error is logged, not swallowed. Until 2026-09-12 both callers dropped it with
// no trace, so an unreadable group looked exactly like a group with no
// siblings. ok is false when the group could not be read.
func (mfs *Service) versionGroupSiblings(book *database.Book, purpose string) ([]database.Book, bool) {
	siblings, err := mfs.db.GetBooksByVersionGroup(*book.VersionGroupID)
	if err != nil {
		slog.Warn("could not read version group; continuing without its siblings",
			"purpose", purpose, "bookID", book.ID, "versionGroupID", *book.VersionGroupID, "error", err)
		return nil, false
	}
	return siblings, true
}

// firstProtectedFileRow returns the first present book_file path of bookID
// that lies under a protected tree, or "". A listing error returns "" (the
// sibling stays usable): every file-touching leg re-checks each path itself
// -- the rename leg through dropProtectedRenameEntries, the embed and tag legs
// through their own isProtectedPath checks -- so this is the second line of
// defence, and refusing the sibling on a transient read error would make the
// user-initiated apply create a duplicate library copy.
func (mfs *Service) firstProtectedFileRow(bookID string) string {
	return mfs.firstProtectedFileRowIn(mfs.readImportRoots(), bookID)
}

// firstProtectedFileRowIn is firstProtectedFileRow with its checks made from the
// import-path read r.
func (mfs *Service) firstProtectedFileRowIn(r *importRootsRead, bookID string) string {
	files, err := mfs.db.GetBookFiles(bookID)
	if err != nil {
		slog.Warn("could not list a version sibling's files to check for protected rows", "bookID", bookID, "error", err)
		return ""
	}
	for _, bf := range files {
		if !bf.Missing && mfs.isProtectedPathIn(r, bf.FilePath) {
			return bf.FilePath
		}
	}
	return ""
}

// autoFetchHasLibraryCopy reports whether auto-fetch may do file work for
// book: only when a library copy ALREADY exists under root_dir, either the
// book itself or a clean version sibling of a protected book. Auto-fetch never
// creates a library copy (owner decision, 2026-09-12): the iTunes importer and
// the organize pass reach it for books nobody asked to copy.
func (mfs *Service) autoFetchHasLibraryCopy(book *database.Book) bool {
	root := libroot.Dir()
	if root == "" {
		return false
	}
	if pathUnderRoot(book.FilePath, root) {
		return true
	}
	return mfs.isProtectedPath(book.FilePath) && mfs.librarySibling(book) != nil
}

// composeCommitGuards runs each non-nil guard in order on the fresh row and
// returns the first refusal; nil when every guard is nil.
func composeCommitGuards(guards ...func(*database.Book) error) func(*database.Book) error {
	var live []func(*database.Book) error
	for _, g := range guards {
		if g != nil {
			live = append(live, g)
		}
	}
	if len(live) == 0 {
		return nil
	}
	return func(fresh *database.Book) error {
		for _, g := range live {
			if err := g(fresh); err != nil {
				return err
			}
		}
		return nil
	}
}
