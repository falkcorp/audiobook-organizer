// file: internal/server/handlers/metadata/browse_test.go
// guid: 8915a369-153a-415f-8ea4-b0928d97be82

package metadatahandler

import "testing"

func TestSeriesResults(t *testing.T) {
	for _, tc := range []struct {
		query, series string
		want          bool
	}{
		{" SHADOW slave ", "Shadow Slave", true},
		{"Shadow", "Shadow Slave", false},
		{"Shadow Slave", "Shadow Slave Returns", false},
		{"", "", false},
	} {
		if got := seriesMatcher(tc.query)(tc.series); got != tc.want {
			t.Errorf("%q / %q: %v", tc.query, tc.series, got)
		}
	}
}
