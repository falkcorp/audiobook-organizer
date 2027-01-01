// file: internal/scanner/missing_paths.go
// guid: b05be39a-adf1-4af8-b5bd-7575884bb122

package scanner

import (
	"slices"
	"strings"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// missingPathsPerLine keeps one log line readable when many files are missing.
const missingPathsPerLine = 50

// missingPaths remembers which recorded files the walks did not find, so a scan
// names a file once, when it goes missing. It lives as long as the process: the
// first scan after a start names every missing file, which gives the later,
// shorter lines something to be compared with.
type missingPaths struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

// note takes what one walked root was missing and what it held, and logs the
// paths that were not missing before.
func (m *missingPaths) note(root string, missing []string, found map[string]database.ScanPendingFile, log logger.Logger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for path := range m.seen {
		if _, ok := found[path]; ok {
			delete(m.seen, path)
		}
	}
	var fresh []string
	for _, path := range missing {
		if _, ok := m.seen[path]; ok {
			continue
		}
		if m.seen == nil {
			m.seen = map[string]struct{}{}
		}
		m.seen[path] = struct{}{}
		fresh = append(fresh, logger.SanitizeLogValue(path))
	}
	slices.Sort(fresh)
	total := len(fresh)
	for part := range slices.Chunk(fresh, missingPathsPerLine) {
		log.Info("scan: %d recorded file(s) under %s are newly missing from the disk: %s",
			total, logger.SanitizeLogValue(root), strings.Join(part, " | "))
	}
}

// forget drops the paths no file record names any more.
func (m *missingPaths) forget(cache map[string]database.ScanCacheEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for path := range m.seen {
		if _, ok := cache[path]; !ok {
			delete(m.seen, path)
		}
	}
}
