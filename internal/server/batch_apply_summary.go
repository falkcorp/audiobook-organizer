// file: internal/server/batch_apply_summary.go
// guid: 3f0b7c1e-9a52-4d6e-b8f1-62d4c0a7e915
//
// The final line of a metadata.batch-apply-cached run, in words the owner can
// act on: "applied 0 of 9 (not confirmed as the same book 8, holds only part
// of the book 1)", then each refused book when the run is small enough to list.

package server

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
)

// batchApplyListRefusedMax is the most refused books the final line names one
// by one. Past it the counts alone say what happened; the op log has a line
// per book either way.
const batchApplyListRefusedMax = 12

// batchApplyCount is one labelled tally of a batch apply's final summary.
type batchApplyCount struct {
	label string
	n     int64
}

// batchApplySummary is the run's final line: "applied N of M", then only the
// counts that are not zero, in order, e.g. "applied 0 of 9 (not confirmed as
// the same book 9)". The owner reads this line in the bell and on the jobs
// page; a list of twenty zero counts hid the one number that mattered
// (2026-12-20). web/src/utils/applyResult.ts parses the same shape: no label
// may contain a comma or a parenthesis.
func batchApplySummary(applied, total int64, counts []batchApplyCount) string {
	var parts []string
	for _, c := range counts {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", c.label, c.n))
		}
	}
	head := fmt.Sprintf("applied %d of %d", applied, total)
	if len(parts) == 0 {
		return head
	}
	return head + " (" + strings.Join(parts, ", ") + ")"
}

// gateRefusalLabels are the certainty gate's refusals in plain words. A reason
// missing here falls back to "refused by the certainty gate".
var gateRefusalLabels = map[string]string{
	applygate.ReasonIdentityStale:                  "not confirmed as the same book",
	applygate.ReasonTranscriptionMismatch:          "audio intro names a different book",
	applygate.ReasonTranscriptionRuntimeUnverified: "length could not be checked",
	applygate.ReasonPartialBook:                    "holds only part of the book",
	applygate.ReasonSeveralBooks:                   "holds several whole books: split it first",
	applygate.ReasonASINConflict:                   "book already has a different ASIN",
	applygate.ReasonRuntimeMismatch:                "length does not match",
	applygate.ReasonRuntimeUnknownOverwrite:        "length unknown",
	applygate.ReasonOwnerRejected:                  "you rejected this match before",
	applygate.ReasonOwnerRejectionCheckFailed:      "your earlier rejections could not be read",
	applygate.ReasonOwnerManualOnly:                "manual-only book: apply it on its own row",
	applygate.ReasonOwnerManualCheckFailed:         "manual-only check failed",
	applygate.ReasonReviewOnlySource:               "source needs a review first",
	applygate.ReasonScoreBelowFloor:                "match score too low",
	applygate.ReasonSequenceMismatch:               "series number differs",
	applygate.ReasonSequenceMissingOnCandidate:     "match has no series number",
	applygate.ReasonBookSequenceConflict:           "series number conflict",
	applygate.ReasonCandidateSequenceConflict:      "series number conflict",
	applygate.ReasonSequenceUnconfirmed:            "series number unconfirmed",
	applygate.ReasonCollectedRuntimeUnconfirmed:    "collected edition length unconfirmed",
	applygate.ReasonTitleDisagrees:                 "title does not match",
	applygate.ReasonTitleUnconfirmed:               "title unconfirmed",
	applygate.ReasonNarratorMismatch:               "narrator does not match",
	applygate.ReasonLanguageMismatch:               "match is in another language",
	applygate.ReasonAuthorRoleCredit:               "author credit is a role",
	applygate.ReasonAuthorNotInPath:                "author not in the folder path",
	applygate.ReasonInsufficientEvidence:           "not enough evidence",
	applygate.ReasonCastInAuthor:                   "cast listed as author",
	applygate.ReasonSeriesNumberLost:               "would lose the series number",
	applygate.ReasonSeriesRenamed:                  "would rename the series",
}

// gateRefusalReason picks the reason that actually stopped a refused book. An
// owner review lifts the certainty legs, so when one of the hard evidence
// checks refused too (partial_book, asin_conflict) that check is what the
// owner has to act on, not the first leg the verdict names. several_books
// comes first: no match can be right until the book is split.
func gateRefusalReason(v *applygate.Verdict) string {
	if v == nil {
		return ""
	}
	for _, ch := range v.Evidence.Checks {
		if ch.Outcome == applygate.OutcomeBlock && ch.Reason == applygate.ReasonSeveralBooks {
			return ch.Reason
		}
	}
	for _, ch := range v.Evidence.Checks {
		if ch.Outcome == applygate.OutcomeBlock && (ch.Reason == applygate.ReasonPartialBook || ch.Reason == applygate.ReasonASINConflict) {
			return ch.Reason
		}
	}
	return v.Reason
}

// gateRefusalLabel is gateRefusalReason in plain words.
func gateRefusalLabel(v *applygate.Verdict) string {
	r := gateRefusalReason(v)
	if l, ok := gateRefusalLabels[r]; ok {
		return l
	}
	if r == "" {
		return "refused by the certainty gate"
	}
	return "refused by the certainty gate: " + strings.ReplaceAll(r, "_", " ")
}

// batchApplyRefusals collects the gate refusals by plain reason and the
// refused books by name. Workers call add concurrently.
type batchApplyRefusals struct {
	mu      sync.Mutex
	byLabel map[string]int64
	order   []string
	books   []string
	more    int
}

func (r *batchApplyRefusals) addGate(v *applygate.Verdict) {
	l := gateRefusalLabel(v)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byLabel == nil {
		r.byLabel = map[string]int64{}
	}
	if _, ok := r.byLabel[l]; !ok {
		r.order = append(r.order, l)
	}
	r.byLabel[l]++
}

// addBook names one refused book and why, e.g.
// `"Preface" by "Unknown": not confirmed as the same book`.
func (r *batchApplyRefusals) addBook(id string, out applyOutcome, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.books) >= batchApplyListRefusedMax {
		r.more++
		return
	}
	r.books = append(r.books, batchApplyBookLabel(id, out)+": "+why)
}

// counts returns the gate tallies, largest first (ties in first-seen order).
func (r *batchApplyRefusals) counts() []batchApplyCount {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]batchApplyCount, 0, len(r.order))
	for _, l := range r.order {
		out = append(out, batchApplyCount{label: l, n: r.byLabel[l]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].n > out[j].n })
	return out
}

// list is the "; not applied: ..." tail, "" when no book was refused. Books
// are sorted so the line does not depend on worker order.
func (r *batchApplyRefusals) list() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.books) == 0 {
		return ""
	}
	books := append([]string(nil), r.books...)
	sort.Strings(books)
	s := "; not applied: " + strings.Join(books, "; ")
	if r.more > 0 {
		s += fmt.Sprintf("; and %d more (see the run's log)", r.more)
	}
	return s
}

// applySkipLabel is a non-gate skip reason in plain words.
func applySkipLabel(reason string) string {
	switch reason {
	case applySkipNoCachedCandidates:
		return "no candidates fetched"
	case applySkipDecodeFailed:
		return "candidate unreadable"
	case applySkipApplyFailed:
		return "apply failed"
	case applySkipBookNotFound:
		return "book not found"
	case applySkipFileWorkWouldFail:
		return "the rename could not land"
	case applySkipStaleCandidate:
		return "the candidate changed since it was shown: reload the page"
	case applySkipMarkedNoMatch:
		return "marked no match"
	case applySkipAuthorsUnreadable:
		return "authors unreadable"
	case applySkipBookRetired:
		return "trashed or merged away"
	case "":
		return "not applied"
	}
	return strings.ReplaceAll(reason, "_", " ")
}
