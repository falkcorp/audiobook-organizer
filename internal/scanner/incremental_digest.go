// file: internal/scanner/incremental_digest.go
// guid: 64881379-1dd5-4065-9537-aadd9db4f938

package scanner

import (
	"os"
	"sync"
)

// Cache only the digest, never a decision to skip saving a book. An absent
// database row can be a transient save failure. A later scan must retry it.
type digestEntry struct {
	info os.FileInfo
	hash string
}

var scanDigests struct {
	sync.Mutex
	entries map[string]digestEntry
}

func incrementalDigest(f *os.File, info os.FileInfo, compute func(*os.File, int64) (string, error)) (string, error) {
	globalScanCacheMu.RLock()
	incremental := globalScanCache != nil
	_, known := globalScanCache[f.Name()]
	globalScanCacheMu.RUnlock()
	if !incremental || known {
		// A forced read must invalidate the previous digest even if an editor
		// preserved the file size and modification time.
		scanDigests.Lock()
		delete(scanDigests.entries, f.Name())
		scanDigests.Unlock()
		return compute(f, info.Size())
	}
	scanDigests.Lock()
	entry, ok := scanDigests.entries[f.Name()]
	scanDigests.Unlock()
	if ok && sameDigestSource(entry.info, info) {
		return entry.hash, nil
	}
	hash, err := compute(f, info.Size())
	if err != nil || hash == "" {
		return hash, err
	}
	if after, err := f.Stat(); err == nil && sameDigestSource(info, after) {
		scanDigests.Lock()
		if scanDigests.entries == nil {
			scanDigests.entries = make(map[string]digestEntry)
		}
		if len(scanDigests.entries) >= 65536 {
			for path := range scanDigests.entries {
				delete(scanDigests.entries, path)
				break
			}
		}
		scanDigests.entries[f.Name()] = digestEntry{info, hash}
		scanDigests.Unlock()
	}
	return hash, nil
}

func sameDigestSource(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}
