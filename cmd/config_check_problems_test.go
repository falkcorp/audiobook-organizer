// file: cmd/config_check_problems_test.go
// version: 0.1.0
// guid: 3c7e9a41-60d2-4f8b-b15e-9a2d7c4e8f63
// last-edited: 2026-11-28

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// The one line a passing config check ends with (F7-09 D6 r6 m2), pinned as
// literal text here so a change to configCheckPassed is a deliberate edit of both.
const wantPassLine = "checked: operator-supplied values; stored values are validated at start"

const scansPath = "modules.books.scan.concurrent_scans"

// TestConfigCheck_RefusesAnOperatorSettingStartRefuses (r6 m2): config check ran
// the projection, which accepts a value that decodes, and not the validation the
// start runs after it, so a negative concurrent_scans passed the check and stopped
// the server with "invalid configuration". A setting an operator layer sets is now
// judged by config.Problems, through every layer, and the setting is named.
// Mutant: drop the OperatorProblems call from configCheckProjection and every row
// fails by name (exit 0, no problem printed).
func TestConfigCheck_RefusesAnOperatorSettingStartRefuses(t *testing.T) {
	for _, l := range []struct {
		name  string
		apply func(t *testing.T) []string
	}{
		{"environment", func(t *testing.T) []string {
			t.Setenv(cutover.CanonicalEnv(coreconfig.Path(scansPath)), "-1")
			return nil
		}},
		{"operator file", func(t *testing.T) []string {
			file := filepath.Join(t.TempDir(), "gotham.yaml")
			doc := "modules:\n  books:\n    scan:\n      concurrent_scans: -1\n"
			if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"--config", file}
		}},
		{"--set flag", func(t *testing.T) []string { return []string{"--set", scansPath + "=-1"} }},
	} {
		t.Run(l.name, func(t *testing.T) {
			isolateInitConfig(t)
			out, err := runConfigCheck(t, l.apply(t)...)
			if err == nil {
				t.Fatalf("config check exited 0 on a negative concurrent_scans\n%s", out)
			}
			if !errors.Is(err, errConfigCheckInvalid) {
				t.Errorf("config check = %v, want errConfigCheckInvalid\n%s", err, out)
			}
			if !strings.Contains(out, "concurrent_scans must be >= 0") {
				t.Errorf("config check does not name the setting and the rule:\n%s", out)
			}
			if strings.Contains(out, wantPassLine) {
				t.Errorf("a failing check printed the pass line:\n%s", out)
			}
		})
	}
}

// TestConfigCheck_DoesNotJudgeWhatNoOperatorLayerSets (r6 m2): a problem that
// needs a value the operator layers do not give is the start's to judge. The
// disk-quota percentage is out of range only while the disk-quota switch is on; an
// operator that sets the percentage alone (the switch may be stored) is not
// refused, and the pass line says what was not seen. It pins the documented
// boundary (a problem that needs a stored value passes, with the line that says
// so). The lock test itself is killed by TestOperatorProblems_OnlyLockedSettings
// in internal/books: a layer-set value here makes no problem to wrongly refuse.
func TestConfigCheck_DoesNotJudgeWhatNoOperatorLayerSets(t *testing.T) {
	isolateInitConfig(t)
	t.Setenv(cutover.CanonicalEnv("modules.books.quota.disk_quota_percent"), "101")
	out, err := runConfigCheck(t)
	if err != nil {
		t.Fatalf("config check = %v on a value only a stored switch could make a problem\n%s", err, out)
	}
	if !strings.Contains(out, wantPassLine) {
		t.Errorf("config check does not say what it did not see:\n%s", out)
	}
}

// TestConfigCheck_PassLineIsPrintedOnceAndOnlyOnAPass (r6 m2): a clean check ends
// with exactly one wantPassLine; a refusal by core's list, by the books boot, by
// the projection or by a problem never prints it, because the line says the
// operator values were fine. Mutant: print it before the projection and the
// projection row fails; print it twice and the clean row fails.
func TestConfigCheck_PassLineIsPrintedOnceAndOnlyOnAPass(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		isolateInitConfig(t)
		out, err := runConfigCheck(t, "--set", "integrations.notify.email.port=587")
		if err != nil {
			t.Fatalf("config check = %v\n%s", err, out)
		}
		if n := strings.Count(out, wantPassLine); n != 1 {
			t.Errorf("the pass line is printed %d times:\n%s", n, out)
		}
		if lines := strings.Split(strings.TrimSpace(out), "\n"); lines[len(lines)-1] != wantPassLine {
			t.Errorf("the pass line is not the last line:\n%s", out)
		}
	})
	for name, setup := range map[string]func(t *testing.T) []string{
		"a retired name": func(t *testing.T) []string {
			t.Setenv("ABO_INTEGRATIONS_AI_OPENAI_BASE_URL", "http://192.0.2.7/v1")
			return nil
		},
		"a value the projection cannot read": func(t *testing.T) []string {
			return []string{"--set", "integrations.notify.email.port=penguin-gotham"}
		},
		"a problem": func(t *testing.T) []string { return []string{"--set", scansPath + "=-1"} },
	} {
		t.Run(name, func(t *testing.T) {
			isolateInitConfig(t)
			out, err := runConfigCheck(t, setup(t)...)
			if err == nil {
				t.Fatalf("config check exited 0\n%s", out)
			}
			if strings.Contains(out, "checked: operator-supplied") {
				t.Errorf("a failing check printed the pass line:\n%s", out)
			}
		})
	}
}
