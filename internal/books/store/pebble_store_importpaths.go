// file: internal/books/store/pebble_store_importpaths.go
// guid: eb97f1d9-af89-4dc7-add9-70ab7c30d137

package store

import (
	"context"
	"encoding/json"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// importRoots is books' import roots as the stats and quick queries read them
// (HEAD's GetAllImportPaths): the installed roots service, none when books has
// not installed one. The import_path: family is M6's source and retired at
// the flip (ruling R19), so the store no longer reads or writes it.
func importRoots() []roots.ImportRoot {
	all, _ := roots.Installed().List(context.Background())
	return all
}

// CountBooksByPathPrefix returns the number of books that originated from the
// given import path. It checks SourceImportPath first (set on books discovered
// after the source-import-path change), then falls back to FilePath for older
// records. This keeps counts correct after auto-organize relocates books.
func (p *PebbleStore) CountBooksByPathPrefix(prefix string) (int, error) {
	if prefix == "" {
		return 0, nil
	}
	// Fast path: memdb scan is ~200× faster than Pebble + JSON unmarshal.
	//
	// Gated on UseMemDB as well as publication. Dispatching on `p.mem() != nil`
	// alone made the Pebble branch below unreachable whenever memdb was up,
	// which is not merely a dormant fallback: it silently reduces any
	// conformance test that flips UseMemDB to comparing memdb against itself.
	// ListBooksByITunesPID had the same defect and was fixed on 2026-08-14 for
	// the same reason. See aggregate_count_conformance_test.go.
	if mem := p.memOrFallback("CountBooksByPathPrefix"); mem != nil {
		return mem.CountBooksByPathPrefix(prefix)
	}
	count := 0
	if err := forEachBookRow(p.db, func(rowID string, rowValue []byte) error {
		var b Book
		if json.Unmarshal(rowValue, &b) != nil {
			return nil
		}
		// Matches the memdb counterpart, which has always excluded the trash.
		// See aggregate_count_conformance_test.go.
		if bookIsSoftDeleted(&b) {
			return nil
		}
		if b.SourceImportPath != nil && *b.SourceImportPath != "" {
			if pathutil.IsWithin(*b.SourceImportPath, prefix) {
				count++
			}
		} else if pathutil.IsWithin(b.FilePath, prefix) {
			count++
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return count, nil
}
