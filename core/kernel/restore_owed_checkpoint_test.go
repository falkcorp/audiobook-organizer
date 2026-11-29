// file: core/kernel/restore_owed_checkpoint_test.go
// version: 0.1.0
// guid: 4c625464-92ec-4a2c-af25-e82e3e74f63d
// last-edited: 2026-11-29

package kernel

import (
	"bytes"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/authstore"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// cfgWith is the host's identity config with the alfred module's upgrade steps:
// the seed step, then migs.
func (h *evHost) cfgWith(migs ...storage.Migration) Config {
	c := h.cfg
	c.Modules = []module.Module{storageMod("alfred", nil, append([]storage.Migration{seedStep(1, "cave")}, migs...)...).with(func(m *module.Manifest) {
		m.Permissions = []rbac.PermissionSpec{{Name: "alfred:signal", Title: "Signal"}}
	})}
	return c
}

// ownerPrincipal is a principal that may do everything, as makeAdmin's actor.
func ownerPrincipal(u auth.User) *auth.Principal {
	return &auth.Principal{Method: auth.MethodSession, Perms: holdsAll{}, User: &u}
}

// keyStatuses is the status of each of user's API keys by name.
func keyStatuses(t *testing.T, k *Kernel, user auth.UserID) map[string]auth.KeyStatus {
	t.Helper()
	out := map[string]auth.KeyStatus{}
	for key, err := range k.ident.svc.Auth.APIKeys(t.Context(), user) {
		if err != nil {
			t.Fatal(err)
		}
		out[key.Name] = key.Status
	}
	return out
}

// S2: a checkpoint restored offline, and the very next boot is the identity
// boot (no boot in between has bumped the store's generation or turned the
// journal's evidence stale). The checkpoint was taken by an upgrade after one key
// was revoked; a second key was revoked after it, and a third was never touched.
// The restored store has the second key active again. The boot that runs the
// hooks must copy the audit records the restored store lacks, revoke the second
// key from the journal, leave the third alone and ask no admin to review: the
// restore's pre-swap store covers it.
func TestOwedRestore_ACheckpointRestoreRunsCoveredWhenNoBootCameBetween(t *testing.T) {
	checkpointRestoreRunsCovered(t, false, false)
}

// S1, the owner's path: the build before the flip is booted once on the restored
// store (the rollback's previous binary, standing in as an identity-off boot),
// which opens it in its new directory and moves its generation one on from the one
// the journal recorded. The identity boot after it still adopts the journal as
// covered: the audit records are copied forward, the key revoked after the
// checkpoint stays revoked, the one never touched stays active, nobody is asked
// to review, the journal closes and the boot after that runs nothing.
func TestOwedRestore_ACheckpointRestoreRunsCoveredAfterOneBootOfThePreviousBuild(t *testing.T) {
	checkpointRestoreRunsCovered(t, true, false)
}

// The window of that path: what the previous build's start left in the store the
// hooks run over. A session, a temp-login link and an invite minted in it, and an
// API key written in it (as M3's importer writes one that HEAD minted), are all
// after the placement. The sessions and the one-time tokens are deleted, and the
// key needs confirmation, while the key the owner left alone stays active.
func TestOwedRestore_ACredentialMintedWhileThePreviousBuildServedDoesNotSurvive(t *testing.T) {
	checkpointRestoreRunsCovered(t, true, true)
}

// checkpointRestoreRunsCovered is the checkpoint-restore story of the cells
// above; previousBoot adds one identity-off boot between the restore and the
// identity boot, and window adds credentials written into c/auth after it.
func checkpointRestoreRunsCovered(t *testing.T, previousBoot, window bool) {
	h := newOwedHost(t)
	v1, v2 := h.cfgWith(), h.cfgWith(caveStep(2, "bane"))

	k := h.mustBoot(v1)
	oracle := makeAdmin(t, k, "oracle")
	actor := ownerPrincipal(oracle)
	for _, name := range []string{"key-robin", "key-lucius", "key-fox"} {
		if _, _, err := k.ident.svc.Auth.CreateAPIKey(t.Context(), actor, auth.KeySpec{Owner: oracle.ID, Name: name, Scopes: []rbac.Permission{"alfred:signal"}}); err != nil {
			t.Fatal(err)
		}
	}
	revoke := func(k *Kernel, name string) {
		t.Helper()
		for key, err := range k.ident.svc.Auth.APIKeys(t.Context(), oracle.ID) {
			if err != nil {
				t.Fatal(err)
			}
			if key.Name == name {
				if err := k.ident.svc.Auth.RevokeAPIKey(t.Context(), actor, key.ID); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatalf("no key %s", name)
	}
	revoke(k, "key-robin") // before the checkpoint: the restored store holds it
	h.close(k)

	up := h.mustBoot(v2)     // the upgrade takes the checkpoint here
	revoke(up, "key-lucius") // after it: only the pre-swap store and the journal hold it
	h.close(up)

	name := h.pointer()
	res, err := RestoreOffline(h.ctx, v2, RestoreOfflineRequest{Checkpoint: name, AcceptLoss: true})
	if err != nil {
		t.Fatalf("RestoreOffline: %v", err)
	}
	ev := h.appliedEvidence(res.ID)
	if ev.SourceJournalSeq == nil || *ev.SourceJournalSeq == 0 {
		t.Fatalf("the checkpoint restore recorded seq %v, want the journal's seq at the checkpoint", ev.SourceJournalSeq)
	}
	if got := openRestores(t, h); len(got) != 1 || got[0] != res.ID {
		t.Fatalf("open restores = %v, want [%s]", got, res.ID)
	}

	if previousBoot {
		off := v1
		off.IdentityBoot = false
		prev := h.mustBoot(off)
		if prev.ident != nil && prev.ident.p4d.Hooks.Ran {
			t.Fatal("the identity-off boot ran the restore hooks")
		}
		h.close(prev)
		if got := openRestores(t, h); len(got) != 1 || got[0] != res.ID {
			t.Fatalf("open restores after the previous build's boot = %v, want [%s]", got, res.ID)
		}
	}
	var minted windowCreds
	if window {
		minted = mintInWindow(t, h, v1, oracle)
	}
	if previousBoot {
		// The premise of the path: the store stands one generation past the one the
		// journal recorded, as the previous build's start left it.
		pre, err := offlineKernel(v1)
		if err != nil {
			t.Fatal(err)
		}
		live, ok := pre.generationBeforeOpen(h.ctx)
		if err := pre.closeOffline(h.ctx); err != nil {
			t.Fatal(err)
		}
		if !ok || ev.PlacedGeneration == nil || live != *ev.PlacedGeneration+1 {
			t.Fatalf("live generation %d (read %v), recorded %v: want the recorded one plus one", live, ok, ev.PlacedGeneration)
		}
	}

	k = h.mustBoot(v1)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the boot after the checkpoint restore ran no hooks")
	}
	rep := k.ident.p4d.Hooks
	if got := rep.Counts[audit.CountRecordsCopied]; got == 0 {
		t.Errorf("hook counts %v: no audit record was copied from the pre-swap store", rep.Counts)
	}
	if len(rep.Report.AdminsToReview) != 0 {
		t.Errorf("admins to review = %v, want none: the run was covered", rep.Report.AdminsToReview)
	}
	got := keyStatuses(t, k, oracle.ID)
	want := map[string]auth.KeyStatus{"key-robin": auth.KeyRevoked, "key-lucius": auth.KeyRevoked, "key-fox": auth.KeyActive}
	if window {
		want["key-window"] = auth.KeyNeedsConfirmation
		minted.assertGone(t, k)
	}
	for name, st := range want {
		if got[name] != st {
			t.Errorf("%s = %q, want %q (all: %v)", name, got[name], st, got)
		}
	}
	if !marked(t, h, res.ID) {
		t.Error("the restore's journal was not closed")
	}
	h.close(k)
	if again := h.mustBoot(v1); again.ident.p4d.Hooks.Ran {
		t.Errorf("the boot after the closing run ran the hooks again: counts %v", again.ident.p4d.Hooks.Counts)
	}
}

// A restore that closes at the generation a later restore places: R1 restores a
// checkpoint, its identity boot runs the hooks and closes the journal, and R2
// restores a checkpoint of the store as R1 left it. R1's window (the generation it
// recorded and the one after it) reaches the generation R2 places, but R1 is the
// older journal and is closed, so it cannot claim R2's store: R2 is covered like
// any restore booted straight into the identity build, the audit records are
// copied forward, nobody is asked to review, a key revoked after R2's checkpoint
// stays revoked and one never touched stays active.
func TestOwedRestore_ASecondCheckpointRestoreAfterACoveredOneStaysCovered(t *testing.T) {
	h := newOwedHost(t)
	v1, v2 := h.cfgWith(), h.cfgWith(caveStep(2, "bane"))

	k := h.mustBoot(v1)
	oracle := makeAdmin(t, k, "oracle")
	actor := ownerPrincipal(oracle)
	for _, name := range []string{"key-robin", "key-lucius", "key-fox"} {
		if _, _, err := k.ident.svc.Auth.CreateAPIKey(t.Context(), actor, auth.KeySpec{Owner: oracle.ID, Name: name, Scopes: []rbac.Permission{"alfred:signal"}}); err != nil {
			t.Fatal(err)
		}
	}
	revoke := func(k *Kernel, name string) {
		t.Helper()
		for key, err := range k.ident.svc.Auth.APIKeys(t.Context(), oracle.ID) {
			if err != nil {
				t.Fatal(err)
			}
			if key.Name == name {
				if err := k.ident.svc.Auth.RevokeAPIKey(t.Context(), actor, key.ID); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatalf("no key %s", name)
	}
	h.close(k)

	// R1: the checkpoint the first upgrade took, restored after key-robin was
	// revoked in the upgraded store.
	up := h.mustBoot(v2)
	revoke(up, "key-robin")
	h.close(up)
	r1, err := RestoreOffline(h.ctx, v2, RestoreOfflineRequest{Checkpoint: h.pointer(), AcceptLoss: true})
	if err != nil {
		t.Fatalf("R1 RestoreOffline: %v", err)
	}
	ev1 := h.appliedEvidence(r1.ID)
	k = h.mustBoot(v1)
	if !k.ident.p4d.Hooks.Ran || !marked(t, h, r1.ID) {
		t.Fatalf("R1: hooks ran = %v, closed = %v", k.ident.p4d.Hooks.Ran, marked(t, h, r1.ID))
	}
	h.close(k)

	// R2: the upgrade after R1 takes a checkpoint of the store as R1 left it;
	// key-lucius is revoked after it, key-fox never is.
	up = h.mustBoot(v2)
	revoke(up, "key-lucius")
	h.close(up)
	r2, err := RestoreOffline(h.ctx, v2, RestoreOfflineRequest{Checkpoint: h.pointer(), AcceptLoss: true})
	if err != nil {
		t.Fatalf("R2 RestoreOffline: %v", err)
	}
	ev2 := h.appliedEvidence(r2.ID)
	if ev1.PlacedGeneration == nil || ev2.PlacedGeneration == nil {
		t.Fatalf("recorded generations: R1 %v, R2 %v", ev1.PlacedGeneration, ev2.PlacedGeneration)
	}
	// The premise of the cell: R2 places the generation R1's closing boot left, the
	// one inside R1's window.
	if *ev2.PlacedGeneration != *ev1.PlacedGeneration+1 {
		t.Fatalf("R1 placed generation %d, R2 %d: want R2 one after R1", *ev1.PlacedGeneration, *ev2.PlacedGeneration)
	}
	if got := openRestores(t, h); len(got) != 1 || got[0] != r2.ID {
		t.Fatalf("open restores = %v, want [%s]", got, r2.ID)
	}

	k = h.mustBoot(v1)
	if !k.ident.p4d.Hooks.Ran {
		t.Fatal("the boot after R2 ran no hooks")
	}
	rep := k.ident.p4d.Hooks
	if got := rep.Counts[audit.CountRecordsCopied]; got == 0 {
		t.Errorf("hook counts %v: no audit record was copied from the pre-swap store", rep.Counts)
	}
	if len(rep.Report.AdminsToReview) != 0 {
		t.Errorf("admins to review = %v, want none: R2 was covered", rep.Report.AdminsToReview)
	}
	got := keyStatuses(t, k, oracle.ID)
	want := map[string]auth.KeyStatus{"key-robin": auth.KeyRevoked, "key-lucius": auth.KeyRevoked, "key-fox": auth.KeyActive}
	for name, st := range want {
		if got[name] != st {
			t.Errorf("%s = %q, want %q (all: %v)", name, got[name], st, got)
		}
	}
	if !marked(t, h, r2.ID) {
		t.Error("R2's journal was not closed")
	}
	h.close(k)
}

// epochRunOf is whether the store holds auth's RestoreEpochRun marker of restore
// id's run: the c/auth row PostRestore's step 3 stages with the credential-epoch
// bump, whose run key is restore:<id>:seq:<n>. A run that never went through the
// hooks leaves none, and an archive's completion record (c/backup) is no such row.
func epochRunOf(t *testing.T, k *Kernel, id string) bool {
	t.Helper()
	ks, ok := k.store.db.Keyspace("core/auth")
	if !ok {
		t.Fatal("no core/auth keyspace")
	}
	want := []byte("restore:" + id + ":")
	for kv, err := range ks.Scan(t.Context(), storage.ScanOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(kv.Value, want) {
			return true
		}
	}
	return false
}

// A journal that cannot take the restore line does not skip the adopted run's
// hooks: with no line the run has no completion record to read, and it must still
// bump the credential epochs, end the sessions and write its marker. The backup
// directory is read-only, so the journal cannot be created and the restore line
// cannot be appended (restoreLine logs it and goes on); the cell checks that the
// run really had no line before it asks for the hooks' marker.
func TestOwedRestore_AnAdoptedRunWhoseRestoreLineCouldNotBeJournaledStillRunsItsHooks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	h, id := hostLossRestore(t)
	dir := resolveBackupDir("", h.cfg.StoragePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	k := h.mustBoot(h.cfg)
	if line := k.ident.p4d.Reapply.RestoreLine; line != 0 {
		t.Fatalf("the restore line was journaled at seq %d: the cell does not exercise a run with none", line)
	}
	if !k.ident.p4d.Hooks.Ran {
		t.Error("an adopted run whose restore line could not be journaled skipped its hooks")
	}
	if !epochRunOf(t, k, id) {
		t.Error("the store holds no marker of the run's credential-epoch bump: the hooks never ran")
	}
	if !marked(t, h, id) {
		t.Error("the restore's journal was not closed")
	}
	h.close(k)
}

// markStatFS is a filesystem on which stat of a restore journal's hooks.done mark
// fails, as a store whose journal directory this boot cannot probe would: the
// restore journals read at P0a's end (ListRestores) refuse, and nothing else
// does.
type markStatFS struct{ vfs.FS }

func (m markStatFS) Unwrap() vfs.FS { return m.FS }

func (m markStatFS) Stat(name string) (vfs.FileInfo, error) {
	if filepath.Base(name) == restoreswap.HooksDoneMark {
		return nil, &os.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
	}
	return m.FS.Stat(name)
}

// N3: a boot that does not declare the identity build neither reads the restore
// journals for an open one nor refuses over them: a journal this boot cannot
// probe does not stop the old build from booting, since only the identity boot
// adopts a journal. The identity boot, which needs the journals, refuses. The
// boot filesystem seam admits only the real filesystem or an in-memory one, so
// the step is called directly, at the state P0a leaves it in.
func TestOwedRestore_APreFlipBootDoesNotReadTheRestoreJournals(t *testing.T) {
	h, _ := hostLossRestore(t)
	ctx := bootseam.With(t.Context(), &bootseam.Seams{BuildID: swapBuild, FS: markStatFS{vfs.Default}})
	boot := func(identity bool) (*Kernel, error) {
		k := &Kernel{cfg: Config{StateDir: h.state, IdentityBoot: identity}, swap: &kernelSwap{out: restoreswap.Outcome{Boot: restoreswap.BootPlain}}}
		return k, k.noteLiveGeneration(ctx)
	}
	if k, err := boot(false); err != nil || k.swap.liveGen != nil {
		t.Errorf("the pre-flip boot over a journal it cannot probe: err %v, live generation %v, want neither", err, k.swap.liveGen)
	}
	if _, err := boot(true); err == nil {
		t.Error("the identity boot over a journal it cannot probe went on: it would run without knowing what is owed")
	}
}

// adoptWarn is the WARN the boot logs when it adopts an open restore journal.
func adoptWarn(t *testing.T, h *evHost) string {
	t.Helper()
	var logs bytes.Buffer
	c := h.cfg
	c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.mustBoot(c)
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "a restore journal is open") {
			return line
		}
	}
	t.Fatalf("no WARN for the open restore journal in:\n%s", logs.String())
	return ""
}

// N1: the WARN of an adopted journal says what coverage the run is set to have,
// and says it of the journal only when it has the seq to cover from; it is logged
// before the set-aside store opens, so it never says the store was covered. A restore that recorded no journal seq
// (foreign) reads the set-aside store but derives no revocation from the journal,
// so every key needs confirmation; the WARN must not claim the journal covers them.
func TestOwedRestore_TheAdoptWarnNamesTheCoverageTheRunHas(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(h *evHost, id string)
		want    []string
		wantNot []string
		covered string
	}{
		{"seq recorded: the journal covers the keys", func(h *evHost, id string) {
			h.setEvidence(id, func(e *restorejournal.Evidence) { s := uint64(3); e.SourceJournalSeq = &s })
		}, []string{"set to cover the run with the store the restore replaced"}, []string{"fail-closed (", "no journal coverage"}, "cover_attempted=true"},
		{"no seq recorded: foreign, the set-aside store is read and the journal covers nothing", func(h *evHost, id string) {},
			[]string{"set to read the store the restore replaced", "no journal coverage of the API keys", "every key needs confirmation"}, []string{"set to cover the run"}, "cover_attempted=false"},
		{"no set-aside store: fail-closed", func(h *evHost, id string) {
			if err := os.RemoveAll(h.setAside(id)); err != nil {
				t.Fatal(err)
			}
		}, []string{"fail-closed"}, []string{"set to cover", "set to read"}, "cover_attempted=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, id := hostLossRestore(t)
			tc.prepare(h, id)
			line := adoptWarn(t, h)
			for _, w := range append(tc.want, tc.covered) {
				if !strings.Contains(line, w) {
					t.Errorf("the WARN lacks %q:\n%s", w, line)
				}
			}
			for _, w := range tc.wantNot {
				if strings.Contains(line, w) {
					t.Errorf("the WARN says %q:\n%s", w, line)
				}
			}
		})
	}
}

// restoreLinesOf is how many restore lines of restore id the host's revocation
// journal holds.
func restoreLinesOf(t *testing.T, k *Kernel, id string) int {
	t.Helper()
	chain, err := journal.ReadFile(k.ident.journal.Path(), k.sec.store)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range chain.Lines {
		if info, ok := l.RestoreInfo(); ok && info.RestoreID == id {
			n++
		}
	}
	return n
}

// O6: a restore that was swapped back after it was applied is not owed: a swap
// back is not a store change, the store the restore placed is gone. Its journal
// is not adopted and no boot closes it.
func TestOwedRestore_ASwappedBackRestoreIsNotOwed(t *testing.T) {
	h, id := hostLossRestore(t)
	h.rewrite(id, func(recs []restorejournal.Record) []restorejournal.Record {
		return append(recs, restorejournal.Record{At: owedClock, Step: restoreswap.StepSwappedBack, Actor: "robin"})
	})
	if got := openRestores(t, h); len(got) != 0 {
		t.Fatalf("open restores = %v: a swapped-back restore reads as owed", got)
	}
	k := h.mustBoot(h.cfg)
	if got := k.ident.p4d.Reapply.Class; got == classRestoreBoot {
		t.Errorf("class = %s: the boot adopted a swapped-back restore", got)
	}
	if marked(t, h, id) {
		t.Error("the boot closed the journal of a restore that was swapped back")
	}
}

// O6, the other direction: a swap-back that came before the restore was applied
// offline is history, not a reason the applied restore owes nothing. Only a
// swap-back after the owed record cancels it.
func TestOwedRestore_ASwapBackBeforeTheOfflineApplyDoesNotCancelIt(t *testing.T) {
	h, id := hostLossRestore(t)
	h.rewrite(id, func(recs []restorejournal.Record) []restorejournal.Record {
		i := owedIndex(recs)
		earlier := restorejournal.Record{At: recs[i].At.Add(-time.Millisecond), Step: restoreswap.StepSwappedBack, Actor: "robin"}
		return slices.Insert(recs, i, earlier)
	})
	if got := openRestores(t, h); len(got) != 1 || got[0] != id {
		t.Fatalf("open restores = %v, want [%s]: an earlier swap-back cancelled the applied restore", got, id)
	}
	k := h.mustBoot(h.cfg)
	if !k.ident.p4d.Hooks.Ran || !marked(t, h, id) {
		t.Errorf("hooks ran = %v, closed = %v, want both", k.ident.p4d.Hooks.Ran, marked(t, h, id))
	}
}

// M15: the mark that closes an adopted journal is written after the hooks, so a
// mark that cannot be written leaves the hooks done and the journal open. The
// boot refuses by name. The next boot finds the store one generation on from the
// one the journal recorded (the refused boot's open moved it), still the placed
// store, and closes the journal on the run's own Done record: it appends no
// second restore line and no second set of audit records. A mark written before
// the hooks would have closed it on the boot that refused, or, refused, left the
// hooks to run on the next boot, which this cell sees as a run.
func TestOwedRestore_AMarkThatCannotBeWrittenLeavesTheHooksDoneAndTheJournalOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a directory mode does not stop root")
	}
	h, id := hostLossRestore(t)
	dir := filepath.Join(h.state, "restore", id)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, err := h.boot(h.cfg)
	if err == nil || !strings.Contains(err.Error(), "close restore journal") {
		t.Fatalf("the boot with a read-only journal directory = %v, want the refusal to close the journal", err)
	}
	if marked(t, h, id) {
		t.Fatal("the journal was closed with its directory read-only")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	k := h.mustBoot(h.cfg)
	if k.ident.p4d.Hooks.Ran {
		t.Errorf("the boot after the refused close ran the hooks again: counts %v", k.ident.p4d.Hooks.Counts)
	}
	if got := restoreLinesOf(t, k, id); got != 1 {
		t.Errorf("restore lines for %s = %d, want the one the first run appended", id, got)
	}
	if !marked(t, h, id) {
		t.Error("the second boot did not close the journal on the run's own Done record")
	}
}

// M13: the mark is lost after the hooks ran (a crash between the hooks' last
// commit and the mark) and the very next boot finds the journal open with the
// first boot's open having moved the store's generation on by one. The store is
// still the placed one, so the run's own Done record closes the journal: the hooks
// do not run a second time (a second sign-out) and the restore keeps its one line.
func TestOwedRestore_ALostMarkIsClosedOnTheRunsOwnDoneRecordOneGenerationOn(t *testing.T) {
	h, id := hostLossRestore(t)
	k := h.mustBoot(h.cfg)
	h.close(k)
	h.removeMark(id)

	k = h.mustBoot(h.cfg)
	if k.ident.p4d.Hooks.Ran {
		t.Errorf("the boot after a lost mark ran the hooks again: counts %v", k.ident.p4d.Hooks.Counts)
	}
	if !marked(t, h, id) {
		t.Error("the boot after a lost mark left the journal open")
	}
	if got := restoreLinesOf(t, k, id); got != 1 {
		t.Errorf("restore lines for %s = %d, want 1", id, got)
	}
}

// windowCreds are the credentials mintInWindow wrote.
type windowCreds struct {
	owner             auth.UserID
	sessionID         string
	tempLogin, invite auth.Token
	// oneTime are the stored IDs of the three one-time tokens by kind: a temp-login
	// link is what a password reset and any other one-off sign-in link is, an
	// invite makes an account, and the bootstrap token opens first-run setup.
	oneTime map[auth.OneTimeKind]string
}

// mintInWindow writes credentials into the restored store's c/auth as they would
// be there when the identity boot's hooks run after the previous build served the
// store: a session, a temp-login link (the kind a password reset or any other
// one-off sign-in link is), an invite and a bootstrap token (the previous build
// cannot write these into c/auth, and M3 deletes HEAD's by rule, so they are the
// closest real rows the hooks must still refuse; cmd's
// TestRestoreOffline_CheckpointThenPreviousBuildServed_ItsKeyNeedsConfirming runs
// the real chain, previous build and M3 included, for a key and a session), and an API key through the importer's
// own entry point (ImportAPIKey, with the creation time after the placement and
// Imported set, as M3 stages a key HEAD minted). The store is opened offline
// through the kernel's own storage options, so nothing migrates.
func mintInWindow(t *testing.T, h *evHost, cfg Config, owner auth.User) windowCreds {
	t.Helper()
	k, err := offlineKernel(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = k.closeOffline(h.ctx) }()
	opts, err := k.storageOptions(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	opts.MustExist, opts.StateFiles = true, nil
	opened, err := storage.Open(h.ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	db, err := opened.Offline()
	if err != nil {
		_ = opened.Close()
		t.Fatal(err)
	}
	defer func() {
		if err := opened.Close(); err != nil {
			t.Error(err)
		}
	}()
	ks, ok := db.Keyspace(authstore.Owner)
	if !ok {
		t.Fatal("the store has no c/auth keyspace")
	}
	st, err := authstore.New(ks, authstore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	b := st.NewBatch()
	defer func() { _ = b.Close() }()
	c := windowCreds{owner: owner.ID}
	rec := &auth.SessionRecord{UserID: owner.ID, Origin: auth.OriginPassword,
		CredentialEpoch: owner.CredentialEpoch, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if _, err = st.IssueSession(b, rec); err != nil {
		t.Fatal(err)
	}
	c.sessionID = rec.PublicID
	c.oneTime = map[auth.OneTimeKind]string{}
	temp := &auth.OneTimeToken{Kind: auth.OneTimeTempLogin, UserID: owner.ID, CreatedBy: owner.ID,
		CredentialEpoch: owner.CredentialEpoch, CreatorEpoch: owner.CredentialEpoch, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if c.tempLogin, err = st.IssueOneTime(b, temp); err != nil {
		t.Fatal(err)
	}
	invite := &auth.OneTimeToken{Kind: auth.OneTimeInvite, CreatedBy: owner.ID, Username: "huntress", Role: rbac.RoleAdmin,
		CredentialEpoch: owner.CredentialEpoch, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if c.invite, err = st.IssueOneTime(b, invite); err != nil {
		t.Fatal(err)
	}
	boot := &auth.OneTimeToken{Kind: auth.OneTimeBootstrap, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if _, err = st.IssueOneTime(b, boot); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []*auth.OneTimeToken{temp, invite, boot} {
		c.oneTime[tok.Kind] = tok.ID
	}
	if err := st.ImportAPIKey(b, &auth.APIKey{ID: "key-window", Owner: owner.ID, Name: "key-window",
		Scopes: []rbac.Permission{"alfred:signal"}, Status: auth.KeyActive, CreatedAt: now, ExpiresAt: now.Add(48 * time.Hour), Imported: true},
		auth.HashCredential(auth.Token("abk_key-window"))); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(h.ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	return c
}

// assertGone fails for each credential of c the booted kernel still honours: the
// session is no longer listed for its user, and neither one-time token resolves.
func (c windowCreds) assertGone(t *testing.T, k *Kernel) {
	t.Helper()
	svc := k.ident.svc.Auth
	// Each token is looked for by its stored ID in the store itself, so a kind with
	// no lookup of its own (the bootstrap token) is checked the same way. This runs
	// before the lookups below: ConsumeTempLogin takes the token it opens.
	for kind, id := range c.oneTime {
		for tok, err := range k.ident.users.ScanOneTime(t.Context(), kind) {
			if err != nil {
				t.Fatal(err)
			}
			if tok.ID == id {
				t.Errorf("the %s token minted in the window is still stored (%s)", kind, id)
			}
		}
	}
	for v, err := range svc.Sessions(t.Context(), c.owner) {
		if err != nil {
			t.Fatal(err)
		}
		if v.PublicID == c.sessionID {
			t.Errorf("the session minted in the window still answers (%s)", v.PublicID)
		}
	}
	if _, err := svc.LookupInvite(t.Context(), string(c.invite), auth.ClientInfo{}); err == nil {
		t.Error("the invite minted in the window still resolves")
	}
	if _, err := svc.ConsumeTempLogin(t.Context(), string(c.tempLogin), "", auth.ClientInfo{}); err == nil {
		t.Error("the temp-login link minted in the window still opens a session")
	}
}
