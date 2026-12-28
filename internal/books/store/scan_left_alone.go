// file: internal/books/store/scan_left_alone.go
// guid: 8618aa95-f5f4-4104-b965-8edbd0589be1

package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"
)

const scanLeftAlonePrefix = "scan_left_alone:"

// ScanLeftAlone is a scan's note that it read a folder and left files in it
// without a record on purpose: a copy of a listed book, a trashed book's file.
// Such files have no row that says they were read, so without the note every scan
// takes them for new. It only keeps the folder out of the scan queue, and only
// while everything the decision rested on is as it was.
type ScanLeftAlone struct {
	Folder string `json:"folder"`
	// Listing is the folder's audio files as the walk before the scan saw them
	// (ScanPending.Listing).
	Listing string `json:"listing"`
	// Files are the names of the files left alone.
	Files []string `json:"files"`
	// Rules stands for the scan's rules and the settings they read.
	Rules string `json:"rules"`
	// Books is the state of each book the decision named, by id.
	Books map[string]string `json:"books,omitempty"`
	// JudgedAt is when the folder was read.
	JudgedAt time.Time `json:"judged_at"`
}

// ScanLeftAloneStore keeps the notes, one per folder.
type ScanLeftAloneStore interface {
	// ListScanLeftAlone returns every readable note by folder. A note that does
	// not decode is left out, so its folder is read again.
	ListScanLeftAlone(context.Context) (map[string]ScanLeftAlone, error)
	PutScanLeftAlone(context.Context, ScanLeftAlone) error
	DeleteScanLeftAlone(ctx context.Context, folder string) error
}

func (p *PebbleStore) ListScanLeftAlone(ctx context.Context) (map[string]ScanLeftAlone, error) {
	out := map[string]ScanLeftAlone{}
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pairs, next, err := p.ScanPrefixPage(scanLeftAlonePrefix, cursor, 1024)
		if err != nil {
			return nil, err
		}
		for _, kv := range pairs {
			var n ScanLeftAlone
			if json.Unmarshal(kv.Value, &n) == nil && kv.Key == scanLeftAlonePrefix+ScanPendingID(n.Folder) {
				out[n.Folder] = n
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

func (p *PebbleStore) PutScanLeftAlone(ctx context.Context, n ScanLeftAlone) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(n.Folder) || n.Listing == "" || n.Rules == "" || len(n.Files) == 0 {
		return errors.New("incomplete note of files left alone")
	}
	n.Folder = filepath.Clean(n.Folder)
	data, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return p.SetRaw(scanLeftAlonePrefix+ScanPendingID(n.Folder), data)
}

func (p *PebbleStore) DeleteScanLeftAlone(ctx context.Context, folder string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.DeleteRaw(scanLeftAlonePrefix + ScanPendingID(folder))
}
