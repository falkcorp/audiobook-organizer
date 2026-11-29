// file: core/internal/restoreswap/escape_evidence.go
// version: 0.1.0
// guid: 4b8e2c71-9a3d-4f06-b5c8-7d1e0a6f3c92
// last-edited: 2026-11-29

package restoreswap

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// escapeEvidenceFile is the escape's Evidence, durable beside escape.started
// in the failed journal's directory. It is written before the escape's first
// move and before escape.started, so a started escape always has it unless an
// older binary started it.
//
// The Evidence has to be taken before the first move because the escape sets
// the failed store aside: a rerun that read the live path afterwards would
// find no store there and record that as absent, which is the one answer that
// can clear the restore hooks.
const escapeEvidenceFile = "escape.evidence.json"

// witnessRank orders what a witness read can say by how much it owes: seen
// owes the restore hooks, unreadable may owe them, absent does not. Any value
// the journal does not name ranks as unreadable (restorejournal.Witness).
func witnessRank(w restorejournal.Witness) int {
	switch w {
	case restorejournal.WitnessSeen:
		return 2
	case restorejournal.WitnessAbsent:
		return 0
	}
	return 1
}

// joinWitness is the reading that owes the most: seen over unreadable over
// absent. A later reading can only move a witness toward owed, never clear it.
func joinWitness(a, b restorejournal.Witness) restorejournal.Witness {
	switch max(witnessRank(a), witnessRank(b)) {
	case 2:
		return restorejournal.WitnessSeen
	case 0:
		return restorejournal.WitnessAbsent
	}
	return restorejournal.WitnessUnreadable
}

// firstNonEmpty keeps the earliest reading of an install ID: the one taken
// before any store changed.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstNum(a, b *uint64) *uint64 {
	if a != nil {
		return a
	}
	return b
}

// escapeFirstEvidence is the Evidence of an escape that has not started: this
// run's reading (src, taken before any move) joined with the failed journal's
// intent (failed, nil when its restore recorded none). The intent's reading of
// the store before that restore and this run's reading of the store the failed
// boot left are both facts about what the restore replaces, so each witness
// takes the one that owes more. The install ID keeps the intent's, the earlier
// reading. The incoming witnesses are this source's alone.
func escapeFirstEvidence(failed, now *restorejournal.Evidence) *restorejournal.Evidence {
	if now == nil {
		now = &restorejournal.Evidence{
			LocationFile:  restorejournal.WitnessUnreadable,
			OutgoingStore: restorejournal.WitnessUnreadable,
			IncomingStore: restorejournal.WitnessUnreadable,
		}
	}
	ev := *now
	if failed == nil {
		return &ev
	}
	ev.LocationFile = joinWitness(failed.LocationFile, now.LocationFile)
	ev.OutgoingStore = joinWitness(failed.OutgoingStore, now.OutgoingStore)
	ev.OutgoingInstallID = firstNonEmpty(failed.OutgoingInstallID, now.OutgoingInstallID)
	return &ev
}

// escapeRerunEvidence is the Evidence of a rerun of an escape that started:
// persisted, the first run's (nil when there is none to read), merged with the
// rerun's own reading now. The location file, the outgoing store and its
// install ID are the persisted ones, never the rerun's reading of the live
// path, which after a set-aside finds no store. The rerun's reading can only
// move a witness toward owed (joinWitness). Everything the rerun reads about
// its own source (incoming witness and install ID, sequence, generation,
// archive) fills what the first run did not record.
func escapeRerunEvidence(persisted, now *restorejournal.Evidence) *restorejournal.Evidence {
	if now == nil {
		now = &restorejournal.Evidence{IncomingStore: restorejournal.WitnessUnreadable}
	}
	if persisted == nil {
		// Escape started, no Evidence to read: the first run's reading of the
		// store it replaced is gone and the live path no longer shows it. Owed.
		// The location file is not among the escape's set-asides
		// (restorejournal.SetAsides moves the DB path, its sidecars and the
		// intent's Targets), so this run's own reading of it stands.
		ev := *now
		ev.OutgoingStore = restorejournal.WitnessUnreadable
		ev.OutgoingInstallID = ""
		return &ev
	}
	ev := *persisted
	ev.LocationFile = joinWitness(persisted.LocationFile, now.LocationFile)
	ev.OutgoingStore = joinWitness(persisted.OutgoingStore, now.OutgoingStore)
	ev.IncomingStore = joinWitness(persisted.IncomingStore, now.IncomingStore)
	ev.IncomingInstallID = firstNonEmpty(persisted.IncomingInstallID, now.IncomingInstallID)
	ev.ArchiveID = firstNonEmpty(persisted.ArchiveID, now.ArchiveID)
	ev.DBPath = firstNonEmpty(persisted.DBPath, now.DBPath)
	ev.SourceJournalSeq = firstNum(persisted.SourceJournalSeq, now.SourceJournalSeq)
	ev.SourceAuditHighWater = firstNum(persisted.SourceAuditHighWater, now.SourceAuditHighWater)
	ev.PlacedGeneration = firstNum(persisted.PlacedGeneration, now.PlacedGeneration)
	return &ev
}

// escapeEvidenceOf is the Evidence this run of the escape records, and
// whether it still has to be persisted (a first run). failed is the failed
// journal's intent Evidence, started whether escape.started exists, and now
// this run's own reading. A persisted file that is missing or does not decode
// is nil (logged): the rerun records the owed side. A rerun does not read
// failed again: the first run joined it into the persisted Evidence.
func (s *Swapper) escapeEvidenceOf(id string, started bool, failed, now *restorejournal.Evidence) (ev *restorejournal.Evidence, persist bool) {
	if !started {
		return escapeFirstEvidence(failed, now), true
	}
	persisted, err := s.readEscapeEvidence(id)
	if err != nil {
		s.o.Logger.Warn("restoreswap: the escape started without readable Evidence; the restore records it as unreadable", "id", id, "err", err)
		persisted = nil
	}
	return escapeRerunEvidence(persisted, now), false
}

func (s *Swapper) writeEscapeEvidence(id string, ev *restorejournal.Evidence) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("restoreswap: encode the escape's evidence: %w", err)
	}
	return writeFileAtomic(s.fs, s.markPath(id, escapeEvidenceFile), b, privateFile)
}

// readEscapeEvidence reads the persisted Evidence; an absent file is an error.
func (s *Swapper) readEscapeEvidence(id string) (*restorejournal.Evidence, error) {
	f, err := s.fs.Open(s.markPath(id, escapeEvidenceFile))
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	var ev restorejournal.Evidence
	if err := json.Unmarshal(b, &ev); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	return &ev, nil
}
