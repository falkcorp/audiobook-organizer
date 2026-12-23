// file: internal/metadata/blank_start_test.go
// guid: bf3fa05c-d0c5-40ac-8401-ee19aa5bb463

package metadata

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A file whose first part never arrived has no tags at its front, and TagLib
// looks for the first sound frame byte by byte: on prod (2026-12-22) a 598 MB
// file kept the book's page from ever loading.
func TestExtractMetadata_AFileThatStartsBlankAnswersAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Lespada.mp3")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 600<<20); err != nil {
		t.Fatal(err)
	}
	done := make(chan Metadata, 1)
	go func() {
		m, err := ExtractMetadata(path, nil)
		if err != nil {
			t.Errorf("ExtractMetadata: %v", err)
		}
		done <- m
	}()
	select {
	case m := <-done:
		if m.Title != "Lespada" || !m.UsedFilenameFallback {
			t.Fatalf("got %+v, want the title from the file name", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still reading a file with no tags after 5 s")
	}
}

func TestStartsBlank(t *testing.T) {
	for name, tc := range map[string]struct {
		data []byte
		want bool
	}{
		"blank":            {make([]byte, 2*blankStart), true},
		"tag at the front": {append([]byte("ID3"), make([]byte, 2*blankStart)...), false},
		"a little padding": {append(make([]byte, blankStart/2), "\xff\xfb\x90\x64"...), false},
		"short and blank":  {make([]byte, 100), false},
		"empty":            {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if got := startsBlank(f); got != tc.want {
				t.Fatalf("startsBlank = %v, want %v", got, tc.want)
			}
		})
	}
}
