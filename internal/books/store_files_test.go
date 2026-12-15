// file: internal/books/store_files_test.go
// guid: 40e82a43-8488-4c48-8732-a54bb263d3eb

package books

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// flipOn is a books module the way serve ships it: Options' paths set
// (declaresFlip is a database named), so its manifest declares the level steps,
// M8 and the upgrade floor.
func flipOn() *booksModule {
	return &booksModule{stateDir: "/srv/gotham/state", dbPath: "/srv/gotham/main.pebble"}
}

// storeDB is the store under a fixture directory laid out as serve lays it out.
func storeDB(dir string) string { return filepath.Join(dir, "db", "audiobooks.pebble") }

// levelsAt reads the level sidecar the store's boot wrote.
func levelsAt(t *testing.T, work string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(storeDB(work) + ".storage-levels")
	require.NoError(t, err)
	out := map[string]string{}
	for f := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(f), " "); ok {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// dirImage is every file under dir by relative path and content, so a boot that
// wrote nothing can be told from one that rewrote a sidecar.
func dirImage(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// Pebble's own files (tables, manifest, WAL, lock) are rewritten by any open:
		// the refusal can come after the open, and a compaction replaces tables
		// without changing a row. The rows are compared by rawKVs; this image is for
		// the sidecars and everything else beside the store.
		if strings.Contains(p, ".pebble"+string(filepath.Separator)) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = string(b)
		return nil
	}))
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }

// changeOf says what a write did to a file whose content went from before to
// after: the bytes it appended (a log line names the boot that wrote it), or,
// for a rewrite, both sizes and the new tail. A bare "changed" left a CI-only
// failure of TestCutoverRefusedByOlderBuilds with nothing to say which boot
// wrote state/logs/abo.log.
func changeOf(before, after string) string {
	const max = 4096
	clip := func(s string) string {
		if len(s) > max {
			return "..." + s[len(s)-max:]
		}
		return s
	}
	if strings.HasPrefix(after, before) {
		return fmt.Sprintf("appended %q", clip(after[len(before):]))
	}
	return fmt.Sprintf("rewritten, %d bytes before and %d after, ending %q", len(before), len(after), clip(after))
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	require.NoError(t, err, s)
	return n
}

// imageDiff names the files that differ between two dirImages (names only: the
// contents are large and a failure message must stay readable).
func imageDiff(before, after map[string]string) []string {
	var out []string
	for k, v := range before {
		if w, ok := after[k]; !ok {
			out = append(out, "removed "+k)
		} else if w != v {
			out = append(out, "changed "+k+": "+changeOf(v, w))
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			out = append(out, "added "+k)
		}
	}
	slices.Sort(out)
	return out
}

// shapedReady reports whether GET /health says "ready":true, read inside the
// API envelope as scripts/deploy_wait_ready.py reads it.
func shapedReady(c *composed) (bool, error) {
	w := c.serve(http.MethodGet, "/health", nil)
	if w.Code != http.StatusOK {
		return false, fmt.Errorf("GET /health: %d %s", w.Code, w.Body.String())
	}
	var doc struct {
		Data struct {
			Ready bool `json:"ready"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		return false, fmt.Errorf("GET /health: %w: %s", err, w.Body.String())
	}
	return doc.Data.Ready, nil
}

// copyR0Corpus copies the pre-R2 store fixture (the R0 corpus' overlay store,
// laid out as serve lays it out: db/audiobooks.pebble beside state/) into a new
// temporary directory: a store R2 never booted, which books' upgrade floor
// refuses.
func copyR0Corpus(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	require.NoError(t, copyR2StoreTree(filepath.Join(r2RepoRoot(t), filepath.FromSlash(r2corpusDirRel), "overlay"), dst))
	return dst
}
