// file: core/kernel/schedparity_starter.go
// version: 0.1.0
// guid: 4e8a2c17-b305-49d6-a7f1-6c0d93e5b821
// last-edited: 2026-11-28

//go:build schedparity

package kernel

import (
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/tasks"
)

// ScheduleParityStarter is the test-only hook behind the schedparity build tag:
// the stager the scheduler starts through, handed to the schedule kit
// (tasks/taskstest/schedule Config.Starter) by the app's schedule parity test
// (internal/books/schedule_parity_test.go, F5-14). The kit refuses to run without
// a starter, because a scheduler's starts carry the schedule origin only through
// a stager the executor minted (executor.ScheduleStager), and the kernel is that
// stager's one non-test caller (archtest's TestSystemStartMinters_*). An app
// package cannot mint it, so the app's parity test reaches it here.
//
// The file is built only by the jobs that pass -tags schedparity (the Makefile's
// test-schedparity target and the CI job that calls it). No release build, no
// Dockerfile and no default test run carries it (core/archtest's
// TestScheduleParityTag_InNoReleaseBuild), so no binary a person runs can mint
// the schedule origin from outside the kernel's own boot.
func ScheduleParityStarter(x tasks.Executor) (tasks.Stager, error) {
	return executor.ScheduleStager(x)
}
