// file: internal/server/scan_process_message_test.go
// guid: 7f4191e3-e827-4bdc-8667-3296c11fcec2

package server

import "testing"

func TestPendingProgressMessage(t *testing.T) {
	cases := []struct {
		done, batch, queued int
		want                string
	}{
		{40, 120, 5000, "Processed 40 of 120 new or changed files in this batch (folder: Dune); 4960 files left in the scan queue"},
		{3, 3, -1, "Processed 3 of 3 new or changed files in this batch (folder: Dune)"},
		{5, 5, 2, "Processed 5 of 5 new or changed files in this batch (folder: Dune); 0 files left in the scan queue"},
	}
	for _, c := range cases {
		if got := pendingProgressMessage(c.done, c.batch, c.queued, "Dune"); got != c.want {
			t.Errorf("pendingProgressMessage(%d, %d, %d) = %q, want %q", c.done, c.batch, c.queued, got, c.want)
		}
	}
}
