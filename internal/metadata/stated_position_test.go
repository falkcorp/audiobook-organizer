// file: internal/metadata/stated_position_test.go
// guid: de43bdcf-6d27-43c4-ab5d-9ffeb9656134

package metadata

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStatesPosition(t *testing.T) {
	for _, c := range []struct {
		text, series, title string
		position            int
		want                bool
	}{
		{"Tidewater Pact - 2 - Night Falls", "Tidewater Pact", "Night Falls", 2, true},
		{"Tidewater Pact - 003 - Night Falls", "The Tidewater Pact", "Night Falls", 3, true},
		{"Night Falls - Book Four of the Tidewater Pact Series", "Tidewater Pact", "Night Falls", 4, true},
		{"Night Falls (The Tidewater Pact, Book 7) (Unabridged)", "tidewater pact", "Night Falls", 7, true},
		{"Night Falls: Tidewater Pact #3", "Tidewater Pact", "Night Falls", 3, true},
		{"Book 12 - Night Falls - Tidewater Pact Series", "The Tidewater Pact", "Night Falls", 12, true},
		{"Night Falls, Book 1", "Night Falls", "Night Falls", 1, true},
		{"Tidewater Pact Series 3.5 - Night Falls", "Tidewater Pact", "Night Falls", 3, true},

		{"8 - Night Falls", "Night Falls", "Night Falls", 8, false},
		{"2 - Night Falls - Tidewater Pact", "Tidewater Pact", "Night Falls", 2, false},
		{"Night Falls - 8", "Night Falls", "Night Falls", 8, false},
		{"Tidewater Pact - 8 of 9", "Tidewater Pact", "Night Falls", 8, false},
		{"Tidewater Pact - Part 8", "Tidewater Pact", "Night Falls", 8, false},
		{"10", "Tidewater Pact", "Night Falls", 10, false},
		{"Tidewater Pact - 2 - Night Falls", "Tidewater Pact", "Night Falls", 3, false},
		{"Tidewater Pact - 2 - Night Falls", "", "Night Falls", 2, false},
		{"Tidewater Pact 1999", "Tidewater Pact", "Night Falls", 199, false},
		{"Glass Tidewater - 2 - Night Falls", "Water", "Night Falls", 2, false},
		{"The Tidewater Pactum 2", "Tidewater Pact", "Night Falls", 2, false},
	} {
		require.Equal(t, c.want, StatesPosition(c.text, c.series, c.title, c.position), "%q in %q", c.text, c.series)
	}
}
