// file: internal/repairs/rowsort.go
// guid: 59364689-36a8-48ef-ab87-9f31869f021f

package repairs

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Row sort keys: the columns of the lane's compact view.
const (
	SortTitle  = "title"
	SortAuthor = "author"
	SortChange = "change"
	SortReason = "reason"
	SortRisk   = "risk"
)

// ErrUnknownSort: SortedPage was asked for a sort key it does not know.
var ErrUnknownSort = errors.New("repairs: unknown sort")

// RowSort orders a page's matching rows. Text compares the way a person reads
// it (util.CompareNatural), so "2 files" comes before "10 files"; rows that tie
// stay in RowID order in either direction.
type RowSort struct {
	Key  string // a Sort* key; "" is RowID order
	Desc bool
}

func (s RowSort) validate() error {
	switch s.Key {
	case "", SortTitle, SortAuthor, SortChange, SortReason, SortRisk:
		return nil
	}
	return fmt.Errorf("%w %q (want title, author, change, reason or risk)", ErrUnknownSort, s.Key)
}

// sortFields is the part of a stored row a sort key is made from.
type sortFields struct {
	RowID      string            `json:"row_id"`
	BookIDs    []string          `json:"book_ids"`
	Title      string            `json:"title"`
	Author     string            `json:"author"`
	Current    map[string]string `json:"current"`
	Proposed   map[string]string `json:"proposed"`
	Reason     string            `json:"reason"`
	Risk       string            `json:"risk"`
	Skipped    string            `json:"skipped"`
	SkipReason string            `json:"skip_reason"`
}

func sortFieldsOf(r *Row) sortFields {
	return sortFields{RowID: r.RowID, BookIDs: r.BookIDs, Title: r.Title, Author: r.Author, Current: r.Current,
		Proposed: r.Proposed, Reason: r.Reason, Risk: r.Risk, Skipped: r.Skipped, SkipReason: r.SkipReason}
}

// text is what the lane shows in the column key (web repairs/rowHelpers.ts:
// changeSummary, rowReason), so the order follows what the reader sees.
func (f *sortFields) text(key string, skippedView bool) string {
	switch key {
	case SortTitle:
		if f.Title == "" && len(f.BookIDs) > 0 {
			return f.BookIDs[0]
		}
		return firstNonEmpty(f.Title, f.RowID)
	case SortAuthor:
		return f.Author
	case SortChange:
		return f.change()
	case SortReason:
		if skippedView {
			return firstNonEmpty(f.SkipReason, f.Skipped, f.Reason)
		}
		return f.Reason
	}
	return f.Risk
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func (f *sortFields) change() string {
	keys := map[string]bool{}
	for k := range f.Current {
		keys[k] = true
	}
	for k := range f.Proposed {
		keys[k] = true
	}
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if now, after := f.Current[k], f.Proposed[k]; now != after {
			parts = append(parts, k+": "+now+" → "+after)
		}
	}
	return strings.Join(parts, "; ")
}

// isSkippedFilter reports whether filter pages skipped rows, whose reason
// column shows why each was skipped.
func isSkippedFilter(filter string) bool {
	return filter == FilterSkipped || filter == FilterOwnerApplicable || strings.HasPrefix(filter, FilterSkippedKindPrefix)
}

// sortMatches reorders match (indexes into p.Rows, in RowID order) by sort.
func (p *PlanResult) sortMatches(match []int, sort RowSort, skippedView bool) {
	type keyed struct {
		i    int
		text string
	}
	rows := make([]keyed, len(match))
	for k, i := range match {
		f := sortFieldsOf(&p.Rows[i])
		rows[k] = keyed{i, f.text(sort.Key, skippedView)}
	}
	slices.SortStableFunc(rows, func(a, b keyed) int {
		c := util.CompareNatural(a.text, b.text)
		if sort.Desc {
			return -c
		}
		return c
	})
	for k := range rows {
		match[k] = rows[k].i
	}
}
