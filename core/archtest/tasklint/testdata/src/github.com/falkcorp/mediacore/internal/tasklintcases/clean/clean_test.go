// file: core/archtest/tasklint/testdata/src/github.com/falkcorp/mediacore/internal/tasklintcases/clean/clean_test.go
// guid: 262cd051-9412-44a0-a9ce-d84f0b366b2a

package clean

import "github.com/falkcorp/mediacore/tasks"

// Test files are never reported: an unregistered kind, an empty Sequential
// reason and a Common without Help here are not findings.
var testOnly = tasks.Task("clean.test-only", tasks.TaskSpec[tasks.NoParams, tasks.NoResult]{
	Common: tasks.Common{Title: "x"}})

var seq = tasks.Sequential("")
