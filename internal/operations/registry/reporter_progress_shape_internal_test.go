// file: internal/operations/registry/reporter_progress_shape_internal_test.go
// guid: 1c83eead-be8d-4ff8-a4e4-b82ead2a022e

package registry

import "testing"

func TestProgressShape(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"abc", "abc"},
		{"12", "#"},
		{"Books 3/76994", "Books #/#"},
		{"1.5 GB", "# GB"},
		{"delta -3 and +4.25", "delta # and #"},
		{"part-3 of 9", "part-# of #"},
		{"v1.2.3", "v#.#"},
		{"end 5.", "end #."},
		{"x9y99z", "x#y#z"},
		{"Books 3/76994 (scanned 4, skipped 12)", "Books #/# (scanned #, skipped #)"},
	}
	for _, c := range cases {
		if got := progressShape(c.in); got != c.want {
			t.Errorf("progressShape(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
