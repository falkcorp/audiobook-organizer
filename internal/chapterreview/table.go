// file: internal/chapterreview/table.go
// guid: d41a9c06-72e5-4b3f-8a17-6c0e5f2b94d8

package chapterreview

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// The orderings a table keeps, one per Query.Sort value.
const (
	orderTitle = iota
	orderDuration
	orderFiles
	orderCount
)

func orderOf(sortKey string) int {
	switch sortKey {
	case SortDuration:
		return orderDuration
	case SortFiles:
		return orderFiles
	}
	return orderTitle
}

// table is one derivation prepared for answering requests, immutable once built.
// Everything a request would otherwise recompute is computed here once: the
// lower-cased search text, one ascending ordering per sort key (indexes into
// rows), and the per-reason counts of the whole list. A request then costs no sort
// and no ToLower: with no filter a page is a slice of an ordering, and with a
// filter it is one linear pass over an ordering that copies only the rows of the
// page.
type table struct {
	rows   []Row
	title  []string // lower-cased Row.Title, parallel to rows
	author []string // lower-cased Row.Author, parallel to rows
	asc    [orderCount][]int32
	counts map[string]int // rows per reason over the whole list
}

// newTable prepares rows. It keeps rows (no copy): the caller must not modify the
// slice afterwards.
func newTable(rows []Row) *table {
	t := &table{
		rows:   rows,
		title:  make([]string, len(rows)),
		author: make([]string, len(rows)),
		counts: map[string]int{},
	}
	for i := range rows {
		t.title[i] = strings.ToLower(rows[i].Title)
		t.author[i] = strings.ToLower(rows[i].Author)
		for _, r := range rows[i].Reasons {
			t.counts[r]++
		}
	}
	for o := range t.asc {
		idx := make([]int32, len(rows))
		for i := range idx {
			idx[i] = int32(i)
		}
		slices.SortFunc(idx, func(a, b int32) int { return t.compare(o, a, b) })
		t.asc[o] = idx
	}
	return t
}

// compare orders rows a and b under ordering o: the ordering's own key, then the
// lower-cased title, then the book ID. The book ID makes it a total order, so a
// descending request is the same ordering walked backwards, tie-break included.
func (t *table) compare(o int, a, b int32) int {
	ra, rb := &t.rows[a], &t.rows[b]
	switch o {
	case orderDuration:
		if c := cmp.Compare(ra.DurationSec, rb.DurationSec); c != 0 {
			return c
		}
	case orderFiles:
		if c := cmp.Compare(ra.FileCount, rb.FileCount); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(t.title[a], t.title[b]); c != 0 {
		return c
	}
	return cmp.Compare(ra.BookID, rb.BookID)
}

// Select filters, counts, sorts and pages the table. It does not modify the
// table, so concurrent requests share one. The Rows it returns are copies of the
// structs; the slices and Refusal inside them are shared and read-only.
func (t *table) Select(q Query) Result {
	needle := strings.ToLower(strings.TrimSpace(q.Search))
	filtered := q.Files == FilesSingle || q.Files == FilesMulti || needle != "" || q.Hidden != nil
	n := len(t.rows)
	order := t.asc[orderOf(q.Sort)]
	offset := max(q.Offset, 0)

	// Without a Files, Search or Hidden filter every count and the total are known up
	// front, so the pass below can stop as soon as the page is full.
	var counts map[string]int
	if filtered {
		counts = map[string]int{}
	} else {
		counts = maps.Clone(t.counts)
	}

	// Never nil: an empty page is an empty list on the wire, not null.
	page := make([]Row, 0, min(max(q.Limit, 0), n))
	pos := 0 // rows seen that match the Reason filter
	for k := range n {
		i := order[k]
		if q.Desc {
			i = order[n-1-k]
		}
		row := &t.rows[i]
		if filtered {
			if q.Hidden != nil && q.Hidden(row.BookID) {
				continue
			}
			if q.Files == FilesSingle && row.FileCount != 1 || q.Files == FilesMulti && row.FileCount < 2 {
				continue
			}
			if needle != "" && !strings.Contains(t.title[i], needle) && !strings.Contains(t.author[i], needle) {
				continue
			}
			for _, r := range row.Reasons {
				counts[r]++
			}
		}
		if q.Reason != "" && !slices.Contains(row.Reasons, q.Reason) {
			continue
		}
		if pos >= offset && (q.Limit <= 0 || pos < offset+q.Limit) {
			page = append(page, *row)
		}
		pos++
		if !filtered && q.Limit > 0 && pos >= offset+q.Limit {
			break
		}
	}
	total := pos
	if !filtered {
		total = n
		if q.Reason != "" {
			total = counts[q.Reason]
		}
	}
	return Result{Rows: page, Total: total, Counts: counts}
}
