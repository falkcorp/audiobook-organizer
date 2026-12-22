// file: core/outbox/relay_summary_test.go
// guid: 642fa93d-59f1-4709-a725-6a761e1ca711

package outbox

import "testing"

func TestRelaySummary(t *testing.T) {
	var r relay
	if got := r.summary(); got != "no messages queued or processed" {
		t.Error(got)
	}
	r.sequenced.Add(3)
	r.moved.Add(8)
	if got := r.summary(); got != "3 messages queued, 5 delivery attempts processed" {
		t.Error(got)
	}
}
