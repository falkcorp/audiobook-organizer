// file: core/kernel/restore_hooked_key_test.go
// version: 0.1.0
// guid: 4d8a2c71-6e35-4f90-b1a7-93c5e0d2f648
// last-edited: 2026-11-28

package kernel

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// The completion record of a restore line (c/backup/restore_hooked/<seq>) travels
// inside an archive, so what it says is only believed when it names the run that
// is reading it: a restore boot's intent key, an external line's own identity in
// the verified journal. These cells carry records the live host never wrote
// (keyless, of another run, of another host's journal) and check that the hooks
// run, that the effects of every hook are present, and that the records the host
// did write still end a run for good.

// putHookedRecord writes raw at the restore line seq's record, as a restored archive
// carries it.
func (fx *rxFx) putHookedRecord(seq uint64, raw string) {
	fx.t.Helper()
	ks := fx.bks()
	b := ks.NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.In(ks).Set([]byte(fmt.Sprintf("restore_hooked/%020d", seq)), []byte(raw)); err != nil {
		fx.t.Fatal(err)
	}
	if err := b.Commit(fx.ctx, storage.Sync); err != nil {
		fx.t.Fatal(err)
	}
}

// hookedRaw is a completion record as a build wrote it: key "" is the shape of a
// build before the key existed.
func hookedRaw(key string) string {
	if key == "" {
		return `{"at":"2026-11-10T05:00:00Z","counts":{"api_keys_revoked":1}}`
	}
	return fmt.Sprintf(`{"at":"2026-11-10T05:00:00Z","key":%q}`, key)
}

// hookedUnder reports whether the record of the line seq carries key.
func (fx *rxFx) hookedUnder(seq uint64, key string) bool {
	fx.t.Helper()
	ok, err := journal.Hooked(fx.ctx, fx.bks(), seq, key)
	if err != nil {
		fx.t.Fatal(err)
	}
	return ok
}

func (fx *rxFx) epoch(id string) int64 { return int64(fx.userRow(id).CredentialEpoch) }

// auditRuns counts audit's restore records by the run they belong to.
func (fx *rxFx) auditRuns() map[string]int {
	fx.t.Helper()
	out := map[string]int{}
	for rec, err := range fx.aud.Query(fx.ctx, audit.Filter{Target: entity.Ref{Module: "core", Kind: "restore"}, Limit: audit.MaxQueryLimit}) {
		if err != nil {
			fx.t.Fatal(err)
		}
		out[rec.Target.ID]++
	}
	return out
}

// capture is a logger whose output a test reads.
type capturedLog struct{ buf bytes.Buffer }

func newCapturedLog() (*capturedLog, *slog.Logger) {
	c := &capturedLog{}
	return c, slog.New(slog.NewTextHandler(&c.buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// count is the number of log lines that contain every one of parts.
func (c *capturedLog) count(parts ...string) int {
	n := 0
	for line := range strings.SplitSeq(c.buf.String(), "\n") {
		ok := line != ""
		for _, p := range parts {
			ok = ok && strings.Contains(line, p)
		}
		if ok {
			n++
		}
	}
	return n
}

func (c *capturedLog) has(parts ...string) bool { return c.count(parts...) > 0 }

// hooksRan asserts what a run of every hook leaves: it ran, auth bumped the
// credential epoch of the user once, and audit's records are there.
func hooksRan(t *testing.T, fx *rxFx, hres restoreHooksResult, user string, epochBefore int64) {
	t.Helper()
	if !hres.Ran {
		t.Fatal("the restore hooks did not run")
	}
	if got := fx.epoch(user); got != epochBefore+1 {
		t.Errorf("credential epoch %d, want %d: auth's hook did not run exactly once", got, epochBefore+1)
	}
	if hres.Counts[auth.CountEpochsBumped] == 0 {
		t.Errorf("counts %v: auth's epoch bump is missing", hres.Counts)
	}
	if hres.Counts[audit.CountRecordsAppended]+hres.Counts[audit.CountRecordsCopied] == 0 {
		t.Errorf("counts %v: audit's records are missing", hres.Counts)
	}
}

// TestRestoreHooks_CarriedCompletionRecordRunsHooks: an archive restored through
// a restore boot holds a completion record at the seq the new restore line gets,
// with no key or with another run's. The hooks run.
func TestRestoreHooks_CarriedCompletionRecordRunsHooks(t *testing.T) {
	for name, raw := range map[string]func(seq uint64) string{
		"no key":                       func(uint64) string { return hookedRaw("") },
		"another restore's intent key": func(seq uint64) string { return hookedRaw(fmt.Sprintf("restore:restore-0:seq:%d", seq)) },
		"a line key of another journal": func(seq uint64) string {
			return hookedRaw(fmt.Sprintf("line:%d/%064d", seq, 7))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRestoreScene(t, uncommitted)
			seq := s.chain().IntactEnd() + 1
			s.putHookedRecord(seq, raw(seq))
			before := s.epoch(s.robin)
			res, hres := s.boot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil)
			if res.RestoreLine != seq {
				t.Fatalf("the restore line is %d, the record is at %d: the cell does not meet at one seq", res.RestoreLine, seq)
			}
			hooksRan(t, s.rxFx, hres, s.robin, before)
			if !s.hookedUnder(seq, fmt.Sprintf("restore:restore-1:seq:%d", seq)) {
				t.Errorf("the completed run is not recorded under its own key")
			}
		})
	}
}

// TestRestoreHooks_CarriedCompletionRecordLogged: a keyless record that is
// ignored is logged by line, so a sign-out after an upgrade can be explained.
func TestRestoreHooks_CarriedCompletionRecordLogged(t *testing.T) {
	s := newRestoreScene(t, uncommitted)
	seq := s.chain().IntactEnd() + 1
	s.putHookedRecord(seq, hookedRaw(""))
	lg, l := newCapturedLog()
	s.log = l
	s.boot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil)
	if !lg.has("level=WARN", "had no binding to its restore", keylessCostText, "signed every user out", "pending invite links, password-reset and other temporary sign-in links, and unused bootstrap tokens", fmt.Sprintf("restore_lines=[%d]", seq)) {
		t.Errorf("no WARN naming the line for the keyless record:\n%s", lg.buf.String())
	}
}

// TestReplacedStore_CarriedCompletionRecordRunsHooks: a replaced store holds a
// record at the seq of the external line the boot appends. Whether it carries no
// key, a line key from a journal that started again on this host (the same
// keyring, another history), or one from another host's journal, the hooks run.
func TestReplacedStore_CarriedCompletionRecordRunsHooks(t *testing.T) {
	// Another history under the same keyring: its line at the same seq has its
	// own MAC.
	sameKeys := newBatcave(t)
	sameKeys.clock.mu.Lock()
	sameKeys.clock.t = sameKeys.clock.t.Add(7 * time.Hour)
	sameKeys.clock.mu.Unlock()
	sameKeys.swapIn(sameKeys.archive)
	sameKeys.boot(nil, nil)
	// Another host: its own keyring and chain.
	other := newBatcaveWith(t, &rxKeys{active: "d1", secret: map[string][]byte{"d1": []byte("joker-d1")}})
	other.swapIn(other.archive)
	other.boot(nil, nil)

	for name, lineOf := range map[string]func() journal.Line{
		"no key":                 nil,
		"a restarted journal":    sameKeys.externalLine,
		"another host's journal": other.externalLine,
	} {
		t.Run(name, func(t *testing.T) {
			g := newBatcave(t)
			g.swapIn(g.archive)
			seq := g.chain().IntactEnd() + 1
			key := ""
			if lineOf != nil {
				foreign := lineOf()
				if foreign.Seq != seq {
					t.Fatalf("the foreign line is %d, the new line is %d: the cell does not meet at one seq", foreign.Seq, seq)
				}
				key = completionKeyOfLine(foreign)
			}
			g.putHookedRecord(seq, hookedRaw(key))
			before := g.epoch(g.robin)
			res, hres := g.boot(nil, nil)
			line := g.externalLine()
			if res.RestoreLine != seq || line.Seq != seq {
				t.Fatalf("restore line %d, journal line %d, record at %d", res.RestoreLine, line.Seq, seq)
			}
			if key != "" && key == completionKeyOfLine(line) {
				t.Fatalf("the foreign line has this line's MAC: the cell proves nothing")
			}
			hooksRan(t, g.rxFx, hres, g.robin, before)
			if !g.hookedUnder(seq, completionKeyOfLine(line)) {
				t.Error("the completed run is not recorded under the line's key")
			}
		})
	}
}

// TestReplacedStore_CarriedRecordCrashBeforeMarkResumesHooks: the same carried
// record, and a boot that crashes after the line and before it records anything:
// the next boot finds the line owed, because the record is not the line's own.
func TestReplacedStore_CarriedRecordCrashBeforeMarkResumesHooks(t *testing.T) {
	for name, raw := range map[string]string{"no key": hookedRaw(""), "another run's key": hookedRaw("run:00ff")} {
		t.Run(name, func(t *testing.T) {
			g := newBatcave(t)
			g.swapIn(g.archive)
			seq := g.chain().IntactEnd() + 1
			g.putHookedRecord(seq, raw)
			boom := fmt.Errorf("the host died")
			failing := func(hookEnv) ([]journal.RestoreHook, error) { return nil, boom }
			if _, _, err := g.tryBoot(nil, nil, failing); err == nil {
				t.Fatal("the failing boot did not fail")
			}
			before := g.epoch(g.robin)
			g.restart()
			res, hres := g.boot(nil, nil)
			if len(res.Owed) != 1 || res.Owed[0].Seq != seq {
				t.Fatalf("owed %d line(s), want the line at %d: a carried record ended the run", len(res.Owed), seq)
			}
			hooksRan(t, g.rxFx, hres, g.robin, before)
		})
	}
}

// TestRestoreHooks_CrashAfterMarkHookedRunsNothingTwice: a restore boot that
// dies after its record and before the restore journal's hooks_done is resumed
// as the same restore: no second run, the epoch moved once, nothing counted.
func TestRestoreHooks_CrashAfterMarkHookedRunsNothingTwice(t *testing.T) {
	s := newRestoreScene(t, uncommitted)
	before := s.epoch(s.robin)
	steps := &rxSteps{fail: map[string]error{"hooks_done": fmt.Errorf("the host died")}}
	res, hres, err := s.tryBoot(archiveBoot("restore-1", "arch-1", s.previous, steps), nil, nil)
	if err == nil {
		t.Fatal("the boot did not fail")
	}
	_ = hres
	key := fmt.Sprintf("restore:restore-1:seq:%d", res.RestoreLine)
	if !s.hookedUnder(res.RestoreLine, key) {
		t.Fatal("the record was not written under the intent's key before the crash")
	}
	s.restart()
	_, hres2, err := s.tryBoot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hres2.Ran || len(hres2.Counts) != 0 {
		t.Errorf("the resumed boot ran %v, counted %v", hres2.Ran, hres2.Counts)
	}
	if got := s.epoch(s.robin); got != before+1 {
		t.Errorf("credential epoch %d, want %d: bumped once for the restore", got, before+1)
	}
	if n := len(s.auditRuns()); n != 1 {
		t.Errorf("audit holds the records of %d runs, want 1", n)
	}
}

// TestReplacedStore_FinishedLineEndsItsRunForGood: a plain boot after a finished
// external restore has nothing to run, again and again, though the run's ID is
// gone, and a run file a crash left behind is removed without making it owed.
func TestReplacedStore_FinishedLineEndsItsRunForGood(t *testing.T) {
	g := newBatcave(t)
	g.swapIn(g.archive)
	before := g.epoch(g.robin)
	_, hres := g.boot(nil, nil)
	hooksRan(t, g.rxFx, hres, g.robin, before)
	line := g.externalLine()
	if !g.hookedUnder(line.Seq, completionKeyOfLine(line)) {
		t.Fatal("the record is not under the line's key")
	}
	for i := range 2 {
		g.restart()
		if _, err := journal.EnsureHookRun(g.state, "owed:left-by-a-crash", g.clock.now()); err != nil && i == 0 {
			t.Fatal(err)
		}
		res, again := g.boot(nil, nil)
		if again.Ran || len(res.Owed) != 0 || len(again.Counts) != 0 {
			t.Fatalf("plain boot %d: hooks ran %v, owed %d, counts %v", i+1, again.Ran, len(res.Owed), again.Counts)
		}
		if got := g.epoch(g.robin); got != before+1 {
			t.Fatalf("plain boot %d: credential epoch %d, want %d", i+1, got, before+1)
		}
	}
	if len(g.restoreLines()) != 1 {
		t.Errorf("%d restore lines: a plain boot appended one", len(g.restoreLines()))
	}
}

// TestReplacedStore_PartialRunOwesOnlyTheUnrecordedLine: two external lines are
// owed and a crash left the first one's record: the next boot runs for the second
// only, and the first keeps its record.
func TestReplacedStore_PartialRunOwesOnlyTheUnrecordedLine(t *testing.T) {
	g := newBatcave(t)
	for range 2 {
		if _, err := g.comp.AppendLine(g.ctx, journal.RestoreLineOf(journal.RestoreInfo{Kind: journal.RestoreExternal}, g.clock.now())); err != nil {
			t.Fatal(err)
		}
	}
	g.restart()
	lines := g.restoreLines()
	if len(lines) != 2 {
		t.Fatalf("%d restore lines, want 2", len(lines))
	}
	first, second := lines[0], lines[1]
	if err := journal.MarkHooked(g.ctx, g.bks(), first.Seq, completionKeyOfLine(first), g.clock.now(), nil); err != nil {
		t.Fatal(err)
	}
	before := g.epoch(g.robin)
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 1 || res.Owed[0].Seq != second.Seq {
		t.Fatalf("owed %v, want only the line at %d", res.Owed, second.Seq)
	}
	hooksRan(t, g.rxFx, hres, g.robin, before)
	if !g.hookedUnder(first.Seq, completionKeyOfLine(first)) || !g.hookedUnder(second.Seq, completionKeyOfLine(second)) {
		t.Error("a line's record is missing or under the wrong key")
	}
	g.restart()
	if _, again := g.boot(nil, nil); again.Ran {
		t.Error("the hooks ran again after both lines were recorded")
	}
}

// TestReplacedStore_KeylessRecordRunsOnceAfterUpgrade: a store holds the keyless
// record a build before the key wrote for a past external restore. The first boot
// of this build does not trust it and runs the hooks for that line once, naming
// the line in the log; the run records under the line's key and no boot runs it
// again. The cost, pinned: auth's epoch moves once more and audit holds one
// further set of records for the line.
func TestReplacedStore_KeylessRecordRunsOnceAfterUpgrade(t *testing.T) {
	g := newBatcave(t)
	g.swapIn(g.archive)
	g.boot(nil, nil)
	line := g.externalLine()
	g.putHookedRecord(line.Seq, hookedRaw("")) // what the build before wrote
	runsBefore := g.auditRuns()
	epochBefore := g.epoch(g.robin)

	lg, l := newCapturedLog()
	g.log = l
	g.restart()
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 1 || res.Owed[0].Seq != line.Seq {
		t.Fatalf("owed %d line(s): the keyless record was trusted", len(res.Owed))
	}
	hooksRan(t, g.rxFx, hres, g.robin, epochBefore)
	if !lg.has("level=WARN", "had no binding to its restore", keylessCostText, fmt.Sprintf("restore_lines=[%d]", line.Seq)) {
		t.Errorf("no WARN naming the line:\n%s", lg.buf.String())
	}
	if !g.hookedUnder(line.Seq, completionKeyOfLine(line)) {
		t.Error("the re-run is not recorded under the line's key")
	}
	runsAfter := g.auditRuns()
	if len(runsAfter) != len(runsBefore)+1 {
		t.Errorf("audit holds %d run(s) of records, want one more than the %d before: %v", len(runsAfter), len(runsBefore), runsAfter)
	}

	for i := range 2 {
		g.restart()
		res, again := g.boot(nil, nil)
		if again.Ran || len(res.Owed) != 0 || len(again.Counts) != 0 {
			t.Fatalf("boot %d after the re-run: hooks ran %v, owed %d, counts %v", i+2, again.Ran, len(res.Owed), again.Counts)
		}
	}
	if got := g.epoch(g.robin); got != epochBefore+1 {
		t.Errorf("credential epoch %d, want %d", got, epochBefore+1)
	}
	if got := len(g.auditRuns()); got != len(runsAfter) {
		t.Errorf("audit holds %d run(s) after the later boots, want %d", got, len(runsAfter))
	}
}

// TestRestoreHooks_PastRestoreRecordsAreNotConsulted: records of past archive
// restores, with or without a key, are never read by a plain boot, so an upgrade
// runs nothing for them.
func TestRestoreHooks_PastRestoreRecordsAreNotConsulted(t *testing.T) {
	s := newRestoreScene(t, uncommitted)
	res, _ := s.boot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil)
	s.putHookedRecord(res.RestoreLine, hookedRaw("")) // the record of the build before
	epochBefore := s.epoch(s.robin)
	lg, l := newCapturedLog()
	s.log = l
	s.restart()
	pres, hres := s.boot(nil, nil)
	if hres.Ran || len(pres.Owed) != 0 || len(hres.Counts) != 0 {
		t.Fatalf("plain boot: hooks ran %v, owed %d, counts %v", hres.Ran, len(pres.Owed), hres.Counts)
	}
	if s.epoch(s.robin) != epochBefore {
		t.Error("the credential epoch moved")
	}
	if lg.has("level=WARN", "restore_hooked") {
		t.Errorf("a plain boot read a past restore's record:\n%s", lg.buf.String())
	}
}

// TestRestoreHooks_ArchiveTakenAfterAGenuineRestoreRunsTheNewRestoresHooks: an
// archive made on this host after a restore completed legitimately holds that
// restore's record. Restoring it later is another restore with its own line and
// intent: its hooks run.
func TestRestoreHooks_ArchiveTakenAfterAGenuineRestoreRunsTheNewRestoresHooks(t *testing.T) {
	s := newRestoreScene(t, uncommitted)
	first, _ := s.boot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil)
	s.restart()
	after := s.snapshot("after-restore-1") // carries restore-1's record
	prev2 := s.snapshot("previous2")
	s.swapIn(after)
	before := s.epoch(s.robin)
	res, hres := s.boot(archiveBoot("restore-2", "arch-2", prev2, &rxSteps{}), nil)
	if res.RestoreLine == first.RestoreLine {
		t.Fatalf("both restores have the line at %d", res.RestoreLine)
	}
	hooksRan(t, s.rxFx, hres, s.robin, before)
	if !s.hookedUnder(first.RestoreLine, fmt.Sprintf("restore:restore-1:seq:%d", first.RestoreLine)) {
		t.Error("the carried genuine record was removed: records are left in place")
	}
	if !s.hookedUnder(res.RestoreLine, fmt.Sprintf("restore:restore-2:seq:%d", res.RestoreLine)) {
		t.Error("the second restore is not recorded under its own key")
	}
}

// TestReplacedStore_OlderArchiveWhoseJournalSurvivesRunsTheOwedHooks: the journal
// file outlives a restore to an older archive that has no record for a line the
// journal holds. The line reads owed against the restored store, and its hooks
// run there (no second line is appended).
func TestReplacedStore_OlderArchiveWhoseJournalSurvivesRunsTheOwedHooks(t *testing.T) {
	g := newBatcave(t)
	g.swapIn(g.archive)
	g.boot(nil, nil)
	line := g.externalLine()
	g.restart()
	g.swapIn(g.archive2) // an older store: no record for the line
	before := g.epoch(g.robin)
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 1 || res.Owed[0].Seq != line.Seq || len(g.restoreLines()) != 1 {
		t.Fatalf("owed %d, restore lines %d: want the surviving line owed and no new line", len(res.Owed), len(g.restoreLines()))
	}
	hooksRan(t, g.rxFx, hres, g.robin, before)
	if !g.hookedUnder(line.Seq, completionKeyOfLine(line)) {
		t.Error("the run is not recorded under the line's key")
	}
}

// TestCompletionKeys: the key of an external line is its seq and MAC, an empty
// MAC has none, a restore boot's is the intent's, and no key is ever shared
// between the two kinds.
func TestCompletionKeys(t *testing.T) {
	a := journal.Line{Seq: 4, MAC: "ab12"}
	b := journal.Line{Seq: 4, MAC: "cd34"}
	if completionKeyOfLine(a) == "" || completionKeyOfLine(a) == completionKeyOfLine(b) {
		t.Errorf("line keys: %q, %q", completionKeyOfLine(a), completionKeyOfLine(b))
	}
	if completionKeyOfLine(journal.Line{Seq: 4}) != "" {
		t.Error("a line without a MAC has a key")
	}
	rb := &restoreBoot{ID: "restore-1"}
	in := restoreHooksInput{Restore: rb, Result: reapplyResult{Owed: []journal.Line{a}}}
	if got := in.completionKey(9); got != hookRunKey(hookEnv{RestoreID: "restore-1", RestoreSeq: 9}) {
		t.Errorf("restore boot key = %q", got)
	}
	if got := (restoreHooksInput{Restore: &restoreBoot{}}).completionKey(9); got != "" {
		t.Errorf("a restore with no intent ID has the key %q", got)
	}
	plain := restoreHooksInput{Result: reapplyResult{Owed: []journal.Line{a, b}}}
	if got := plain.completionKey(4); got != completionKeyOfLine(a) {
		t.Errorf("plain key = %q", got)
	}
	if got := plain.completionKey(5); got != "" {
		t.Errorf("a seq that is not owed has the key %q", got)
	}
}

// rawHooked is the stored bytes of the record of the line seq, "" when absent.
func (fx *rxFx) rawHooked(seq uint64) string {
	fx.t.Helper()
	raw, err := fx.bks().Get(fx.ctx, []byte(fmt.Sprintf("restore_hooked/%020d", seq)))
	if errors.Is(err, storage.ErrNotFound) {
		return ""
	}
	if err != nil {
		fx.t.Fatal(err)
	}
	return string(raw)
}

// foreignKeys are the two shapes of key a record can carry that this host did
// not write: a restore key of the right form whose ID differs, and a line key of
// the right form whose MAC was computed under a keyring that is not this host's.
func foreignKeys(seq uint64) map[string]string {
	mac := hmac.New(sha256.New, []byte("joker-d1"))
	_, _ = fmt.Fprintf(mac, "line %d", seq)
	return map[string]string{
		"a restore key whose ID differs":           fmt.Sprintf("restore:20261128T010203Z-0badf00d:seq:%d", seq),
		"a line key with a MAC of another keyring": fmt.Sprintf("line:%d/%s", seq, hex.EncodeToString(mac.Sum(nil))),
	}
}

// TestHookedRecords_FromAnArchiveAreIgnoredAndNamed: an archive carries records at
// the seq of the line the boot appends and at the one after it, each in both
// shapes of key. The hooks run; a WARN names the line whose record was ignored;
// the record of the line is replaced by the run's own and the record the boot
// never consults is left in place.
func TestHookedRecords_FromAnArchiveAreIgnoredAndNamed(t *testing.T) {
	for shape := range foreignKeys(1) {
		t.Run("restore boot/"+shape, func(t *testing.T) {
			s := newRestoreScene(t, uncommitted)
			seq := s.chain().IntactEnd() + 1
			s.putHookedRecord(seq, hookedRaw(foreignKeys(seq)[shape]))
			s.putHookedRecord(seq+1, hookedRaw(foreignKeys(seq + 1)[shape]))
			next := s.rawHooked(seq + 1)
			lg, l := newCapturedLog()
			s.log = l
			before := s.epoch(s.robin)
			res, hres := s.boot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil)
			if res.RestoreLine != seq {
				t.Fatalf("the restore line is %d, the record is at %d: the cell does not meet at one seq", res.RestoreLine, seq)
			}
			hooksRan(t, s.rxFx, hres, s.robin, before)
			if !lg.has("level=WARN", "another run", fmt.Sprintf("restore_line=%d", seq)) {
				t.Errorf("no WARN naming line %d:\n%s", seq, lg.buf.String())
			}
			if !s.hookedUnder(seq, fmt.Sprintf("restore:restore-1:seq:%d", seq)) {
				t.Error("the completed run is not recorded under its own key")
			}
			if got := s.rawHooked(seq + 1); got != next {
				t.Errorf("the record of line %d changed: %s, was %s", seq+1, got, next)
			}
		})
		t.Run("replaced store/"+shape, func(t *testing.T) {
			g := newBatcave(t)
			g.swapIn(g.archive)
			seq := g.chain().IntactEnd() + 1
			g.putHookedRecord(seq, hookedRaw(foreignKeys(seq)[shape]))
			g.putHookedRecord(seq+1, hookedRaw(foreignKeys(seq + 1)[shape]))
			next := g.rawHooked(seq + 1)
			lg, l := newCapturedLog()
			g.log = l
			before := g.epoch(g.robin)
			res, hres := g.boot(nil, nil)
			line := g.externalLine()
			if res.RestoreLine != seq || line.Seq != seq {
				t.Fatalf("restore line %d, journal line %d, record at %d", res.RestoreLine, line.Seq, seq)
			}
			hooksRan(t, g.rxFx, hres, g.robin, before)
			if !lg.has("level=WARN", "another run", fmt.Sprintf("restore_line=%d", seq)) {
				t.Errorf("no WARN naming line %d:\n%s", seq, lg.buf.String())
			}
			if !g.hookedUnder(seq, completionKeyOfLine(line)) {
				t.Error("the completed run is not recorded under the line's key")
			}
			if got := g.rawHooked(seq + 1); got != next {
				t.Errorf("the record of line %d changed: %s, was %s", seq+1, got, next)
			}
		})
	}
}

// TestDeriveRestoreBoot_RefusesARestoreWithNoIntentID: a restore boot whose
// outcome carries no intent ID (or one that is not a path segment) is refused at
// derivation with a named error and no restoreBoot, because the hook run of such
// a restore could not be named.
func TestDeriveRestoreBoot_RefusesARestoreWithNoIntentID(t *testing.T) {
	for _, id := range []string{"", ".", ".."} {
		t.Run(fmt.Sprintf("id %q", id), func(t *testing.T) {
			h, c, first := restoreHost(t)
			h.close(first)
			h.stage("r-derive-noid", restorejournal.KindRevert, h.stagedCopy("r-derive-noid", "robin"))
			c.IdentityBoot = false
			k := h.mustBoot(c)
			k.swap.out.ID = id
			rb, err := k.deriveRestoreBoot(h.ctx)
			if !errors.Is(err, errRestoreNoIntentID) || rb != nil {
				t.Fatalf("derive = %v, %v; want errRestoreNoIntentID and no restore boot", rb, err)
			}
		})
	}
}

// TestRestoreHooks_RefuseARestoreWithNoIntentID: the same refusal where the key is
// used. The hooks do not run: auth's epoch bump and audit's records are not
// idempotent without a name for the run.
func TestRestoreHooks_RefuseARestoreWithNoIntentID(t *testing.T) {
	s := newRestoreScene(t, uncommitted)
	before := s.epoch(s.robin)
	auditBefore := s.auditRuns()
	_, hres, err := s.tryBoot(archiveBoot("", "arch-1", s.previous, &rxSteps{}), nil, nil)
	if !errors.Is(err, errRestoreNoIntentID) {
		t.Fatalf("boot = %v, want errRestoreNoIntentID", err)
	}
	if hres.Ran {
		t.Error("the hooks ran for a restore with no intent ID")
	}
	if got := s.epoch(s.robin); got != before {
		t.Errorf("credential epoch %d, want %d: a hook ran", got, before)
	}
	if got := s.auditRuns(); !maps.Equal(got, auditBefore) {
		t.Errorf("audit runs %v, want %v: a hook ran", got, auditBefore)
	}
}

// adminRole stores a custom role that grants core:admin (the fixture's rbac store
// holds no seeded built-ins) and returns its name.
func (fx *rxFx) adminRole() rbac.RoleName {
	fx.t.Helper()
	const trustee rbac.RoleName = "custom.trustee"
	b := fx.roles.NewBatch()
	defer func() { _ = b.Close() }()
	if err := fx.roles.PutRole(b, &rbac.Role{Name: trustee, Title: "Trustee", Origin: rbac.OriginCustom, Added: []rbac.Permission{"core:admin"}, Version: 1}); err != nil {
		fx.t.Fatal(err)
	}
	if err := b.Commit(fx.ctx, storage.Sync); err != nil {
		fx.t.Fatal(err)
	}
	return trustee
}

// issueSession opens a session for user in the live store.
func (fx *rxFx) issueSession(user string) {
	fx.t.Helper()
	fx.commit(func(b *storage.Batch) error {
		_, err := fx.auth.IssueSession(b, &auth.SessionRecord{UserID: auth.UserID(user), Origin: auth.OriginPassword, ExpiresAt: fx.clock.now().Add(time.Hour)})
		return err
	})
}

// sessionsOf counts the sessions the store holds for user.
func (fx *rxFx) sessionsOf(user string) int {
	fx.t.Helper()
	n := 0
	for _, err := range fx.auth.ScanUserSessions(fx.ctx, auth.UserID(user)) {
		if err != nil {
			fx.t.Fatal(err)
		}
		n++
	}
	return n
}

// keyDisabledLines counts the api_key.disabled lines the journal holds for each key.
func (fx *rxFx) keyDisabledLines() map[string]int {
	fx.t.Helper()
	out := map[string]int{}
	for _, l := range fx.chain().Lines {
		if l.Kind == journal.APIKeyDisabled {
			out[l.Subject.ID]++
		}
	}
	return out
}

// grantAdmin gives the user a role that grants core:admin.
func (fx *rxFx) grantAdmin(user string) {
	fx.t.Helper()
	role := fx.adminRole()
	up := *fx.userRow(user)
	up.Roles, up.Version = append(slices.Clone(up.Roles), role), up.Version+1
	fx.commit(func(b *storage.Batch) error { return fx.auth.PutUser(b, &up) })
}

// keylessCostWarn is the words of the WARN a boot gives when it ran the hooks again
// for a record with no key.
const keylessCostWarn = "had no binding to its restore"

// keylessCostText is the part of that WARN that holds on a restore boot and on any
// other: the record was not trusted and the hooks ran on this boot, and the cost
// of the run reaches every user, not only admins.
const keylessCostText = "was not trusted, so the restore hooks ran for that restore on this boot"

// TestReplacedStore_KeylessUpgradeCost pins what a keyless completion record
// costs an installation that holds confirmed API keys: the hooks run again for
// the verified external restore line, with no pre-swap store and no journal
// coverage, so every active key needs an admin to re-enable it, every session
// ends, the user's credential epoch moves once, the admin is listed for review,
// and each key has exactly one api_key.disabled line. The boot gives one WARN,
// with the number of keys.
func TestReplacedStore_KeylessUpgradeCost(t *testing.T) {
	g := newBatcave(t)
	g.swapIn(g.archive)
	// The first boot appends the verified external restore line and runs no hooks, so
	// the keys it finds are still the confirmed ones; its record is made the shape an
	// earlier build wrote.
	noHooks := func(hookEnv) ([]journal.RestoreHook, error) { return nil, nil }
	if _, hres, err := g.tryBoot(nil, nil, noHooks); err != nil || !hres.Ran {
		t.Fatalf("first boot: hooks ran %v, %v", hres.Ran, err)
	}
	line := g.externalLine()
	g.putHookedRecord(line.Seq, hookedRaw(""))

	g.grantAdmin(g.robin)
	active := []string{"key-redrobin", "key-batmobile"}
	for _, id := range active {
		if got := g.keyStatus(id); got != auth.KeyActive {
			t.Fatalf("%s = %q before the boot, want active: the cell does not start from confirmed keys", id, got)
		}
	}
	g.issueSession(g.robin)
	g.issueSession(g.robin)
	epoch := g.epoch(g.robin)
	// A user who holds no role, with a session and pending one-time links: the run
	// reaches every user, not only the admins.
	plain := g.user("dick-grayson")
	g.issueSession(plain)
	g.issueOneTime(auth.OneTimeInvite)
	g.issueOneTime(auth.OneTimeTempLogin)
	plainEpoch := g.epoch(plain)

	lg, l := newCapturedLog()
	g.log = l
	g.restart()
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 1 || res.Owed[0].Seq != line.Seq || !hres.Ran {
		t.Fatalf("owed %d line(s), hooks ran %v: the keyless record was trusted", len(res.Owed), hres.Ran)
	}
	if n := g.sessionsOf(plain); n != 0 {
		t.Errorf("%d session(s) of a user who is no admin left", n)
	}
	if got := g.epoch(plain); got != plainEpoch+1 {
		t.Errorf("credential epoch of a user who is no admin %d, want %d", got, plainEpoch+1)
	}
	for _, kind := range []auth.OneTimeKind{auth.OneTimeInvite, auth.OneTimeTempLogin} {
		if n := g.oneTimeCount(kind); n != 0 {
			t.Errorf("%d pending %s link(s) left", n, kind)
		}
	}
	for _, id := range active {
		if got := g.keyStatus(id); got != auth.KeyNeedsConfirmation {
			t.Errorf("%s = %q, want needs_confirmation", id, got)
		}
	}
	if got := g.keyStatus("key-spoiler"); got != auth.KeyRevoked {
		t.Errorf("key-spoiler = %q, want revoked: a revoked key stays revoked", got)
	}
	for count, want := range map[string]int{auth.CountKeysUnconfirmed: 2, auth.CountEpochsBumped: 2, audit.CountRecordsAppended: 2} {
		if got := hres.Counts[count]; got != want {
			t.Errorf("counts[%s] = %d, want %d: %v", count, got, want, hres.Counts)
		}
	}
	if n := g.sessionsOf(g.robin); n != 0 {
		t.Errorf("%d session(s) left", n)
	}
	if got := g.epoch(g.robin); got != epoch+1 {
		t.Errorf("credential epoch %d, want %d", got, epoch+1)
	}
	if !slices.Equal(hres.Report.AdminsToReview, []string{g.robin}) {
		t.Errorf("admins to review = %v, want [%s]", hres.Report.AdminsToReview, g.robin)
	}
	if stored, err := journal.ReadRestoreReport(t.Context(), g.bks()); err != nil || !slices.Equal(stored.Review, []string{g.robin}) {
		t.Errorf("stored report = %+v, %v, want review [%s]", stored, err, g.robin)
	}
	lines := g.keyDisabledLines()
	for _, id := range active {
		if lines[id] != 1 {
			t.Errorf("%s has %d api_key.disabled line(s), want 1: %v", id, lines[id], lines)
		}
	}
	if len(lines) != len(active) {
		t.Errorf("api_key.disabled lines for %d key(s), want %d: %v", len(lines), len(active), lines)
	}
	if n := lg.count("level=WARN", keylessCostWarn); n != 1 {
		t.Errorf("%d WARN(s) about the record, want exactly 1:\n%s", n, lg.buf.String())
	}
	if !lg.has("level=WARN", keylessCostWarn, "re-enable", fmt.Sprintf("restore_lines=[%d]", line.Seq), "api_keys_needing_reenable=2") {
		t.Errorf("the WARN does not name the line and the number of keys:\n%s", lg.buf.String())
	}
}

// TestRestore_ABackupOfTheEarlierBuildCostsTheKeysAgain: the cost is per store, not
// per host. A backup taken before the upgrade carries the keyless record of an
// external restore line the journal still holds; restoring it and then booting
// plainly runs the hooks for that line again with no coverage, so the keys that
// were active need re-enabling and the epoch moves again.
func TestRestore_ABackupOfTheEarlierBuildCostsTheKeysAgain(t *testing.T) {
	g := newBatcave(t)
	g.swapIn(g.archive)
	// The external line is journaled and no hooks run, so the backup's keys are the
	// confirmed ones; the record is the shape the build before wrote.
	noHooks := func(hookEnv) ([]journal.RestoreHook, error) { return nil, nil }
	if _, _, err := g.tryBoot(nil, nil, noHooks); err != nil {
		t.Fatal(err)
	}
	line := g.externalLine()
	g.putHookedRecord(line.Seq, hookedRaw(""))
	g.restart()
	earlier := g.snapshot("earlier-build")

	// The host, upgraded since, restores that backup.
	g.restart()
	previous := g.snapshot("upgraded")
	g.swapIn(earlier)
	g.boot(archiveBoot("restore-2", "arch-2", previous, &rxSteps{}), nil)
	g.restart()
	g.grantAdmin(g.robin)
	g.issueSession(g.robin)
	var active int
	for _, id := range []string{"key-redrobin", "key-batmobile", "key-spoiler"} {
		if st := g.keyStatus(id); st == auth.KeyActive || st == auth.KeyDisabled {
			active++
		}
	}
	if active != 2 {
		t.Fatalf("%d key(s) active before the plain boot, want 2: the cell does not start from confirmed keys", active)
	}
	epoch := g.epoch(g.robin)

	lg, l := newCapturedLog()
	g.log = l
	g.restart()
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 1 || res.Owed[0].Seq != line.Seq || !hres.Ran {
		t.Fatalf("owed %d line(s), hooks ran %v: the line of the earlier build's record is not run again", len(res.Owed), hres.Ran)
	}
	if got := hres.Counts[auth.CountKeysUnconfirmed]; got != active {
		t.Errorf("counts[%s] = %d, want %d: %v", auth.CountKeysUnconfirmed, got, active, hres.Counts)
	}
	if got := g.epoch(g.robin); got != epoch+1 {
		t.Errorf("credential epoch %d, want %d", got, epoch+1)
	}
	if n := g.sessionsOf(g.robin); n != 0 {
		t.Errorf("%d session(s) left", n)
	}
	if n := lg.count("level=WARN", keylessCostWarn); n != 1 {
		t.Errorf("%d WARN(s) about the record, want exactly 1:\n%s", n, lg.buf.String())
	}
}

// TestHookedRecords_AKeyCutShortOrChangedIsAnotherRuns: a record whose key is the
// run's own key with a character more, one fewer, or in capitals is not the run's
// (a restore boot, where the run's key is known before the boot).
func TestHookedRecords_AKeyCutShortOrChangedIsAnotherRuns(t *testing.T) {
	own := func(seq uint64) string { return fmt.Sprintf("restore:restore-1:seq:%d", seq) }
	for name, mutate := range map[string]func(string) string{
		"cut short":   func(k string) string { return k[:len(k)-1] },
		"one more":    func(k string) string { return k + "0" },
		"in capitals": strings.ToUpper,
	} {
		t.Run(name, func(t *testing.T) {
			s := newRestoreScene(t, uncommitted)
			seq := s.chain().IntactEnd() + 1
			s.putHookedRecord(seq, hookedRaw(mutate(own(seq))))
			before := s.epoch(s.robin)
			res, hres := s.boot(archiveBoot("restore-1", "arch-1", s.previous, &rxSteps{}), nil)
			if res.RestoreLine != seq {
				t.Fatalf("the restore line is %d, the record is at %d: the cell does not meet at one seq", res.RestoreLine, seq)
			}
			hooksRan(t, s.rxFx, hres, s.robin, before)
			if !s.hookedUnder(seq, own(seq)) {
				t.Error("the completed run is not recorded under its own key")
			}
		})
	}
}

// TestReplacedStore_NoRecordNoLinePaysNothing: a host that holds no completion
// record and no external restore line boots without running the hooks, so keys
// stay active, sessions stay, no epoch moves, no report is written and nothing
// is warned about.
func TestReplacedStore_NoRecordNoLinePaysNothing(t *testing.T) {
	g := newBatcave(t)
	admin := g.user("oracle-barbara", g.adminRole())
	g.key("key-oracle-net", admin, auth.KeyActive)
	g.issueSession(g.robin)
	g.issueSession(admin)
	epochs := map[string]int64{g.robin: g.epoch(g.robin), admin: g.epoch(admin)}

	lg, l := newCapturedLog()
	g.log = l
	g.restart()
	res, hres := g.boot(nil, nil)
	if hres.Ran || len(res.Owed) != 0 || len(hres.Counts) != 0 {
		t.Fatalf("hooks ran %v, owed %d, counts %v", hres.Ran, len(res.Owed), hres.Counts)
	}
	for _, id := range []string{"key-redrobin", "key-batmobile", "key-oracle-net"} {
		if got := g.keyStatus(id); got != auth.KeyActive {
			t.Errorf("%s = %q, want active", id, got)
		}
	}
	for _, u := range []string{g.robin, admin} {
		if n := g.sessionsOf(u); n != 1 {
			t.Errorf("%s holds %d session(s), want 1", u, n)
		}
		if got := g.epoch(u); got != epochs[u] {
			t.Errorf("%s: credential epoch %d, want %d", u, got, epochs[u])
		}
	}
	if len(hres.Report.AdminsToReview) != 0 {
		t.Errorf("admins to review = %v", hres.Report.AdminsToReview)
	}
	if stored, err := journal.ReadRestoreReport(t.Context(), g.bks()); err != nil || len(stored.Review) != 0 || len(stored.Kept) != 0 {
		t.Errorf("stored report = %+v, %v, want none", stored, err)
	}
	if lines := g.keyDisabledLines(); len(lines) != 0 {
		t.Errorf("api_key.disabled lines %v, want none", lines)
	}
	if lg.has("level=WARN") {
		t.Errorf("a plain boot warned:\n%s", lg.buf.String())
	}
}

// TestRestoreBoot_AnIntentOfAnEarlierBuildIsResumedOnce: a restore staged by a
// build that named its restores with eight random hex digits (before the ID was
// widened) and still in flight when this build starts is resumed as it is: its
// hooks run once, its completion record is keyed by that ID, and the next boot
// runs nothing. Only the IDs this build mints are 128 bits; ValidID is a
// path-segment check and must not be tightened to the new form while such an
// intent can exist.
func TestRestoreBoot_AnIntentOfAnEarlierBuildIsResumedOnce(t *testing.T) {
	const legacyID = "20261128T010203Z-ba7c4ae1"
	if regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{32}$`).MatchString(legacyID) {
		t.Fatalf("%s is the new ID form: the cell must use the earlier build's", legacyID)
	}
	h, c, first := restoreHost(t)
	// A disabled user, so the store's head is above the manifest's journal seq.
	actor := &auth.Principal{Method: auth.MethodSession, Perms: holdsAll{}, User: &auth.User{ID: "u-alfred", Username: "alfred"}}
	u, err := first.ident.svc.Auth.CreateUser(t.Context(), actor, auth.NewUser{Username: "lucius", Password: fixturePassword})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.ident.svc.Auth.SetStatus(t.Context(), actor, u.ID, auth.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	src := newArchiveSource()
	src.intentInstall = "live"
	src.manifest.JournalSeq = 1
	stageArchive(t, h, first, legacyID, src)
	h.close(first)

	k, err := h.boot(c)
	if err != nil {
		t.Fatalf("an intent of the earlier build did not resume: %v (ValidID(%q) = %v)", err, legacyID, restorejournal.ValidID(legacyID))
	}
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the restore hooks did not run for an intent of the earlier build")
	}
	chain, err := journal.ReadFile(k.ident.journal.Path(), k.sec.store)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []uint64
	for _, l := range chain.Lines {
		if info, ok := l.RestoreInfo(); ok && info.RestoreID == legacyID {
			seqs = append(seqs, l.Seq)
		}
	}
	if len(seqs) != 1 {
		t.Fatalf("restore lines for %s = %v, want exactly one", legacyID, seqs)
	}
	ks, ok := k.store.db.Keyspace(journal.Owner)
	if !ok {
		t.Fatal("no backup keyspace")
	}
	key := fmt.Sprintf("restore:%s:seq:%d", legacyID, seqs[0])
	if done, err := journal.Hooked(t.Context(), ks, seqs[0], key); err != nil || !done {
		t.Errorf("the completion record under %q: done %v, %v", key, done, err)
	}
	h.close(k)

	k2, err := h.boot(c)
	if err != nil {
		t.Fatalf("the boot after the resumed restore: %v", err)
	}
	if k2.ident.p4d.Hooks.Ran {
		t.Error("the restore hooks ran again on the boot after the resumed restore")
	}
}

// issueOneTime stores a pending one-time link of kind.
func (fx *rxFx) issueOneTime(kind auth.OneTimeKind) {
	fx.t.Helper()
	fx.commit(func(b *storage.Batch) error {
		_, err := fx.auth.IssueOneTime(b, &auth.OneTimeToken{Kind: kind, ExpiresAt: fx.clock.now().Add(time.Hour)})
		return err
	})
}

// oneTimeCount is the number of pending one-time links of kind.
func (fx *rxFx) oneTimeCount(kind auth.OneTimeKind) int {
	fx.t.Helper()
	n := 0
	for _, err := range fx.auth.ScanOneTime(fx.ctx, kind) {
		if err != nil {
			fx.t.Fatal(err)
		}
		n++
	}
	return n
}

// TestReplacedStore_KeylessSecondOwedLineIsNamed: two external lines are owed, the
// first with no record and the second with the keyless record of an earlier build.
// The boot's own line is the first, so the second is named only by what
// unhookedExternal reports, and the one WARN lists it.
func TestReplacedStore_KeylessSecondOwedLineIsNamed(t *testing.T) {
	g := newBatcave(t)
	for range 2 {
		if _, err := g.comp.AppendLine(g.ctx, journal.RestoreLineOf(journal.RestoreInfo{Kind: journal.RestoreExternal}, g.clock.now())); err != nil {
			t.Fatal(err)
		}
	}
	g.restart()
	lines := g.restoreLines()
	if len(lines) != 2 {
		t.Fatalf("%d restore lines, want 2", len(lines))
	}
	first, second := lines[0], lines[1]
	g.putHookedRecord(second.Seq, hookedRaw(""))

	lg, l := newCapturedLog()
	g.log = l
	g.restart()
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 2 || res.RestoreLine != first.Seq || !hres.Ran {
		t.Fatalf("owed %d line(s), restore line %d (first is %d), hooks ran %v", len(res.Owed), res.RestoreLine, first.Seq, hres.Ran)
	}
	if n := lg.count("level=WARN", keylessCostWarn); n != 1 {
		t.Errorf("%d WARN(s) about the record, want exactly 1:\n%s", n, lg.buf.String())
	}
	if !lg.has("level=WARN", keylessCostWarn, fmt.Sprintf("restore_lines=[%d]", second.Seq)) {
		t.Errorf("the WARN does not name the second line, %d:\n%s", second.Seq, lg.buf.String())
	}
}

// TestReplacedStore_ForeignRecordOfAnOwedLineIsNamedOnce: an earlier boot appended
// the external line and crashed before its hooks; the store carries a record of
// another run at that seq. The plain boot that resumes it reads the record once
// and says so once.
func TestReplacedStore_ForeignRecordOfAnOwedLineIsNamedOnce(t *testing.T) {
	g := newBatcave(t)
	g.swapIn(g.archive)
	noHooks := func(hookEnv) ([]journal.RestoreHook, error) { return nil, nil }
	if _, _, err := g.tryBoot(nil, nil, noHooks); err != nil {
		t.Fatal(err)
	}
	line := g.externalLine()
	g.putHookedRecord(line.Seq, hookedRaw("run:00ff"))

	lg, l := newCapturedLog()
	g.log = l
	g.restart()
	res, hres := g.boot(nil, nil)
	if len(res.Owed) != 1 || res.Owed[0].Seq != line.Seq || !hres.Ran {
		t.Fatalf("owed %d line(s), hooks ran %v: the record of another run was trusted", len(res.Owed), hres.Ran)
	}
	if n := lg.count("level=WARN", "another run", fmt.Sprintf("restore_line=%d", line.Seq)); n != 1 {
		t.Errorf("%d WARN(s) naming the record of another run, want exactly 1:\n%s", n, lg.buf.String())
	}
}
