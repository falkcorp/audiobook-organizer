// file: internal/maintenance/jobs/result_guard_norace_test.go
// version: 0.1.0
// guid: e49b72a0-5c18-4d63-8f2e-07a6d3c9b1f5
// last-edited: 2026-11-28

//go:build !race

package jobs

// raceEnabled is false in a normal test build; see result_guard_race_test.go.
const raceEnabled = false
