// file: core/kernel/startup_steps_guard_test.go
// version: 1.0.0
// guid: 7c3e1a95-4b2d-4f80-a6e9-0d5b82c4f173
// last-edited: 2026-12-09

package kernel

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/archtest"
	"github.com/falkcorp/mediacore/health"
)

// TestStartupSteps_KernelRunsOnlyTableRows is TODO-F8-03-BOOT-WIRING's
// acceptance (05-health §5H.6, I4): archtest's startup guard over the kernel
// against the real table, health.CoreStartupSteps(). Every t.startup.Run step
// the kernel runs is a literal row of it, and the one core row that is the
// kernel's own (EnsureSecureStateDir, step 0 of P0) is run.
//
// The other core rows are HEAD's boot steps, which the app runs through
// Deps.Startup (internal/books boot.go and server_lifecycle.go), outside this
// module: "never run" here is expected for exactly those, and books' own guard
// (internal/books TestStartupTable_MatchesRunCallSites) holds every row of the
// process table, core's included, to a Run call.
func TestStartupSteps_KernelRunsOnlyTableRows(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the core module's packages")
	}
	var table []string
	for _, s := range health.CoreStartupSteps() {
		table = append(table, s.Name)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := archtest.ModuleRoot(wd)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := archtest.StartupStepFindings(root, table, "kernel")
	if err != nil {
		t.Fatal(err)
	}
	appRun := map[string]bool{
		"guardAgainstKeyRegeneration": true, "initEncryption": true, "config.Validate": true,
		"opRegistrationGate": true, "http": true,
	}
	for _, f := range findings {
		name, ok := strings.CutPrefix(f, "table row ")
		if ok {
			if q, err := strconv.Unquote(strings.SplitN(name, " ", 2)[0]); err == nil && appRun[q] &&
				strings.HasSuffix(f, "is never run by any Startup.Run call") {
				continue
			}
		}
		t.Error(f)
	}
}
