// file: internal/authorname/placeholder_decorated_test.go
// guid: 93e7a0aa-cf76-4960-bb9e-528c8740e377

package authorname

import "testing"

func TestIsPlaceholderDecorated(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"Unknown Author", true},
		{"  unknown author  ", true},
		{"Unknown Author (Unabridged)", true},
		{"Unknown Author [Unabridged]", true},
		{"Unknown Author (Unabridged) (2019)", true},
		{"", false},
		{"   ", false},
		{"(Unabridged)", false},
		{"Terry Pratchett", false},
		{"Terry Pratchett (Unabridged)", false},
		{"Unknown Authors", false},
	}
	for _, tc := range cases {
		if got := IsPlaceholderDecorated(tc.in); got != tc.want {
			t.Errorf("IsPlaceholderDecorated(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// IsPlaceholder stays exact: its other callers ask about values that are
	// not filename parses.
	if IsPlaceholder("Unknown Author (Unabridged)") {
		t.Error("IsPlaceholder accepted a decorated form; it must stay exact")
	}
}
