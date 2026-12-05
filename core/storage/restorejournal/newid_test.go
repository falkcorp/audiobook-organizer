// file: core/storage/restorejournal/newid_test.go
// version: 0.1.0
// guid: 41bbf341-86b6-4399-b9c7-3260f36a0cab
// last-edited: 2026-11-28

package restorejournal

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// TestNewID_RandomPartIs128Bits: an intent ID names the restore that owns a hook
// completion record, so its random part is 128 bits of crypto/rand, read from the
// ID itself (not from the constant that sets it), after the readable time prefix.
func TestNewID_RandomPartIs128Bits(t *testing.T) {
	at := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	id := NewID(at)
	prefix, rnd, ok := strings.Cut(id, "-")
	if !ok || prefix != "20261128T010203Z" {
		t.Fatalf("ID %q: want the time prefix 20261128T010203Z, a dash, then the random part", id)
	}
	raw, err := hex.DecodeString(rnd)
	if err != nil || rnd != strings.ToLower(rnd) {
		t.Fatalf("random part %q is not lower-case hex: %v", rnd, err)
	}
	if len(raw) != 16 {
		t.Fatalf("random part is %d bytes (%d bits), want 16 bytes (128 bits): %q", len(raw), 8*len(raw), id)
	}
	if !ValidID(id) {
		t.Errorf("ValidID(%q) = false", id)
	}
}

// TestNewID_NeverRepeatsInOneInstant: a thousand IDs minted for the same instant
// are all different.
func TestNewID_NeverRepeatsInOneInstant(t *testing.T) {
	at := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	seen := map[string]bool{}
	for range 1000 {
		id := NewID(at)
		if seen[id] {
			t.Fatalf("ID %q was minted twice for one instant", id)
		}
		seen[id] = true
	}
}

// TestValidID_TakesTheShortFormOfEarlierBuilds: an intent staged before the random
// part was 128 bits (8 hex digits) is still an ID every reader accepts.
func TestValidID_TakesTheShortFormOfEarlierBuilds(t *testing.T) {
	if !ValidID("20261120T010203Z-0badf00d") {
		t.Error("an intent ID of an earlier build is refused")
	}
}

// TestNewID_SortsByTimeByName: two IDs minted in time order sort in time order by
// name, whatever their random parts are, because the readers that pick the newest
// restore (backup's undo point, the rewrite journal's sort) compare names. A
// hundred pairs, so a random part ahead of the time would not pass by luck.
func TestNewID_SortsByTimeByName(t *testing.T) {
	first := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	for i := range 100 {
		a, b := NewID(first), NewID(first.Add(time.Second))
		if a >= b {
			t.Fatalf("pair %d: %q does not sort before %q, minted a second later", i, a, b)
		}
	}
	// the prefix is fixed-width, so a later month or year still sorts after
	late := NewID(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC))
	if early := NewID(time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)); early >= late {
		t.Errorf("%q does not sort before %q", early, late)
	}
}
