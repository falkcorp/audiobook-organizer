// file: internal/applygate/applygate.go
// guid: 2f8d4a61-0c3b-4e7a-9d52-b6e1f3a08c47

// Package applygate is the certainty gate every BULK metadata apply consults
// before it writes a candidate onto a book: the cached batch apply
// (metadata.batch-apply-cached), the op-results batch apply
// (/metadata/batch-apply-candidates) and the metadata auto-upgrade.
//
// Why it exists. Bulk apply took the top-scored candidate with no score floor
// and no identity check, and the owner watched it put "Big Cats 3" onto the
// file for "Big Cats 1" more than once. An apply overwrites series, position,
// ISBN, ASIN, cover and description, and with auto_rename_on_apply and
// auto_write_tags_on_apply on it also retags and moves the files, so one wrong
// match does damage in three places. A book that fails this gate is NOT
// applied; it is reported with a reason so it goes to manual review.
//
// The gate has four legs, all required, behind two hard refusals no
// owner-review pin lifts: owner_rejected (owner_rejected.go: the owner
// rejected this candidate) and owner_manual_only (manual_only.go):
//
//  1. score: >= MinScore, or >= MinScoreAudioConfirmed when the book's
//     transcribed (audio-derived) title/author independently confirm the
//     candidate. These are the auto-upgrade thresholds, moved here from
//     internal/metabatch so both paths share one number. As in auto-upgrade, a
//     book WITH a transcribed title whose candidate does not match it is
//     refused outright, whatever the score.
//  2. identity: the caller's staleness check (metafetch.ValidateCachedIdentity
//     for cache-backed applies) passed. The caller runs it and hands in the
//     error, because only the caller knows where the candidate came from.
//     A candidate found by searching the book's transcribed title whose
//     title matches that transcription passes here when the caller proves
//     the query was the only difference (EvaluateTranscribed).
//  3. sequence: CheckSequence — the book's volume number and the candidate's
//     must agree.
//  4. evidence: CheckEvidenceInBatch (evidence.go) — no hard contradiction from the
//     runtime, author-role, author-vs-path, title, narrator, ASIN,
//     cast-in-author (cast.go), series-number-lost (booknum.go) or
//     partial-book (partial.go) checks, and at least MinAgreements
//     independent signals positively agree. The last three only ever block.
//
// It must never be imported by internal/metafetch: the gate wraps the apply
// from outside, it is not part of ApplyMetadataCandidateWithOptions (the single-book
// manual apply in the UI is the user choosing, and is deliberately ungated).
package applygate

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/seqnum"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// MinScore is the minimum candidate score for an unattended apply.
const MinScore = 0.90

// MinScoreAudioConfirmed relaxes MinScore when the candidate independently
// matches the book's audio-derived title/author.
const MinScoreAudioConfirmed = metafetch.LeastAppliableScore

// Reason vocabulary. Stable strings: they are counted in dry-run summaries and
// op logs.
const (
	// ReasonIdentityStale: the cached identity no longer holds -- the query
	// drifted, the book's ASIN was replaced, or the candidate row is marked
	// stale (metafetch.CandidateIdentityStale).
	ReasonIdentityStale         = "identity_stale"
	ReasonTranscriptionMismatch = "transcription_mismatch"
	// ReasonTranscriptionRuntimeUnverified: the audio intro matches the
	// candidate but its runtime did not confirm it (a fragment, a mismatch,
	// or no comparable runtime: MetadataCandidate.TranscriptionRuntimeCheck).
	// Owner decision 2026-10-29: a transcription match is only "this is the
	// book" once the candidate's runtime agrees, so it is never grounds for
	// an unattended apply.
	ReasonTranscriptionRuntimeUnverified = "transcription_runtime_unverified"
	ReasonScoreBelowFloor                = "score_below_floor"
	ReasonSequenceMismatch               = "sequence_mismatch"
	ReasonSequenceMissingOnCandidate     = "sequence_missing_on_candidate"
	ReasonBookSequenceConflict           = "book_sequence_conflict"
	ReasonCandidateSequenceConflict      = "candidate_sequence_conflict"
	// ReasonSequenceUnconfirmed: the sequence leg passed only by setting a
	// weak number aside (a leading ordinal, a track number) while the stored
	// series position was the book's only strong number. That position is
	// the field most likely to be stale, so the pass is not enough for an
	// unattended apply: the title must agree against a title that is not just
	// the series name, and the runtime must be known and agree
	// (corroborationRefusal).
	ReasonSequenceUnconfirmed = "sequence_unconfirmed"
	// ReasonCollectedRuntimeUnconfirmed: the book or the candidate is a
	// collected edition (an omnibus, a box set, a range of volumes) and the
	// runtime check did not agree. A collected edition's identity is a
	// number and a few words, and two editions of one author share both, so
	// only a known runtime within RuntimeAgreeRatio applies one unattended.
	ReasonCollectedRuntimeUnconfirmed = "collected_edition_runtime_unconfirmed"
	// ReasonReviewOnlySource refuses a candidate from a review-only source
	// (ReviewOnlySource: Open Library, Google Books). An owner review pin
	// of the shown candidate lifts it -- that is the owner applying it by
	// hand. The hashless bulk marker does not: nobody saw the candidate
	// (Verdict.UnseenOwnerReviewOverridable).
	ReasonReviewOnlySource = "review_only_source"
)

// ReviewOnlySource reports whether c comes from a REVIEW-ONLY source: Open
// Library or Google Books, the candidate fetch's fallback providers
// (metafetch.IsReviewOnlyCandidateSource). Owner decision 2026-10-06: such a
// candidate is never applied unattended. Every bulk evaluation refuses it
// (EvaluateTranscribed, and so Evaluate / EvaluateInBatch: the cached and
// op-result batch applies and the metadata upgrade), and the transcription
// auto-apply, which applies without this gate, checks it too. Only an owner
// review of the shown candidate (OwnerReviewOverridable; never the hashless
// marker, UnseenOwnerReviewOverridable) applies one.
//
// A candidate marked TranscriptDisagrees is review-only too (owner ruling
// 2026-11-29): the batch fetch found it by a transcript naming a different work
// than the book's own title, so either the file is misfiled or the title is
// wrong, and only the owner can say which. The stored title's own check
// already refuses most of them; this is the explicit, owner-overridable
// refusal that does not depend on it.
//
// So is a candidate found by the book's series and number
// (metafetch.SearchQuerySourceSeriesVolume): its title is another one, and
// applying it renames the book.
func ReviewOnlySource(c *metafetch.MetadataCandidate) bool {
	return c != nil && (metafetch.IsReviewOnlyCandidateSource(c.Source) || c.TranscriptDisagrees ||
		c.SearchQuerySource == metafetch.SearchQuerySourceSeriesVolume)
}

// SourceNumber is one number found in one place.
type SourceNumber struct {
	Source string `json:"source"` // series_position | title | subtitle | file_name | folder_name
	Number string `json:"number"`
	Form   string `json:"form"`
	// Weak marks a number that is about the file or its place in a list, not
	// about the volume: a leading ordinal ("08 - Title"), the number a
	// chapter/track/disc/part word or an "N of M" names when that is the
	// number the reader parsed, or a collected edition's range read off a file
	// or folder name. A weak number is set aside whenever a stronger source
	// exists; with no stronger source it still counts, so it can only ever
	// remove a conflict between two sources, never hide the book's only number
	// (BookNumbers, agree). Setting a weak number aside that DISAGREES with the
	// stronger source is never enough to apply unattended: the stronger
	// sources are fields an earlier apply can have written, so the verdict
	// carries SequenceVerdict.WeakSetAside and the gate refuses it as
	// sequence_unconfirmed.
	Weak bool `json:"weak,omitempty"`
}

// SequenceVerdict is the result of CheckSequence.
type SequenceVerdict struct {
	Pass             bool           `json:"pass"`
	Reason           string         `json:"reason,omitempty"`
	Detail           string         `json:"detail,omitempty"`
	BookNumbers      []SourceNumber `json:"book_numbers,omitempty"`
	CandidateNumbers []SourceNumber `json:"candidate_numbers,omitempty"`
	// WeakSetAside is set on a PASSING verdict that set a weak number aside
	// although it disagrees with the book's strong number: the text says what
	// was set aside, why it looks like a track or list number, and why the
	// remaining sources do not settle it. EvaluateTranscribed always refuses
	// it as sequence_unconfirmed, whatever the title and runtime say: every
	// strong source on the book (the stored title, the stored series position,
	// an unmarked file or folder name) is a field an earlier apply or rename
	// can have written, so none is independent evidence of the volume.
	WeakSetAside string `json:"weak_set_aside,omitempty"`
}

// Verdict is the whole gate's decision for one book/candidate pair.
type Verdict struct {
	Allowed        bool    `json:"allowed"`
	Reason         string  `json:"reason,omitempty"`
	Detail         string  `json:"detail,omitempty"`
	Score          float64 `json:"score"`
	ScoreFloor     float64 `json:"score_floor"`
	AudioConfirmed bool    `json:"audio_confirmed"`
	// ScoreReason is the score leg's own refusal (transcription_mismatch or
	// score_below_floor), set even when an earlier leg is the one Reason
	// reports, so an owner-review override can name every leg it overrode.
	ScoreReason string          `json:"score_reason,omitempty"`
	Sequence    SequenceVerdict `json:"sequence"`
	Evidence    EvidenceVerdict `json:"evidence"`
	// TranscriptionAgreesOnReview is the shared matcher's result on its own
	// (ReviewedTranscriptionAgrees). It is an annotation for an owner-reviewed
	// row apply and decides nothing: no leg reads it.
	TranscriptionAgreesOnReview bool `json:"transcription_agrees_on_review,omitempty"`
	// Unconfirmed lists the combined-leg reasons (ReasonSequenceUnconfirmed,
	// ReasonCollectedRuntimeUnconfirmed) that WOULD refuse this pair, whatever
	// earlier leg refused first. They are computed unconditionally so an owner
	// override record (RefusingReasons) never silently covers a reason the owner
	// was not shown.
	Unconfirmed []string `json:"unconfirmed,omitempty"`
	// IdentityEvidence is set when the candidate passed the title check or
	// the identity leg on the transcribed title it was found by
	// (EvaluateTranscribed) and the verdict is not identity_stale or
	// owner_manual_only; the same value is stamped on the candidate.
	IdentityEvidence *metafetch.CandidateIdentityEvidence `json:"identity_evidence,omitempty"`
	// NearMiss is set on a verdict the near-miss rule let through
	// (LiftNearMiss): the refusals it set aside, and why.
	NearMiss *NearMiss `json:"near_miss,omitempty"`
}

// TranscriptionConfirms reports whether the candidate's title/author match
// the book's transcribed title/author closely enough for a path with NOBODY
// reviewing the result: the certainty gate's score leg (and so every
// Evaluate/EvaluateInBatch, i.e. metadata.upgrade and an unpinned batch
// apply) and metadata.upgrade's candidate ranking.
//
// It is origin/main's rule (util.MainTranscriptionConfirms: normalized title
// equality, transcribed author as a substring of the candidate author, with
// initials spacing and punctuation folded per the owner's 2026-09-14
// decision) AND the shared matcher (ReviewedTranscriptionAgrees). The AND
// makes it refuse every pair main refused except those that differ only in
// how initials are written ("R.A." vs "R. A."), so an unreviewed apply is
// never otherwise looser than it was, and a confirmation can never lower the
// floor to MinScoreAudioConfirmed where main would have kept MinScore. The looser
// matcher on its own only annotates an owner-reviewed row apply, which a human
// has already looked at.
func TranscriptionConfirms(book *database.Book, c *metafetch.MetadataCandidate) bool {
	return CheckTranscription(book, c).Confirms
}

// TranscriptionCheck is TranscriptionConfirms with its working shown: the
// verdict, the failing leg and both sides' values, so a refusal can say why.
// The decision is Confirms and is exactly TranscriptionConfirms.
type TranscriptionCheck struct {
	// Confirms is the TranscriptionConfirms verdict.
	Confirms bool
	// Main is origin/main's rule (exact title leg, substring author leg).
	Main util.TranscriptionMatch
	// SharedTitleOK / SharedAuthorOK are the shared matcher's legs
	// (util.TitleAgrees, util.AuthorAgrees). They are only evaluated when
	// Main confirmed; SharedChecked says so.
	SharedChecked                 bool
	SharedTitleOK, SharedAuthorOK bool
	// Raw values on each side, as stored (the Main fields are normalized).
	TranscribedTitle, TranscribedAuthor string
	CandidateTitle, CandidateAuthor     string
}

// CheckTranscription evaluates TranscriptionConfirms and keeps the evidence.
// It decides nothing differently from the bool it backs.
func CheckTranscription(book *database.Book, c *metafetch.MetadataCandidate) TranscriptionCheck {
	var chk TranscriptionCheck
	if book == nil || c == nil || book.TranscribedTitle == nil || *book.TranscribedTitle == "" {
		return chk
	}
	chk.TranscribedTitle, chk.TranscribedAuthor = *book.TranscribedTitle, derefStr(book.TranscribedAuthor)
	chk.CandidateTitle, chk.CandidateAuthor = c.Title, c.Author
	chk.Main = util.MainTranscriptionMatch(c.Title, c.Author, chk.TranscribedTitle, chk.TranscribedAuthor)
	if !chk.Main.Confirms() {
		return chk
	}
	chk.SharedChecked = true
	chk.SharedTitleOK = util.TitleAgrees(c.Title, c.SeriesPosition, chk.TranscribedTitle)
	chk.SharedAuthorOK = util.AuthorAgrees(c.Author, chk.TranscribedAuthor)
	chk.Confirms = chk.SharedTitleOK && chk.SharedAuthorOK
	return chk
}

// MismatchDetail is the transcription_mismatch refusal sentence: which leg
// failed, then both sides' values, in the style of runtime_mismatch ("files
// 905 min, candidate 452 min (50% off)").
func (t TranscriptionCheck) MismatchDetail() string {
	heard := strconv.Quote(t.TranscribedTitle)
	if t.TranscribedAuthor != "" {
		heard += " by " + strconv.Quote(t.TranscribedAuthor)
	}
	cand := strconv.Quote(t.CandidateTitle) + " by " + strconv.Quote(t.CandidateAuthor)
	var leg string
	switch {
	case !t.Main.TitleOK:
		leg = "exact-title leg failed (normalized " + strconv.Quote(t.Main.TranscribedTitle) +
			" != " + strconv.Quote(t.Main.CandidateTitle) + ")"
	case !t.Main.AuthorOK:
		leg = "substring-author leg failed (normalized transcribed author " + strconv.Quote(t.Main.TranscribedAuthor) +
			" not in candidate author " + strconv.Quote(t.Main.CandidateAuthor) + ")"
	case !t.SharedTitleOK:
		leg = "shared title matcher failed"
	default:
		leg = "shared author matcher failed"
	}
	return "book has a transcribed title the candidate does not match: " + leg +
		"; transcribed " + heard + ", candidate " + cand
}

// ReviewedTranscriptionAgrees is the shared matcher alone (util.TitleAgrees
// with the candidate's series position, then util.AuthorAgrees against the
// transcribed author field). It forgives what Whisper does to a real book
// (credits after the author, a misspelled surname, a spoken series trailer)
// and so is LOOSER than main in places. Use it only to annotate an apply an
// owner reviewed; never to decide an unreviewed one (TranscriptionConfirms).
func ReviewedTranscriptionAgrees(book *database.Book, c *metafetch.MetadataCandidate) bool {
	if book == nil || c == nil || book.TranscribedTitle == nil || *book.TranscribedTitle == "" {
		return false
	}
	if !util.TitleAgrees(c.Title, c.SeriesPosition, *book.TranscribedTitle) {
		return false
	}
	return util.AuthorAgrees(c.Author, derefStr(book.TranscribedAuthor))
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ScoreGate applies legs 1 of the gate: the transcription hard gate and the
// score floor. It is exported separately because auto-upgrade uses it to rank
// several candidates before choosing one. ok=false carries the reason.
//
// rt is the book's canonical runtime (database.LoadBookRuntime). The
// transcription only counts as confirmation -- lowering the floor to
// MinScoreAudioConfirmed, standing in for the title check, adding an
// agreement -- when the candidate's runtime confirms it
// (metafetch.TranscriptionRuntimeVerdict, evaluated LIVE here). Otherwise the
// candidate is refused as ReasonTranscriptionRuntimeUnverified. The live
// check, not the candidate's TranscriptionRuntimeCheck stamp, decides: a
// cached candidate, or one searched before Whisper ran or before the runtime
// was measured, carries an old boosted score and no stamp, and must not slip
// through. rt is read only when the transcription confirms the candidate.
func ScoreGate(book *database.Book, rt database.BookRuntime, c *metafetch.MetadataCandidate) (ok bool, floor float64, audioConfirmed bool, reason string) {
	audioConfirmed = TranscriptionConfirms(book, c)
	if audioConfirmed && metafetch.TranscriptionRuntimeVerdict(rt, c.DurationSec) != nil {
		return false, MinScore, false, ReasonTranscriptionRuntimeUnverified
	}
	floor = MinScore
	if audioConfirmed {
		floor = MinScoreAudioConfirmed
	}
	hasTranscribedTitle := book != nil && book.TranscribedTitle != nil && *book.TranscribedTitle != ""
	if hasTranscribedTitle && !audioConfirmed {
		// A score-only pass would let a same-author, wrong-title record win.
		return false, floor, false, ReasonTranscriptionMismatch
	}
	if c.Score < floor {
		return false, floor, audioConfirmed, ReasonScoreBelowFloor
	}
	return true, floor, audioConfirmed, ""
}

// Evaluate runs all three legs. identityErr is the caller's staleness check
// result (nil = passed). Every leg is computed even after one fails, so a
// dry-run report shows the sequence evidence for a book blocked on score.
// rt is the book's canonical runtime (database.LoadBookRuntime). authors is
// the book's LIVE author credit (see Authors); the gate never reads
// book.Author.
//
// It reads no rejections: a caller that can read the owner's rejections
// passes them to EvaluateInBatch.
func Evaluate(book *database.Book, authors Authors, rt database.BookRuntime, c *metafetch.MetadataCandidate, identityErr error) Verdict {
	return EvaluateInBatch(book, authors, rt, c, identityErr, nil, nil)
}

// EvaluateInBatch is Evaluate for a bulk apply that knows its whole batch:
// claims (built from every book of the batch before any is applied) lets the
// evidence leg see a sibling folder holding another part of the same book.
// nil is the single-book case and skips only that sibling test.
// rejections is the book's owner rejections (LoadRejections; nil skips the
// owner-rejected leg).
func EvaluateInBatch(book *database.Book, authors Authors, rt database.BookRuntime, c *metafetch.MetadataCandidate, identityErr error, claims *ClaimIndex, rejections *Rejections) Verdict {
	return EvaluateTranscribed(book, authors, rt, c, identityErr, claims, rejections, TranscribedSearch{}, ManualOnlyGuard{})
}

// EvaluateTranscribed is EvaluateInBatch for a candidate the caller knows was
// found by searching the book's transcribed title (ts; the zero value is
// EvaluateInBatch exactly). When the candidate's title matches that
// transcription, title and heard author (TranscribedSearchConfirms), the
// match is identity evidence:
//
//   - the title check, which compares the candidate with the book's stored
//     title and path and so blocks a book titled "" or "Chapter 3", is raised
//     to NEUTRAL (never to agree: the query is the gate's own text), so the
//     candidate applies only with a runtime that agrees; a conflict between
//     the two title fields is never lifted (applyTranscribedTitle);
//   - an identity_stale error passes too, but ONLY when ts.ExplainsStaleIdentity:
//     the caller proved the cached row differs from the book in its query
//     alone. identity_stale for any other reason (an author change, a row
//     for another title, a stand-in that was not a transcription) stays hard.
//
// Every other leg is unchanged: an ASIN conflict, a partial book, a runtime
// or sequence mismatch still refuse. The evidence is recorded on the Verdict
// and stamped onto c (MetadataCandidate.IdentityEvidence) when it was used
// and the verdict is not identity_stale or owner_manual_only, so the apply
// log can say why the candidate passed (or which other leg refused it)
// without an identity refusal reading as an accepted identity.
//
// guard is the bulk-apply owner-manual-only check (ManualOnlyGuard; the zero
// value is a single-book caller and skips it). A Doctor Who / Big Finish /
// Torchwood book, found by any of its fields, the query it was searched by
// or the candidate's title or series, is refused as owner_manual_only before
// every other leg, and no bulk owner-review pin lifts that.
//
// rejections is the book's owner rejections (owner_rejected.go). A rejected
// candidate is refused as owner_rejected -- and an unreadable rejection list
// as owner_rejection_check_failed -- before every other leg, and no
// owner-review pin of any origin lifts either. nil skips the leg.
func EvaluateTranscribed(book *database.Book, authors Authors, rt database.BookRuntime, c *metafetch.MetadataCandidate, identityErr error, claims *ClaimIndex, rejections *Rejections, ts TranscribedSearch, guard ManualOnlyGuard) Verdict {
	v := Verdict{Score: c.Score}
	scoreOK, floor, audio, scoreReason := ScoreGate(book, rt, c)
	v.ScoreFloor, v.AudioConfirmed, v.ScoreReason = floor, audio, scoreReason
	v.TranscriptionAgreesOnReview = ReviewedTranscriptionAgrees(book, c)
	v.Sequence = CheckSequence(book, c)
	v.Evidence = CheckEvidenceInBatch(book, authors, rt, c, audio, claims)

	// A confirming transcription is identity evidence unless something on
	// the book contradicts it (transcribedLiftRefusal): then it lifts
	// neither the title check nor identity_stale.
	confirms := ts.Query != "" && TranscribedSearchConfirms(ts, c)
	refusal := ""
	if confirms {
		refusal = transcribedLiftRefusal(book, authors, c, ts)
	}
	match := confirms && refusal == ""
	used := false
	if confirms && !ts.OwnTitleSearchable {
		used = applyTranscribedTitle(&v.Evidence, ts.Query, refusal, audio)
	}
	var identityLifted bool
	if ts.OwnTitleSearchable {
		identityLifted = identityErr != nil && ownTitleIdentityLifts(book, authors, c, ts, &v.Evidence)
		if identityLifted && match {
			used = true
		}
	} else {
		identityLifted = identityErr != nil && TranscribedIdentityLifts(book, authors, c, ts)
		if identityLifted {
			used = true
		}
	}
	seqUnconfirmed, collUnconfirmed := "", ""
	seqUnconfirmed = v.Sequence.WeakSetAside
	collUnconfirmed = collectedRuntimeRefusal(book, c, v.Sequence, v.Evidence)
	if seqUnconfirmed != "" {
		v.Unconfirmed = append(v.Unconfirmed, ReasonSequenceUnconfirmed)
	}
	if collUnconfirmed != "" {
		v.Unconfirmed = append(v.Unconfirmed, ReasonCollectedRuntimeUnconfirmed)
	}
	manualReason, manualDetail := ManualOnlyDetail(book, c, ts, guard)
	rejectReason, rejectDetail := rejections.refusal(c)

	switch {
	case rejectReason != "":
		v.Reason, v.Detail = rejectReason, rejectDetail
	case manualReason != "":
		v.Reason, v.Detail = manualReason, manualDetail
	case identityErr != nil && !identityLifted:
		v.Reason, v.Detail = ReasonIdentityStale, identityErr.Error()
		if ts.ExplainsStaleIdentity && !match {
			heard := strconv.Quote(ts.Query)
			if a := strings.TrimSpace(ts.Author); a != "" {
				heard += " by " + strconv.Quote(a)
			}
			v.Detail += "; the candidate " + strconv.Quote(c.Title) + " by " + strconv.Quote(c.Author) +
				" does not match the transcription " + heard + " it was found by"
		}
	case ReviewOnlySource(c):
		// After identity_stale on purpose: an owner review lifts this
		// reason (OwnerReviewOverridable), and must not lift a stale
		// identity hidden behind it.
		v.Reason = ReasonReviewOnlySource
		if c.SearchQuerySource == metafetch.SearchQuerySourceSeriesVolume {
			v.Detail = "found by the book's series and number under another title: applied by hand from the review page, never unattended"
		} else if c.TranscriptDisagrees && !metafetch.IsReviewOnlyCandidateSource(c.Source) {
			v.Detail = "the transcription names a different work than the book's title (a misfiled file or a wrong title): applied by hand from the review page, never unattended"
		} else {
			v.Detail = c.Source + " candidates are review-only: applied by hand from the review page, never unattended"
		}
	case !scoreOK:
		v.Reason = scoreReason
		switch scoreReason {
		case ReasonScoreBelowFloor:
			v.Detail = "score " + ftoa(c.Score) + " < floor " + ftoa(floor)
		case ReasonTranscriptionRuntimeUnverified:
			// The same live check ScoreGate refused on, so the detail names
			// its verdict (fragment / runtime_mismatch / runtime_unknown).
			v.Detail = "the audio intro matches but its runtime is not confirmed"
			if chk := metafetch.TranscriptionRuntimeVerdict(rt, c.DurationSec); chk != nil {
				v.Detail = chk.Verdict + ": " + chk.Detail
			}
		default:
			v.Detail = CheckTranscription(book, c).MismatchDetail()
		}
	case !v.Sequence.Pass:
		v.Reason, v.Detail = v.Sequence.Reason, v.Sequence.Detail
	case !v.Evidence.Pass:
		v.Reason, v.Detail = v.Evidence.Reason, v.Evidence.Detail
	case seqUnconfirmed != "":
		v.Reason = ReasonSequenceUnconfirmed
		v.Detail = seqUnconfirmed
	case collUnconfirmed != "":
		v.Reason = ReasonCollectedRuntimeUnconfirmed
		v.Detail = collUnconfirmed
	default:
		v.Allowed = true
	}
	if used && v.Reason != ReasonIdentityStale && v.Reason != ReasonOwnerManualOnly &&
		v.Reason != ReasonOwnerManualCheckFailed && v.Reason != ReasonOwnerRejected &&
		v.Reason != ReasonOwnerRejectionCheckFailed {
		ev := &metafetch.CandidateIdentityEvidence{
			Kind:   metafetch.IdentityEvidenceTranscribedTitle,
			Query:  ts.Query,
			Source: ts.Source,
			Detail: "found by searching the transcribed title " + strconv.Quote(ts.Query) + ", which the candidate's title matches",
		}
		v.IdentityEvidence = ev
		c.IdentityEvidence = ev
	}
	return v
}

// CheckSequence compares the book's volume number with the candidate's.
//
// Book numbers come from the series position, the title, and the primary
// file's name and folder name. Candidate numbers come from its series
// position, title and subtitle (Audible often carries "Book 3" only in the
// subtitle). Decision rule:
//
//   - the book's sources disagree with each other → BLOCK (book_sequence_conflict):
//     one of them is wrong, very possibly from an earlier bad apply, and the
//     gate cannot tell which;
//   - the candidate's sources disagree with each other → BLOCK;
//   - book has a number, candidate has none → BLOCK;
//   - both have one and they differ → BLOCK;
//   - neither has one, or only the candidate has one → pass.
//
// A number is a single position or a range (seqnum.Number.IsRange: "Books
// 1-3", position "1-3"). A range equals only the same range, so a single
// volume is never matched to a box set, a box set never to one of its
// volumes, and "Books 1-3" never to "Books 1-5". Weak numbers (SourceNumber
// .Weak: leading ordinals and track numbers) are set aside whenever a stronger
// source exists on the same side, so "08 - Title" against series position 6
// is one book numbered 6, not a conflict. When the weak number disagrees with
// that stronger source the verdict passes with WeakSetAside set, and the gate
// (EvaluateTranscribed) refuses it as sequence_unconfirmed: a stored position
// or title can be stale, and the gate cannot tell which of the two numbers is.
func CheckSequence(book *database.Book, c *metafetch.MetadataCandidate) SequenceVerdict {
	v := SequenceVerdict{BookNumbers: BookNumbers(book), CandidateNumbers: CandidateNumbers(c)}
	bookSide := resolve(v.BookNumbers, false)
	candSide := resolve(v.CandidateNumbers, false)
	bookNum, bookOK, bookConflict := bookSide.Num, bookSide.OK, bookSide.Conflict
	candNum, candOK, candConflict := candSide.Num, candSide.OK, candSide.Conflict
	// The side whose verdict decides the pass: the weak numbers it dropped are
	// the ones that must still equal the number its remaining sources agreed on.
	decided := bookSide

	switch {
	case bookConflict:
		v.Reason, v.Detail = ReasonBookSequenceConflict, "book sources disagree: "+describe(v.BookNumbers)
	case !bookOK:
		// No number on the book: nothing to protect.
		v.Pass = true
	case candConflict:
		v.Reason, v.Detail = ReasonCandidateSequenceConflict, "candidate sources disagree: "+describe(v.CandidateNumbers)
	case !candOK:
		// Only here, where the candidate names no number, does a part suffix
		// stand aside: "Rogue Lawyer - 001" and "Wheel of Time - 003" look the
		// same, so a candidate with a DIFFERENT number still refuses below.
		if skip := resolve(v.BookNumbers, true); !skip.OK && !skip.Conflict {
			decided = skip
			v.Pass = true
			v.Detail = "book's only number is a part suffix (" + describe(v.BookNumbers) + "), candidate has no number"
			break
		}
		v.Reason, v.Detail = ReasonSequenceMissingOnCandidate, "book is #"+bookNum.Text+" ("+describe(v.BookNumbers)+"), candidate has no number"
	case !seqnum.Equal(bookNum, candNum):
		v.Reason, v.Detail = ReasonSequenceMismatch, "book is #"+bookNum.Text+", candidate is #"+candNum.Text
		if bookNum.IsRange() || candNum.IsRange() {
			v.Detail += " (a collected edition is never matched to a different range or to a single volume)"
		}
	default:
		v.Pass = true
	}
	if v.Pass {
		v.WeakSetAside = weakSetAside(decided)
	}
	return v
}

// weakSetAside refuses what resolve set aside: it returns a reason ("" for
// none) when any weak number resolve dropped differs from the number the
// remaining sources agreed on. It reads only resolve's own partition, so what
// counts as a strong source is decided in one place; there is no second
// notion of "strong" here to drift from it. The rule it enforces: the
// sequence leg passes only if every book-side number, weak ones included,
// equals the candidate's; weak numbers change the REASON (review, with a
// track-number explanation, instead of a hard conflict), never the outcome
// from refuse to allow.
//
// There is no independent source to corroborate with: the stored title, the
// stored series position and a file or folder name (a "Book N" marker
// included: the shipped naming patterns copy the stored title into both
// names) are all fields an earlier, possibly wrong, apply or rename can have
// written, so a weak number that disagrees with them is never confirmed by
// them. An earlier version let the title and runtime checks stand in for a
// second source; they cannot: the title check then agreed on any shared title
// segment, so two volumes of one storyline confirmed each other. It now agrees
// only on a whole title (titlecompare.go), but the stored title is still a field
// an earlier apply can have written, so an agreeing title confirms a number only
// by repeating what that apply wrote, and no corroboration path is added back.
func weakSetAside(side sideNumber) string {
	if len(side.Dropped) == 0 || len(side.Kept) == 0 {
		return ""
	}
	strong := side.Kept[0]
	for _, w := range side.Dropped {
		if n, _ := seqnum.ParsePosition(w.Number); !seqnum.Equal(side.Num, n) {
			return weakKind(w) + " " + w.Number + " in the " + w.Source + " looks like a list or track number, not a volume; " +
				"it was set aside for the " + strong.Source + " " + strong.Number + ", but the stored title, the stored series position and the file and folder names " +
				"are all fields an earlier apply can have written, so the volume is not confirmed"
		}
	}
	return ""
}

// weakKind names how a weak number was read, for a detail an owner reads.
func weakKind(s SourceNumber) string {
	if n, ok := seqnum.ParsePosition(s.Number); ok && n.IsRange() {
		return "the range"
	}
	if s.Form == "leading" {
		return "the leading number"
	}
	return "the track, disc or part number"
}

// Forms of a book source that may be only a part number. They count like any
// other number, except when the candidate names no number at all: then
// CheckSequence sets them aside (agree with skipPart). A part suffix and a
// series "Wheel of Time - 003" look the same, so a candidate with a
// different number must still refuse.
const (
	// FormPartSuffix: a title, file or folder name whose only number is a
	// multi-part rip's part suffix ("Rogue Lawyer - 001"), on a book with no
	// series name of its own.
	FormPartSuffix = "part_suffix"
	// FormDerivedPosition: a series position equal to that part number with
	// no source independent of the suffix behind it. The importer turns
	// "Rogue Lawyer - 001" into series "Rogue Lawyer" #1
	// (matcher.IdentifySeries), so such a position is the suffix again, not
	// a second piece of evidence.
	FormDerivedPosition = "part_suffix_position"
	// FormRangeEndpoint: a series position equal to an end of the range the
	// book's own TITLE states ("Books 1-3" with position 3). The importer
	// read the range as its last (plural) or first (singular) number and
	// stored that, so the position is the title again, not a second opinion.
	// The range governs and the position is set aside on every comparison;
	// a position inside the range (2 for "Books 1-3") is a real
	// disagreement and still blocks. Only the title sets it aside: a range
	// in a folder or file name is weak, and never overrides a position.
	FormRangeEndpoint = "range_endpoint_position"
)

// BookNumbers lists every number found on the book, one per source: its series
// position, title, subtitle, and the primary file's name and folder name.
//
// A part suffix ("- 001", see seqnum.PartSuffix) is marked, and so is a
// series position that only repeats it (set aside only when the candidate
// has no number; see CheckSequence), unless the book carries a series name
// other than the title's own words (then the suffix may be a volume, and the
// gate keeps refusing) or another source names the number independently. On
// the 2026-09-14 prod preview "Rogue Lawyer - 001", "The Rooster Bar - 001"
// and others were refused as "book is #1 (series_position=1, title=1)".
func BookNumbers(book *database.Book) []SourceNumber {
	if book == nil {
		return nil
	}
	var out []SourceNumber
	var stems []string
	add := func(src string, n seqnum.Number, ok bool) {
		if ok {
			out = append(out, SourceNumber{Source: src, Number: n.Text, Form: n.Form})
		}
	}
	// addText reads one text.
	addText := func(src, text string) {
		if n, stem, ok := seqnum.PartSuffix(text); ok {
			out = append(out, SourceNumber{Source: src, Number: n.Text, Form: FormPartSuffix})
			stems = append(stems, stem)
			return
		}
		n, ok := seqnum.Parse(text)
		if !ok {
			return
		}
		out = append(out, SourceNumber{Source: src, Number: n.Text, Form: n.Form,
			Weak: weakBookNumber(src, text, n)})
		// seqnum.Parse reads ONE number per text and prefers the leading one,
		// so a leading list number would hide a number the title itself
		// states ("01 - Batman: Year 2" has the 2 as well as the 01). For the
		// stored TITLE the text after the leading number is read too, so adding
		// a list number to a title never removes the title's own number from
		// the comparison. File and folder names are not: their trailing number
		// is routinely a track count ("01 Opening Credits 57.mp3").
		if n.Form == "leading" && src == "title" {
			if rest := leadingNumberRe.ReplaceAllString(text, ""); rest != text {
				if rn, rok := seqnum.Parse(rest); rok && rn.Form != "leading" {
					out = append(out, SourceNumber{Source: src, Number: rn.Text, Form: rn.Form,
						Weak: weakBookNumber(src, rest, rn)})
				}
			}
		}
	}
	switch {
	case book.SeriesPositionRaw != nil && strings.TrimSpace(*book.SeriesPositionRaw) != "":
		n, ok := seqnum.ParsePosition(*book.SeriesPositionRaw)
		add("series_position", n, ok)
	case book.SeriesSequence != nil && *book.SeriesSequence > 0:
		n, ok := seqnum.ParsePosition(itoa(*book.SeriesSequence))
		add("series_position", n, ok)
	}
	addText("title", book.Title)
	// The stored subtitle is the book's own text as much as its title is
	// ("Batman, Book 2" there is a volume): the candidate side reads its
	// subtitle too, so a volume only the subtitle states is compared rather
	// than passed for want of a number.
	if sub := strings.TrimSpace(derefStr(book.Subtitle)); sub != "" {
		addText("subtitle", sub)
	}

	if p := strings.TrimSpace(book.FilePath); p != "" {
		base := filepath.Base(p)
		if ext := filepath.Ext(base); ext != "" && len(ext) <= 5 {
			// A file: its name (sans extension) and its folder.
			addText("file_name", strings.TrimSuffix(base, ext))
			addText("folder_name", filepath.Base(filepath.Dir(p)))
		} else {
			// A directory (multi-file book): its own name.
			addText("folder_name", base)
		}
	}
	out = markRangeEndpoint(out, "title", "subtitle")
	return discountPartSuffix(book, out, stems)
}

// trackTagRe is a chapter, track, disc or part tag word at a word boundary and
// the number it names ("Chapter 1", "Track 07", "Disc 2", "Pt. 3"); "ch" is
// matched only as a whole word, so "Watch 2" is not a chapter. trackOfRe is
// the "3 of 20" track form. Both are anchored on purpose: the shared
// metadata.ExtractTrackInfoFromFilename patterns are not, and a weak mark is
// a reason to set a number aside.
var (
	trackTagRe = regexp.MustCompile(`(?i)\b(?:chapter|chap|ch|track|trk|disc|disk|cd|part|pt)\.?\s*0*(\d+(?:\.\d+)?)\b`)
	// leadingNumberRe is the leading list number seqnum.Parse reads as a
	// "leading" number, with its separator.
	leadingNumberRe = regexp.MustCompile(`^\s*\d{1,3}(?:\.\d+)?\s*[-._:)]?\s+`)
	trackOfRe       = regexp.MustCompile(`(?i)(?:^|[\s_.\-\[(])0*(\d+)\s+of\s+\d+\b`)
	// trackLeadRe is a number that STARTS the text and is directly followed by
	// a tag word ("02 Chapter 1", "03 - Track 07"): the leading number is the
	// ordinal of that chapter or track in its list.
	trackLeadRe = regexp.MustCompile(`(?i)^\W*0*(\d+(?:\.\d+)?)\s*[-._)]*\s*(?:chapter|chap|ch|track|trk|disc|disk|cd|part|pt)\b`)
)

// weakBookNumber reports whether a number read from one of the book's own
// texts says something about the file or its list position rather than the
// volume. src is the source name, text the text it was read from.
//
//   - an explicit keyword ("Book 3", "Vol. 2", "#4") and a bracketed number
//     are the title speaking about the volume: never weak;
//   - a collected edition's range read off a file or folder name labels the
//     set of files, not the book: weak;
//   - a LEADING number ("08 - Title", "02 Title") numbers the title in a
//     list, whether the list is a series folder or a set of tracks: weak;
//   - the number a chapter, track, disc or part tag word (or "N of M") names,
//     or the leading number such a tag word follows ("02 Chapter 1"), and only
//     when that IS the number the reader parsed: a track tag elsewhere
//     in the text says nothing about a volume number read from a different
//     place ("Year One 3 - Track 07" is volume 3, the track is 7).
//
// A trailing number ("Big Cats 3", "Knightfall Omnibus 2") is the shape the
// gate was built to protect and stays strong, so bundle words (omnibus, pack,
// box set, collection) are never tag words here.
func weakBookNumber(src, text string, n seqnum.Number) bool {
	if n.Form == "marker" || n.Form == "bracket" {
		return false
	}
	if n.IsRange() {
		return src == "file_name" || src == "folder_name"
	}
	if n.Form == "leading" {
		return true
	}
	for _, m := range trackTagRe.FindAllStringSubmatch(text, -1) {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && f == n.Value {
			return true
		}
	}
	for _, m := range trackLeadRe.FindAllStringSubmatch(text, -1) {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && f == n.Value {
			return true
		}
	}
	for _, m := range trackOfRe.FindAllStringSubmatch(text, -1) {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && f == n.Value {
			return true
		}
	}
	return false
}

// markRangeEndpoint sets aside a series position that equals an end of a range
// stated by one of rangeSources (the book's own title; a candidate's title or
// subtitle) (FormRangeEndpoint).
func markRangeEndpoint(src []SourceNumber, rangeSources ...string) []SourceNumber {
	var title seqnum.Number
	hasRange := false
	for _, s := range src {
		if !slices.Contains(rangeSources, s.Source) || s.Weak || s.Form == FormPartSuffix {
			continue
		}
		if n, ok := seqnum.ParsePosition(s.Number); ok && n.IsRange() {
			title, hasRange = n, true
		}
	}
	if !hasRange {
		return src
	}
	for i, s := range src {
		if s.Source != "series_position" {
			continue
		}
		n, ok := seqnum.ParsePosition(s.Number)
		if ok && !n.IsRange() && (n.Value == title.Value || n.Value == title.Last) {
			src[i].Form = FormRangeEndpoint
		}
	}
	return src
}

// discountPartSuffix applies the BookNumbers rule to the sources a part
// suffix was found in. stems are the texts before each suffix.
func discountPartSuffix(book *database.Book, out []SourceNumber, stems []string) []SourceNumber {
	if len(stems) == 0 {
		return out
	}
	if hasRealSeries(book, stems) {
		// A real series: "- 001" may be its volume. Count it as Parse reads it.
		for i := range out {
			if out[i].Form == FormPartSuffix {
				out[i].Form = "trailing"
			}
		}
		return out
	}
	parts := map[string]bool{}
	independent := false
	for _, s := range out {
		switch {
		case s.Form == FormPartSuffix:
			parts[s.Number] = true
		case s.Source != "series_position":
			independent = true
		}
	}
	if !independent {
		for i := range out {
			if out[i].Source == "series_position" && parts[out[i].Number] {
				out[i].Form = FormDerivedPosition
			}
		}
	}
	return out
}

// hasRealSeries reports whether the book carries a series name that is not
// just the words of a part-suffixed title ("Rogue Lawyer" for "Rogue Lawyer -
// 001", which is what matcher.IdentifySeries invents at import).
func hasRealSeries(book *database.Book, stems []string) bool {
	s := strings.TrimSpace(seriesName(book))
	if s == "" {
		return false
	}
	st := tokens(s, true)
	for _, stem := range stems {
		if sameWords(st, tokens(stem, true)) {
			return false
		}
	}
	return true
}

func sameWords(a, b map[string]bool) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// counted reports whether a source number takes part in agree.
func counted(s SourceNumber) bool {
	return s.Form != FormPartSuffix && s.Form != FormDerivedPosition
}

// sideNumber is one side's reduced number and the partition that produced it.
type sideNumber struct {
	Num      seqnum.Number
	OK       bool // at least one source remains
	Conflict bool // two remaining sources name different numbers
	// Kept are the sources that decided Num; Dropped are the weak numbers set
	// aside because a stronger source remained (they are never part of Kept).
	Kept, Dropped []SourceNumber
}

// resolve is the ONE place that decides which sources of a side count: with
// skipPart the part-suffix ones are dropped (counted), a position set aside as
// a range endpoint is always dropped (it states the title's range a second
// time, not a number of its own), and weak sources are dropped when any
// non-weak one remains (a part suffix is non-weak, so it keeps them out
// exactly as a stored position does). When only weak sources remain they all
// stay: a weak number is still the side's only evidence, and ambiguity must
// not turn into a pass. The weak sources it drops are returned in Dropped so
// the sequence leg can refuse when any of them differs from Num.
func resolve(src []SourceNumber, skipPart bool) sideNumber {
	var kept []SourceNumber
	strong := false
	for _, s := range src {
		if s.Form == FormRangeEndpoint || (skipPart && !counted(s)) {
			continue
		}
		kept = append(kept, s)
		if !s.Weak {
			strong = true
		}
	}
	var r sideNumber
	if strong {
		for _, s := range kept {
			if s.Weak {
				r.Dropped = append(r.Dropped, s)
			} else {
				r.Kept = append(r.Kept, s)
			}
		}
	} else {
		r.Kept = kept
	}
	for _, s := range r.Kept {
		cur, _ := seqnum.ParsePosition(s.Number)
		if !r.OK {
			r.Num, r.OK = cur, true
			continue
		}
		if !seqnum.Equal(r.Num, cur) {
			r.Conflict = true
			return r
		}
	}
	return r
}

// CandidateNumbers lists every number found on the candidate, one per source.
func CandidateNumbers(c *metafetch.MetadataCandidate) []SourceNumber {
	if c == nil {
		return nil
	}
	var out []SourceNumber
	if n, ok := seqnum.ParsePosition(c.SeriesPosition); ok {
		out = append(out, SourceNumber{Source: "series_position", Number: n.Text, Form: n.Form})
	}
	if n, ok := seqnum.Parse(c.Title); ok {
		out = append(out, SourceNumber{Source: "title", Number: n.Text, Form: n.Form})
	}
	if n, ok := seqnum.Parse(c.Subtitle); ok {
		out = append(out, SourceNumber{Source: "subtitle", Number: n.Text, Form: n.Form})
	}
	// The same endpoint rule as the book side: a provider that states "Books
	// 1-3" in its title or subtitle and a position equal to an end of that
	// range is stating the range twice, not two numbers.
	return markRangeEndpoint(out, "title", "subtitle")
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
func itoa(i int) string     { return strconv.Itoa(i) }

func describe(src []SourceNumber) string {
	parts := make([]string, 0, len(src))
	for _, s := range src {
		p := s.Source + "=" + s.Number
		if !counted(s) {
			p += " (part number)"
		}
		if s.Form == FormRangeEndpoint {
			p += " (end of the title's range)"
		}
		if s.Weak {
			if n, ok := seqnum.ParsePosition(s.Number); ok && n.IsRange() {
				p += " (range on a file or folder name)"
			} else {
				p += " (list or track number)"
			}
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

// ownTitleIdentityLifts is the identity_stale lift for a book with its own
// searchable title whose cache row is hashed under the transcript query (the
// batch fetch's primary, ts): the proof the caller holds (ts.
// ExplainsStaleIdentity: the row asked (Query, the current author)) plus one
// of two facts about the candidate. Either the stored title agrees with it
// (ownTitleAgrees, or the evidence leg's title check, the one that gates every
// apply) -- the own-title stand-in's find on the same row; or it confirms the
// transcription, nothing on the book contradicts it and the title check does
// not block it, in which case the unlifted title check still decides. Neither lifts anything an own-title row
// would not have passed before the transcript became the primary query.
func ownTitleIdentityLifts(book *database.Book, authors Authors, c *metafetch.MetadataCandidate, ts TranscribedSearch, ev *EvidenceVerdict) bool {
	if !ts.ExplainsStaleIdentity || strings.TrimSpace(ts.Query) == "" {
		return false
	}
	if ownTitleAgrees(book, c) {
		return true
	}
	titleOutcome := ""
	for i := range ev.Checks {
		if ev.Checks[i].Name == "title" {
			titleOutcome = ev.Checks[i].Outcome
		}
	}
	if titleOutcome == OutcomeAgree {
		return true
	}
	return titleOutcome != OutcomeBlock && TranscribedSearchConfirms(ts, c) && transcribedLiftRefusal(book, authors, c, ts) == ""
}
