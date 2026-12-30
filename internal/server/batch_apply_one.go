// file: internal/server/batch_apply_one.go
// guid: 4e91c082-77a3-4d16-b5f8-2c0a9e3d4671

package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// cachedApplyReader is the read side of cachedApplyService: what PLANNING a cached
// apply (planCachedApply and the transcription proofs it asks) reads from the
// metadata service. It writes nothing, so the dry run (previewService) and a native
// store can carry it without carrying an apply.
type cachedApplyReader interface {
	GetCachedCandidates(bookID string) (*metafetch.MetadataCandidateCache, bool, error)
	// ValidateCachedIdentityForBook is the identity leg of the bulk-apply gate:
	// the cache row must have been fetched for the book's current title/author.
	// liveAuthors is database.LiveBookAuthorNames for the book.
	ValidateCachedIdentityForBook(entry *metafetch.MetadataCandidateCache, book *database.Book, liveAuthors []string) error
	// CachedQueryMatchesIdentity reports whether the row was fetched for
	// query (a transcribed stand-in title) and the book's current author:
	// the proof that lets the gate accept a transcription-found candidate
	// (cachedTranscribedSearch).
	CachedQueryMatchesIdentity(entry *metafetch.MetadataCandidateCache, book *database.Book, liveAuthors []string, query string) bool
}

// cachedApplyService is the narrow slice of *metafetch.Service that applying one
// cached candidate needs. It exists so the per-book logic can be tested against
// fakes without standing up a Server — the four regression tests that used to
// drive this through the HTTP handler now drive applyCachedCandidateForBookTimed
// directly, so the behaviour they pin is still the behaviour production runs.
//
// That equivalence is the whole point of the interface. Before this extraction
// the logic lived inline in the gin handler; moving it to a background op
// without extracting it would have left the tests exercising a code path
// production no longer used.
type cachedApplyService interface {
	cachedApplyReader
	// ApplyMetadataCandidateWithOptions is ApplyMetadataCandidateWithOptions; opts records
	// an owner-reviewed override of the certainty gate in the change history.
	ApplyMetadataCandidateWithOptions(id string, candidate metafetch.MetadataCandidate, fields []string, opts metafetch.ApplyOptions) (*metafetch.FetchMetadataResponse, error)
	// There is deliberately no cache-invalidation method here. The apply
	// used to delete the book's cached candidates after every write, the
	// candidate it had just applied included, so an auto-apply that did not
	// mark the book applied left it with neither a status nor a candidate.
	// When the apply changes the book's title or author the store marks the
	// row Stale (database candidateSearchIdentityChanged); the row is not
	// deleted. Otherwise it still answers for the book and stays.
	// FinishApplyFileWork is the shared file-side sequel to an apply: cover
	// download, file I/O, and a tag write that happens exactly once.
	// checkpoint, when non-nil, is the caller's scan stand-down check, re-run
	// before each file-writing step; nil means the caller holds none.
	FinishApplyFileWork(ctx context.Context, id, pendingCoverURL string, fileIO, writeTags bool, intent metafetch.FetchIntent, checkpoint func() error) error
	// FinishApplyFileWorkTimed is FinishApplyFileWork recording its phases
	// into pt and logging the per-book "apply phase durations" line.
	FinishApplyFileWorkTimed(ctx context.Context, id, pendingCoverURL string, fileIO, writeTags bool, intent metafetch.FetchIntent, checkpoint func() error, pt *metafetch.ApplyPhaseTimings) error
	// RenamePreflight reports, before anything is written, that the write-back
	// rename following an apply of candidate is known to fail (wrapping
	// metafetch.ErrApplyFileWorkWouldFail). See applySkipFileWorkWouldFail.
	RenamePreflightWithOptions(id string, candidate metafetch.MetadataCandidate, fields []string, opts metafetch.ApplyOptions) error
}

// searchQueryResolverReader is what metabatch.ResolveCandidateSearchQueryMemo
// reads besides the book itself.
type searchQueryResolverReader interface {
	// BookDirLister: the resolver reads the other rows in a book's folder
	// (metabatch.SkipKindSiblingPart).
	database.BookDirLister
	// authority.Reader: the resolver refuses a title that is a known
	// person's name (the authority lists).
	authority.Reader
}

// bookReader reads the book the gate judges the candidate against, its file
// rows and its author credits: the gate's runtime check compares the
// canonical runtime (database.LoadBookRuntime, the sum over the files), never
// Book.Duration, and its author checks compare the LIVE authors
// (database.LiveBookAuthorNames), never the Book.Author snapshot.
type bookReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	manualOnlyReader
	database.BookAuthorReader
	searchQueryResolverReader
	// RejectedCandidateReader feeds the gate's owner-rejected leg
	// (applygate.LoadRejections): the same store the reject handler writes.
	metafetch.RejectedCandidateReader
	// SettingReader serves the transcript-first ladder's rollback flag
	// (batchPrimaryQuery): the apply paths must resolve the same primary
	// query the fetch did, flag off included.
	metabatch.SettingReader
	sameRecordReader
}

// manualOnlyReader feeds the owner-manual-only guard (bulkManualOnlyGuard) the
// book's series name and its franchise tags.
type manualOnlyReader interface {
	GetSeriesByID(id int) (*database.Series, error)
	GetBookTagsDetailed(bookID string) ([]database.BookTag, error)
}

// sameRecordReader finds the books that already hold a candidate's record.
type sameRecordReader interface {
	GetBookIDsByISBNASIN(isbn10, isbn13, asin string) ([]string, error)
	GetBooksByMetadataSourceHash(hash string) ([]database.Book, error)
}

// couldMerge reports whether applying c to book could leave two entries with
// one record, which the apply then merges (metafetch MATCH-4): another live
// book outside its version group carries the ASIN, was applied from the same
// record or from the one book was applied from before (an apply that keeps the
// book's title keeps that older hash, and merges on it), or would take the
// same match in this batch. What it cannot read, or a
// call with no batch index, counts as yes.
func couldMerge(books bookReader, book *database.Book, c *metafetch.MetadataCandidate, claims *applygate.ClaimIndex) bool {
	asin := strings.TrimSpace(c.ASIN)
	hash := metafetch.CandidateSourceHash(*c)
	if claims == nil || asin == "" || hash == "" {
		return true
	}
	others := claims.OtherClaimants(book.ID, c)
	for _, a := range slices.Compact([]string{asin, strings.ToUpper(asin)}) {
		ids, err := books.GetBookIDsByISBNASIN("", "", a)
		if err != nil {
			return true
		}
		others = append(others, ids...)
	}
	hashes := []string{hash}
	if book.MetadataSourceHash != nil && *book.MetadataSourceHash != "" && *book.MetadataSourceHash != hash {
		hashes = append(hashes, *book.MetadataSourceHash)
	}
	for _, h := range hashes {
		applied, err := books.GetBooksByMetadataSourceHash(h)
		if err != nil {
			return true
		}
		for i := range applied {
			others = append(others, applied[i].ID)
		}
	}
	group := ""
	if book.VersionGroupID != nil {
		group = *book.VersionGroupID
	}
	for _, id := range others {
		if id == book.ID {
			continue
		}
		o, err := books.GetBookByID(id)
		if err != nil {
			return true
		}
		if o != nil && !o.IsRetired() && (group == "" || o.VersionGroupID == nil || *o.VersionGroupID != group) {
			return true
		}
	}
	return false
}

// bulkManualOnlyGuard builds the certainty gate's owner-manual-only input
// (applygate.ManualOnlyGuard) for a bulk planner: the store-backed half of
// the check, which the gate cannot do itself -- the book's series name, its
// author credits, its franchise tags and every book_file path
// (applygate.BulkManualOnlyGuard). A read failure goes in ReadErr, which the
// gate refuses as owner_manual_check_failed (hard, not overridable) -- never
// read as "not manual-only".
//
// rowApproval is a single review row the owner approved: one book, chosen by
// the owner, which is how the owner rule says these books ARE applied, so it
// gets no guard. Every other caller -- a review-page bulk button, a script,
// the preview, the batch-apply-candidates op -- is bulk.
//
// searchQuery is the query the candidate was found by (the op result's
// recorded query, or the cached path's current resolver answer), checked too:
// a stand-in the gate is not told about (a folder title) can still name the
// library.
func bulkManualOnlyGuard(books bookReader, book *database.Book, rowApproval bool, searchQuery string) applygate.ManualOnlyGuard {
	if rowApproval {
		return applygate.ManualOnlyGuard{}
	}
	return applygate.BulkManualOnlyGuard(applygate.ManualOnlyReaders{Files: books, Series: books, Authors: books, Tags: books}, book, searchQuery)
}

// applyOutcome is the result of applying one book's cached candidate.
type applyOutcome struct {
	Applied bool
	// Reason is set when Applied is false, using the batchSkip* vocabulary.
	Reason string
	Err    error
	// Gate is the certainty gate's verdict, set whenever the gate ran. When
	// Reason is applySkipGateBlocked, Gate.Reason says which leg refused.
	Gate *applygate.Verdict
	// OwnerReviewed is true when the gate refused but the owner's pinned
	// review overrode it (see applygate.OwnerReviewOverridable). Set on the
	// plan, so it is true whether or not a later step then refused the book.
	OwnerReviewed bool
	// OwnerReplace is true when the request asked a review-page bulk button
	// to replace existing values (metafetch.BulkApplyModeReplace) and this
	// book's review_bulk pin let it overwrite. Set only on an applied
	// outcome: a book that was not applied replaced nothing.
	OwnerReplace bool
	// WriteBackFailed is true when the metadata WAS applied to the database but
	// writing it into the audio files failed. Deliberately separate from
	// !Applied: the database change is real and durable, and reporting the book
	// as "not applied" would send someone re-applying work that succeeded.
	WriteBackFailed bool
	// HistoryFailed is true when an owner-reviewed apply WAS written but its
	// change history was not recorded (metafetch.ErrApplyHistoryIncomplete).
	// Applied stays true for the same reason as WriteBackFailed; the op counts
	// and logs it, because that history is the only record of the override.
	HistoryFailed bool
	// CoverErr is set when the metadata was applied but the new cover could not
	// be downloaded; the book keeps its previous one. Not a write-back failure.
	// errors.Is(CoverErr, metadata.ErrCoverNotFound) marks a dead link.
	CoverErr error
	// HistoryErr and WriteBackErr hold the error behind HistoryFailed and
	// WriteBackFailed respectively. Both can be set on one book (the history
	// write failed, then the file work failed too), so each flag keeps its own
	// error and Err joins them: before 2026-09-14 the write-back error
	// overwrote the history error in Err, and the owner lost the only signal
	// that the override had no record.
	HistoryErr   error
	WriteBackErr error
	// SkippedLocked lists the lock keys (database.UserLockableFields) the apply
	// left alone because the user has locked or overridden them. The apply
	// still counts as Applied -- every other field landed -- but an op summary
	// that said "applied" while a locked title was silently dropped would be
	// lying by omission, so the op counts and logs these.
	SkippedLocked []string
	// BookTitle / BookAuthor are the book as it was when the plan read it,
	// and Candidate the cached candidate the plan chose (nil when none was
	// reached). Carried only so the op log can say WHICH book got WHAT --
	// "book not applied" with a bare id was the whole trail before.
	BookTitle  string
	BookAuthor string
	Candidate  *metafetch.MetadataCandidate
	// Judged is what the gate read for this book, kept so the batch apply can
	// remember a structural refusal against exactly those inputs
	// (applyRefusalLedger). Nil on a plan that never reached the gate.
	Judged *applyRefusalInputs
}

// withPlan stamps the plan's book and candidate onto an outcome.
func (o applyOutcome) withPlan(plan cachedApplyPlan) applyOutcome {
	if plan.Book != nil {
		o.BookTitle = plan.Book.Title
		if plan.Book.Author != nil {
			o.BookAuthor = plan.Book.Author.Name
		}
	}
	o.Candidate = plan.Candidate
	o.Judged = plan.Judged
	return o
}

// Skip reason vocabulary, shared with the HTTP response shape in
// internal/server/handlers/metadata_cache.go.
const (
	applySkipNoCachedCandidates = "no_cached_candidates"
	applySkipDecodeFailed       = "decode_failed"
	applySkipApplyFailed        = "apply_failed"
	applySkipBookNotFound       = "book_not_found"
	// applySkipGateBlocked: the certainty gate (internal/applygate) refused the
	// candidate. The book is left untouched for manual review.
	applySkipGateBlocked = "gate_blocked"
	// applySkipFileWorkWouldFail: write-back was requested and the rename that
	// follows the apply is known to fail (metafetch.RenamePreflight). The apply
	// is refused so the database and the files never disagree; nothing was
	// written.
	applySkipFileWorkWouldFail = metafetch.ApplyRefusedReasonFileWorkWouldFail
	// applySkipStaleCandidate: the request pinned the candidate the owner was
	// looking at, and the top cached candidate is no longer that one (the cache
	// was refetched after the page loaded). Applying would put a record on the
	// book that nobody reviewed, so nothing is written.
	applySkipStaleCandidate = "stale_candidate"
	// applySkipMarkedNoMatch: the owner marked the book "no match" and nobody
	// picked this candidate, so an automatic apply leaves it alone. A
	// review-lane approval of the candidate (a hash-checked owner-review pin)
	// overrides the mark, as the single-book dialog does; the hashless owner
	// marker does not, since nobody was shown a candidate for that book. The
	// preview drops these books (excludedFromPreview).
	applySkipMarkedNoMatch = "marked_no_match"
	// applySkipAuthorsUnreadable: the book's live author credits (AuthorID
	// and the book_authors join) could not be read, so the certainty gate has
	// nothing true to judge the candidate's author against. Judging it as
	// authorless would LOOSEN the gate (no author to overwrite, so an unknown
	// runtime no longer blocks), so the book is refused and nothing written.
	applySkipAuthorsUnreadable = "authors_unreadable"
	// applySkipAlreadyApplied: the book's metadata has already been applied
	// (database.MetadataApplied: review status "matched" or
	// "audio_confirmed") and nobody approved this candidate for it as a single
	// review row. Nothing is written. Until 2026-10-05 an apply deleted the
	// book's cached candidates, so an applied book had nothing to apply and
	// fell out as no_cached_candidates; now the candidates stay, and without
	// this skip a bulk apply would apply every applied book again -- file
	// work, a tag write, an iTunes write-back and a history entry each time,
	// and in replace mode an overwrite of the owner's later edits. The preview
	// reports these rows as verdict "skipped", reason "already_applied".
	applySkipAlreadyApplied = "already_applied"
	// applySkipBookRetired: the book is retired (database.Book.IsRetired: in
	// the trash, or absorbed into another book) and nobody confirmed THIS book:
	// a row pin is the owner approving one book on its review row and still
	// applies; no pin, a review-page bulk pin and the hashless marker do not.
	// Nothing is written. The preview reports these rows as verdict "skipped",
	// reason "book_retired". Not recorded in the structural-refusal ledger: it is
	// not a gate refusal.
	applySkipBookRetired = "book_retired"
)

// refuseRetired is the retirement refusal both plan functions share, the one
// place the unattended applies decide a book is retired. owner is the row pin
// when the caller has one (planOpResultApply has none): only a single-row
// review pin lets a retired book through, because that click is the owner
// confirming one book (metafetch.CandidatePin.IsRowReview).
func refuseRetired(book *database.Book, cand *metafetch.MetadataCandidate, pin *metafetch.CandidatePin) (cachedApplyPlan, bool) {
	if !book.IsRetired() || metafetch.PinAllowsRetired(pin) {
		return cachedApplyPlan{}, false
	}
	return cachedApplyPlan{Book: book, Candidate: cand, Reason: applySkipBookRetired,
		Err: fmt.Errorf("book %s: %w", book.ID, metafetch.ErrBookRetired)}, true
}

// ownerRejectedAtApply is the gate verdict for an apply that
// metafetch.Service.ApplyMetadataCandidateWithOptions refused for the
// owner's rejection (err: ErrOwnerRejectedNotApplied, or
// ErrOwnerRejectionCheckFailed) after the plan's gate allowed it: the plan's
// verdict with the owner-rejected leg's refusal in front.
func ownerRejectedAtApply(planned *applygate.Verdict, err error) *applygate.Verdict {
	var v applygate.Verdict
	if planned != nil {
		v = *planned
	}
	v.Allowed = false
	v.Reason = applygate.ReasonOwnerRejected
	if errors.Is(err, metafetch.ErrOwnerRejectionCheckFailed) {
		v.Reason = applygate.ReasonOwnerRejectionCheckFailed
	}
	v.Detail = err.Error()
	return &v
}

// cachedApplyPlan is the decision for one book, made BEFORE anything is
// written. The real apply and the dry-run preview both come from
// planCachedApply, so the preview reports exactly the choice the apply makes.
type cachedApplyPlan struct {
	Book      *database.Book
	Candidate *metafetch.MetadataCandidate
	// Reason is empty when the plan is "apply"; otherwise an applySkip* value.
	Reason string
	Err    error
	Gate   *applygate.Verdict
	// OwnerReviewed: the gate refused, the request's pin matched, and every
	// refusing leg is one an owner review overrides. Reason is then "".
	OwnerReviewed bool
	// ReviewApproved: the owner clicked Apply on this ONE row in the review
	// lane (a pin with origin "row" that matched the top cached candidate),
	// whether the gate then passed or refused it. It makes the apply
	// overwrite (owner ruling 2026-09-14, "any row I approve overwrites").
	// A review-page BULK button (origin "review_bulk") lifts the gate like a
	// row (owner ruling 2026-09-27) but overwrites only when the request asks
	// for replace (BulkReplace); otherwise bulk applies stay fill-only (owner
	// decision A3#3). It is kept apart from
	// OwnerReviewed on purpose: OwnerReviewed records a GATE OVERRIDE in the
	// change history, and a row the gate passed overrode nothing.
	ReviewApproved bool
	// AllowRetired: the plan's pin is one that may write a retired book
	// (metafetch.PinAllowsRetired: a single review row). It becomes
	// ApplyOptions.AllowRetired, which the apply's own start and under-lock
	// checks read, so a book retired between this plan and the commit is
	// refused for every pin except this one, bulk "Replace existing" included.
	AllowRetired bool
	// DropAuthors are the current authors the owner chose to replace, taken
	// from a single row's pin only (metafetch.ApplyOptions.DropAuthors).
	DropAuthors []int
	// BulkReplace: the owner switched the review page's bulk toggle to
	// "Replace existing" (owner ruling 2026-09-27) and this book carries a
	// review_bulk pin (hash-checked or the hashless marker), so the bulk
	// apply overwrites filled fields and records an owner replace. Set only
	// by withBulkMode, which only the cached apply calls: the dry-run preview
	// and planOpResultApply never see a mode, so they never set it.
	BulkReplace bool
	// UnseenBulk: BulkReplace on the hashless marker. Nobody was shown the
	// candidate, so the overwrite keeps the automatic-apply guards
	// (metafetch.ApplyOptions.UnseenCandidate).
	UnseenBulk bool
	// Pinnable: the plan came from a path that accepts an owner-review pin
	// (planCachedApply). The op-results path (planOpResultApply) takes none,
	// so its dry run must never claim an owner review would apply a book.
	Pinnable bool
	// FolderReviewable: the plan is refused only because the candidate was
	// found by the book's work folder (identity_stale on the stand-in query),
	// which an owner's single review row lifts. Set on a plan without a row
	// pin, so the dry-run preview reports the book as review-only.
	FolderReviewable bool
	// TranscriptReviewable: the plan is refused only because the candidate was
	// found by the book's transcribed title (identity_stale with
	// ts.ExplainsStaleIdentity) or by another stand-in the book is searched by
	// today (cachedStandInExplains: a folder name, a file stem), which any
	// owner review that SAW the candidate lifts: a single row or a hash-checked bulk pin, never the hashless
	// marker. Set on a plan without such a pin, so the dry-run preview and the
	// lane report the book as one a review can apply.
	TranscriptReviewable bool
	// Judged is the inputs the gate evaluated, set once the gate has run
	// (planCachedApply). The preview ignores it; the batch apply fingerprints
	// it to remember a structural refusal.
	Judged *applyRefusalInputs
}

// reviewOnly reports whether a pinless plan refused the book on legs a
// review-page approval lifts, on a path that accepts a pin: the book can land
// only as a review-page apply. Gate is nil on the early skip plans, so it is
// checked explicitly rather than trusted to Reason.
func (p cachedApplyPlan) reviewOnly() bool {
	return p.Pinnable && p.Reason == applySkipGateBlocked && p.Gate != nil && (p.Gate.OwnerReviewOverridable() || p.FolderReviewable || p.TranscriptReviewable)
}

// rowReviewOnly reports whether the book can land only through the single-row
// Apply: reviewOnly holds, but only because of FolderReviewable. Since
// 2026-12-20 a seen bulk pin lifts a stand-in row too (TranscriptReviewable),
// so this holds only where the folder lift alone lands the book.
func (p cachedApplyPlan) rowReviewOnly() bool {
	return p.reviewOnly() && !p.Gate.OwnerReviewOverridable() && !p.TranscriptReviewable
}

// reviewOnlyUnseen is reviewOnly under the hashless owner marker's rule
// (applygate.Verdict.UnseenOwnerReviewOverridable): the book can land as a
// select-all apply, which sends the marker for a book the lane never loaded.
// planCachedApply lifts the gate for the marker by the same rule, so the
// preview and the apply agree.
func (p cachedApplyPlan) reviewOnlyUnseen() bool {
	return p.Pinnable && p.Reason == applySkipGateBlocked && p.Gate != nil && p.Gate.UnseenOwnerReviewOverridable()
}

// withBulkMode applies the request's bulk mode to a plan planCachedApply made
// for pin. Only replace changes anything, and only on a plan that will apply
// (Reason "") for a book whose pin is a review-page BULK pin: a row pin
// already overwrites, and a book without an owner-review pin (script, API,
// another origin) stays fill-only and fully gated whatever the mode. mode is
// the normalized value (metafetch.NormalizeBulkApplyMode).
func (p cachedApplyPlan) withBulkMode(pin *metafetch.CandidatePin, mode string) cachedApplyPlan {
	if mode != metafetch.BulkApplyModeReplace || p.Reason != "" || pin == nil || !pin.IsOwnerReview() || pin.IsRowReview() {
		return p
	}
	p.BulkReplace = true
	p.UnseenBulk = pin.IsUnseenOwnerReview()
	return p
}

// applyOptions is the ApplyOptions for plan, used by the apply, its rename
// preflight and the dry-run preview alike, so no two of them can disagree
// about a row.
//
// Overwriting is keyed on the pin ORIGIN, never on whether the gate was
// lifted: a single-row approval (ReviewApproved, origin "row", owner ruling
// 2026-09-14) overwrites filled descriptive fields, and so does a review-page
// bulk pin in replace mode (BulkReplace, below). Every other batch row is
// fill-only (owner decision A3#3): no pin, a script's pin, and a review-page
// bulk button's "review_bulk" pin or hashless marker in fill mode. A bulk
// button lifts the certainty gate like a row (owner ruling 2026-09-27) and
// that lift is recorded (OwnerReviewed + GateOverride), but it writes only
// into empty fields, unless the owner switched the bulk toggle to "Replace
// existing" (BulkReplace, owner ruling 2026-09-27): then it overwrites and
// records an owner replace (OwnerReplace).
//
// Preview (the pinless dry run, which knows no button): a gate-passed row
// previews fill-only, which is what a pinless (script or API) apply or a
// review-page bulk apply writes. A row only a review can land (reviewOnly)
// previews as its single-row approval would apply it: overwrite, with the
// override labels (unchanged since 2026-09-14). The same row applied from a
// review-page BULK button gets the same override labels but stays fill-only,
// so it fills where this preview showed an overwrite; and a gate-passed row
// the owner approves with the single-row Apply overwrites where this showed
// a fill.
func (p cachedApplyPlan) applyOptions() metafetch.ApplyOptions {
	overridden := p.OwnerReviewed || p.reviewOnly()
	opts := metafetch.ApplyOptions{FillOnly: !(p.ReviewApproved || p.BulkReplace || p.reviewOnly()), AllowRetired: p.AllowRetired, DropAuthors: p.DropAuthors}
	if p.BulkReplace {
		opts.OwnerReplace = true
		opts.UnseenCandidate = p.UnseenBulk
	}
	if p.Gate != nil && p.Gate.NearMiss != nil {
		// couldMerge held every pair it could see; a book that took the record
		// since then must not be merged either.
		opts.SkipHashElection = true
	}
	if overridden {
		// OwnerReviewed, not a non-empty summary, is what makes the apply
		// record the override and require its history: an empty
		// RefusingReasons must not turn a reviewed apply into an ordinary one.
		opts.OwnerReviewed = true
		summary := ""
		if p.Gate != nil {
			summary = p.Gate.OverrideSummary()
		}
		opts.GateOverride = cmp.Or(summary, applygate.ReasonOwnerReviewed)
	}
	return opts
}

// planCachedApply picks the top cached candidate and runs the certainty gate
// on it. It reads only. A refused top candidate does NOT fall through to the
// second one: choosing among candidates is what manual review is for.
// claims is the batch's buildClaimIndex result (nil = no batch context).
//
// pin is the candidate the owner was looking at when they clicked an apply
// button on the review page, nil for every other caller (scripts, API
// clients, the dry run). The lane shows the same top cached candidate this
// applies, so a pin that no longer matches means the cache was refetched
// since: stale_candidate, nothing written. A matching owner-review pin (a
// single row or a bulk button, owner ruling 2026-09-27) makes the apply
// owner-reviewed: the gate still runs and its verdict is reported, but a
// refusal from a certainty leg does not block
// (applygate.OwnerReviewOverridable lists which legs still do).
//
// The one pin that is not matched is the hashless owner marker
// (CandidatePin.IsUnseenOwnerReview): a bulk button applied a book the lane
// held no candidate hash for. There is nothing to check for staleness, so it
// is owner-reviewed on the top cached candidate as it stands, and it does not
// lift a "no match" mark. No pin, or a pin of any other origin, means the
// ordinary hard gate.
func planCachedApply(svc cachedApplyReader, books bookReader, id string, claims *applygate.ClaimIndex, pin *metafetch.CandidatePin) cachedApplyPlan {
	return planCachedApplyForRun(svc, books, id, claims, pin, false)
}

// A batch writes files unattended even for reviewed rows. Use that same
// retirement policy at planning time and in the under-lock database check.
func planCachedApplyForRun(svc cachedApplyReader, books bookReader, id string, claims *applygate.ClaimIndex, pin *metafetch.CandidatePin, batch bool) cachedApplyPlan {
	// A series assignment pins a snapshot, not a cache slot. Use the same
	// planner and owner gates without granting single-book retirement or
	// manual-only exceptions to a multi-book request.
	series := pin != nil && pin.Origin == "series"
	var entry *metafetch.MetadataCandidateCache
	if series {
		pick := pin.SeriesPick
		if pick == nil || strings.TrimSpace(pick.Series) == "" || strings.TrimSpace(pick.Title) == "" || pick.Source == "" {
			return cachedApplyPlan{Reason: applySkipStaleCandidate, Err: errors.New("missing series pick")}
		}
		raw, err := json.Marshal(pick)
		if err != nil {
			return cachedApplyPlan{Reason: applySkipDecodeFailed, Err: err}
		}
		entry = &metafetch.MetadataCandidateCache{BookID: id, Candidates: []json.RawMessage{raw}}
	} else {
		var err error
		entry, _, err = svc.GetCachedCandidates(id)
		if err != nil || entry == nil || len(entry.Candidates) == 0 {
			return cachedApplyPlan{Reason: applySkipNoCachedCandidates, Err: err}
		}
	}
	var cand metafetch.MetadataCandidate
	if derr := json.Unmarshal(entry.Candidates[0], &cand); derr != nil {
		return cachedApplyPlan{Reason: applySkipDecodeFailed, Err: derr}
	}
	book, berr := books.GetBookByID(id)
	if berr != nil || book == nil {
		if berr == nil {
			berr = fmt.Errorf("book %s not found", id)
		}
		return cachedApplyPlan{Candidate: &cand, Reason: applySkipBookNotFound, Err: berr}
	}
	if series {
		if pin.ContentHash == "" || pin.ContentHash != metafetch.CandidateHash(cand) {
			return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipStaleCandidate, Err: errors.New("series pick changed since review")}
		}
		if pin.BookTitle != book.Title {
			return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipStaleCandidate, Err: errors.New("book title changed since series review")}
		}
		reviewed := *pin
		reviewed.Origin = metafetch.PinOriginReviewBulk
		pin = &reviewed
	}
	// A retired book is left alone unless the owner approved it on its own
	// review row. Checked before the pin and applied tests, so a bulk pin on a
	// retired book reports book_retired, not stale_candidate or already_applied.
	retirementPin := pin
	if batch {
		retirementPin = nil
	}
	if plan, retired := refuseRetired(book, &cand, retirementPin); retired {
		return plan
	}
	// An applied book is left alone unless the owner approved this candidate
	// on its single review row (a row pin, still checked for staleness
	// below): that click is the owner choosing to re-apply. A review-page bulk
	// button, its hashless marker, a script's pin and no pin all skip it.
	// Checked before the stale-pin test, so a bulk pin on an applied book
	// reports already_applied, not stale_candidate.
	if database.MetadataApplied(book.MetadataReviewStatus) && (pin == nil || !pin.IsRowReview()) {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipAlreadyApplied,
			Err: fmt.Errorf("book %s: metadata already applied (review status %q)", id, *book.MetadataReviewStatus)}
	}
	unseen := pin != nil && pin.IsUnseenOwnerReview()
	if pin != nil && !unseen && !pin.Matches(cand) {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipStaleCandidate,
			Err: fmt.Errorf("reviewed candidate %q (%s) is no longer the top cached candidate %q (%s)", pin.Title, pin.Source, cand.Title, cand.Source)}
	}
	// A no-match book is left alone unless the owner approved this candidate
	// in the review lane, which overrides their own mark (the apply then
	// records the match, replacing no_match, like the single-book dialog).
	// The hashless marker does not: nobody was shown this book's candidate.
	if metafetch.IsMarkedNoMatch(book.MetadataReviewStatus) && (pin == nil || !pin.IsOwnerReview() || unseen) {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipMarkedNoMatch,
			Err: fmt.Errorf("book %s: %w", id, metafetch.ErrMarkedNoMatch)}
	}
	authors, aerr := database.LiveBookAuthorNames(books, book)
	if aerr != nil {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipAuthorsUnreadable, Err: aerr}
	}
	var idErr error
	if !series {
		idErr = svc.ValidateCachedIdentityForBook(entry, book, authors)
	}
	ts := cachedTranscribedSearch(svc, books, entry, book, authors, idErr)
	// A row fetched by the book's work folder hashes the folder's name, not
	// the book's title, so it reads as a stale query. Two searches do that: the
	// folder-parse variant (source folder_person_title) and the stand-in for an
	// unsearchable title (folder_title). Only the first may be lifted, and only
	// by an owner's single review row (cachedFolderSearchExplains), when the
	// book still resolves to exactly that folder query and the row was fetched
	// for the current author; unattended and bulk paths keep identity_stale.
	folderExplains := cachedFolderSearchExplains(svc, books, entry, book, authors, idErr)
	// standInExplains: the row was fetched for whatever stand-in the batch
	// fetch searches this book by today (a folder name, a file stem, a
	// transcription), with the current author. Only a seen owner-review pin
	// acts on it (below); see cachedStandInExplains.
	standInExplains := cachedStandInExplains(svc, books, entry, book, authors, idErr)
	// The row is marked stale (the book was retitled or re-credited after the
	// fetch), or the book's ASIN was replaced or cleared after this row was
	// fetched and the candidate does not carry the new one
	// (metafetch.CandidateIdentityStale).
	// A candidate naming another ASIN is refused as asin_conflict anyway; this
	// catches the one that names none (Open Library, Google Books), which the
	// ASIN check passes. It joins the identity leg as identity_stale, and no
	// transcription lifts it: a transcription can explain a stale query, not a
	// book now identified by another record.
	if idStaleErr := metafetch.CandidateIdentityStale(entry, book, &cand); idStaleErr != nil {
		ts.ExplainsStaleIdentity = false
		folderExplains = false
		standInExplains = false
		if idErr == nil {
			idErr = idStaleErr
		} else {
			idErr = fmt.Errorf("%w; %w", idStaleErr, idErr)
		}
	}
	// The owner-manual-only bypass keys on the PIN. Each row pin is an
	// explicit owner approval of this one book's candidate: the owner clicked
	// Apply on that row, which is how the owner rule says Doctor Who / Big
	// Finish books are applied. A row pin only ever arrives on a one-book
	// request: the HTTP route answers 400 to one beside other books, the
	// queued-run merge never combines one, and the op's Run refuses it (the
	// review page sends each row-pinned click as its own request, even ones
	// inside its 500ms debounce window). So the bypass cannot reach a book the
	// owner did not look at. A bulk button's pin (origin "review_bulk") and the
	// hashless marker are not row pins and get the guard.
	//
	// The owner's rejections are read for every caller, pinned or not: a
	// rejected candidate is refused as owner_rejected, and no pin lifts that
	// (applygate.OwnerReviewOverridable) -- the lane sends a pin for whatever
	// it showed, so a pin is no proof the owner meant to undo a rejection.
	rowReview := pin != nil && pin.IsRowReview()
	guard := bulkManualOnlyGuard(books, book, rowReview, batchPrimaryQuery(books, book).Title)
	rejections := applygate.LoadRejections(books, book.ID)
	// The book's files are read ONCE and serve both the gate (its canonical
	// runtime) and the refusal fingerprint, so a refusal is remembered against
	// the very rows it was judged on.
	files, rt := gateFilesAndRuntime(books, book)
	evaluate := func(idErr error) applygate.Verdict {
		return applygate.EvaluateTranscribed(book, authors, rt, &cand, idErr, claims, rejections, ts, guard)
	}
	gateErr := idErr
	if folderExplains && rowReview {
		gateErr = nil // the owner saw this candidate on its row: the folder query is explained
	}
	v := evaluate(gateErr)
	// An owner-reviewed apply of a row fetched by the book's transcribed title.
	// The row's source hash is the transcript query's, so it reads as
	// identity_stale however often it is refetched, and the unattended
	// confirmation (MainTranscriptionMatch: exact title, heard author inside the
	// candidate's) fails on ordinary speech-recognition noise: "Robert Green"
	// for Greene, "Graham McNeel" for McNeill, "Recorded Books presents ..." or
	// "Book 3" around the title. 2026-12-16: 91 of the owner's 99 picks;
	// 2026-12-20: 8 of 9 more, after the series-aware check below was added.
	//
	// The owner saw this candidate (a hash-checked pin: never the hashless
	// marker) and the row is proven to differ from the book in its query only
	// (ts.ExplainsStaleIdentity; a candidate naming another ASIN than the book's
	// was cleared above). That review answers the identity question the
	// transcription could not (owner ruling 2026-12-20: "I told it to apply the
	// metadata"). Every other leg still runs and still refuses on its own terms
	// (partial_book, asin_conflict, an owner rejection, a manual-only book).
	// Unattended and unpinned applies are unchanged.
	//
	// The same holds for a row fetched by any other stand-in the book is
	// searched by today (standInExplains: a folder name or file stem, for a
	// book whose own title is junk such as "01 of 14"). 2026-12-20: the
	// owner's pick for "01 of 14" (The Will of the Empress, fetched by its
	// folder "Circle Reforged") stayed identity_stale through a forced
	// refetch, because the apply rechecks the row against the junk title.
	transcriptLift := ts.ExplainsStaleIdentity && strings.TrimSpace(ts.Query) != ""
	// The near-miss rule is for an apply nobody reviewed: a pin has its own
	// lifts below, and a review button must not record a rule as the reviewer.
	if pin == nil && !v.Allowed {
		if lifted, ok := applygate.LiftNearMiss(v, book, rt, &cand, transcriptLift || standInExplains); ok && !couldMerge(books, book, &cand, claims) {
			v = lifted
		}
	}
	if !v.Allowed && v.Reason == applygate.ReasonIdentityStale && pin != nil && pin.IsOwnerReview() && !unseen &&
		(transcriptLift || standInExplains) {
		if lifted := evaluate(nil); lifted.Allowed || lifted.OwnerReviewOverridable() {
			var note string
			switch {
			case transcriptLift && reviewedTranscriptExplains(ts, &cand):
				note = " (owner-reviewed: found by the transcription " + strconv.Quote(ts.Query) + ", which names this candidate by series and title)"
			case transcriptLift:
				note = " (owner-reviewed: found by the transcription " + strconv.Quote(ts.Query) + ", which does not confirm it on its own; the owner's review does)"
			default:
				note = " (owner-reviewed: found by searching the book's stand-in title " + strconv.Quote(batchPrimaryQuery(books, book).Title) + "; the owner's review confirms it)"
			}
			lifted.Detail = strings.TrimSpace(lifted.Detail + note)
			v = lifted
		}
	}

	// Any owner-review pin (row, bulk, or the hashless marker) lifts the
	// certainty gate -- the marker short of review_only_source (below). A single-row pin is an approval that overwrites
	// (ReviewApproved); a bulk button stays fill-only unless the request asks
	// for replace (withBulkMode, applied by the caller). A stale pin never gets
	// here (stale_candidate above, nothing written).
	ownerReview := pin != nil && pin.IsOwnerReview()
	plan := cachedApplyPlan{Book: book, Candidate: &cand, Gate: &v, Pinnable: true, ReviewApproved: series || (pin != nil && pin.IsRowReview()), OwnerReviewed: series && v.Allowed,
		AllowRetired: metafetch.PinAllowsRetired(retirementPin),
		Judged: &applyRefusalInputs{RawCandidate: entry.Candidates[0], SearchFingerprint: entry.SearchFingerprint, CacheStale: entry.Stale,
			Book: book, Authors: authors, Files: files}}
	if rowReview {
		plan.DropAuthors = pin.DropAuthorIDs
	}
	if !v.Allowed && folderExplains && !rowReview {
		// Without a row pin the folder query stays identity_stale. Say whether
		// a row pin would lift it, so the preview and the lane agree with the
		// apply (reviewOnly).
		lifted := evaluate(nil)
		plan.FolderReviewable = lifted.Allowed || lifted.OwnerReviewOverridable()
	}
	if !v.Allowed && v.Reason == applygate.ReasonIdentityStale &&
		(pin == nil || !pin.IsOwnerReview() || unseen) && (transcriptLift || standInExplains) {
		// The lift above needs a seen owner-review pin. Say whether one would
		// land the book, so the preview and the lane agree with the apply.
		lifted := evaluate(nil)
		plan.TranscriptReviewable = lifted.Allowed || lifted.OwnerReviewOverridable()
	}
	if !v.Allowed {
		// Only an owner-review pin earns the override. A pin of any other
		// origin was still checked for staleness above, and gets the hard gate.
		// The hashless marker lifts everything a pin does except
		// review_only_source: nobody was shown this candidate, and a
		// review-only one is applied only by an owner who saw it
		// (applygate.Verdict.UnseenOwnerReviewOverridable).
		overridable := v.OwnerReviewOverridable()
		if unseen {
			overridable = v.UnseenOwnerReviewOverridable()
		}
		if ownerReview && overridable {
			plan.OwnerReviewed = true
			return plan
		}
		plan.Reason = applySkipGateBlocked
		plan.Err = fmt.Errorf("%s: %s", v.Reason, v.Detail)
	}
	return plan
}

// planOpResultApply is planCachedApply for /metadata/batch-apply-candidates,
// whose candidate comes from a candidate-fetch OperationResult rather than the
// cache, so ValidateCachedIdentity has no row to check. Its identity leg is
// the equivalent staleness check the transcription path uses: the book's
// title and author NOW must still be the ones the candidate was fetched for
// (CandidateResult.Book, recorded at fetch time). A rename or re-author since
// the fetch means the candidate answers a question the book no longer asks.
func planOpResultApply(books bookReader, id string, cr CandidateResult, claims *applygate.ClaimIndex) cachedApplyPlan {
	if cr.Candidate == nil {
		return cachedApplyPlan{Reason: applySkipNoCachedCandidates}
	}
	cand := *cr.Candidate
	book, berr := books.GetBookByID(id)
	if berr != nil || book == nil {
		if berr == nil {
			berr = fmt.Errorf("book %s not found", id)
		}
		return cachedApplyPlan{Candidate: &cand, Reason: applySkipBookNotFound, Err: berr}
	}
	if plan, retired := refuseRetired(book, &cand, nil); retired {
		return plan
	}
	// An applied book is always left alone here. planCachedApply lets a single
	// review-row pin re-apply one, but nobody picks candidates on this path, so
	// there is no pin to honour. The op result's own "applied" status is not
	// enough: it is written only when THIS path applies the book, so a book
	// applied since the fetch by the cached bulk apply, the review lane, the
	// single-book dialog or another op still has a "matched" result, and
	// without this check batch-apply-candidates (and its preview) would apply
	// it again -- file work, a tag write, an iTunes write-back and a history
	// entry each time. Checked before no-match, like planCachedApply.
	if database.MetadataApplied(book.MetadataReviewStatus) {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipAlreadyApplied,
			Err: fmt.Errorf("book %s: metadata already applied (review status %q)", id, *book.MetadataReviewStatus)}
	}
	// Nobody picks candidates on this path, so a no-match book is always left.
	if metafetch.IsMarkedNoMatch(book.MetadataReviewStatus) {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipMarkedNoMatch,
			Err: fmt.Errorf("book %s: %w", id, metafetch.ErrMarkedNoMatch)}
	}
	authors, aerr := database.LiveBookAuthorNames(books, book)
	if aerr != nil {
		return cachedApplyPlan{Book: book, Candidate: &cand, Reason: applySkipAuthorsUnreadable, Err: aerr}
	}
	idErr := fetchTimeIdentity(cr.Book.Title, cr.Book.Author, cr.SearchQuery, book, authors)
	ts := opResultTranscribedSearch(books, book, cr)
	if idErr == nil && searchedByStandIn(cr) {
		// The book was searched by a stand-in, not its own title, so an
		// unchanged title proves nothing about the candidate: the question the
		// fetch asked was the stand-in. This is the op path's equivalent of the
		// cached path's hash mismatch. Only a transcription the book still
		// resolves to may explain it, and the gate lifts it only when the
		// candidate's title matches that transcription; a folder-name search
		// stays identity_stale.
		idErr = fmt.Errorf("%w: book %s was searched by its %s %q, not its title",
			metafetch.ErrStaleMetadataCache, book.ID, cr.SearchQuerySource, cr.SearchQuery)
		ts.ExplainsStaleIdentity = ts.Query != ""
	}
	// Nobody picks candidates on this path: it is always bulk. The owner's
	// rejections are read from the store, not from this op's result status:
	// a rejection flips the status only in the op the owner had open, so
	// another op's result for the same candidate still says "matched".
	v := applygate.EvaluateTranscribed(book, authors, gateRuntime(books, book), &cand, idErr, claims,
		applygate.LoadRejections(books, book.ID), ts,
		bulkManualOnlyGuard(books, book, false, cr.SearchQuery))
	plan := cachedApplyPlan{Book: book, Candidate: &cand, Gate: &v}
	if !v.Allowed {
		plan.Reason = applySkipGateBlocked
		plan.Err = fmt.Errorf("%s: %s", v.Reason, v.Detail)
	}
	return plan
}

// cachedTranscribedSearch tells the gate whether the cached candidate was
// found by searching the book's transcribed title, with the proof
// EvaluateTranscribed needs to lift identity_stale. It is consulted only when
// the identity check failed as stale (a row matching the book's own title
// was searched by that title, so there is nothing to explain).
//
// The proof is two facts, both about the book as it is NOW:
//   - the batch fetch would search it by a transcribed title today
//     (metabatch.ResolveCandidateSearchQueryMemo: its stored title is still
//     unsearchable and that transcription is still the first usable one);
//   - the cache row was written for exactly that query and a current author
//     (metafetch.Service.CachedQueryMatchesIdentity).
//
// A row fetched for another query, another author, or before the book got a
// real title fails one of them, and the refusal stays identity_stale.
//
// The search also carries the book's first present file path
// (transcribedFirstFile), from which the gate reads the work folder that can
// contradict the transcription.
func cachedTranscribedSearch(svc cachedApplyReader, books bookReader, entry *metafetch.MetadataCandidateCache, book *database.Book, authors []string, idErr error) applygate.TranscribedSearch {
	if idErr == nil || !errors.Is(idErr, metafetch.ErrStaleMetadataCache) {
		return applygate.TranscribedSearch{}
	}
	cur := batchPrimaryQuery(books, book)
	if !cur.Usable || !metabatch.IsTranscribedSource(cur.Source) {
		return applygate.TranscribedSearch{}
	}
	if !svc.CachedQueryMatchesIdentity(entry, book, authors, cur.Title) {
		return applygate.TranscribedSearch{}
	}
	return applygate.TranscribedSearch{Query: cur.Title, Author: cur.Author, Source: cur.Source, ExplainsStaleIdentity: true,
		FirstFilePath: transcribedFirstFile(books, book), OwnTitleSearchable: metabatch.OwnTitleSearchable(books, book, nil)}
}

// cachedFolderSearchExplains reports whether a cached row's stale identity is
// explained by the folder-parse variant: the book still resolves to a
// folder_person_title query (metabatch.ResolveCandidateSearchQueryMemo: its stored
// title is a person's name or its own author, and
// metadata_fetch.folder_parse_person_title is on) and the row was fetched for
// exactly that query and the book's current author
// (svc.CachedQueryMatchesIdentity). It is the folder analogue of
// cachedTranscribedSearch's proof, but it lifts nothing by itself: the caller
// lets only an owner's single review row past identity_stale on it. The stand-in
// for a title with nothing to search by (folder_title) is NOT explained: it was
// identity_stale on every path before the variant and stays so.
func cachedFolderSearchExplains(svc cachedApplyReader, books bookReader, entry *metafetch.MetadataCandidateCache, book *database.Book, authors []string, idErr error) bool {
	if idErr == nil || !errors.Is(idErr, metafetch.ErrStaleMetadataCache) || !config.Snapshot().MetadataFetch.FolderParsePersonTitle {
		return false
	}
	cur := batchPrimaryQuery(books, book)
	if !cur.Usable || cur.Source != metabatch.SearchQuerySourceFolderPersonTitle {
		return false
	}
	return svc.CachedQueryMatchesIdentity(entry, book, authors, cur.Title)
}

// cachedStandInExplains reports whether a stale cached row was fetched for the
// stand-in title the batch fetch searches book by today
// (batchPrimaryQuery: a transcription, a folder name or a file stem, never
// the book's own title) and a current author
// (svc.CachedQueryMatchesIdentity). The row then differs from the book in its
// query only. It lifts nothing by itself: planCachedApply acts on it only for
// a hash-checked owner-review pin, which shows the owner saw this candidate.
// Unattended and bulk paths without one keep identity_stale.
func cachedStandInExplains(svc cachedApplyReader, books bookReader, entry *metafetch.MetadataCandidateCache, book *database.Book, authors []string, idErr error) bool {
	if idErr == nil || !errors.Is(idErr, metafetch.ErrStaleMetadataCache) {
		return false
	}
	cur := batchPrimaryQuery(books, book)
	if !cur.Usable || cur.Source == metabatch.SearchQuerySourceTitle || strings.TrimSpace(cur.Title) == "" {
		return false
	}
	return svc.CachedQueryMatchesIdentity(entry, book, authors, cur.Title)
}

// reviewedTranscriptExplains labels an owner-reviewed lift of identity_stale
// (it no longer decides it, 2026-12-20). It reports whether the candidate is
// the record the book's transcribed-title search names: the row was fetched
// for that query and the current author (ts.ExplainsStaleIdentity), the
// candidate's title agrees with the query once its series and volume are read
// out of it (util.TitleAgreesWithSeries), and a heard author (more than three
// characters, as MainTranscriptionMatch) agrees with the candidate's.
func reviewedTranscriptExplains(ts applygate.TranscribedSearch, c *metafetch.MetadataCandidate) bool {
	q := strings.TrimSpace(ts.Query)
	if !ts.ExplainsStaleIdentity || q == "" || c == nil {
		return false
	}
	if !util.TitleAgreesWithSeries(c.Title, c.Series, c.SeriesPosition, q) {
		return false
	}
	if a := strings.TrimSpace(ts.Author); len(a) > 3 && !util.AuthorAgrees(c.Author, a) {
		return false
	}
	return true
}

// transcribedFirstFile is the book's first present file path for
// applygate.TranscribedSearch.FirstFilePath (metabatch.FirstPresentFilePath).
// A read failure answers "": the gate then reads the work folder from the
// book's own FilePath (metadata.WorkFolderTitle, which handles a directory),
// so the folder check still runs.
func transcribedFirstFile(books bookReader, book *database.Book) string {
	p, err := metabatch.FirstPresentFilePath(books, book.ID)
	if err != nil {
		return ""
	}
	return p
}

// searchedByStandIn reports whether an op-result candidate's fetch searched a
// stand-in for the book's title (a transcription or the folder name,
// metabatch.ResolveCandidateSearchQueryMemo) rather than the title itself.
func searchedByStandIn(cr CandidateResult) bool {
	return cr.SearchQuerySource != "" && cr.SearchQuerySource != metabatch.SearchQuerySourceTitle
}

// opResultTranscribedSearch is cachedTranscribedSearch for an op-result
// candidate, whose fetch recorded the query it searched
// (CandidateResult.SearchQuery). It names the transcribed query only when the
// book would still be searched by exactly it. It does not set
// ExplainsStaleIdentity: planOpResultApply does, and only when the stand-in
// search is the sole reason the identity is stale.
func opResultTranscribedSearch(books bookReader, book *database.Book, cr CandidateResult) applygate.TranscribedSearch {
	if cr.SearchQuery == "" || !metabatch.IsTranscribedSource(cr.SearchQuerySource) {
		return applygate.TranscribedSearch{}
	}
	cur := batchPrimaryQuery(books, book)
	if !cur.Usable || cur.Title != cr.SearchQuery || !metabatch.IsTranscribedSource(cur.Source) {
		return applygate.TranscribedSearch{}
	}
	return applygate.TranscribedSearch{Query: cur.Title, Author: cur.Author, Source: cur.Source,
		FirstFilePath: transcribedFirstFile(books, book), OwnTitleSearchable: metabatch.OwnTitleSearchable(books, book, nil)}
}

// excludedFromPreview reports whether the bulk-apply preview leaves this book
// out entirely (no row, not counted): the owner rejected every match for it.
func excludedFromPreview(plan cachedApplyPlan) bool {
	return plan.Reason == applySkipMarkedNoMatch
}

// fetchTimeIdentity fails closed when the book's current title or author is
// not the one recorded when its candidates were fetched.
//
// The fetch recorded CandidateBookInfo.Author, which is the Book.Author
// snapshot (metabatch.BuildCandidateBookInfo), not the live author. So the
// recorded author is accepted when it is the book's author in any form a
// fetch could have recorded: the snapshot (what the batch fetch records
// today, so no row that passed before fails now), the live primary author, or
// every live author joined as the API's author_name joins them. Anything else
// was fetched for an author the book no longer has.
//
// searchQuery is the query the fetch recorded (CandidateResult.SearchQuery).
// A row with no title AND no query is a legacy row that recorded nothing and
// fails closed; a row that recorded its query but no title is a book whose
// stored title was blank when fetched (it was searched by a stand-in), and it
// is judged like any other: is the title still what it was. Passing here is
// not enough for a stand-in search: planOpResultApply then fails it as stale
// unless a matching transcription explains it (searchedByStandIn).
func fetchTimeIdentity(fetchedTitle, fetchedAuthor, searchQuery string, book *database.Book, liveAuthors []string) error {
	if strings.TrimSpace(fetchedTitle) == "" && strings.TrimSpace(searchQuery) == "" {
		return fmt.Errorf("%w: fetch result for book %s recorded no title", metafetch.ErrStaleMetadataCache, book.ID)
	}
	if util.NormalizeTitle(fetchedTitle) != util.NormalizeTitle(book.Title) {
		return fmt.Errorf("%w: book %s title changed since the fetch (%q -> %q)", metafetch.ErrStaleMetadataCache, book.ID, fetchedTitle, book.Title)
	}
	forms := metafetch.CurrentAuthorForms(book, liveAuthors)
	for _, cur := range forms {
		if util.NormalizeAuthor(fetchedAuthor) == util.NormalizeAuthor(cur) {
			return nil
		}
	}
	return fmt.Errorf("%w: book %s author changed since the fetch (%q -> %q)", metafetch.ErrStaleMetadataCache, book.ID, fetchedAuthor, strings.Join(forms, " | "))
}

// applyCachedCandidateForBookPhased applies one eligible cached candidate.
// A batch reserves destinations here and performs audio writes in phase two.
//
// FILE I/O — KEEP IN STEP WITH THE SINGLE-BOOK PATH. The sibling is
// applyAudiobookMetadataImpl in internal/server/handlers/metadata/handler.go.
// The two drifted apart once: the sibling wrote tags and embedded cover art
// while this path only updated the database and enqueued the iTunes batcher, so
// applied metadata never reached the files and nothing logged a failure. If you
// add file-side work to either path, add it to both.
//
// The caller supplies concurrency; this function does the work for exactly one
// book and never spawns goroutines. It takes no path lock, and the caller must
// not hold one around it: FinishApplyFileWork locks each write itself, on the
// path it is about to write (the library copy's for a protected book, the
// post-rename path for the tags), and the lock is not reentrant. Until
// 2026-09-12 this re-read the book and locked its path around the whole
// sequel, which for a protected book was not the path the sequel wrote, and
// which held one key across the rename.
//
// checkpoint is the op's scan stand-down check (nil in tests); the file-side
// sequel re-runs it before each file-writing step.
//
// mode is the request's normalized bulk mode (metafetch.NormalizeBulkApplyMode;
// "" is fill). It reaches the plan through withBulkMode only, so the dry-run
// preview, which calls planCachedApply directly, can never honour it.
func applyCachedCandidateForBookPhased(
	ctx context.Context,
	svc cachedApplyService,
	books bookReader,
	id string,
	writeBack bool,
	checkpoint func() error,
	pt *metafetch.ApplyPhaseTimings,
	claims *applygate.ClaimIndex,
	pin *metafetch.CandidatePin,
	mode string, batch *batchWrites,
) (result applyOutcome) {
	// Only the batch apply op runs this, so every file write it starts is a
	// bulk write: no .bak-* sibling per file (owner decision D69).
	ctx = tagger.WithoutBackup(ctx)
	applyStart := time.Now()
	plan := planCachedApplyForRun(svc, books, id, claims, pin, batch != nil).withBulkMode(pin, mode)
	if plan.Reason != "" {
		return applyOutcome{Reason: plan.Reason, Err: plan.Err, Gate: plan.Gate, OwnerReviewed: plan.OwnerReviewed}.withPlan(plan)
	}

	// The apply below writes the database first and the files after. On
	// 2026-09-13 three books got their new metadata and then failed the rename
	// ("link <tmp> <dest>: file already exists"), leaving the database and the
	// disk disagreeing. When the file side is known to fail, refuse here,
	// before any write. Only with writeBack: without it there is no rename.
	// An owner review does not lift this: it is not a certainty judgement.
	//
	// The preflight plans the apply's own options: a fill-only and an
	// overwriting apply can rename to different targets.
	opts := plan.applyOptions()
	if writeBack {
		var err error
		if planner, ok := svc.(interface {
			RenamePreflightTargets(string, metafetch.MetadataCandidate, []string, metafetch.ApplyOptions) ([]string, error)
		}); batch != nil && ok {
			var paths []string
			paths, err = planner.RenamePreflightTargets(id, *plan.Candidate, nil, opts)
			if err == nil {
				err = batch.reserve(id, paths)
			}
			if err == nil {
				defer func() {
					if !result.Applied {
						batch.release(id, paths)
					}
				}()
			}
		} else {
			err = svc.RenamePreflightWithOptions(id, *plan.Candidate, nil, opts)
		}
		if errors.Is(err, metafetch.ErrBookRetired) {
			return applyOutcome{Reason: applySkipBookRetired, Err: err}.withPlan(plan)
		}
		if err != nil {
			return applyOutcome{Reason: applySkipFileWorkWouldFail, Err: err, Gate: plan.Gate, OwnerReviewed: plan.OwnerReviewed}.withPlan(plan)
		}
	}

	// fields nil: every field the candidate provides, minus the user's locks.
	// An unreviewed row is fill-only: it never overwrites a filled descriptive
	// field (owner decision A3#3). An owner-reviewed row was hand-picked in the
	// review lane, so it may overwrite, like the single-book apply (owner
	// decision 2026-09-14). opts is the value the preflight above planned.
	resp, aerr := svc.ApplyMetadataCandidateWithOptions(id, *plan.Candidate, nil, opts)
	// A response with ErrApplyHistoryIncomplete means the write stands and
	// only its history is missing: finish the apply (so the database and the
	// files agree) and report the history failure, rather than calling a
	// written book unapplied.
	historyErr := error(nil)
	if aerr != nil && resp != nil && errors.Is(aerr, metafetch.ErrApplyHistoryIncomplete) {
		historyErr, aerr = aerr, nil
	}
	if aerr != nil && (errors.Is(aerr, metafetch.ErrOwnerRejectedNotApplied) || errors.Is(aerr, metafetch.ErrOwnerRejectionCheckFailed)) {
		// The owner rejected the candidate between the plan (whose gate read
		// the rejections) and the apply, or the apply's own re-read failed:
		// the apply's backstop refused it and nothing was written. Reported
		// as the gate's owner-rejected refusal, which no pin lifts.
		return applyOutcome{Reason: applySkipGateBlocked, Err: aerr, Gate: ownerRejectedAtApply(plan.Gate, aerr)}.withPlan(plan)
	}
	if aerr != nil && errors.Is(aerr, metafetch.ErrMarkedNoMatch) {
		// Marked "no match" between the plan and the apply: nothing written,
		// reported as the skip it is rather than a failure.
		return applyOutcome{Reason: applySkipMarkedNoMatch, Err: aerr, Gate: plan.Gate}.withPlan(plan)
	}
	if aerr != nil && errors.Is(aerr, metafetch.ErrBookRetired) {
		// Trashed or merged away between the plan and the apply: nothing
		// written, reported as the skip it is rather than a failure.
		return applyOutcome{Reason: applySkipBookRetired, Err: aerr, Gate: plan.Gate}.withPlan(plan)
	}
	if aerr != nil {
		return applyOutcome{Reason: applySkipApplyFailed, Err: aerr, Gate: plan.Gate, OwnerReviewed: plan.OwnerReviewed}.withPlan(plan)
	}
	pt.Since(metafetch.PhaseApplyDB, applyStart)

	// Every later return is an applied outcome; carry the skipped locks on all
	// of them. resp is non-nil on a nil error (ApplyMetadataCandidateWithOptions's
	// contract), but the mocks in this package's tests return (nil, nil), and a
	// nil deref here would turn "no response" into a crashed op.
	out := applyOutcome{Applied: true, Gate: plan.Gate, OwnerReviewed: plan.OwnerReviewed, OwnerReplace: plan.BulkReplace}.withPlan(plan)
	// Err is always errors.Join(HistoryErr, WriteBackErr): a later failure
	// must never replace an earlier one, and errors.Is still finds either.
	failWriteBack := func(err error) {
		cover, err := metafetch.SplitCoverError(err)
		out.CoverErr = cover
		if err == nil {
			return
		}
		out.WriteBackFailed, out.WriteBackErr = true, err
		out.Err = errors.Join(out.HistoryErr, out.WriteBackErr)
	}
	if historyErr != nil {
		out.HistoryFailed, out.HistoryErr, out.Err = true, historyErr, historyErr
	}
	pendingCover := ""
	if resp != nil {
		out.SkippedLocked = resp.SkippedLockedFields
		pendingCover = resp.PendingCoverURL
	}

	if !writeBack || batch != nil {
		// No file I/O and no tags were asked for, but the new cover is still
		// downloaded: ApplyMetadataCandidateWithOptions kept the previous cover_url until
		// the image is on disk, and until 2026-09-12 nothing on this path ever
		// fetched it, so a batch-applied book kept its old cover forever.
		if err := svc.FinishApplyFileWorkTimed(ctx, id, pendingCover, false, false, metafetch.Unattended, checkpoint, pt); err != nil {
			failWriteBack(err)
		}
		return out
	}

	// Cover download, then the file I/O (the rename lives in there), then the
	// tags -- once. This used to call ApplyMetadataFileIO and then
	// WriteBackMetadataForBook, and with auto_write_tags_on_apply on the first
	// already wrote the tags, so every file was tagged twice.
	//
	// Applied stays true on a failure -- the database change is real and
	// durable -- but the file side is flagged, which is exactly why
	// WriteBackFailed is separate from !Applied. The core still writes tags
	// after a rename failure and reports the rename error first, because
	// "rename failed" localises the fault better than what it causes.
	if err := svc.FinishApplyFileWorkTimed(ctx, id, pendingCover, true, true, metafetch.Unattended, checkpoint, pt); err != nil {
		failWriteBack(err)
	}
	return out
}

// gateRuntime is the book's canonical runtime for the certainty gate. A failed
// file read is logged and yields an UNKNOWN runtime (the gate then treats the
// runtime as missing evidence), never Book.Duration promoted to a total.
func gateRuntime(books bookReader, book *database.Book) database.BookRuntime {
	_, rt := gateFilesAndRuntime(books, book)
	return rt
}

// gateFilesAndRuntime is gateRuntime that also returns the file rows it read
// (nil when the read failed). It is database.LoadBookRuntime with the rows kept.
func gateFilesAndRuntime(books bookReader, book *database.Book) ([]database.BookFile, database.BookRuntime) {
	files, err := books.GetBookFiles(book.ID)
	if err != nil {
		logger.WarnCtx(context.Background(), "apply gate: book files unreadable; runtime treated as unknown",
			"book_id", book.ID, "err", err)
		// A nil reader is LoadBookRuntime's "rows not read" answer.
		rt, _ := database.LoadBookRuntime(nil, book)
		return nil, rt
	}
	return files, database.PlayedRuntime(book, files)
}
