// file: internal/maintenance/jobs/result_guard_race_test.go
// version: 0.1.0
// guid: 3d8c1f64-92a7-4e05-b6c3-a1f07d5e92b8
// last-edited: 2026-11-28

//go:build race

package jobs

// raceEnabled is true when the test binary is built with -race. The two
// worst-case size cells of result_guard_test.go build 100,000 items of about 1 KB
// and encode them several times: under the race detector that is about 100 s and
// 1.8 GB each (measured 2026-11-28), so they run a twentieth of the items there
// and the full 100,000 in the ordinary build, which CI also runs.
const raceEnabled = true
