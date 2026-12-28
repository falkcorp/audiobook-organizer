// file: internal/books/head_schedule_golden_test.go
// guid: 3b6b6562-3bb0-485f-ad3c-4173d5dbecf4

package books

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
)

var updateHeadSchedule = flag.Bool("update-head-schedule", false, "rewrite testdata/head_schedule from HEAD's scheduler")

// headSchedule is everything HEAD's scheduler did in one parity scenario: what
// runParity compares core with. The files are the oracle's answers frozen while
// HEAD's scheduler still exists to give them, so it can be deleted
// (docs/plans/2026-12-retire-head-job-system.md, PR 4) and core checked against
// the files. Once it is gone they cannot be regenerated.
type headSchedule struct {
	Header   map[string]string                `json:"_header"`
	Settings map[string]string                `json:"settings,omitempty"` // HEAD's rows after the scenario's pre steps
	Tasks    map[string]int                   `json:"tasks"`              // fires by HEAD task name
	Params   map[tasks.Kind][]json.RawMessage `json:"params,omitempty"`   // what each fire was sent
	// Steps holds only the steps where HEAD did something or a clock moved.
	Steps map[int]headScheduleStep `json:"steps"`
}

type headScheduleStep struct {
	Lines  []string                 `json:"lines,omitempty"`  // headLines
	Clocks map[tasks.Kind]time.Time `json:"clocks,omitempty"` // the clocks that changed at this step
}

var headScheduleName = regexp.MustCompile(`[^A-Za-z0-9]+`)

// checkHeadSchedule compares HEAD's side of the running scenario with its frozen
// file, or writes the file under -update-head-schedule.
func checkHeadSchedule(t *testing.T, res parityResult, clocks []map[tasks.Kind]time.Time) {
	t.Helper()
	got := headSchedule{Settings: res.settings, Tasks: res.headTasks, Params: res.headParams, Steps: map[int]headScheduleStep{}}
	prev := map[tasks.Kind]time.Time{}
	for i, lines := range res.head {
		st := headScheduleStep{Lines: lines, Clocks: map[tasks.Kind]time.Time{}}
		for k, at := range clocks[i] {
			if !prev[k].Equal(at) {
				st.Clocks[k] = at.UTC()
			}
			prev[k] = at
		}
		require.Len(t, clocks[i], len(prev), "HEAD dropped a clock, which the file cannot say")
		if len(st.Lines) > 0 || len(st.Clocks) > 0 {
			got.Steps[i] = st
		}
	}
	name := strings.Trim(headScheduleName.ReplaceAllString(t.Name(), "-"), "-") + ".json"
	path := filepath.Join("testdata", "head_schedule", name)
	if *updateHeadSchedule {
		got.Header = map[string]string{"file": "internal/books/" + filepath.ToSlash(path), "guid": headScheduleGUID(t, path)}
		b, err := json.Marshal(got)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, append(b, '\n'), 0o644))
		return
	}
	b, err := os.ReadFile(path)
	require.NoError(t, err, "no frozen HEAD schedule for this scenario")
	var want headSchedule
	require.NoError(t, json.Unmarshal(b, &want))
	want.Header = nil
	wantJSON, err := json.MarshalIndent(want, "", " ")
	require.NoError(t, err)
	gotJSON, err := json.MarshalIndent(got, "", " ")
	require.NoError(t, err)
	require.Equal(t, string(wantJSON), string(gotJSON), "HEAD's scheduler no longer does what %s froze", path)
}

// headScheduleGUID keeps a file's guid across a rewrite.
func headScheduleGUID(t *testing.T, path string) string {
	t.Helper()
	if b, err := os.ReadFile(path); err == nil {
		var old headSchedule
		if json.Unmarshal(b, &old) == nil && old.Header["guid"] != "" {
			return old.Header["guid"]
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
