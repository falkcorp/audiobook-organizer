// file: internal/books/head_schedule_golden_test.go
// guid: 3b6b6562-3bb0-485f-ad3c-4173d5dbecf4

package books

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
)

// headSchedule is everything HEAD's scheduler did in one parity scenario: what
// runParity compares core with. The files are that scheduler's own answers,
// written from it just before it was deleted
// (docs/plans/2026-12-retire-head-job-system.md, PR 4), so they cannot be
// regenerated: a scenario whose steps or config change needs its file edited by
// hand, and one with no file cannot be added.
type headSchedule struct {
	Settings map[string]string                `json:"settings"` // HEAD's rows after the history before the scenario
	Tasks    map[string]int                   `json:"tasks"`    // fires by HEAD task name
	Params   map[tasks.Kind][]json.RawMessage `json:"params"`   // what each fire was sent
	// Steps holds only the steps where HEAD did something or a clock moved.
	Steps map[int]headScheduleStep `json:"steps"`
}

type headScheduleStep struct {
	Lines  []string                 `json:"lines"`  // rendered as coreLines renders core's events
	Clocks map[tasks.Kind]time.Time `json:"clocks"` // the clocks that changed at this step
}

var headScheduleName = regexp.MustCompile(`[^A-Za-z0-9]+`)

// loadHeadSchedule reads the running scenario's frozen file.
func loadHeadSchedule(t *testing.T) headSchedule {
	t.Helper()
	name := strings.Trim(headScheduleName.ReplaceAllString(t.Name(), "-"), "-") + ".json"
	b, err := os.ReadFile(filepath.Join("testdata", "head_schedule", name))
	require.NoError(t, err, "no frozen HEAD schedule for this scenario")
	var s headSchedule
	require.NoError(t, json.Unmarshal(b, &s))
	return s
}

// tagWriterKind left the nightly window on purpose after the freeze: HEAD ran it
// there once a night, core ticks it on its own while tag writes are allowed
// (TestTagWriterSchedule).
const tagWriterKind tasks.Kind = "books.library.write-back-pending"

// withoutTagWriter is a step's lines with tagWriterKind taken out of the window's
// members. legacyScheduledKinds leaves it out of core's side.
func withoutTagWriter(lines []string) []string {
	var out []string
	for _, l := range lines {
		members, ok := strings.CutPrefix(l, "window [")
		if !ok {
			out = append(out, l)
			continue
		}
		ms := slices.DeleteFunc(strings.Fields(strings.TrimSuffix(members, "]")), func(m string) bool { return m == string(tagWriterKind) })
		if len(ms) > 0 {
			out = append(out, "window ["+strings.Join(ms, " ")+"]")
		}
	}
	return out
}

// replay is what HEAD did at each of a scenario's n steps, less the tag writer's
// window runs, and every clock it held after each.
func (s headSchedule) replay(t *testing.T, n int) (lines [][]string, clocks []map[tasks.Kind]time.Time) {
	t.Helper()
	held := map[tasks.Kind]time.Time{}
	for i := range n {
		maps.Copy(held, s.Steps[i].Clocks)
		lines = append(lines, withoutTagWriter(s.Steps[i].Lines))
		clocks = append(clocks, maps.Clone(held))
	}
	last := slices.Max(append(slices.Collect(maps.Keys(s.Steps)), -1))
	require.Less(t, last, n, "the frozen file holds a step the scenario does not have")
	return lines, clocks
}

// headTaskDefIDs is HEAD's scheduler task name to def ID map (taskV2DefIDs),
// from the frozen copy the kind rename map is generated from.
func headTaskDefIDs(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("kindrename", "testdata", "head_scheduler_tasks.golden"))
	require.NoError(t, err)
	out := map[string]string{}
	for l := range strings.Lines(string(b)) {
		if f := strings.Fields(l); len(f) == 3 && f[0] == "task" {
			out[f[1]] = f[2]
		}
	}
	require.NotEmpty(t, out)
	return out
}
