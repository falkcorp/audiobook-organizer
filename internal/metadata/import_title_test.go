// file: internal/metadata/import_title_test.go
// guid: 32499d4b-3ce7-4fc6-b930-a3152fcd9efd

package metadata

import (
	"os"
	"path/filepath"
	"testing"
)

func TestImportedTitle(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"shelf/03 - Quillmoor.m4b", "shelf/04 - Brackenfall.m4b",
		"parts/01 - Quillmoor.mp3", "parts/02 - Quillmoor.mp3",
		"tracks/Track01.mp3", "tracks/Track02.mp3",
		"alone/12 - Quillmoor.mp3",
	} {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exts := []string{".mp3", ".m4b"}
	cases := []struct {
		name, title, file string
		dur               int
		want              string
	}{
		{"numbered book beside other books", "03 - Quillmoor", "shelf/03 - Quillmoor.m4b", 36000, "Quillmoor"},
		{"one chapter of several", "01 - Quillmoor", "parts/01 - Quillmoor.mp3", 3600, "01 - Quillmoor"},
		{"chapter known only by its tag", "02 - Quillmoor", "tracks/Track02.mp3", 0, "02 - Quillmoor"},
		{"short file alone in its folder", "12 - Quillmoor", "alone/12 - Quillmoor.mp3", 600, "12 - Quillmoor"},
		{"long file alone in its folder", "12 - Quillmoor", "alone/12 - Quillmoor.mp3", 36000, "Quillmoor"},
		{"book of several files", "2 - Quillmoor", "", 0, "Quillmoor"},
		{"real number title", "1984", "", 0, "1984"},
		{"real number title with a word", "96 Hours", "", 0, "96 Hours"},
		{"real date title", "11/22/63", "", 0, "11/22/63"},
		{"number then chapter", "01 - Chapter 3", "", 0, "01 - Chapter 3"},
	}
	for _, c := range cases {
		file := c.file
		if file != "" {
			file = filepath.Join(dir, file)
		}
		if got := ImportedTitle(c.title, file, c.dur, exts); got != c.want {
			t.Errorf("%s: ImportedTitle(%q) = %q, want %q", c.name, c.title, got, c.want)
		}
	}
}

func TestSameTitleButForPrefix(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"03 - Quillmoor", "Quillmoor", true},
		{"Quillmoor", "03 - quillmoor", true},
		{"1 - Quillmoor", "2 - Quillmoor", true},
		{"Quillmoor", "Quillmoor", false},
		{"03 - Quillmoor", "Brackenfall", false},
		{"1984", "Quillmoor", false},
	}
	for _, c := range cases {
		if got := SameTitleButForPrefix(c.a, c.b); got != c.want {
			t.Errorf("SameTitleButForPrefix(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
