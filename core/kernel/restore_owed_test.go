// file: core/kernel/restore_owed_test.go
// version: 0.1.0
// guid: 0b6e41d8-3f27-4c95-8a1d-9e5c72b0f348
// last-edited: 2026-11-29

package kernel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// An offline restore (storage restore-offline) applies a store and runs no hook:
// the next identity boot owes them. These cells run the real restore over real
// stores and then boot, and name what each rule means for a person: the boot
// after a restore onto a new host signs the old users out once, and a boot after
// that leaves them alone.

// openRestores is the restore journals that owe their hooks and are not closed.
func openRestores(t *testing.T, h *evHost) []string {
	t.Helper()
	all, err := restoreswap.ListRestores(bootseam.FS(h.ctx), h.state)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range all {
		if s.Open() {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

// marked is whether restore id's journal directory holds hooks.done.
func marked(t *testing.T, h *evHost, id string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(h.state, "restore", id, restoreswap.HooksDoneMark))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// onlyRestore is the ID of the host's one restore journal.
func onlyRestore(t *testing.T, h *evHost) string {
	t.Helper()
	all, err := restoreswap.ListRestores(bootseam.FS(h.ctx), h.state)
	if err != nil || len(all) != 1 {
		t.Fatalf("restore journals = %d, %v, want exactly one", len(all), err)
	}
	return all[0].ID
}

// newOwedHost is an evHost over identityHost's config, so a restore staged by
// stageArchive and one run by RestoreOffline read the same modules.
func newOwedHost(t *testing.T) *evHost {
	t.Helper()
	h, c := identityHost(t)
	return &evHost{swapHost: h, cfg: c}
}

// hostLossRestore is an archive of a host that served as the identity build,
// restored offline onto a host whose store is from before the flip: the restore
// the next boot owes its hooks for. It returns the host and the restore's ID.
func hostLossRestore(t *testing.T) (*evHost, string) {
	t.Helper()
	src := newOwedHost(t)
	src.seed()
	saved := src.archiveOf()
	h := newOwedHost(t)
	h.seedPreFlip()
	h.restoreArchive(saved)
	return h, onlyRestore(t, h)
}

func (h *evHost) journalFile(id string) string {
	return filepath.Join(restorejournal.JournalDir(h.state, id), restorejournal.JournalName)
}

// writeRecords replaces restore id's journal with recs.
func (h *evHost) writeRecords(id string, recs []restorejournal.Record) {
	h.t.Helper()
	var buf bytes.Buffer
	for _, r := range recs {
		raw, err := json.Marshal(r)
		if err != nil {
			h.t.Fatal(err)
		}
		buf.Write(append(raw, '\n'))
	}
	if err := os.MkdirAll(filepath.Dir(h.journalFile(id)), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.journalFile(id), buf.Bytes(), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// rewrite edits restore id's journal records.
func (h *evHost) rewrite(id string, f func([]restorejournal.Record) []restorejournal.Record) {
	h.t.Helper()
	h.writeRecords(id, f(slices.Clone(h.journal(id))))
}

// owedRecord is the record of a restore applied with its hooks owed: the owed
// record of every journal these cells read.
func owedIndex(recs []restorejournal.Record) int {
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Step == restoreswap.StepAppliedOffline || (recs[i].Step == restoreswap.StepMarkerWritten && recs[i].HooksOwed) {
			return i
		}
	}
	return -1
}

// setEvidence edits the Evidence of restore id's owed record.
func (h *evHost) setEvidence(id string, f func(*restorejournal.Evidence)) {
	h.t.Helper()
	h.rewrite(id, func(recs []restorejournal.Record) []restorejournal.Record {
		i := owedIndex(recs)
		if i < 0 || recs[i].Evidence == nil {
			h.t.Fatalf("restore %s: no owed record with evidence in %v", id, stepsOf(recs))
		}
		ev := *recs[i].Evidence
		f(&ev)
		recs[i].Evidence = &ev
		return recs
	})
}

// plant writes a restore journal of kind that was staged at at, and, when owed
// is not nil, applied offline with those witnesses and generation.
func (h *evHost) plant(id string, at time.Time, kind restorejournal.Kind, owed *restorejournal.Evidence) {
	h.t.Helper()
	recs := []restorejournal.Record{{At: at, Step: restoreswap.StepStaged, Actor: "robin", Note: string(kind)}}
	if owed != nil {
		recs = append(recs, restorejournal.Record{At: at.Add(time.Second), Step: restoreswap.StepAppliedOffline, Actor: "robin", Evidence: owed})
	}
	h.writeRecords(id, recs)
}

// firstOf is the time of the restore's first journal record, which orders it
// among the journals (restoreswap.RestoreSummary.First).
func firstOf(h *evHost, id string) time.Time {
	var at time.Time
	h.rewrite(id, func(recs []restorejournal.Record) []restorejournal.Record {
		at = recs[0].At
		return recs
	})
	return at
}

// oweEvidence is the evidence of a restore that owes its hooks (a store that
// served is the incoming one), recording generation gen.
func oweEvidence(gen *uint64) *restorejournal.Evidence {
	return &restorejournal.Evidence{
		LocationFile: restorejournal.WitnessAbsent, OutgoingStore: restorejournal.WitnessAbsent, IncomingStore: restorejournal.WitnessSeen,
		IncomingInstallID: "batcave", ArchiveID: "joker-archive", PlacedGeneration: gen,
	}
}

// paidEvidence is the evidence of a restore that owes nothing: nothing was served
// on either side.
func paidEvidence(gen *uint64) *restorejournal.Evidence {
	return &restorejournal.Evidence{
		LocationFile: restorejournal.WitnessAbsent, OutgoingStore: restorejournal.WitnessAbsent, IncomingStore: restorejournal.WitnessAbsent,
		ArchiveID: "joker-archive", PlacedGeneration: gen,
	}
}

func (h *evHost) removeMark(id string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.state, "restore", id, restoreswap.HooksDoneMark)); err != nil {
		h.t.Fatal(err)
	}
}

// restoreLineOf is the seq of the restore line of restore id in the host's
// revocation journal, 0 when it has none.
func restoreLineOf(t *testing.T, k *Kernel, id string) uint64 {
	t.Helper()
	chain, err := journal.ReadFile(k.ident.journal.Path(), k.sec.store)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range chain.Lines {
		if info, ok := l.RestoreInfo(); ok && info.RestoreID == id {
			return l.Seq
		}
	}
	return 0
}

// putHooked writes a restore_hooked record at seq, as a restored archive carries it.
func putHooked(t *testing.T, k *Kernel, seq uint64, key string) {
	t.Helper()
	ks := k.ident.backupKS
	b := ks.NewBatch()
	defer func() { _ = b.Close() }()
	raw := fmt.Sprintf(`{"at":"2026-11-10T05:00:00Z","key":%q}`, key)
	if err := b.In(ks).Set([]byte(fmt.Sprintf("restore_hooked/%020d", seq)), []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(t.Context(), storage.Sync); err != nil {
		t.Fatal(err)
	}
}

// hookedRecords counts the stored restore_hooked records.
func hookedRecords(t *testing.T, k *Kernel) int {
	t.Helper()
	n := 0
	for _, err := range k.ident.backupKS.Scan(t.Context(), storage.ScanOptions{Start: []byte("restore_hooked/"), End: []byte("restore_hooked0")}) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// owedEpoch is the generation of k's store.
func owedGeneration(t *testing.T, k *Kernel) uint64 { return generation(t, k) }

var owedClock = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// C1: the boot after an offline restore runs the restore hooks once, takes the
// restore's journal as its own restore boot, and writes the mark that closes it;
// the boot after that has nothing to run.
func TestOwedRestore_NextBootRunsTheHooksOnceAndClosesTheJournal(t *testing.T) {
	h, id := hostLossRestore(t)
	if got := openRestores(t, h); len(got) != 1 || got[0] != id {
		t.Fatalf("open restores before the boot = %v, want [%s]", got, id)
	}
	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the boot after an offline restore ran no restore hooks")
	}
	if got := k.ident.p4d.Reapply.Class; got != classRestoreBoot {
		t.Errorf("class = %s, want %s", got, classRestoreBoot)
	}
	if !marked(t, h, id) {
		t.Error("the restore's hooks.done was not written")
	}
	if got := openRestores(t, h); len(got) != 0 {
		t.Errorf("open restores after the boot = %v, want none", got)
	}
	h.close(k)

	again := h.mustBoot(h.cfg)
	if again.ident.p4d.Hooks.Ran {
		t.Error("the second boot ran the restore hooks again")
	}
}

// bootIdentityOff boots h's store with the identity switch off and closes it: the
// boot an online restore meets when a build before the flip applies it, which
// journals marker_written{HooksOwed} and applied with no evidence.
func (h *evHost) bootIdentityOff() {
	h.t.Helper()
	off := h.cfg
	off.IdentityBoot = false
	h.close(h.mustBoot(off))
}

// C2: a restore staged online that a boot without the identity build applied
// carries no evidence; its journal says marker_written{HooksOwed}, which reads as
// owed, so the next identity boot runs the hooks.
func TestOwedRestore_AnOnlineStagedRestoreWithNoEvidenceIsOwed(t *testing.T) {
	h := newOwedHost(t)
	first := h.mustBoot(h.cfg)
	src := newArchiveSource()
	src.intentInstall = "live"
	stageArchive(t, h.swapHost, first, "r-staged-online", src)
	h.close(first)
	h.bootIdentityOff()
	recs := h.journal("r-staged-online")
	i := owedIndex(recs)
	if i < 0 || recs[i].Step != restoreswap.StepMarkerWritten || recs[i].Evidence != nil {
		t.Fatalf("journal %v: want marker_written{HooksOwed} with no evidence", stepsOf(recs))
	}
	if got := openRestores(t, h); !slices.Equal(got, []string{"r-staged-online"}) {
		t.Fatalf("open restores = %v, want the staged one", got)
	}

	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the identity boot after an online-staged restore ran no hooks")
	}
	if !marked(t, h, "r-staged-online") {
		t.Error("its hooks.done was not written")
	}
}

// C3: an applied_offline from a build before the evidence field says nothing of
// the witnesses; with no hooks_owed it is the known gap (no hooks), and with
// hooks_owed it is owed.
func TestOwedRestore_AnAppliedOfflineWithNoEvidenceIsOwedOnlyWhenItSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		owed    bool
		wantRun bool
	}{{"no flag", false, false}, {"hooks_owed", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, id := hostLossRestore(t)
			h.rewrite(id, func(recs []restorejournal.Record) []restorejournal.Record {
				i := owedIndex(recs)
				recs[i].Evidence, recs[i].HooksOwed = nil, tc.owed
				return recs
			})
			k := h.mustBoot(h.cfg)
			if got := k.ident.p4d.Reapply.Class == classRestoreBoot; got != tc.wantRun {
				t.Errorf("adopted as a restore boot = %v, want %v (class %s)", got, tc.wantRun, k.ident.p4d.Reapply.Class)
			}
			if got := marked(t, h, id); got != tc.wantRun {
				t.Errorf("hooks.done written = %v, want %v", got, tc.wantRun)
			}
		})
	}
}

// C4: any witness that is not absent owes the hooks, whether or not it names an
// install: a store seen with no install ID, and one that could not be read. Only
// three absent witnesses owe nothing.
func TestOwedRestore_EveryWitnessButAbsentIsOwed(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*restorejournal.Evidence)
		owed bool
	}{
		{"seen with no install ID", func(e *restorejournal.Evidence) { e.IncomingInstallID, e.OutgoingInstallID = "", "" }, true},
		{"outgoing seen", func(e *restorejournal.Evidence) {
			e.IncomingStore, e.OutgoingStore = restorejournal.WitnessAbsent, restorejournal.WitnessSeen
			e.IncomingInstallID, e.OutgoingInstallID = "", ""
		}, true},
		{"location file seen", func(e *restorejournal.Evidence) {
			e.IncomingStore, e.LocationFile = restorejournal.WitnessAbsent, restorejournal.WitnessSeen
			e.IncomingInstallID = ""
		}, true},
		{"unreadable", func(e *restorejournal.Evidence) {
			e.IncomingStore = restorejournal.WitnessUnreadable
			e.IncomingInstallID = ""
		}, true},
		{"all absent", func(e *restorejournal.Evidence) {
			e.IncomingStore, e.IncomingInstallID, e.OutgoingInstallID = restorejournal.WitnessAbsent, "", ""
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id := hostLossRestore(t)
			h.setEvidence(id, tc.edit)
			k := h.mustBoot(h.cfg)
			if got := marked(t, h, id); got != tc.owed {
				t.Errorf("restore ran its hooks and closed = %v, want %v", got, tc.owed)
			}
			if got := k.ident.p4d.Hooks.Ran && k.ident.p4d.Reapply.Class == classRestoreBoot; got != tc.owed {
				t.Errorf("hooks ran as a restore boot = %v, want %v", got, tc.owed)
			}
		})
	}
}

// C5 (Q2-c): a journal with its mark is closed for good. A store that is then put
// in place by hand (an older copy, with the restore's files untouched) is still
// classified on the boot, as an external replacement, and its hooks run for that.
func TestOwedRestore_AClosedJournalIsNeverAdoptedAndTheClassifierStillRuns(t *testing.T) {
	h, id := hostLossRestore(t)
	older := h.archiveOf()
	k := h.mustBoot(h.cfg)
	if !marked(t, h, id) {
		t.Fatal("the restore's hooks did not run on the first boot")
	}
	h.close(k)
	if err := os.RemoveAll(h.db); err != nil {
		t.Fatal(err)
	}
	copyTree(t, older, h.db)

	again := h.mustBoot(h.cfg)
	if got := again.ident.p4d.Reapply.Class; got != classReplaced {
		t.Errorf("class = %s, want %s: an older store put in place by hand is a replaced one", got, classReplaced)
	}
	if got := openRestores(t, h); len(got) != 0 {
		t.Errorf("open restores = %v: the closed journal was adopted again", got)
	}
	if !again.ident.p4d.Hooks.Ran {
		t.Error("the replaced store's hooks did not run: the classifier was skipped after a closure")
	}
}

// makeAdmin adds an admin user to k's store: a holder the hooks list for review
// when they have no pre-swap store to read.
func makeAdmin(t *testing.T, k *Kernel, name string) auth.User {
	t.Helper()
	actor := &auth.Principal{Method: auth.MethodSession, Perms: holdsAll{}, User: &auth.User{ID: "u-alfred", Username: "alfred"}}
	u, err := k.ident.svc.Auth.CreateUser(t.Context(), actor, auth.NewUser{Username: name, Password: fixturePassword, Roles: []rbac.RoleName{rbac.RoleAdmin}})
	if err != nil {
		t.Fatal(err)
	}
	return *u
}

// C6 (Q3-a): a journal that is newer than an open one never closes it. A rewrite
// journal (M8's, which also records marker_written{hooks_owed}), a newer restore
// that owes nothing and an older restore that owes nothing are all someone else's:
// the open one's hooks run, and only its mark is written.
func TestOwedRestore_NewerJournalsNeverCloseAnOlderOne(t *testing.T) {
	h, id := hostLossRestore(t)
	rewrite := "rewrite-20261130T130000Z"
	h.writeRecords(rewrite, []restorejournal.Record{
		{At: owedClock.Add(time.Hour), Step: restoreswap.StepStaged, Actor: "robin", Note: string(restorejournal.KindRewrite)},
		{At: owedClock.Add(time.Hour + time.Second), Step: restoreswap.StepMarkerWritten, Actor: "robin", HooksOwed: true, Evidence: oweEvidence(nil)},
	})
	newer := "r-newer-owes-nothing"
	h.plant(newer, time.Now().Add(time.Hour), restorejournal.KindArchive, paidEvidence(nil))
	older := "r-older-owes-nothing"
	h.plant(older, owedClock.Add(-24*time.Hour), restorejournal.KindRevert, paidEvidence(nil))

	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran || !marked(t, h, id) {
		t.Fatalf("the open restore's hooks ran = %v, closed = %v, want both", k.ident.p4d.Hooks.Ran, marked(t, h, id))
	}
	for _, other := range []string{rewrite, newer, older} {
		if marked(t, h, other) {
			t.Errorf("journal %s was closed by the run of %s", other, id)
		}
	}
}

// C6, the other side: a newer restore that owes its hooks too is run with the
// older one, once, and both are closed; neither closes the other on its own say.
func TestOwedRestore_TwoOpenJournalsRunOnceFailClosedAndBothClose(t *testing.T) {
	src := newOwedHost(t)
	k0 := src.mustBoot(src.cfg)
	oracle := makeAdmin(t, k0, "oracle")
	src.close(k0)
	saved := src.archiveOf()
	h := newOwedHost(t)
	h.seedPreFlip()
	h.restoreArchive(saved)
	older := onlyRestore(t, h)
	newer := "r-newer-owes"
	h.plant(newer, time.Now().Add(time.Hour), restorejournal.KindArchive, oweEvidence(nil))

	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("no hooks ran")
	}
	if got, want := k.ident.p4d.Hooks.Report.AdminsToReview, []string{string(oracle.ID)}; !slices.Equal(got, want) {
		t.Errorf("admins to review = %v, want %v: several open journals run fail-closed", got, want)
	}
	for _, id := range []string{older, newer} {
		if !marked(t, h, id) {
			t.Errorf("journal %s was not closed by the one run", id)
		}
	}
	h.close(k)
	if again := h.mustBoot(h.cfg); again.ident.p4d.Hooks.Ran {
		t.Error("the boot after the run ran the hooks again")
	}
}

// olderOpenThenStagedRestore is an offline restore (an archive holding an admin)
// that no boot has run the hooks of, and a second restore staged online over it
// that the next identity boot applies at P0a. It returns the host, the older
// restore's ID and the admin.
func olderOpenThenStagedRestore(t *testing.T) (*evHost, string, auth.User) {
	t.Helper()
	src := newOwedHost(t)
	k0 := src.mustBoot(src.cfg)
	oracle := makeAdmin(t, k0, "oracle")
	src.close(k0)
	saved := src.archiveOf()
	h := newOwedHost(t)
	h.seedPreFlip()
	h.restoreArchive(saved)
	older := onlyRestore(t, h)

	off := h.cfg
	off.IdentityBoot = false
	plain := h.mustBoot(off)
	rsrc := newArchiveSource()
	rsrc.intentInstall = "live"
	stageArchive(t, h.swapHost, plain, "r-newer-online", rsrc)
	h.close(plain)
	if got := openRestores(t, h); !slices.Equal(got, []string{older}) {
		t.Fatalf("open restores before the boot = %v, want [%s]", got, older)
	}
	return h, older, oracle
}

// C7 (Q3-b): an offline restore A is open and a second restore R is staged online
// and applied by this boot's P0a. R's run takes A along: one run, fail-closed (A's
// set-aside store is not R's pre-swap store, so every admin is listed), A's mark
// written after R's `applied`, nothing left open, and the boot after quiet.
func TestOwedRestore_ARestoreBootTakesAnOlderOpenJournalAlongFailClosed(t *testing.T) {
	h, older, oracle := olderOpenThenStagedRestore(t)
	order := &labelOrder{}
	h.ctx = bootseam.With(h.t.Context(), &bootseam.Seams{BuildID: swapBuild, Labels: order})
	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the restore boot ran no hooks")
	}
	if got, want := k.ident.p4d.Hooks.Report.AdminsToReview, []string{string(oracle.ID)}; !slices.Equal(got, want) {
		t.Errorf("admins to review = %v, want %v: the older open journal makes the run fail-closed", got, want)
	}
	if !marked(t, h, older) {
		t.Errorf("the older journal %s was not closed", older)
	}
	if got := lastStepOf(h.journal("r-newer-online")); got != restoreswap.StepApplied {
		t.Errorf("the restore's journal ends at %q, want applied", got)
	}
	applied, mark := order.index("swap.journal.applied"), order.index(restoreswap.LabelHooksMark)
	if applied < 0 || mark < 0 || mark < applied {
		t.Errorf("labels %v: the mark at %d, applied at %d; want the mark after applied", order.labels, mark, applied)
	}
	h.close(k)
	h.ctx = bootseam.With(h.t.Context(), &bootseam.Seams{BuildID: swapBuild})
	if again := h.mustBoot(h.cfg); again.ident.p4d.Hooks.Ran {
		t.Error("the boot after the restore ran the hooks again")
	}
}

// C7, the warning: a restore boot that finds an older journal still open says so,
// naming that journal's ID, and says the run is fail-closed.
func TestOwedRestore_ARestoreBootWarnsNamingTheOlderOpenJournal(t *testing.T) {
	h, older, _ := olderOpenThenStagedRestore(t)
	var logs bytes.Buffer
	c := h.cfg
	c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.mustBoot(c)
	var warned bool
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "older_restore="+older) && strings.Contains(line, "fail-closed") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no WARN naming the older journal %s and the fail-closed run in:\n%s", older, logs.String())
	}
}

// C8 (Q3-c): the reset closes nothing. A reset of the store after an offline
// restore A leaves A open; the reset boot's fresh store is not the one A placed,
// so A's hooks run there fail-closed, once, and close it.
func TestOwedRestore_AResetClosesNothingAndTheOpenJournalFiresOnItsBoot(t *testing.T) {
	h, id := hostLossRestore(t)
	h.stageReset("r-reset-after", restorejournal.ResetStore)
	if got := openRestores(t, h); !slices.Equal(got, []string{id}) {
		t.Fatalf("open restores after staging the reset = %v, want [%s]", got, id)
	}
	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Error("the reset boot ran none of the open restore's hooks")
	}
	if !marked(t, h, id) {
		t.Errorf("the open restore %s was not closed by the reset boot", id)
	}
	if marked(t, h, "r-reset-after") {
		t.Error("the reset journal was given a hooks.done: a reset closes no restore, and is not one")
	}
}

// C9 (Q4-a), the shape of production: a store from before the flip, whose only
// journal is M8's rewrite-<time>Z, booted as the identity build twice. No hook
// runs, no restore line is written, no completion record is stored and nothing
// is marked, and the second boot is a plain one.
func TestOwedRestore_ProdShapePreFlipStoreWithARewriteJournalRunsNoHooks(t *testing.T) {
	h := newOwedHost(t)
	h.seedPreFlip()
	id := "rewrite-20261120T044000Z"
	h.writeRecords(id, []restorejournal.Record{
		{At: owedClock, Step: restoreswap.StepStaged, Actor: "robin", Note: string(restorejournal.KindRewrite)},
		{At: owedClock.Add(time.Second), Step: restoreswap.StepMarkerWritten, Actor: "robin", HooksOwed: true},
		{At: owedClock.Add(2 * time.Second), Step: restoreswap.StepApplied, Actor: "robin"},
	})
	for boot := 1; boot <= 2; boot++ {
		k := h.mustBoot(h.cfg)
		if k.ident.p4d.Hooks.Ran {
			t.Errorf("boot %d ran the restore hooks", boot)
		}
		if got := restoreLineOf(t, k, id); got != 0 {
			t.Errorf("boot %d wrote a restore line (%d) for the rewrite journal", boot, got)
		}
		if got := hookedRecords(t, k); got != 0 {
			t.Errorf("boot %d stored %d completion records", boot, got)
		}
		if marked(t, h, id) {
			t.Errorf("boot %d wrote a hooks.done for the rewrite journal", boot)
		}
		if boot == 2 {
			if c := k.ident.p4d.Reapply.Class; c != classSame && c != classRelocated {
				t.Errorf("boot 2 class = %s, want %s or %s", c, classSame, classRelocated)
			}
		}
		h.close(k)
	}
}

// ranOnce boots h's store as the identity build, which runs the hooks of the
// open restore id (a host loss restore); it returns the store's generation after
// that boot and the restore line the boot wrote, and closes the kernel.
func (h *evHost) ranOnce(id string) (gen, line uint64) {
	h.t.Helper()
	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran || !marked(h.t, h, id) {
		h.t.Fatalf("the first boot ran its hooks = %v, closed = %v", k.ident.p4d.Hooks.Ran, marked(h.t, h, id))
	}
	gen, line = owedGeneration(h.t, k), restoreLineOf(h.t, k, id)
	if line == 0 {
		h.t.Fatal("the first boot wrote no restore line")
	}
	h.close(k)
	return gen, line
}

// C10: the Done record of a journal's own hook run closes it only when its store
// is provably the one the restore placed: the generation the store holds is the
// one the journal recorded or the one after it (the previous build started on the
// store), and no other journal's window holds it. The first boot after the
// restore passes this (the generation is read before the open bumps it), and so
// does the one after a crash between the hooks and the mark; here the journal is
// made to read live again after the first boot ran, with the mark lost, to show
// what each shape does.
func TestOwedRestore_ADoneRecordClosesOnlyAProvablyLiveSoleJournal(t *testing.T) {
	type shape struct {
		name    string
		prepare func(h *evHost, id string, gen uint64)
		skip    bool // the hooks are skipped: the Done record counts
	}
	setGen := func(g *uint64) func(h *evHost, id string, gen uint64) {
		return func(h *evHost, id string, _ uint64) {
			h.setEvidence(id, func(e *restorejournal.Evidence) { e.PlacedGeneration = g })
		}
	}
	plus := func(gen uint64) *uint64 { g := gen + 1; return &g }
	minus := func(gen, n uint64) *uint64 { g := gen - n; return &g }
	for _, tc := range []shape{
		{"live", func(h *evHost, id string, gen uint64) { setGen(&gen)(h, id, gen) }, true},
		{"generation mismatch", func(h *evHost, id string, gen uint64) { setGen(plus(gen))(h, id, gen) }, false},
		{"field-less", setGen(nil), false},
		// The window is the recorded generation and the one after it: the build
		// before the flip may have started on the restored store and bumped it.
		{"one generation after the recorded", func(h *evHost, id string, gen uint64) { setGen(minus(gen, 1))(h, id, gen) }, true},
		{"two generations after the recorded", func(h *evHost, id string, gen uint64) { setGen(minus(gen, 2))(h, id, gen) }, false},
		{"another journal records the same generation, one before the live one", func(h *evHost, id string, gen uint64) {
			setGen(minus(gen, 1))(h, id, gen)
			h.plant("r-same-generation", owedClock.Add(-time.Hour), restorejournal.KindArchive, paidEvidence(minus(gen, 1)))
		}, false},
		// (The restore under test is journaled at the real time, so a journal planted an
		// hour from now is the newer one, and one at owedClock the older.)
		// A journal placed BEFORE this one cannot claim the live store: this restore
		// replaced it, and its window reaching the live generation is what an earlier
		// covered restore leaves behind. A journal placed AFTER this one can.
		{"an older journal's window holds the live generation: it recorded the one before", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("r-window-overlaps", owedClock.Add(-time.Hour), restorejournal.KindArchive, paidEvidence(minus(gen, 1)))
		}, true},
		{"an older journal records the live generation while this one records the one before", func(h *evHost, id string, gen uint64) {
			setGen(minus(gen, 1))(h, id, gen)
			h.plant("r-records-live", owedClock.Add(-time.Hour), restorejournal.KindArchive, paidEvidence(&gen))
		}, true},
		{"a newer journal's window holds the live generation: it recorded the one before", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("r-newer-window-overlaps", time.Now().Add(time.Hour), restorejournal.KindArchive, paidEvidence(minus(gen, 1)))
		}, false},
		{"a newer journal records the live generation while this one records the one before", func(h *evHost, id string, gen uint64) {
			setGen(minus(gen, 1))(h, id, gen)
			h.plant("r-newer-records-live", time.Now().Add(time.Hour), restorejournal.KindArchive, paidEvidence(&gen))
		}, false},
		// Journals that began at the very same instant are ordered by ID, so the order is
		// total: the one with the greater ID is the newer.
		{"an equal-First journal with a lesser ID is older: its window holds the live generation", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("0-equal-first-lesser-id", firstOf(h, id), restorejournal.KindArchive, paidEvidence(minus(gen, 1)))
		}, true},
		{"an equal-First journal with a greater ID is newer: its window holds the live generation", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("zz-equal-first-greater-id", firstOf(h, id), restorejournal.KindArchive, paidEvidence(minus(gen, 1)))
		}, false},
		{"another journal's window is two generations back", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("r-two-back", owedClock.Add(-time.Hour), restorejournal.KindArchive, paidEvidence(minus(gen, 2)))
		}, true},
		{"another journal records the same generation", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("r-same-generation", owedClock.Add(-time.Hour), restorejournal.KindArchive, paidEvidence(&gen))
		}, false},
		{"unreadable journal", func(h *evHost, id string, gen uint64) {
			raw, err := os.ReadFile(h.journalFile(id))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(h.journalFile(id), append([]byte("not json\n"), raw...), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"two open journals, the newest holding the Done record", func(h *evHost, id string, gen uint64) {
			setGen(&gen)(h, id, gen)
			h.plant("r-older-owes", owedClock.Add(-48*time.Hour), restorejournal.KindArchive, oweEvidence(nil))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id := hostLossRestore(t)
			gen, _ := h.ranOnce(id)
			h.removeMark(id)
			tc.prepare(h, id, gen)

			k := h.mustBoot(h.cfg)
			if got := k.ident.p4d.Hooks.Ran; got == tc.skip {
				t.Errorf("hooks ran = %v, want %v (the Done record counts: %v)", got, !tc.skip, tc.skip)
			}
			if !marked(t, h, id) {
				t.Error("the journal was left open")
			}
		})
	}
}

// C11 (Q2-b): a completion record counts for a restore line only under exactly
// restore:<id>:seq:<n>, n that line: a record under a key that merely begins with
// it, under another seq's, or under another restore's, is read as not done, and
// the hooks run again, even when every other proof holds.
func TestOwedRestore_ADoneRecordUnderAnotherKeyIsNotDone(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  func(id string, n uint64) string
	}{
		{"a key that begins with it", func(id string, n uint64) string { return fmt.Sprintf("restore:%s:seq:%d", id, n*10) }},
		{"another seq", func(id string, n uint64) string { return fmt.Sprintf("restore:%s:seq:%d", id, n+1) }},
		{"another restore", func(_ string, n uint64) string { return fmt.Sprintf("restore:r-joker:seq:%d", n) }},
	} {
		// At the placed generation and one past it (the previous build started on the
		// store): the journal's own record is the only one either place trusts.
		for _, placed := range []struct {
			name  string
			after uint64
		}{{"placed", 0}, {"one generation after the placed", 1}} {
			t.Run(tc.name+"/"+placed.name, func(t *testing.T) {
				h, id := hostLossRestore(t)
				k := h.mustBoot(h.cfg)
				n := restoreLineOf(t, k, id)
				gen := owedGeneration(t, k)
				putHooked(t, k, n, tc.key(id, n))
				h.close(k)
				h.removeMark(id)
				recorded := gen - placed.after
				h.setEvidence(id, func(e *restorejournal.Evidence) { e.PlacedGeneration = &recorded })

				again := h.mustBoot(h.cfg)
				if !again.ident.p4d.Hooks.Ran {
					t.Errorf("the hooks did not run again for a record under %q", tc.key(id, n))
				}
			})
		}
	}
}

// Q2-a: an archive carries the completion record of a restore that is open on this
// host. A second offline restore places that archive; the first journal's
// recorded generation is not the store's, so the record it finds is the
// archive's and the hooks run.
func TestOwedRestore_AnArchiveCarryingADoneRecordDoesNotCloseAnOpenJournal(t *testing.T) {
	h, a := hostLossRestore(t)
	h.ranOnce(a)
	saved := h.archiveOf()
	h.removeMark(a)
	h.restoreArchive(saved)
	all, err := restoreswap.ListRestores(bootseam.FS(h.ctx), h.state)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.ID != a {
			if err := restoreswap.MarkHooksDone(h.ctx, bootseam.FS(h.ctx), h.state, s.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := openRestores(t, h); !slices.Equal(got, []string{a}) {
		t.Fatalf("open restores = %v, want only %s", got, a)
	}

	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Error("the hooks did not run: the archive's completion record closed the journal")
	}
}

// planFor is the restore boot the identity boot would build for h's open
// journals: it boots the store with the identity switch off, which leaves every
// journal open, and plans on that kernel.
func (h *evHost) planFor(liveUnreadable bool) *restoreBoot {
	h.t.Helper()
	// The generation the store holds before the boot opens it, read as P0a's end
	// reads it on an identity boot (noteLiveGeneration), which this identity-off
	// boot, kept from running the hooks, does not.
	pre, err := offlineKernel(h.cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	g, ok := pre.generationBeforeOpen(h.ctx)
	if err := pre.closeOffline(h.ctx); err != nil {
		h.t.Fatal(err)
	}
	off := h.cfg
	off.IdentityBoot = false
	k := h.mustBoot(off)
	k.swap.liveGen = nil // the generation the store held before the boot could not be read
	if ok && !liveUnreadable {
		k.swap.liveGen = &g
	}
	rb, err := k.planOwedRestores(h.ctx, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	if rb == nil {
		h.t.Fatal("no restore boot was planned for the open journals")
	}
	return rb
}

// setAside is where the store restore id replaced was set aside.
func (h *evHost) setAside(id string) string {
	h.t.Helper()
	recs := h.journal(id)
	ev := recs[owedIndex(recs)].Evidence
	return restorejournal.SetAsideDest(h.state, h.db, id, ev.DBPath)
}

// Coverage: the sole open journal whose store is provably live and whose
// set-aside store is there gets the pre-swap store a restore boot gets, and the
// source's journal seq as its boundary. Each of the four conditions is the only
// thing missing in one of these shapes: the run is then fail-closed (no pre-swap
// store), and a seq that was not recorded leaves the pre-swap store open and
// derives no revocation (foreign).
func TestOwedRestore_CoverageNeedsASoleLiveJournalAndItsSetAsideStore(t *testing.T) {
	const seq = 3
	recorded := func(h *evHost, id string) {
		h.setEvidence(id, func(e *restorejournal.Evidence) { s := uint64(seq); e.SourceJournalSeq = &s })
	}
	for _, tc := range []struct {
		name         string
		prepare      func(h *evHost, id string)
		wantPreSwap  bool
		wantForeign  bool
		wantSeq      uint64
		wantTrusting bool
	}{
		{"sole, live, set-aside present, seq recorded", recorded, true, false, seq, true},
		{"condition d: the source seq was not recorded", func(h *evHost, id string) {}, true, true, 0, true},
		{"condition a: another journal is open", func(h *evHost, id string) {
			recorded(h, id)
			h.plant("r-also-open", owedClock.Add(-time.Hour), restorejournal.KindArchive, oweEvidence(nil))
		}, false, false, 0, false},
		{"condition b: the generation does not match", func(h *evHost, id string) {
			recorded(h, id)
			h.setEvidence(id, func(e *restorejournal.Evidence) { g := uint64(99); e.PlacedGeneration = &g })
		}, false, false, 0, false},
		{"condition b: no generation recorded", func(h *evHost, id string) {
			recorded(h, id)
			h.setEvidence(id, func(e *restorejournal.Evidence) { e.PlacedGeneration = nil })
		}, false, false, 0, false},
		{"condition c: the set-aside store is gone", func(h *evHost, id string) {
			recorded(h, id)
			if err := os.RemoveAll(h.setAside(id)); err != nil {
				t.Fatal(err)
			}
		}, false, false, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id := hostLossRestore(t)
			tc.prepare(h, id)
			rb := h.planFor(false)
			if got := rb.PreSwapDir != ""; got != tc.wantPreSwap {
				t.Errorf("pre-swap store %q: set = %v, want %v", rb.PreSwapDir, got, tc.wantPreSwap)
			}
			if tc.wantPreSwap && rb.PreSwapDir != h.setAside(id) {
				t.Errorf("pre-swap store = %q, want the set-aside %q", rb.PreSwapDir, h.setAside(id))
			}
			if rb.Foreign != tc.wantForeign {
				t.Errorf("foreign = %v, want %v", rb.Foreign, tc.wantForeign)
			}
			if tc.wantPreSwap && !tc.wantForeign && rb.SourceSeq != tc.wantSeq {
				t.Errorf("source seq = %d, want %d", rb.SourceSeq, tc.wantSeq)
			}
			if rb.TrustDone != tc.wantTrusting {
				t.Errorf("trust done = %v, want %v", rb.TrustDone, tc.wantTrusting)
			}
		})
	}
}

// Condition b, the live side: a store whose generation could not be read before
// the boot opened it proves nothing, whatever the journal recorded.
func TestOwedRestore_ALiveGenerationThatCouldNotBeReadProvesNothing(t *testing.T) {
	h, id := hostLossRestore(t)
	h.setEvidence(id, func(e *restorejournal.Evidence) { s := uint64(3); e.SourceJournalSeq = &s })
	rb := h.planFor(true)
	if rb.PreSwapDir != "" || rb.TrustDone {
		t.Errorf("pre-swap store %q, trust done %v: want fail-closed with no Done record counted", rb.PreSwapDir, rb.TrustDone)
	}
}

// Condition c, the second half: a set-aside store that is there but does not
// open is not a reason to refuse the boot. The run is fail-closed, the hooks run
// and the journal closes.
func TestOwedRestore_ASetAsideStoreThatDoesNotOpenRunsFailClosedAndTheBootServes(t *testing.T) {
	h, id := hostLossRestore(t)
	prev := h.setAside(id)
	if err := os.RemoveAll(prev); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(prev, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prev, "MANIFEST-000001"), []byte("batarang"), 0o600); err != nil {
		t.Fatal(err)
	}
	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran || !marked(t, h, id) {
		t.Errorf("hooks ran = %v, closed = %v, want both", k.ident.p4d.Hooks.Ran, marked(t, h, id))
	}
}

// Owner path: the owner upgrades to the identity build, rolls back by restoring
// the store from before the upgrade offline, and upgrades again. The restore ran
// no hook when it was applied, so the boot that re-upgrades runs them once (the
// one sign-out the owner is told of), and the boot after that is quiet.
func TestOwedRestore_RollbackRestoreThenReUpgradeRunsTheHooksOnce(t *testing.T) {
	h := newOwedHost(t)
	h.seedPreFlip()
	beforeUpgrade := h.archiveOf()

	upgraded := h.mustBoot(h.cfg)
	makeAdmin(t, upgraded, "oracle")
	h.close(upgraded)

	ev := h.restoreArchive(beforeUpgrade)
	wantWitnesses(t, ev, restorejournal.WitnessSeen, restorejournal.WitnessSeen, restorejournal.WitnessAbsent)
	id := onlyRestore(t, h)

	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the re-upgrade boot ran no restore hooks")
	}
	if !marked(t, h, id) {
		t.Error("the rollback restore was not closed by the re-upgrade boot")
	}
	if got := k.ident.p4d.Hooks.Counts[audit.CountRecordsAppended]; got == 0 {
		t.Errorf("hook counts %v: the run appended no restore audit records", k.ident.p4d.Hooks.Counts)
	}
	h.close(k)
	if again := h.mustBoot(h.cfg); again.ident.p4d.Hooks.Ran {
		t.Error("the boot after the re-upgrade ran the hooks again")
	}
}
