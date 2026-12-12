// file: internal/seqnum/race_enabled_norace_test.go
// guid: b17d4e83-0f5a-4c92-8d36-5a2e9c7f1084

//go:build !race

package seqnum

// raceEnabled is false in a normal test build; see race_enabled_race_test.go.
const raceEnabled = false
