// file: internal/openlibrary/downloader_test.go
// version: 1.3.0
// guid: a7b8c9d0-e1f2-3a4b-5c6d-7e8f9a0b1c2d
// last-edited: 2026-12-06

package openlibrary

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDumpFilename(t *testing.T) {
	assert.Equal(t, "ol_dump_editions_latest.txt.gz", DumpFilename("editions"))
	assert.Equal(t, "ol_dump_authors_latest.txt.gz", DumpFilename("authors"))
	assert.Equal(t, "ol_dump_works_latest.txt.gz", DumpFilename("works"))
}

func TestDownloadFromHTTPServer(t *testing.T) {
	content := []byte("fake dump content for testing")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(content)
	}))
	defer server.Close()

	dir := t.TempDir()
	targetPath := filepath.Join(dir, "test_dump.txt.gz")

	resp, err := http.Get(server.URL)
	require.NoError(t, err)

	f, err := os.Create(targetPath)
	require.NoError(t, err)
	_, err = f.ReadFrom(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	f.Close()

	data, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	assert.Equal(t, content, data)
}

func TestDownloadTracker(t *testing.T) {
	tracker := NewDownloadTracker()

	// Initial state is idle
	p := tracker.Get("editions")
	assert.Equal(t, "idle", p.Status)
	assert.Equal(t, int64(-1), p.TotalSize)

	// Set progress
	tracker.set("editions", &DownloadProgress{
		DumpType: "editions", Status: "downloading",
		Downloaded: 1024, TotalSize: 2048,
	})

	p = tracker.Get("editions")
	assert.Equal(t, "downloading", p.Status)
	assert.Equal(t, int64(1024), p.Downloaded)
	assert.Equal(t, int64(2048), p.TotalSize)

	// GetAll
	all := tracker.GetAll()
	assert.Len(t, all, 1)
	assert.Equal(t, "downloading", all["editions"].Status)
}

func TestDumpSources(t *testing.T) {
	assert.GreaterOrEqual(t, len(DumpSources), 2, "should have at least 2 download sources")
	assert.Contains(t, DumpSources[0], "openlibrary.org")
	assert.Contains(t, DumpSources[1], "archive.org")
}

func gzipBytes(t *testing.T, text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write([]byte(text))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// serveDump serves content with Range and If-Range support (http.ServeContent),
// under the given ETag, and records the request headers it saw.
func serveDump(t *testing.T, content []byte, etag string, seen *[]http.Header) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = append(*seen, r.Header.Clone())
		}
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "dump.txt.gz", time.Unix(1_700_000_000, 0), bytes.NewReader(content))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadFresh(t *testing.T) {
	content := gzipBytes(t, strings.Repeat("new dump line\n", 1000))
	srv := serveDump(t, content, `"v2"`, nil)
	target := filepath.Join(t.TempDir(), DumpFilename("authors"))
	tracker := NewDownloadTracker()

	require.NoError(t, downloadFromURL("authors", srv.URL, target, tracker, nil))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, content, got)
	assert.NoFileExists(t, target+partSuffix)
	assert.NoFileExists(t, target+partSuffix+validatorSuffix)
	assert.Equal(t, "complete", tracker.Get("authors").Status)
}

// The 2026-12-06 prod corruption: an older, shorter dump sat at the target path
// and the download sent Range from its size, appending the new dump's tail to
// it. The existing dump must be replaced whole, never appended to.
func TestDownloadNeverAppendsToExistingDump(t *testing.T) {
	old := gzipBytes(t, strings.Repeat("february line\n", 200))
	content := gzipBytes(t, strings.Repeat("november line, longer\n", 2000))
	require.Greater(t, len(content), len(old))
	var seen []http.Header
	srv := serveDump(t, content, `"nov"`, &seen)
	target := filepath.Join(t.TempDir(), DumpFilename("editions"))
	require.NoError(t, os.WriteFile(target, old, 0o644))

	require.NoError(t, downloadFromURL("editions", srv.URL, target, nil, nil))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, content, got)
	require.Len(t, seen, 1)
	assert.Empty(t, seen[0].Get("Range"), "must not resume from the existing dump file")
}

func TestDownloadResumesPartWithMatchingValidator(t *testing.T) {
	content := gzipBytes(t, strings.Repeat("resumable line\n", 2000))
	var seen []http.Header
	srv := serveDump(t, content, `"same"`, &seen)
	target := filepath.Join(t.TempDir(), DumpFilename("works"))
	half := len(content) / 2
	require.NoError(t, os.WriteFile(target+partSuffix, content[:half], 0o644))
	require.NoError(t, os.WriteFile(target+partSuffix+validatorSuffix, []byte(`"same"`), 0o644))

	require.NoError(t, downloadFromURL("works", srv.URL, target, nil, nil))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, content, got)
	require.Len(t, seen, 1)
	assert.Equal(t, "bytes="+itoa(half)+"-", seen[0].Get("Range"))
	assert.Equal(t, `"same"`, seen[0].Get("If-Range"))
}

func TestDownloadRestartsPartWhenRemoteChanged(t *testing.T) {
	stale := gzipBytes(t, strings.Repeat("old part line\n", 500))
	content := gzipBytes(t, strings.Repeat("replacement dump line\n", 2000))
	srv := serveDump(t, content, `"new"`, nil)
	target := filepath.Join(t.TempDir(), DumpFilename("works"))
	require.NoError(t, os.WriteFile(target+partSuffix, stale[:len(stale)/2], 0o644))
	require.NoError(t, os.WriteFile(target+partSuffix+validatorSuffix, []byte(`"old"`), 0o644))

	require.NoError(t, downloadFromURL("works", srv.URL, target, nil, nil))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, content, got)
}

func TestDownloadRestartsPartWithoutValidator(t *testing.T) {
	content := gzipBytes(t, strings.Repeat("line\n", 3000))
	var seen []http.Header
	srv := serveDump(t, content, `"x"`, &seen)
	target := filepath.Join(t.TempDir(), DumpFilename("authors"))
	require.NoError(t, os.WriteFile(target+partSuffix, []byte("unknown bytes"), 0o644))

	require.NoError(t, downloadFromURL("authors", srv.URL, target, nil, nil))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, content, got)
	require.Len(t, seen, 1)
	assert.Empty(t, seen[0].Get("Range"))
}

func TestDownloadRejectsCorruptGzipAndKeepsExistingDump(t *testing.T) {
	good := gzipBytes(t, "the dump an import last read\n")
	bad := append(gzipBytes(t, "valid start\n"), 0x01, 0x4e, 0x54, 0x00, 0xff)
	srv := serveDump(t, bad, `"bad"`, nil)
	target := filepath.Join(t.TempDir(), DumpFilename("editions"))
	require.NoError(t, os.WriteFile(target, good, 0o644))

	err := downloadFromURL("editions", srv.URL, target, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid gzip stream")

	got, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	assert.Equal(t, good, got, "a bad download must not replace the existing dump")
	assert.NoFileExists(t, target+partSuffix)
}

func TestParseContentRange(t *testing.T) {
	start, total, ok := parseContentRange("bytes 100-199/1000")
	assert.True(t, ok)
	assert.Equal(t, int64(100), start)
	assert.Equal(t, int64(1000), total)

	_, total, ok = parseContentRange("bytes 5-9/*")
	assert.True(t, ok)
	assert.Equal(t, int64(-1), total)

	_, _, ok = parseContentRange("garbage")
	assert.False(t, ok)
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestDownloadReportsProgressWhileDownloadingAndVerifying(t *testing.T) {
	content := gzipBytes(t, strings.Repeat("progress line\n", 50000))
	srv := serveDump(t, content, `"p"`, nil)
	target := filepath.Join(t.TempDir(), DumpFilename("authors"))

	var phases []string
	var lastDownloaded int64
	err := downloadFromURL("authors", srv.URL, target, nil, func(phase string, done, total int64) {
		if len(phases) == 0 || phases[len(phases)-1] != phase {
			phases = append(phases, phase)
		}
		if phase == "downloading" {
			lastDownloaded = done
			assert.Equal(t, int64(len(content)), total)
		}
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"downloading", "verifying"}, phases)
	assert.Equal(t, int64(len(content)), lastDownloaded)
}
