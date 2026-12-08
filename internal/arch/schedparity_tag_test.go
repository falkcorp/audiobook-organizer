// file: internal/arch/schedparity_tag_test.go
// version: 0.1.1
// guid: a3d70e5c-8f29-4b16-9c04-e1b6f2a8d537
// last-edited: 2026-12-07

package arch

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// schedParityBuildFiles are the files that can pass a build tag: goreleaser and
// Docker files at the root, every Makefile (the root's and core's), the workflow
// and Woodpecker files, and every .sh and .py file under scripts/ and
// .github/scripts (scripts/ci/go_test_shards.py is where the default test tags
// are passed). filepath.Glob has no "**", so the script trees are walked.
func schedParityBuildFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	for _, pat := range []string{".goreleaser*", "Dockerfile*", "Makefile*", "core/Makefile*", ".github/workflows/*.yml", ".github/workflows/*.yaml", ".woodpecker/*.yaml", ".woodpecker/*.yml"} {
		m, err := filepath.Glob(filepath.Join(root, pat))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	for _, dir := range []string{"scripts", ".github/scripts", "core/scripts"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == "__pycache__" {
					return filepath.SkipDir
				}
				return nil
			}
			if ext := filepath.Ext(p); ext == ".sh" || ext == ".py" {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// schedParityEmbedListFile mirrors core/archtest/tags.go's one tag-set list for
// the embed check (scripts/tests/test_check_embed_context.py fails when the two
// differ). It lists the packages each set builds with go list and builds
// nothing, so its schedparity entry is the one Python line that may name the tag.
var schedParityEmbedListFile = filepath.Join("core", "scripts", "ci", "check_embed_outputs.py")

// schedParityToken matches the schedparity build tag as a token of a -tags
// value (space, comma, quote or '=' on both sides), not the substring of the
// test-schedparity target's name.
var schedParityToken = regexp.MustCompile(`(^|[\s,"'=])schedparity($|[\s,"'])`)

// TestScheduleParityTag_OnlyTestRunsPassIt: the schedparity tag builds
// core/kernel/schedparity_starter.go, the schedule stager only the kernel may
// mint. The only places that may name it are the Makefile's test-schedparity
// target (a go test or go vet) and a CI step that runs `make test-schedparity`
// or a go test with it. goreleaser and every Dockerfile never name it, and no
// line of the Makefile or of a workflow that names it is a build, install,
// release or image line. core/archtest's TestScheduleParityTag_InNoReleaseBuild
// holds the other half: no tag set that builds a release carries it.
func TestScheduleParityTag_OnlyTestRunsPassIt(t *testing.T) {
	root := repoRootForViper(t)
	files := schedParityBuildFiles(t, root)
	if len(files) < 20 {
		t.Fatalf("found %d build files: the cell would be vacuous", len(files))
	}
	noTagAtAll := func(rel string) bool {
		base := filepath.Base(rel)
		return strings.HasPrefix(base, ".goreleaser") || strings.HasPrefix(base, "Dockerfile")
	}
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, p)
		for i, line := range strings.Split(string(b), "\n") {
			code := line
			if c := strings.TrimSpace(line); strings.HasPrefix(c, "#") {
				continue // a comment names the tag to explain it
			}
			if !schedParityToken.MatchString(code) {
				continue
			}
			if rel == schedParityEmbedListFile && strings.HasPrefix(strings.TrimSpace(code), `TagSet("schedparity"`) {
				continue // the embed check's copy of core/archtest's tag-set list: it runs go list, never a build
			}
			switch {
			case noTagAtAll(rel):
				t.Errorf("%s:%d passes the schedparity tag: a release or image build would carry the kernel's schedule stager:\n\t%s", rel, i+1, strings.TrimSpace(line))
			case !strings.Contains(code, "go test") && !strings.Contains(code, "go -C core vet") && !strings.Contains(code, "go vet"):
				t.Errorf("%s:%d names the schedparity tag on a line that is not a go test or go vet:\n\t%s", rel, i+1, strings.TrimSpace(line))
			case strings.Contains(code, "go build") || strings.Contains(code, "go install") || strings.Contains(code, "goreleaser") || strings.Contains(code, "docker build"):
				t.Errorf("%s:%d passes the schedparity tag to a build:\n\t%s", rel, i+1, strings.TrimSpace(line))
			}
		}
	}
	// Control: the matcher sees the tag in the forms a build file uses it, and
	// not in the test-schedparity target's name.
	for _, hit := range []string{`go build -tags schedparity ./...`, `-tags "embed_frontend,schedparity"`, `-tags=schedparity`, `GOFLAGS="-tags=a schedparity"`} {
		if !schedParityToken.MatchString(hit) {
			t.Errorf("control: %q is not matched", hit)
		}
	}
	for _, miss := range []string{`test-schedparity:`, `make test-schedparity`, `.PHONY: test-schedparity`} {
		if schedParityToken.MatchString(miss) {
			t.Errorf("control: %q is matched", miss)
		}
	}
}
