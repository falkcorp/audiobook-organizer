// file: internal/openlibrary/downloader.go
// version: 1.3.0
// guid: b2c3d4e5-f6a7-8b9c-0d1e-2f3a4b5c6d7e
// last-edited: 2026-12-06

package openlibrary

import (
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Download source URLs — try direct first, then Internet Archive mirror.
var DumpSources = []string{
	"https://openlibrary.org/data",
	"https://archive.org/download/ol_exports",
}

// DumpFilename returns the expected filename for a dump type.
func DumpFilename(dumpType string) string {
	return fmt.Sprintf("ol_dump_%s_latest.txt.gz", dumpType)
}

// DownloadProgress tracks live download state for a single dump type.
type DownloadProgress struct {
	DumpType   string    `json:"dump_type"`
	Status     string    `json:"status"` // "idle", "downloading", "complete", "error"
	Downloaded int64     `json:"downloaded"`
	TotalSize  int64     `json:"total_size"` // -1 if unknown
	Error      string    `json:"error,omitempty"`
	Source     string    `json:"source,omitempty"`
	StartedAt  time.Time `json:"started_at"`
}

// DownloadTracker holds live progress for all download types.
type DownloadTracker struct {
	mu       sync.RWMutex
	progress map[string]*DownloadProgress
}

// NewDownloadTracker creates a new tracker.
func NewDownloadTracker() *DownloadTracker {
	return &DownloadTracker{
		progress: make(map[string]*DownloadProgress),
	}
}

// Get returns the current progress for a dump type.
func (dt *DownloadTracker) Get(dumpType string) *DownloadProgress {
	dt.mu.RLock()
	defer dt.mu.RUnlock()
	if p, ok := dt.progress[dumpType]; ok {
		cp := *p
		return &cp
	}
	return &DownloadProgress{DumpType: dumpType, Status: "idle", TotalSize: -1}
}

// GetAll returns progress for all tracked types.
func (dt *DownloadTracker) GetAll() map[string]*DownloadProgress {
	dt.mu.RLock()
	defer dt.mu.RUnlock()
	result := make(map[string]*DownloadProgress, len(dt.progress))
	for k, v := range dt.progress {
		cp := *v
		result[k] = &cp
	}
	return result
}

func (dt *DownloadTracker) set(dumpType string, p *DownloadProgress) {
	dt.mu.Lock()
	defer dt.mu.Unlock()
	dt.progress[dumpType] = p
}

// ProgressFunc is told, after each chunk of real work, how far a dump has got:
// phase is "downloading" or "verifying", done and total are bytes (total -1
// when unknown). It is how the operation reports liveness: the registry's
// stuck-op watchdog cancels an op that reports nothing for its progress timeout
// (5 minutes), and a 12.7 GB editions download reported nothing between dump
// types, so every full download was cancelled mid-file (prod, 2026-12-06).
// Calls come every 256 KiB; the receiver throttles.
type ProgressFunc func(phase string, done, total int64)

// DownloadDump downloads an Open Library data dump to the target directory.
// Tries each source URL in order, falling back on failure.
// Progress is tracked in the provided tracker (may be nil).
func DownloadDump(dumpType string, targetDir string, tracker *DownloadTracker, progress ProgressFunc) error {
	if err := os.MkdirAll(targetDir, 0o775); err != nil {
		return fmt.Errorf("failed to create target dir: %w", err)
	}

	filename := DumpFilename(dumpType)
	targetPath := filepath.Join(targetDir, filename)

	var lastErr error
	for _, baseURL := range DumpSources {
		sourceURL := fmt.Sprintf("%s/%s", baseURL, filename)
		slog.Info("Trying OL dump download from", "sourceURL", sourceURL)

		err := downloadFromURL(dumpType, sourceURL, targetPath, tracker, progress)
		if err == nil {
			return nil
		}
		slog.Warn("Download from failed, trying next source", "sourceURL", sourceURL, "err", err)
		lastErr = err
	}

	errMsg := fmt.Sprintf("all download sources failed: %v", lastErr)
	if tracker != nil {
		tracker.set(dumpType, &DownloadProgress{
			DumpType: dumpType, Status: "error", Error: errMsg, TotalSize: -1,
		})
	}
	return fmt.Errorf("%s", errMsg)
}

// partSuffix marks an in-progress download. The dump file itself is only ever
// replaced by renaming a finished, verified .part over it, so a failed or
// interrupted download can never damage the dump an import last read.
const partSuffix = ".part"

// validatorSuffix names the sidecar that records which remote file a .part
// holds (its strong ETag, else its Last-Modified). A resume sends it as
// If-Range, so the server returns the rest of THAT file or, if the file has
// changed since, the whole new one.
const validatorSuffix = ".validator"

// errRestart asks downloadFromURL's caller loop to start the file from zero.
var errRestart = errors.New("restart download from zero")

func downloadFromURL(dumpType, sourceURL, targetPath string, tracker *DownloadTracker, progress ProgressFunc) error {
	err := downloadAttempt(dumpType, sourceURL, targetPath, tracker, progress)
	if errors.Is(err, errRestart) {
		discardPart(targetPath)
		err = downloadAttempt(dumpType, sourceURL, targetPath, tracker, progress)
		if errors.Is(err, errRestart) {
			return fmt.Errorf("server would not serve a consistent copy of %s", sourceURL)
		}
	}
	return err
}

func discardPart(targetPath string) {
	_ = os.Remove(targetPath + partSuffix)
	_ = os.Remove(targetPath + partSuffix + validatorSuffix)
}

// responseValidator is the value to resume this response's file with: a strong
// ETag, else Last-Modified, else "" (the file cannot be resumed safely).
func responseValidator(resp *http.Response) string {
	if etag := resp.Header.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
		return etag
	}
	return resp.Header.Get("Last-Modified")
}

// parseContentRange returns start and total from "bytes START-END/TOTAL";
// total is -1 when the server sends "*".
func parseContentRange(v string) (start, total int64, ok bool) {
	rest, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, false
	}
	rng, tot, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, false
	}
	startStr, _, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	total = -1
	if tot != "*" {
		if total, err = strconv.ParseInt(tot, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	return start, total, true
}

// downloadAttempt downloads sourceURL into targetPath+".part", resuming an
// existing .part only when its validator proves it is the same remote file,
// then verifies the gzip stream and renames the .part over targetPath.
//
// The dump file itself is never opened for writing. Until 2026-12-06 this
// resumed by sending Range from the size of the existing dump file with no
// If-Range: when upstream had published a newer dump, the server returned the
// new dump's tail past the old file's length and it was appended to the old
// file, giving a file of exactly the new size that was the old dump plus
// garbage, reported as a complete download in seconds.
func downloadAttempt(dumpType, sourceURL, targetPath string, tracker *DownloadTracker, progress ProgressFunc) error {
	partPath := targetPath + partSuffix
	validatorPath := partPath + validatorSuffix

	var existingSize int64
	var validator string
	if info, err := os.Stat(partPath); err == nil {
		existingSize = info.Size()
		if b, err := os.ReadFile(validatorPath); err == nil {
			validator = strings.TrimSpace(string(b))
		}
		if validator == "" {
			// Nothing proves which file these bytes came from.
			existingSize = 0
		}
	}

	req, err := http.NewRequest(http.MethodGet, sourceURL, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	if existingSize > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existingSize))
		req.Header.Set("If-Range", validator)
	}

	client := &http.Client{Timeout: 0} // no timeout for large downloads
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	var totalSize int64 = -1
	switch resp.StatusCode {
	case http.StatusOK:
		// A fresh copy: either nothing to resume, or the remote file changed
		// (If-Range did not match) and the server sent the whole new one.
		existingSize = 0
		if resp.ContentLength >= 0 {
			totalSize = resp.ContentLength
		}
		if err := os.WriteFile(validatorPath, []byte(responseValidator(resp)), 0o644); err != nil {
			return fmt.Errorf("failed to record download validator: %w", err)
		}
	case http.StatusPartialContent:
		if existingSize == 0 {
			return errRestart
		}
		start, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != existingSize {
			return errRestart
		}
		totalSize = total
	case http.StatusRequestedRangeNotSatisfiable:
		// The .part is not a prefix the server can continue: start over.
		return errRestart
	default:
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, sourceURL)
	}

	if tracker != nil {
		tracker.set(dumpType, &DownloadProgress{
			DumpType: dumpType, Status: "downloading",
			Downloaded: existingSize, TotalSize: totalSize,
			Source: sourceURL, StartedAt: time.Now(),
		})
	}

	flags := os.O_CREATE | os.O_WRONLY
	if existingSize > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		return fmt.Errorf("failed to open download file: %w", err)
	}
	defer f.Close()

	started := time.Now()
	buf := make([]byte, 256*1024)
	downloaded := existingSize
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				return fmt.Errorf("failed to write: %w", writeErr)
			}
			downloaded += int64(n)
			if progress != nil {
				progress("downloading", downloaded, totalSize)
			}
			if tracker != nil {
				tracker.set(dumpType, &DownloadProgress{
					DumpType: dumpType, Status: "downloading",
					Downloaded: downloaded, TotalSize: totalSize,
					Source: sourceURL, StartedAt: started,
				})
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return fmt.Errorf("download interrupted: %w", readErr)
		}
	}
	if totalSize >= 0 && downloaded != totalSize {
		return fmt.Errorf("download incomplete: got %d of %d bytes", downloaded, totalSize)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("failed to sync download: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close download: %w", err)
	}

	// Read the whole stream before it replaces the dump an import would read.
	// A bad copy is discarded so the next attempt starts clean.
	if err := verifyGzip(partPath, progress); err != nil {
		discardPart(targetPath)
		return fmt.Errorf("downloaded %s is not a valid gzip stream: %w", dumpType, err)
	}
	if err := os.Rename(partPath, targetPath); err != nil {
		return fmt.Errorf("failed to move download into place: %w", err)
	}
	_ = os.Remove(validatorPath)

	if tracker != nil {
		tracker.set(dumpType, &DownloadProgress{
			DumpType: dumpType, Status: "complete",
			Downloaded: downloaded, TotalSize: downloaded, Source: sourceURL,
		})
	}

	return nil
}

// verifyGzip reads path to the end through a (multistream) gzip reader, which
// checks every member's CRC and length and fails on trailing bytes that are not
// a gzip header.
func verifyGzip(path string, progress ProgressFunc) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var src io.Reader = f
	if progress != nil {
		var total int64 = -1
		if info, err := f.Stat(); err == nil {
			total = info.Size()
		}
		src = &progressReader{r: f, total: total, report: progress}
	}
	zr, err := gzip.NewReader(bufio.NewReaderSize(src, 1<<20))
	if err != nil {
		return err
	}
	defer zr.Close()
	_, err = io.Copy(io.Discard, zr)
	return err
}

// progressReader reports the compressed bytes read while verifying: reading a
// 12.7 GB dump through gzip takes minutes, long enough on its own to trip the
// stuck-op watchdog.
type progressReader struct {
	r      io.Reader
	done   int64
	total  int64
	report ProgressFunc
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.done += int64(n)
		p.report("verifying", p.done, p.total)
	}
	return n, err
}
