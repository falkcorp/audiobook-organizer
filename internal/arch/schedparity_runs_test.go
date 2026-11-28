// file: internal/arch/schedparity_runs_test.go
// version: 0.1.0
// guid: c58e2d17-4a93-4f06-b7d1-39a0e6f4c825
// last-edited: 2026-11-28

package arch

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// schedParityTarget is the make target that runs the schedule parity oracle.
const schedParityTarget = "test-schedparity"

// requiredParityJob is the ci.yml job (by its `name:`, the check name the
// ruleset requires) whose steps must run the target: a required check that
// already compiles the Go tests, so a red oracle blocks the merge queue. A
// matrix job is never required, so it must not be one.
const requiredParityJob = "Repo Guards"

// makeTargetPrereqs returns the prerequisites of the Makefile target name (the
// words after "name:" on its rule line) and whether the rule exists.
func makeTargetPrereqs(t *testing.T, root, name string) ([]string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `:([^=\n]*)$`)
	m := re.FindSubmatch(b)
	if m == nil {
		return nil, false
	}
	return strings.Fields(string(m[1])), true
}

// TestScheduleParityTag_RunsWhereItBlocks: the parity tests skip without the
// schedparity tag, so a default test run proves nothing about the schedule. The
// oracle must run in four places, each checked on its own (a removed place is
// its own FAIL line): the make target exists, `make test` and `make ci` depend
// on it, ci.yml's required Repo Guards job has a step that runs it (not in a
// matrix, not continue-on-error), and Woodpecker's PR test pipeline runs it.
func TestScheduleParityTag_RunsWhereItBlocks(t *testing.T) {
	root := repoRootForViper(t)

	t.Run("the Makefile has the target", func(t *testing.T) {
		if _, ok := makeTargetPrereqs(t, root, schedParityTarget); !ok {
			t.Errorf("Makefile has no %s target: the schedule parity oracle cannot run anywhere", schedParityTarget)
		}
	})
	for _, parent := range []string{"test", "ci"} {
		t.Run("make "+parent+" runs it", func(t *testing.T) {
			pre, ok := makeTargetPrereqs(t, root, parent)
			if !ok {
				t.Fatalf("Makefile has no %s target", parent)
			}
			for _, p := range pre {
				if p == schedParityTarget {
					return
				}
			}
			t.Errorf("`make %s` does not depend on %s (prerequisites: %v): the oracle skips in that run", parent, schedParityTarget, pre)
		})
	}

	t.Run("a required ci.yml job runs it", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join(root, ".github/workflows/ci.yml"))
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]struct {
				Name            string `yaml:"name"`
				ContinueOnError any    `yaml:"continue-on-error"`
				Strategy        any    `yaml:"strategy"`
				Steps           []struct {
					Run             string `yaml:"run"`
					ContinueOnError any    `yaml:"continue-on-error"`
					If              string `yaml:"if"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(b, &wf); err != nil {
			t.Fatal(err)
		}
		found := false
		for id, j := range wf.Jobs {
			if j.Name != requiredParityJob {
				continue
			}
			found = true
			if j.Strategy != nil || j.ContinueOnError != nil {
				t.Errorf("job %s (%q) has a strategy or continue-on-error: a required check that is either does not gate the queue", id, j.Name)
			}
			ran := false
			for _, s := range j.Steps {
				if strings.TrimSpace(s.Run) == "make "+schedParityTarget && s.ContinueOnError == nil && s.If == "" {
					ran = true
				}
			}
			if !ran {
				t.Errorf("ci.yml job %s (%q, a required check) has no unconditional step running `make %s`: the oracle would skip in every required check", id, j.Name, schedParityTarget)
			}
		}
		if !found {
			t.Errorf("ci.yml has no job named %q: the required check the oracle runs in is gone", requiredParityJob)
		}
	})

	t.Run("Woodpecker's test pipeline runs it", func(t *testing.T) {
		b, err := os.ReadFile(filepath.Join(root, ".woodpecker/test-native-taglib.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var wp struct {
			Steps []struct {
				Name     string   `yaml:"name"`
				Commands []string `yaml:"commands"`
			} `yaml:"steps"`
		}
		if err := yaml.Unmarshal(b, &wp); err != nil {
			t.Fatal(err)
		}
		for _, s := range wp.Steps {
			for _, c := range s.Commands {
				if strings.HasPrefix(strings.TrimSpace(c), "make") && strings.Contains(c, schedParityTarget) {
					return
				}
			}
		}
		t.Errorf(".woodpecker/test-native-taglib.yaml has no step command running `make %s`: the PR test pipeline would skip the oracle", schedParityTarget)
	})
}
