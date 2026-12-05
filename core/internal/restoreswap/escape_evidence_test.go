// file: core/internal/restoreswap/escape_evidence_test.go
// version: 0.1.0
// guid: 6f1d4a83-2b97-4c50-8e3a-9d0c7b5a1e48
// last-edited: 2026-11-29

package restoreswap

import (
	"testing"

	"github.com/falkcorp/mediacore/storage/restorejournal"
)

const (
	seen   = restorejournal.WitnessSeen
	absent = restorejournal.WitnessAbsent
	unread = restorejournal.WitnessUnreadable
)

// A later reading can only move a witness toward owed: seen over unreadable
// over absent, whichever side it came from, and an unnamed value is unreadable.
func TestJoinWitness(t *testing.T) {
	for _, c := range []struct{ a, b, want restorejournal.Witness }{
		{seen, absent, seen}, {absent, seen, seen}, {seen, unread, seen}, {unread, seen, seen},
		{unread, absent, unread}, {absent, unread, unread}, {absent, absent, absent},
		{seen, seen, seen}, {unread, unread, unread},
		{"", absent, unread}, {absent, "", unread}, {"", "", unread}, {"joker", absent, unread},
	} {
		if got := joinWitness(c.a, c.b); got != c.want {
			t.Errorf("joinWitness(%q, %q) = %q, want %q", c.a, c.b, got, c.want)
		}
	}
}

// The first run of an escape: its reading of the store the failed boot left
// joined with the failed restore's intent. The intent's install ID is the
// earlier reading and is kept; the incoming side is this source's alone.
func TestEscapeFirstEvidence(t *testing.T) {
	failed := &restorejournal.Evidence{LocationFile: seen, OutgoingStore: seen, IncomingStore: seen, OutgoingInstallID: "wayne-manor"}
	now := &restorejournal.Evidence{LocationFile: absent, OutgoingStore: absent, IncomingStore: absent, OutgoingInstallID: "arkham", IncomingInstallID: "robin"}
	got := escapeFirstEvidence(failed, now)
	if got.LocationFile != seen || got.OutgoingStore != seen {
		t.Errorf("location, outgoing = %s, %s; want the intent's seen to survive an absent reading", got.LocationFile, got.OutgoingStore)
	}
	if got.OutgoingInstallID != "wayne-manor" {
		t.Errorf("outgoing install = %q, want the intent's, the earlier reading", got.OutgoingInstallID)
	}
	if got.IncomingStore != absent || got.IncomingInstallID != "robin" {
		t.Errorf("incoming = %s, %q; want this source's own reading", got.IncomingStore, got.IncomingInstallID)
	}
	// No intent evidence: this run's reading stands, and none at all is unreadable.
	if got := escapeFirstEvidence(nil, now); got.OutgoingStore != absent || got.OutgoingInstallID != "arkham" {
		t.Errorf("without an intent's evidence = %+v, want this run's reading", got)
	}
	if got := escapeFirstEvidence(nil, nil); got.LocationFile != unread || got.OutgoingStore != unread || got.IncomingStore != unread {
		t.Errorf("with no evidence at all = %+v, want every witness unreadable", got)
	}
	// The intent's install ID is empty (its store had no marker): this run's fills it.
	failed.OutgoingInstallID = ""
	if got := escapeFirstEvidence(failed, now); got.OutgoingInstallID != "arkham" {
		t.Errorf("outgoing install = %q, want this run's when the intent had none", got.OutgoingInstallID)
	}
}

// A rerun: the persisted facts stand; its own reading of the live path, which
// finds nothing once the failed store is set aside, can only add to them.
func TestEscapeRerunEvidence(t *testing.T) {
	seq := uint64(7)
	persisted := &restorejournal.Evidence{LocationFile: seen, OutgoingStore: seen, IncomingStore: unread, OutgoingInstallID: "wayne-manor", SourceJournalSeq: &seq}
	now := &restorejournal.Evidence{LocationFile: absent, OutgoingStore: absent, IncomingStore: absent, OutgoingInstallID: "", IncomingInstallID: "robin"}
	got := escapeRerunEvidence(persisted, now)
	if got.LocationFile != seen || got.OutgoingStore != seen {
		t.Errorf("location, outgoing = %s, %s; want the persisted seen, not the rerun's absent", got.LocationFile, got.OutgoingStore)
	}
	if got.OutgoingInstallID != "wayne-manor" {
		t.Errorf("outgoing install = %q, want the persisted one", got.OutgoingInstallID)
	}
	if got.IncomingStore != unread || got.IncomingInstallID != "robin" || got.SourceJournalSeq == nil || *got.SourceJournalSeq != 7 {
		t.Errorf("incoming side = %+v, want unreadable (join), the rerun's install ID filling the gap, and the persisted seq", got)
	}
	// A rerun reading can still add: an unreadable rerun over a persisted absent is unreadable.
	persisted = &restorejournal.Evidence{LocationFile: absent, OutgoingStore: absent, IncomingStore: absent}
	if got := escapeRerunEvidence(persisted, &restorejournal.Evidence{OutgoingStore: unread}); got.OutgoingStore != unread {
		t.Errorf("a persisted absent joined with an unreadable rerun = %s, want unreadable", got.OutgoingStore)
	}
	// Nothing persisted: the owed side, and no install ID, whatever the rerun read.
	// The escape does not move the location file, so the rerun's own reading of
	// it stands; the store it replaced is unreadable and has no install ID.
	got = escapeRerunEvidence(nil, &restorejournal.Evidence{LocationFile: seen, OutgoingStore: absent, OutgoingInstallID: "arkham", IncomingStore: absent})
	if got.LocationFile != seen || got.OutgoingStore != unread || got.OutgoingInstallID != "" {
		t.Errorf("with nothing persisted = %+v, want the rerun's location reading, the store unreadable and no install ID", got)
	}
}
