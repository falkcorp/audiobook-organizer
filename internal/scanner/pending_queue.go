// file: internal/scanner/pending_queue.go
// guid: 9b7c7ec4-c2a6-4112-a523-8b8cc815373f

package scanner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// PendingIDs keeps at most two pages plus the requested selection in memory.
// Keys are folder hashes, so the first page alone cannot tell us the oldest.
func PendingIDs(ctx context.Context, db database.ScanPendingStore, limit int, skip map[string]bool) ([]string, error) {
	if limit <= 0 {
		limit = 200
	}
	type candidate struct {
		id   string
		seen time.Time
	}
	var oldest []candidate
	after := ""
	now := time.Now()
	for {
		page, err := db.ListScanPending(ctx, "", after, 256)
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			after = row.ID
			if skip[row.ID] || row.Attempts >= 5 || (row.State != "pending" && row.State != "failed") || row.NotBefore.After(now) {
				continue
			}
			oldest = append(oldest, candidate{row.ID, row.FirstSeen})
		}
		slices.SortFunc(oldest, func(a, b candidate) int {
			if n := a.seen.Compare(b.seen); n != 0 {
				return n
			}
			return strings.Compare(a.id, b.id)
		})
		oldest = oldest[:min(len(oldest), limit)]
		if len(page) < 256 {
			break
		}
	}
	ids := make([]string, len(oldest))
	for i, row := range oldest {
		ids[i] = row.id
	}
	return ids, nil
}

// pendingRetryAfter parks a folder a batch gave back unfinished with no error.
const pendingRetryAfter = 15 * time.Minute

type PendingProgress struct {
	Done     int `json:"folders_done"`
	Released int `json:"folders_released"`
	Failed   int `json:"folders_failed"`
	// Deferred counts folders parked because they were not ready to read
	// (PendingDeferral) or given back unfinished.
	Deferred int `json:"folders_deferred,omitempty"`
	// Arriving are those of Deferred with a new file that changed too recently.
	Arriving int             `json:"folders_still_arriving,omitempty"`
	Files    int             `json:"files"`
	Total    int             `json:"total"`
	Finished map[string]bool `json:"finished"`
}

// DrainPending releases even a partially successful claim or a batch whose
// cache setup failed. A cancellation is never charged as a processing failure.
func DrainPending(ctx context.Context, db database.ScanPendingStore, run string, ids []string, state *PendingProgress, save func(string) error, process func(PendingBatch) error) (err error) {
	if state.Finished == nil {
		state.Finished = make(map[string]bool)
	}
	var remaining []string
	for _, id := range ids {
		if state.Finished[id] {
			continue
		}
		row, e := db.GetScanPending(ctx, id)
		if e != nil {
			return e
		}
		if row != nil && row.Attempts < 5 {
			remaining = append(remaining, id)
		}
	}
	rows, err := db.ClaimScanPending(ctx, remaining, run)
	owned := make(map[string]bool, len(rows))
	state.Total = state.Files
	for _, row := range rows {
		owned[row.ID] = true
		state.Total += row.FileCount
	}
	defer func() {
		for id := range owned {
			err = errors.Join(err, db.ReleaseScanPending(context.WithoutCancel(ctx), id, nil))
		}
	}()
	if err != nil || len(rows) == 0 {
		return err
	}
	return process(PendingBatch{Rows: rows, Finish: func(row database.ScanPending, done bool, cause error) error {
		if !owned[row.ID] {
			return errors.New("unexpected pending folder disposition")
		}
		if ctx.Err() != nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
			return errors.Join(ctx.Err(), cause)
		}
		if done && cause == nil {
			if e := db.DeleteScanPending(ctx, row.ID); e != nil {
				return e
			}
			state.Done++
			state.Finished[row.ID] = true
		} else if d, ok := errors.AsType[*PendingDeferral](cause); ok || cause == nil {
			// Not ready, or given back unfinished: park it without charging
			// an attempt, so it does not come straight back as the oldest row
			// and jam the head of the queue (NotBefore).
			until, files := time.Now().Add(pendingRetryAfter), []database.ScanPendingFile(nil)
			if ok {
				until, files = d.Until, d.Files
				if d.Arriving {
					state.Arriving++
				}
			}
			if e := db.DeferScanPending(ctx, row.ID, until, files); e != nil {
				return e
			}
			state.Released++
			state.Deferred++
		} else {
			if e := db.ReleaseScanPending(ctx, row.ID, cause); e != nil {
				return e
			}
			state.Failed++
		}
		delete(owned, row.ID)
		state.Files += row.FileCount
		return save(row.Folder)
	}})
}
