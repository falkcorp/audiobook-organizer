// file: internal/plugins/maintenance/review_hold_payload_check.go
// guid: 0718725b-0e7d-49a7-b378-5a3104fd8794

package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Reporting undecodable review-hold payloads.
//
// A hold's payload is a JSON string inside its record. A payload that does not
// decode still lists, but it is treated differently: search matches its raw text
// (key names included), and a caller with hidden books never sees the hold,
// because nobody can say it does not name one (database.ReviewItemNamesAny).
// Search does not count these: it stops at the first column that matches, so its
// tally would vary with the search term. This check decodes every payload once.

// reviewHoldPayloadCheckKind is the kind of the check.
const reviewHoldPayloadCheckKind tasks.Kind = "books.maintenance.review-hold-payload-check"

// reviewHoldPayloadCheckCap bounds the holds the result names; every count is
// taken over the whole queue before the list is cut.
const reviewHoldPayloadCheckCap = 500

// reviewHoldBadPayload names one hold whose payload does not decode. The payload
// itself is left out: it can be large and it carries library paths.
type reviewHoldBadPayload struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

// reviewHoldPayloadCheckResult is the run's result.
type reviewHoldPayloadCheckResult struct {
	Scanned int `json:"scanned"`
	Bad     int `json:"bad"`
	// Empty counts holds with no payload at all. They are not bad: every reader
	// takes an empty payload as naming nothing.
	Empty     int                    `json:"empty"`
	BadByKind map[string]int         `json:"bad_by_kind"`
	Items     []reviewHoldBadPayload `json:"items"`
	// Truncated is set when Items lists fewer holds than Bad counts.
	Truncated bool `json:"truncated"`
}

// RunSummary is the phrase shown under a finished run.
func (r reviewHoldPayloadCheckResult) RunSummary() string {
	if r.Bad == 0 {
		return fmt.Sprintf("%d review holds checked, every payload readable", r.Scanned)
	}
	return fmt.Sprintf("%d review holds checked, %d with an unreadable payload", r.Scanned, r.Bad)
}

// checkReviewHoldPayloads decodes the payload of every hold of every kind and
// status.
func checkReviewHoldPayloads(store reviewHoldLister) (reviewHoldPayloadCheckResult, error) {
	res := reviewHoldPayloadCheckResult{BadByKind: map[string]int{}, Items: []reviewHoldBadPayload{}}
	// One call for the whole queue: a zero Limit means 50, and paging by offset
	// over a queue that is being written would skip or repeat holds.
	items, total, err := store.ListReviewItems(database.ReviewFilter{Limit: math.MaxInt})
	if err != nil {
		return res, fmt.Errorf("list review holds: %w", err)
	}
	if len(items) != total {
		return res, fmt.Errorf("list review holds: got %d of %d", len(items), total)
	}
	res.Scanned = total
	for _, it := range items {
		if it.Payload == "" {
			res.Empty++
			continue
		}
		// The test ListReviewItems' search and hidden-book filters apply.
		var decoded any
		if err := json.Unmarshal([]byte(it.Payload), &decoded); err != nil {
			res.Bad++
			res.BadByKind[it.Kind]++
			res.Items = append(res.Items, reviewHoldBadPayload{
				ID: it.ID, Kind: it.Kind, Status: it.Status, Error: err.Error(),
			})
		}
	}
	slices.SortFunc(res.Items, func(a, b reviewHoldBadPayload) int { return strings.Compare(a.ID, b.ID) })
	if len(res.Items) > reviewHoldPayloadCheckCap {
		res.Items, res.Truncated = res.Items[:reviewHoldPayloadCheckCap], true
	}
	return res, nil
}

// reviewHoldPayloadCheckDef is the native kind. ReadOnly: it lists holds and
// writes nothing, so Preview and Live do the same thing. A run that finds bad
// payloads succeeds; they are its result.
func reviewHoldPayloadCheckDef(store reviewHoldLister, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g1Common(reviewHoldPayloadCheckKind, sched)
	c.Title = "Review-queue payload check"
	c.Help = "Decodes the payload of every review-queue item, of every kind and status, and lists the " +
		"ones that do not decode: a count, a count per kind, and up to 500 ids with the decode error. " +
		"It checks payloads only; an item whose own record does not decode is not listed by the queue " +
		"and is not counted here. READ ONLY: changes nothing."
	c.Effects = tasks.ReadOnly()
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key(reviewHoldPayloadCheckKind)
	c.Timeout = 10 * time.Minute
	return tasks.Task(reviewHoldPayloadCheckKind, tasks.TaskSpec[struct{}, reviewHoldPayloadCheckResult]{
		Common: c,
		Run: func(rc *tasks.RC, _ struct{}) (reviewHoldPayloadCheckResult, error) {
			if store == nil {
				return reviewHoldPayloadCheckResult{}, errors.New("review-hold-payload-check: no review store")
			}
			res, err := checkReviewHoldPayloads(store)
			if err != nil {
				return reviewHoldPayloadCheckResult{}, fmt.Errorf("review-hold-payload-check: %w", err)
			}
			rc.Log().LogAttrs(rc.Context(), slog.LevelInfo, res.RunSummary())
			rc.Progress().Update(int64(res.Scanned), tasks.Known(int64(res.Scanned)), res.RunSummary())
			return res, nil
		},
	})
}

// reviewHoldPayloadCheckKindList is the kind as the kind list tasklint's
// unregistered-kind rule accepts as a registration root; BooksTaskLists appends
// it.
func reviewHoldPayloadCheckKindList(store reviewHoldLister, sched func(tasks.Kind) *tasks.Schedule) []tasks.Definition {
	return []tasks.Definition{reviewHoldPayloadCheckDef(store, sched)}
}
