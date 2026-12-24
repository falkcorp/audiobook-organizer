// file: internal/metadata/narrator_credit_test.go
// guid: bdab6a57-1429-41a4-a8c8-a1292e8edf0f

package metadata

import "testing"

func TestSplitNarratorCredit(t *testing.T) {
	for _, c := range []struct {
		in, rest, narrator string
		ok                 bool
	}{
		{"The Copper Tide - read by Tobin Marsh", "The Copper Tide", "Tobin Marsh", true},
		{"The Copper Tide - Mara Quill - Narrated by Tobin Marsh", "The Copper Tide - Mara Quill", "Tobin Marsh", true},
		{"The Copper Tide (read by Tobin Marsh)", "The Copper Tide", "Tobin Marsh", true},
		{"The Copper Tide_read by Tobin Marsh", "The Copper Tide", "Tobin Marsh", true},
		{"read by Tobin Marsh", "", "Tobin Marsh", true},
		{"The Copper Tide - read by narrator", "The Copper Tide", "", true},
		{"The Copper Tide, read by the author", "The Copper Tide", "", true},
		{"The Letter Read by Everyone", "The Letter Read by Everyone", "", false},
		{"Bread by Tobin Marsh", "Bread by Tobin Marsh", "", false},
		{"The Copper Tide", "The Copper Tide", "", false},
	} {
		rest, narrator, ok := SplitNarratorCredit(c.in)
		if rest != c.rest || narrator != c.narrator || ok != c.ok {
			t.Errorf("%q: got %q, %q, %v; want %q, %q, %v", c.in, rest, narrator, ok, c.rest, c.narrator, c.ok)
		}
	}
}
