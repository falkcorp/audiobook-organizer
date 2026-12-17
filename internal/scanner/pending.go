// file: internal/scanner/pending.go
// guid: 84b069ea-9f37-48dc-8c02-1f3a392b2e16

package scanner

import (
	"context"
	"errors"
	"os"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// pendingStable runs after claiming, before reading tags. A changed snapshot
// needs a new discovery pass. Deferring it must not consume a retry.
func pendingStable(ctx context.Context, row database.ScanPending, now time.Time) (bool, error) {
	cutoff, _ := rescanGateNow(now)
	for _, file := range row.Files {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		info, err := os.Stat(file.Path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		mtime := info.ModTime()
		if !info.Mode().IsRegular() || info.Size() != file.Size || mtime.Unix() != file.Mtime || mtime.Unix() > cutoff || (!row.LastSeen.IsZero() && mtime.After(row.LastSeen)) {
			return false, nil
		}
	}
	return len(row.Files) > 0, nil
}
