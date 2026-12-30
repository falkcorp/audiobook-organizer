// file: core/archtest/tags_test.go
// guid: 751f130c-4ad8-47c5-b385-a03e0144247b

package archtest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestDistinctTagSets: a set is dropped only when an earlier one selects the same
// non-test files of the module; a tag, a GOOS file suffix or a set with its own
// Patterns keeps it, and a tag that only a test file carries does not.
func TestDistinctTagSets(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod":        "module gotham.test/m\n\ngo 1.27\n",
		"a.go":          "package m\n",
		"a_darwin.go":   "package m\n",
		"tagged.go":     "//go:build batman\n\npackage m\n",
		"only_test.go":  "//go:build robin\n\npackage m\n",
		"sub/b.go":      "package sub\n",
		"sub/tagged.go": "//go:build joker\n\npackage sub\n",
	} {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := DistinctTagSets(dir, []TagSet{
		{Name: "default", GOOS: "linux"},
		{Name: "race", GOOS: "linux", Tags: []string{"race"}},
		{Name: "robin", GOOS: "linux", Tags: []string{"robin"}},
		{Name: "batman", GOOS: "linux", Tags: []string{"batman"}},
		{Name: "batman again", GOOS: "linux", Tags: []string{"race", "batman"}},
		{Name: "joker", GOOS: "linux", Tags: []string{"joker"}},
		{Name: "darwin", GOOS: "darwin", CGOEnabled: "0"},
		{Name: "restricted", Patterns: []string{"./sub"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range got {
		names = append(names, s.Name)
	}
	if want := []string{"default", "batman", "joker", "darwin", "restricted"}; !slices.Equal(names, want) {
		t.Errorf("distinct sets %v, want %v", names, want)
	}
	if _, err := DistinctTagSets(t.TempDir(), DefaultTagSet()); err == nil {
		t.Error("a directory with no module was accepted")
	}
}
