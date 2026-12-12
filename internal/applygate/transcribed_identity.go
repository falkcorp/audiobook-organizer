// file: internal/applygate/transcribed_identity.go
// version: 1.7.1
// guid: fedfaa92-fca3-4c73-b38b-25f4b0426918
// last-edited: 2026-12-12

package applygate

import (
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// TranscribedSearch tells the gate that a candidate was found by searching
// the book's transcribed (audio intro) title rather than its stored title.
// The batch candidate fetch does that for a book whose stored title is empty,
// a placeholder or a chapter number (metabatch.ResolveCandidateSearchQueryMemo),
// and the gate then has nothing on the book row to confirm the candidate by:
// the title check compares against "" or "Chapter 3" and refuses, and a
// cache row hashed with the transcribed query reads as identity_stale.
//
// The caller fills it only from facts it holds, never from the candidate:
// the cached-apply path from the cache row's hash
// (metafetch.Service.CachedQueryMatchesIdentity), the op-result path from the
// query the fetch recorded (CandidateResult.SearchQuery/SearchQuerySource).
type TranscribedSearch struct {
	// Query is the transcribed title the provider search asked. Empty: the
	// candidate was not found by a transcribed-title search.
	Query string
	// Author is the author heard in the same transcription as Query
	// (metabatch.CandidateSearchQuery.Author: the book's or its first file's
	// TranscribedAuthor), "" when none was heard. A candidate must match it as
	// well as the title (TranscribedSearchConfirms).
	Author string
	// Source is where Query came from (a metabatch.SearchQuerySource* value),
	// carried into the recorded evidence.
	Source string
	// ExplainsStaleIdentity: the caller proved the candidate's cache row was
	// fetched for (Query, the book's current author) -- it differs from the
	// book's own identity in the query ONLY. Without that proof an
	// identity_stale error is never lifted.
	ExplainsStaleIdentity bool
	// FirstFilePath is the path of the book's first present file in play
	// order (metabatch.FirstPresentFilePath), "" when the caller has none.
	// The lift refusal reads the book's work folder from it; without it the
	// book's own FilePath is used, which for a multi-file book is a
	// directory (metadata.WorkFolderTitle handles both).
	FirstFilePath string
	// OwnTitleSearchable: the book has a stored title of its own that a
	// provider would be asked as-is (metabatch.OwnTitleSearchable). The
	// transcript is then the batch fetch's primary query by the owner's ruling
	// (2026-11-29), not a stand-in for a title the book lacks, and it must
	// never loosen the gate for such a book:
	//
	//   - it lifts no title check (applyTranscribedTitle is skipped): a
	//     candidate the stored title refuses stays refused, so a file filed
	//     under another book's title is review-only;
	//   - it explains a stale row identity only for a candidate the stored
	//     title itself agrees with (the own-title stand-in's find, which the
	//     row's transcript-hashed identity would otherwise hide), or one that
	//     confirms the transcription -- and the latter then still meets the
	//     unlifted title check.
	//
	// False (a book with no usable title) keeps the earlier behaviour exactly.
	OwnTitleSearchable bool
}

// TranscribedSearchConfirms reports whether candidate c matches the
// transcription it was found by, title AND author. It is the whole rule the
// unattended score leg uses (TranscriptionConfirms), applied to ts instead of
// the book's own transcribed fields: origin/main's util.MainTranscriptionMatch
// (normalized title equality; a heard author longer than 3 characters must
// appear in the candidate's author) AND the shared title matcher
// (util.TitleAgrees with the candidate's series position), so it is never
// looser than main. A provider's fuzzy answer to the query -- "Planet Hulk:
// Gladiator" for "Planet Hulk" -- does not match, and neither does the right
// title by another author ("X, by A" heard, candidate "X" by B).
func TranscribedSearchConfirms(ts TranscribedSearch, c *metafetch.MetadataCandidate) bool {
	q := strings.TrimSpace(ts.Query)
	if c == nil || q == "" || strings.TrimSpace(c.Title) == "" {
		return false
	}
	if !util.MainTranscriptionMatch(c.Title, c.Author, q, strings.TrimSpace(ts.Author)).Confirms() {
		return false
	}
	return util.TitleAgrees(c.Title, c.SeriesPosition, q)
}

// TranscribedIdentityLifts reports whether ts lifts an identity_stale error
// for candidate c on book: the caller proved the cache row differs from the
// book in its query only (ts.ExplainsStaleIdentity), c matches the
// transcription (TranscribedSearchConfirms), and nothing on the book
// contradicts it (transcribedLiftRefusal). It is exactly the identity lift
// EvaluateTranscribed applies, exported for a caller that checks the cache
// identity without running the whole gate (the auto-match-transcribed apply),
// so the two can never disagree about a row.
func TranscribedIdentityLifts(book *database.Book, authors Authors, c *metafetch.MetadataCandidate, ts TranscribedSearch) bool {
	if ts.OwnTitleSearchable {
		// The caller here has no evidence verdict to pair the lift with, and a
		// transcription lifts no title check for a book with its own title, so
		// it lifts identity only for a candidate the stored title itself agrees
		// with (ownTitleAgrees). EvaluateTranscribed also lifts for a candidate
		// that confirms the transcription while the title check does not block
		// it; this narrower rule makes the callers that cannot evaluate that
		// (the maintenance auto-match) refuse where the gate would allow,
		// never the reverse.
		return ts.ExplainsStaleIdentity && strings.TrimSpace(ts.Query) != "" && ownTitleAgrees(book, c)
	}
	if !ts.ExplainsStaleIdentity || strings.TrimSpace(ts.Query) == "" || !TranscribedSearchConfirms(ts, c) {
		return false
	}
	return transcribedLiftRefusal(book, authors, c, ts) == ""
}

// applyTranscribedTitle revises the evidence leg's title check for a
// candidate whose title matches the transcribed title it was found by, and
// reports whether it changed anything.
//
// The query is the gate's own text (the book's transcription or folder name,
// sent to a provider), not a witness for the candidate, so it never makes the
// title AGREE. It raises a title check that has no evidence (a block because
// the stored title is "" or "Chapter 3" and the candidate is unrelated to it,
// or unknown because the book has no title or file name) to NEUTRAL at most,
// and a neutral title applies only with a runtime that agrees (tally). That is
// the same rule every other partial title is under, with no special case. A
// title check that already agreed or is already neutral is left alone.
//
// Three blocks are never lifted:
//
//   - a conflict between the two title fields ("Hush: Part 1" stored,
//     "Hush: Part 2" candidate; CheckResult.fieldBlock), whatever the query
//     or the audio says: a transcription that contradicts the stored title is
//     a case for owner review, not unattended apply;
//   - a candidate whose title is the series name, the title check's hard block
//     (an intro announcing "Batman" names no volume);
//   - a book whose folder names a different work than the transcription, which
//     is evidence against the transcription, not a missing title.
//
// The last two are transcribedLiftRefusal's; refusal is its answer, and when
// set a block is annotated with it and nothing is lifted.
//
// audioConfirmed: the book-level transcribed title already confirmed the
// candidate, which the transcription check counts as one agreement; the title
// check never adds a second one for the same fact.
func applyTranscribedTitle(ev *EvidenceVerdict, query, refusal string, audioConfirmed bool) bool {
	for i := range ev.Checks {
		ch := &ev.Checks[i]
		if ch.Name != "title" || ch.Outcome == OutcomeAgree || ch.Outcome == OutcomeNeutral {
			continue
		}
		if ch.fieldBlock {
			ch.Detail += "; not lifted by the transcribed title " + strconv.Quote(query) + ": the two titles conflict"
			return false
		}
		if refusal != "" {
			if ch.Outcome == OutcomeBlock {
				ch.Detail += "; not lifted by the transcribed title " + strconv.Quote(query) + ": " + refusal
			}
			return false
		}
		detail := "matches the transcribed title " + strconv.Quote(query) + " it was found by"
		if ch.Detail != "" {
			detail += " (stored title and path: " + ch.Detail + ")"
		}
		ch.Reason = ""
		ch.Outcome = OutcomeNeutral
		if audioConfirmed {
			ch.Detail = detail + "; counted once, under transcription"
		} else {
			ch.Detail = detail + "; the query is not a witness, so the runtime must confirm it"
		}
		ev.tally()
		return true
	}
	return false
}

// transcribedLiftRefusal returns why a transcribed-title match may not lift
// the title check, or "":
//
//   - the candidate's title is a series name (candidateTitleIsSeriesName):
//     "Discworld" heard and "Discworld" (series Discworld) returned;
//   - the book's work folder names a different work: an intro heard as
//     "Guards! Guards!" in ".../Terry Pratchett/Mort/" is a mis-filed file or
//     a mis-heard intro, and the gate cannot tell which. A folder that says
//     nothing (a placeholder or chapter folder, metadata.IsUnsearchableTitle)
//     or names one of the book's authors is no evidence either way.
//
// The work folder is metadata.WorkFolderTitle of ts.FirstFilePath when the
// caller read it, else of the book's own FilePath. A multi-file book's
// FilePath is the work folder itself (".../Terry Pratchett/Mort"); read as a
// file path it named "Terry Pratchett" or nothing, and the refusal never
// fired for it.
func transcribedLiftRefusal(book *database.Book, authors Authors, c *metafetch.MetadataCandidate, ts TranscribedSearch) string {
	if candidateTitleIsSeriesName(book, c) {
		return "the candidate's title " + strconv.Quote(c.Title) + " is the series name"
	}
	path := strings.TrimSpace(ts.FirstFilePath)
	if path == "" && book != nil {
		path = book.FilePath
	}
	folder, ok := metadata.WorkFolderTitle(path)
	if !ok || metadata.IsUnsearchableTitle(folder) {
		return ""
	}
	query := ts.Query
	for _, a := range authors {
		// The same person test as metabatch's heading check
		// (authorjunk.SamePersonName): "Roiphe, Anne", "J.R.R. Tolkien".
		if authorjunk.SamePersonName(a, folder) {
			return ""
		}
	}
	if titleSim(query, folder) < 0.5 {
		return "the book's folder names " + strconv.Quote(folder)
	}
	return ""
}

// ownTitleAgrees reports whether the book's stored title and candidate c agree
// under the shared title matcher (util.TitleAgrees with the candidate's series
// position).
func ownTitleAgrees(book *database.Book, c *metafetch.MetadataCandidate) bool {
	return book != nil && c != nil && strings.TrimSpace(book.Title) != "" && util.TitleAgrees(c.Title, c.SeriesPosition, book.Title)
}
