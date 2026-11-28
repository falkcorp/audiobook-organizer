// file: internal/arch/schedparity_tag_test.go
// version: 0.1.0
// guid: a3d70e5c-8f29-4b16-9c04-e1b6f2a8d537
// last-edited: 2026-11-28

package arch

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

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
	var files []string
	for _, pat := range []string{".goreleaser*", "Dockerfile*", "Makefile*", ".github/workflows/*.yml", ".github/workflows/*.yaml", ".woodpecker/*.yaml", ".woodpecker/*.yml", "scripts/**/*.sh"} {
		m, _ := filepath.Glob(filepath.Join(root, pat))
		files = append(files, m...)
	}
	if len(files) < 5 {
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
