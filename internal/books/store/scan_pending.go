// file: internal/books/store/scan_pending.go
// guid: 34694271-489d-467a-9f43-0983fcb7320c

package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

const scanPendingPrefix = "scan_pending:"

var ErrScanPendingBusy = errors.New("pending folder already claimed")

type ScanPendingFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mtime  int64  `json:"mtime"`
	Reason string `json:"reason"`
}

type ScanPending struct {
	FullSweep bool              `json:"full_sweep,omitempty"`
	ID        string            `json:"id"`
	Folder    string            `json:"folder"`
	Root      string            `json:"root"`
	Files     []ScanPendingFile `json:"files"`
	// Listing stands for all audio files the walk saw in the folder, read ones
	// too. Empty when Files is newer than the walk (DeferScanPending).
	Listing    string    `json:"listing,omitempty"`
	FileCount  int       `json:"file_count"`
	TotalBytes int64     `json:"total_bytes"`
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
	State      string    `json:"state"`
	RunID      string    `json:"run_id,omitempty"`
	Attempts   int       `json:"attempts"`
	LastError  string    `json:"last_error,omitempty"`
	// NotBefore parks a folder that was not ready to read (its files changed
	// since discovery, or a batch gave it back unfinished): PendingIDs skips it
	// until then. Zero means ready. Before it existed, such a folder went back
	// as the oldest pending row and every batch picked it again first, so 200
	// unready folders jammed the whole queue (2026-12-21: 380k files stuck
	// behind them for 9 hours). A new discovery snapshot (Upsert) clears it.
	NotBefore time.Time `json:"not_before,omitempty"`
}

// ScanPendingStore is the queue of folders waiting for a deep scan.
type ScanPendingStore interface {
	ScanPendingReader
	ScanPendingWriter
}

// ScanPendingReader reads the pending-folder queue.
type ScanPendingReader interface {
	GetScanPending(context.Context, string) (*ScanPending, error)
	ListScanPending(context.Context, string, string, int) ([]ScanPending, error)
	CountScanPending(context.Context) (int, int, error)
}

// ScanPendingWriter adds, claims and settles pending folders.
type ScanPendingWriter interface {
	UpsertScanPending(context.Context, ScanPending) error
	ClaimScanPending(context.Context, []string, string) ([]ScanPending, error)
	ReleaseScanPending(context.Context, string, error) error
	DeferScanPending(context.Context, string, time.Time, []ScanPendingFile) error
	DeleteScanPending(context.Context, string) error
	ReclaimStaleScanPending(context.Context, func(string) bool) error
}

func ScanPendingID(folder string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(filepath.Clean(folder))))
}

func (p *PebbleStore) GetScanPending(ctx context.Context, id string) (*ScanPending, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := p.GetRaw(scanPendingPrefix + id)
	if err != nil || b == nil {
		return nil, err
	}
	var row ScanPending
	if err := json.Unmarshal(b, &row); err != nil {
		return nil, err
	}
	return &row, nil
}

func (p *PebbleStore) writeScanPending(ctx context.Context, row ScanPending) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return p.SetRaw(scanPendingPrefix+row.ID, data)
}

func (p *PebbleStore) UpsertScanPending(ctx context.Context, row ScanPending) error {
	if !filepath.IsAbs(row.Folder) || !filepath.IsAbs(row.Root) {
		return errors.New("scan folder and root must be absolute")
	}
	row.Folder = filepath.Clean(row.Folder)
	row.Root = filepath.Clean(row.Root)
	rel, err := filepath.Rel(row.Root, row.Folder)
	if err != nil || !filepath.IsLocal(rel) {
		return errors.New("pending folder outside scan root")
	}
	row.ID = ScanPendingID(row.Folder)
	row.TotalBytes = 0
	row.FileCount = len(row.Files)
	for _, f := range row.Files {
		if f.Size < 0 || filepath.Dir(f.Path) != row.Folder {
			return errors.New("invalid pending file")
		}
		row.TotalBytes += f.Size
	}
	p.scanPendingMu.Lock()
	defer p.scanPendingMu.Unlock()
	old, err := p.GetScanPending(ctx, row.ID)
	if err != nil {
		return err
	}
	row.LastSeen = time.Now().UTC()
	row.FirstSeen = row.LastSeen
	row.State, row.RunID, row.LastError, row.Attempts = "pending", "", "", 0
	if old != nil {
		if old.State == "processing" {
			return ErrScanPendingBusy
		}
		row.FirstSeen = old.FirstSeen
		row.Attempts, row.LastError, row.State = old.Attempts, old.LastError, old.State
	}
	return p.writeScanPending(ctx, row)
}

// ListScanPending uses the last returned ID as an exclusive cursor. Filtering
// may require several bounded reads before a page is full.
func (p *PebbleStore) ListScanPending(ctx context.Context, state, after string, limit int) ([]ScanPending, error) {
	if limit <= 0 {
		return nil, errors.New("positive pending page size required")
	}
	cursor := ""
	if after != "" {
		cursor = scanPendingPrefix + after
	}
	var out []ScanPending
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pairs, next, err := p.ScanPrefixPage(scanPendingPrefix, cursor, min(256, limit))
		if err != nil {
			return nil, err
		}
		for _, kv := range pairs {
			var row ScanPending
			if err := json.Unmarshal(kv.Value, &row); err != nil {
				return nil, err
			}
			if kv.Key != scanPendingPrefix+row.ID {
				return nil, errors.New("pending row key mismatch")
			}
			if state == "" || row.State == state {
				out = append(out, row)
				if len(out) == limit {
					return out, nil
				}
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

func (p *PebbleStore) CountScanPending(ctx context.Context) (int, int, error) {
	n, files := 0, 0
	after := ""
	for {
		page, err := p.ListScanPending(ctx, "", after, 256)
		if err != nil {
			return 0, 0, err
		}
		for _, row := range page {
			n++
			files += row.FileCount
			after = row.ID
		}
		if len(page) < 256 {
			return n, files, nil
		}
	}
}

// Each claim is an independent read-modify-write. Return the committed
// prefix on error so the caller can release it without waiting for recovery.
func (p *PebbleStore) ClaimScanPending(ctx context.Context, ids []string, runID string) ([]ScanPending, error) {
	if runID == "" {
		return nil, errors.New("pending claim needs a run ID")
	}
	var claimed []ScanPending
	for _, id := range ids {
		p.scanPendingMu.Lock()
		row, err := p.GetScanPending(ctx, id)
		if err == nil && row != nil && (row.State == "pending" || row.State == "failed") {
			row.State, row.RunID = "processing", runID
			err = p.writeScanPending(ctx, *row)
			if err == nil {
				claimed = append(claimed, *row)
			}
		}
		p.scanPendingMu.Unlock()
		if err != nil {
			return claimed, err
		}
	}
	return claimed, nil
}

func (p *PebbleStore) ReleaseScanPending(ctx context.Context, id string, cause error) error {
	return p.releasePending(ctx, id, "", cause)
}

func (p *PebbleStore) releasePending(ctx context.Context, id, owner string, cause error) error {
	p.scanPendingMu.Lock()
	defer p.scanPendingMu.Unlock()
	row, err := p.GetScanPending(ctx, id)
	if err != nil || row == nil || row.State != "processing" || (owner != "" && row.RunID != owner) {
		return err
	}
	row.RunID, row.State = "", "pending"
	if cause != nil {
		row.Attempts++
		row.LastError = cause.Error()
		row.State = "failed"
	}
	return p.writeScanPending(ctx, *row)
}

// DeferScanPending gives a claimed folder back without charging an attempt and
// parks it until notBefore. files, when non-nil, replaces the folder's snapshot
// (the files as they are now; empty deletes the row, since nothing is left to
// read) and stamps LastSeen, so the next stability check compares against what
// is on disk instead of failing forever on a stale snapshot.
func (p *PebbleStore) DeferScanPending(ctx context.Context, id string, notBefore time.Time, files []ScanPendingFile) error {
	p.scanPendingMu.Lock()
	defer p.scanPendingMu.Unlock()
	row, err := p.GetScanPending(ctx, id)
	if err != nil || row == nil || row.State != "processing" {
		return err
	}
	if files != nil {
		if len(files) == 0 {
			return p.DeleteRaw(scanPendingPrefix + id)
		}
		row.Files, row.Listing = files, ""
		row.FileCount, row.TotalBytes = len(files), 0
		for _, f := range files {
			row.TotalBytes += f.Size
		}
		row.LastSeen = time.Now().UTC()
	}
	row.RunID, row.State, row.NotBefore = "", "pending", notBefore.UTC()
	return p.writeScanPending(ctx, *row)
}

func (p *PebbleStore) DeleteScanPending(ctx context.Context, id string) error {
	p.scanPendingMu.Lock()
	defer p.scanPendingMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.DeleteRaw(scanPendingPrefix + id)
}

// Check liveness outside the lock, then compare the owner again before
// releasing. An intervening claim by a different run must survive.
func (p *PebbleStore) ReclaimStaleScanPending(ctx context.Context, alive func(string) bool) error {
	if alive == nil {
		return errors.New("missing pending run liveness check")
	}
	after := ""
	for {
		page, err := p.ListScanPending(ctx, "processing", after, 256)
		if err != nil {
			return err
		}
		for _, row := range page {
			after = row.ID
			if !alive(row.RunID) {
				if err := p.releasePending(ctx, row.ID, row.RunID, nil); err != nil {
					return err
				}
			}
		}
		if len(page) < 256 {
			return nil
		}
	}
}

// RetryPendingFolder resets only failed claims under the same lock as the
// scanner. A concurrent claim or successful retry must never be overwritten.
func RetryPendingFolder(ctx context.Context, store ScanPendingStore, id string) error {
	p, ok := store.(*PebbleStore)
	if !ok {
		return errors.New("pending retry unavailable")
	}
	p.scanPendingMu.Lock()
	defer p.scanPendingMu.Unlock()
	row, err := p.GetScanPending(ctx, id)
	if err != nil {
		return err
	}
	if row == nil || row.State != "failed" {
		return ErrScanPendingBusy
	}
	row.State, row.Attempts, row.RunID, row.LastError = "pending", 0, "", ""
	return p.writeScanPending(ctx, *row)
}
