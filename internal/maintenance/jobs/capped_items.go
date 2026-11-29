// file: internal/maintenance/jobs/capped_items.go
// version: 0.1.0
// guid: 3f0a9c6e-14b7-4d52-8e1a-b5d27c90f4a8
// last-edited: 2026-11-28

package jobs

import "encoding/json"

// A maintenance job that used to write one op_result: row per item (a journal,
// a book file) and now reports through the run's Result (SetResult) cannot put
// a library-scale list in one run row. cappedItems is the shape every such job
// shares:
//
//   - Totals are EXACT: counted on add, never read back off the listed items,
//     so a status with a million items still reports a million.
//   - Each status lists at most itemCap items. What did not fit is counted per
//     status in Omitted, and the cap itself is in the Result, so a reader can
//     tell a complete list from a cut one. Nothing is truncated silently.
//   - A status the job names as priority (a failure, a protected file) is
//     listed in full and FIRST: the cap never cuts it, and the flat list puts it
//     before every capped status. Its size is bounded by the number of items
//     the run saw, not by the cap.
//
// Size against the run row. A Result is one run record. core's store commits a
// run record inside one storage batch, and refuses a batch above
// core.storage.max_batch_bytes: default 256 MiB (core/storage/boot.go:144,
// checked at core/storage/batch.go:538). The capped statuses stay small
// (itemCap times the item size, per status), but a priority status is bounded
// only by the number of items the run saw, so a Result is NOT bounded by the
// cap: see the measured figures at each job's result type, and result_guard.go
// for what happens when a Result would not fit (the run fails, loudly, naming
// where the full list is, and the Result is not saved).

// resultItemCap is the most items of one capped status a Result lists.
const resultItemCap = 250

// cappedItems collects one run's items by status. It is not safe for concurrent
// use: every caller is single-goroutine (a job's own per-item loop).
type cappedItems[T any] struct {
	itemCap  int
	order    []string        // every status, priority ones first
	priority map[string]bool // listed in full, never cut
	totals   map[string]int
	omitted  map[string]int
	items    map[string][]T

	// byteBudget, when positive, bounds the encoded size of the items kept for
	// the priority statuses (setByteBudget). A run that sees millions of
	// failures must not build a multi-gigabyte list only to be refused when it
	// is saved: past the budget a priority item is still COUNTED (totals stay
	// exact) but no longer kept, and overflowed says so.
	byteBudget int
	itemBytes  int
	overflowed bool
}

// newCappedItems returns a collector for the given statuses. priority are
// listed in full and first; capped follow, each cut at itemCap.
func newCappedItems[T any](itemCap int, priority, capped []string) *cappedItems[T] {
	c := &cappedItems[T]{
		itemCap:  itemCap,
		priority: map[string]bool{},
		totals:   map[string]int{},
		omitted:  map[string]int{},
		items:    map[string][]T{},
	}
	for _, s := range priority {
		c.priority[s] = true
		c.register(s)
	}
	for _, s := range capped {
		c.register(s)
	}
	return c
}

// setByteBudget bounds the encoded size of the priority items kept (see
// byteBudget). Zero, the default, keeps them all.
func (c *cappedItems[T]) setByteBudget(n int) { c.byteBudget = n }

func (c *cappedItems[T]) register(status string) {
	if _, ok := c.totals[status]; ok {
		return
	}
	c.order = append(c.order, status)
	c.totals[status] = 0
	c.omitted[status] = 0
}

// add counts one item under status and lists it unless the status is capped
// and full. A status nobody registered is a capped one, so a new status is
// never lost from the totals.
func (c *cappedItems[T]) add(status string, item T) {
	c.register(status)
	c.totals[status]++
	if c.priority[status] {
		if c.overflowed {
			c.omitted[status]++
			return
		}
		if c.byteBudget > 0 {
			// Sized the way the Result will be encoded (encoding/json), so the
			// budget and the saved Result agree.
			raw, err := json.Marshal(item)
			c.itemBytes += len(raw)
			if err != nil || c.itemBytes > c.byteBudget {
				c.overflowed = true
				c.omitted[status]++
				return
			}
		}
		c.items[status] = append(c.items[status], item)
		return
	}
	if len(c.items[status]) < c.itemCap {
		c.items[status] = append(c.items[status], item)
		return
	}
	c.omitted[status]++
}

// cappedItemsResult is the JSON a Result carries.
type cappedItemsResult[T any] struct {
	// ItemCapPerStatus is the most items a capped status lists.
	ItemCapPerStatus int `json:"item_cap_per_status"`
	// ListedInFull names the statuses the cap never cuts.
	ListedInFull []string `json:"listed_in_full"`
	// Totals is the exact number of items per status.
	Totals map[string]int `json:"totals"`
	// Omitted is how many items per status are counted in Totals but not in
	// Items. Zero for a status that was listed whole.
	Omitted map[string]int `json:"omitted"`
	// Items are the listed items: ListedInFull statuses first, then each capped
	// status in order, each in the order the run saw them.
	Items []T `json:"items"`
}

// result flattens the collector.
func (c *cappedItems[T]) result() cappedItemsResult[T] {
	r := cappedItemsResult[T]{
		ItemCapPerStatus: c.itemCap,
		ListedInFull:     []string{},
		Totals:           map[string]int{},
		Omitted:          map[string]int{},
		Items:            []T{},
	}
	for _, s := range c.order {
		r.Totals[s] = c.totals[s]
		r.Omitted[s] = c.omitted[s]
		if c.priority[s] {
			r.ListedInFull = append(r.ListedInFull, s)
			r.Items = append(r.Items, c.items[s]...)
		}
	}
	for _, s := range c.order {
		if !c.priority[s] {
			r.Items = append(r.Items, c.items[s]...)
		}
	}
	return r
}
