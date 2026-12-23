// file: internal/books/store/scan_skip.go
// guid: 48a0b3ab-25b8-4a0c-9b9c-a529b53d33bb

package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"
)

// scanSkipPrefix + the file's path holds one ScanSkip.
const scanSkipPrefix = "scan_skip:"

// ScanSkip is an audio file that is on disk but was taken off its book on
// purpose. A scan reads a file without a row in a known book's folder as one that
// has just arrived and adds it to that book, so without this record every
// deliberate removal was undone by the next scan.
//
// It holds for the file of that size at that path, and only while no row names the
// path: another file put there, or a file imported by hand, is scanned as usual.
type ScanSkip struct {
	Path   string    `json:"path"`
	Size   int64     `json:"size"`
	Reason string    `json:"reason,omitempty"`
	OpID   string    `json:"op_id,omitempty"`
	At     time.Time `json:"at"`
}

// ScanSkipReader answers which file a scan must leave alone.
type ScanSkipReader interface {
	GetScanSkip(path string) (*ScanSkip, error)
}

// ScanSkipWriter adds and removes the records.
type ScanSkipWriter interface {
	AddScanSkips(skips []ScanSkip) error
	RemoveScanSkips(paths []string) error
}

// GetScanSkip returns the record for path, or nil when there is none or a row names
// the path now. The caller compares the size: it is asked for every file of a scan,
// and only the few with a record need a stat.
func (p *PebbleStore) GetScanSkip(path string) (*ScanSkip, error) {
	raw, err := p.GetRaw(scanSkipPrefix + path)
	if err != nil || raw == nil {
		return nil, err
	}
	var s ScanSkip
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("scan skip record of %s: %w", path, err)
	}
	rows, err := p.BookFilesAtPath(path)
	if err != nil || len(rows) > 0 {
		return nil, err
	}
	return &s, nil
}

// AddScanSkips records skips; one whose path a row still names is left out, since
// the file is not off its book then.
func (p *PebbleStore) AddScanSkips(skips []ScanSkip) error {
	for _, s := range skips {
		if !filepath.IsAbs(s.Path) {
			return fmt.Errorf("scan skip path %q is not absolute", s.Path)
		}
		rows, err := p.BookFilesAtPath(s.Path)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			continue
		}
		if s.At.IsZero() {
			s.At = time.Now().UTC()
		}
		raw, err := json.Marshal(s)
		if err != nil {
			return err
		}
		if err := p.SetRaw(scanSkipPrefix+s.Path, raw); err != nil {
			return err
		}
	}
	return nil
}

// RemoveScanSkips lets scans see the files at paths again.
func (p *PebbleStore) RemoveScanSkips(paths []string) error {
	keys := make([]string, len(paths))
	for i, path := range paths {
		keys[i] = scanSkipPrefix + path
	}
	return p.DeleteRawBatch(keys)
}
