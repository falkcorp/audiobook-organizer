// file: internal/applygate/race_enabled_norace_test.go
// guid: 9ec58909-ccbd-4a86-8619-4f5635349e4b

//go:build !race

package applygate

// raceEnabled is false in a normal test build; see race_enabled_race_test.go.
const raceEnabled = false
