// file: core/storage/restorejournal/evidence.go
// version: 0.1.0
// guid: c1e5a830-6b97-4d24-8f3a-0d7b9c4e2a61
// last-edited: 2026-11-28

package restorejournal

// Witness is what one presence read of an offline restore found, recorded as
// the journal's string: "seen", "absent" or "unreadable". Any other value,
// the empty string a missing field decodes to included, is to be read as
// unreadable: the side that owes the restore hooks, never the side that
// clears them.
type Witness string

const (
	WitnessSeen       Witness = "seen"
	WitnessAbsent     Witness = "absent"
	WitnessUnreadable Witness = "unreadable"
)

// Evidence is the raw facts an offline restore (storage restore-offline)
// records at apply time, on its applied_offline record and, copied from the
// in-flight intent, on a marker_written{HooksOwed} record. It is facts and no
// verdict: the next identity boot that reads it decides whether the restore
// hooks are owed. A marker_written{HooksOwed} record with no Evidence (an
// online-staged restore gathers none) reads as owed: absence is the
// fail-closed side, and no field of it ever clears a restore. An applied_offline
// record with no Evidence, written by a build before this field, is a known
// gap: it cannot be rebuilt, and the rule the next boot applies to it belongs
// to the change that reads this record, not to this one.
//
// The three witnesses (each a presence read, never a value):
//
//   - LocationFile: <state_dir>/backup.location.json exists, which the
//     identity build writes on its first serving boot. A stat error other than
//     not-exist is unreadable.
//   - OutgoingStore: the live store the restore replaces holds a serving
//     boot's marker (c/backup/served_boot or journal_head) or any account
//     (c/auth/). No store at the path is absent; a store that opens with none
//     of the three is absent; any other open or read error is unreadable.
//   - IncomingStore: the same three, read in the store the restore places.
//     Unreadable when it could not be read, and for a rerun of an interrupted
//     escape, which does not open it again.
//
// The numbers are pointers because zero is a real value (a new journal's head
// is 0, a store's first generation is 1): nil is "not recorded", and a
// recorded 0 is a reading.
type Evidence struct {
	LocationFile  Witness `json:"location_file"`
	OutgoingStore Witness `json:"outgoing_store"`
	IncomingStore Witness `json:"incoming_store"`

	// OutgoingInstallID and IncomingInstallID are the install markers of the
	// two stores ("" when a store has none or was not read).
	OutgoingInstallID string `json:"outgoing_install_id,omitempty"`
	IncomingInstallID string `json:"incoming_install_id,omitempty"`
	// ArchiveID and DBPath are the intent's.
	ArchiveID string `json:"archive_id,omitempty"`
	DBPath    string `json:"db_path,omitempty"`

	// SourceJournalSeq is the revocation journal head seq the source had, and
	// SourceAuditHighWater its audit high-water mark: recorded only when the
	// source states them. A checkpoint's record states the seq; an archive
	// restored offline states neither, because the R1 extractor
	// (Config.ArchiveExtract) returns only the archive's ID, and no source
	// states the audit high-water at this seam.
	SourceJournalSeq     *uint64 `json:"source_journal_seq,omitempty"`
	SourceAuditHighWater *uint64 `json:"source_audit_high_water,omitempty"`
	// PlacedGeneration is the store generation (c/storage/epoch) of the store
	// the restore places, read when the source was verified; nil when it could
	// not be read.
	PlacedGeneration *uint64 `json:"placed_generation,omitempty"`
}
