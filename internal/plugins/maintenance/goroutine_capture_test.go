// file: internal/plugins/maintenance/goroutine_capture_test.go
// guid: 8eb4688c-86f3-4db0-897a-051511e50acc

package maintenance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The goroutines started over a loop in extract-wav-clips and
// transcribe-book-intros close over per-iteration variables. These tests give
// every book its own source bytes and require every one of them to arrive in
// exactly one clip, which fails if the captured variables are ever shared
// between iterations (hoisted out of the loop, or a go directive below 1.22).

// copyShim is an ffmpeg that writes its -i input to its last argument.
const copyShim = `src=
prev=
for a; do
  [ "$prev" = -i ] && src="$a"
  prev="$a"
done
cp "$src" "$prev"
`

func wantClips(n int) []string {
	out := make([]string, n)
	for i := range n {
		out[i] = fmt.Sprintf("source-%02d", i)
	}
	return out
}

func readClips(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	slices.Sort(out)
	// extract-wav-clips links each clip under a second, content-hash name, so
	// one source may be listed twice. What matters is that none is missing.
	return slices.Compact(out)
}

func TestExtractWAVClips_EveryBookGetsItsOwnClip(t *testing.T) {
	const n = 3 * extractWAVWorkers
	r := newWAVRun(t, n, copyShim)
	res, err := r.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Extracted != n {
		t.Fatalf("result %+v, want %d extracted", res, n)
	}
	if got := readClips(t, r.cache); !slices.Equal(got, wantClips(n)) {
		t.Fatalf("clip contents = %v, want one clip per source", got)
	}
}

func TestIntroTranscribeExtractOnly_EveryBookGetsItsOwnClip(t *testing.T) {
	const n = 3 * introTranscribeFFWorkers
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\n"+copyShim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Local extraction is refused on a server host; ffmpeg here is the shim.
	t.Setenv("ALLOW_SERVER_DECODE", "1")

	s := t6g4MemStore(t)
	root := t.TempDir()
	for i := range n {
		src := filepath.Join(root, fmt.Sprintf("book-%02d", i), "01.m4b")
		if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, fmt.Appendf(nil, "source-%02d", i), 0o644); err != nil {
			t.Fatal(err)
		}
		b, err := s.CreateBook(&database.Book{Title: fmt.Sprintf("Book %02d", i), FilePath: filepath.Dir(src)})
		if err != nil {
			t.Fatal(err)
		}
		// The clip cache is keyed by the file hash.
		if err := s.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: src, FileHash: fmt.Sprintf("hash-%02d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	p := &Plugin{deps: rootDirDeps{fakeDeps: fakeDeps{store: s}, root: root}}
	if err := p.runIntroTranscribe(context.Background(), liveTranscribeParams(`{"extract_only":true}`), &denomReporter{}); err != nil {
		t.Fatal(err)
	}
	cache := wavCacheDir(root)
	for i := range n {
		got, err := os.ReadFile(cachedClipPath(cache, fmt.Sprintf("hash-%02d", i)))
		if err != nil || string(got) != fmt.Sprintf("source-%02d", i) {
			t.Errorf("book %02d: clip = %q, %v; want its own source", i, got, err)
		}
	}
	if got := readClips(t, cache); !slices.Equal(got, wantClips(n)) {
		t.Fatalf("clip contents = %v, want one clip per source", got)
	}
}
