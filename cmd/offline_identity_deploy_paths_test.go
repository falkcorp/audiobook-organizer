// file: cmd/offline_identity_deploy_paths_test.go
// version: 0.1.0
// guid: 9c2d5e71-3f8a-4b06-a1d4-7e5b0c93f286
// last-edited: 2026-11-28

package cmd

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/fsnotify/fsnotify"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/auth/password"
	"github.com/falkcorp/mediacore/storage"
)

// The two offline paths the identity declaration reaches on deploy day that the
// every-command sweep stops short of: the owner's cutover-blockers run (list
// and fix) on the store the pre-flip release served, and a full storage
// reset on a flipped store applied by the next boot. Both run through the real
// cobra wrapper with books' real offline options.

// identityPrefixes are the keyspaces of the three owners the identity
// declaration adds offline (core/kernel identityOwners): core/auth, core/rbac
// and core/backup (the revocation journal's head records).
var identityPrefixes = []string{"c/auth/", "c/rbac/", "c/backup/"}

// rawKeys is every key of the store at dbPath with its value, read through a
// read-only Pebble open, so nothing a store opener would add is counted.
func rawKeys(t *testing.T, dbPath string) map[string][]byte {
	t.Helper()
	db, err := pebble.Open(dbPath, &pebble.Options{ReadOnly: true, FormatMajorVersion: database.PebbleFormatMajorVersion})
	if err != nil {
		t.Fatalf("raw read-only open: %v", err)
	}
	defer func() { _ = db.Close() }()
	it, err := db.NewIter(nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for it.First(); it.Valid(); it.Next() {
		out[string(it.Key())] = append([]byte(nil), it.Value()...)
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

// fileSet is every regular file under root, relative to it.
func fileSet(t *testing.T, root string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out[rel] = true
		}
		return nil
	})
	return out
}

func newKeys(before, after map[string][]byte) []string {
	var out []string
	for k := range after {
		if _, ok := before[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func identityShaped(keys []string) []string {
	var out []string
	for _, k := range keys {
		for _, p := range identityPrefixes {
			if strings.HasPrefix(k, p) {
				out = append(out, k)
			}
		}
	}
	return out
}

const (
	// Two HEAD user rows that do not decode: M3's preflight names both. The
	// first is fixed; the second is left blocking, so the last list proves the
	// fix cleared only its own row.
	blockedUserFix  = "01M7HARVEYBVLL0CK00000000Q"
	blockedUserLeft = "01M7JERVMETCH000000000000Q"
)

// TestCutoverBlockers_OnAPreFlipServedStore_ListFixWriteNothingIdentityShaped:
// the owner's deploy-day path (deploy/owner/cutover-blockers-list.sh and
// -apply.sh, through rollback_helper.py) runs `storage cutover-blockers` on the
// cutover build, with the service stopped, over the store the pre-flip release
// served. With the identity boot declared offline (#5107), list must name the
// blocking rows, fix must clear the row it names and only that one, and neither
// may write into the identity owners' keyspaces or add a revocation journal: the
// flip has not run, so there is no identity state to write. (The delete leg is
// the bind fix's cell: kernel.OpenCutoverBlockers did not bind M3's legacy
// reader, so a real delete dereferenced a nil reader.)
func TestCutoverBlockers_OnAPreFlipServedStore_ListFixWriteNothingIdentityShaped(t *testing.T) {
	stateDir, dbPath := preFlipStore(t)
	s, err := database.OpenStandalone(dbPath, database.StandaloneOptions{})
	if err != nil {
		t.Fatalf("open the HEAD store: %v", err)
	}
	for _, id := range []string{blockedUserFix, blockedUserLeft} {
		if err := s.SetRaw("u:"+id, []byte(`{"id": "`+id+`", "username": `)); err != nil {
			t.Fatalf("plant the corrupt u: row: %v", err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	keysBefore, filesBefore := rawKeys(t, dbPath), fileSet(t, stateDir)

	dir := t.TempDir()
	rowsFile := filepath.Join(dir, "rows.json")
	out, err := offlineRun(t, dbPath, "storage", "cutover-blockers", "list", "--out", rowsFile)
	if undeclared(err) {
		t.Fatalf("cutover-blockers list is refused for the declaration: %v", err)
	}
	if err != nil {
		t.Fatalf("cutover-blockers list = %v\n%s", err, out)
	}
	fixHex, leftHex := hex.EncodeToString([]byte("u:"+blockedUserFix)), hex.EncodeToString([]byte("u:"+blockedUserLeft))
	for _, h := range []string{fixHex, leftHex} {
		if !strings.Contains(out, "keyhex="+h) {
			t.Fatalf("list does not name the row keyhex=%s:\n%s", h, out)
		}
	}
	if strings.Contains(out, `"username": `) {
		t.Errorf("list printed a row's value:\n%s", out)
	}
	if fi, err := os.Stat(rowsFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("list --out wrote no 0600 file: %v %v", fi, err)
	}

	_, hash, err := password.New(password.Options{}).Hash("harvey-bullock-gcpd-badge-0451")
	if err != nil {
		t.Fatal(err)
	}
	repaired, err := json.Marshal(map[string]any{"id": blockedUserFix, "username": "harvey.bullock", "email": "",
		"password_hash_algo": "argon2id", "password_hash": hash, "roles": []string{"viewer"}, "status": "active",
		"created_at": "2026-11-10T11:00:00Z", "updated_at": "2026-11-10T11:00:00Z", "version": 1})
	if err != nil {
		t.Fatal(err)
	}
	from, err := json.Marshal([]map[string]any{{"key": fixHex, "value": repaired}})
	if err != nil {
		t.Fatal(err)
	}
	fromFile := filepath.Join(dir, "repaired.json")
	if err := os.WriteFile(fromFile, from, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := offlineRun(t, dbPath, "storage", "cutover-blockers", "fix", "hex:"+fixHex, "--from", fromFile); err != nil {
		t.Fatalf("cutover-blockers fix = %v\n%s", err, out)
	}
	if out, err := offlineRun(t, dbPath, "storage", "cutover-blockers", "list"); err != nil || strings.Contains(out, "keyhex="+fixHex) || !strings.Contains(out, "keyhex="+leftHex) {
		t.Fatalf("after the fix, list must name only the row left blocking (keyhex=%s): err=%v\n%s", leftHex, err, out)
	}

	keysAfter, filesAfter := rawKeys(t, dbPath), fileSet(t, stateDir)
	if !bytes.Equal(keysAfter["u:"+blockedUserFix], repaired) {
		t.Errorf("the fixed row holds %q, want the repaired value", keysAfter["u:"+blockedUserFix])
	}
	if !bytes.Equal(keysAfter["u:"+blockedUserLeft], keysBefore["u:"+blockedUserLeft]) {
		t.Errorf("the fix changed the row it does not name")
	}
	added := newKeys(keysBefore, keysAfter)
	t.Logf("keys the commands added: %v", added)
	if bad := identityShaped(added); len(bad) != 0 {
		t.Errorf("cutover-blockers wrote into the identity owners' keyspaces on a pre-flip store: %v", bad)
	}
	if bad := identityShaped(sortedKeys(keysAfter)); len(bad) != 0 {
		t.Errorf("the pre-flip store holds identity-owner keys afterwards: %v", bad)
	}
	for f := range filesAfter {
		if !filesBefore[f] && strings.HasSuffix(f, "revocations.journal") {
			t.Errorf("cutover-blockers created a revocation journal on a pre-flip store: %s", f)
		}
	}
	if j := journalFiles(stateDir, filepath.Dir(dbPath)); len(j) != 0 {
		t.Errorf("a revocation journal exists beside a pre-flip store after cutover-blockers: %v", j)
	}
}

func sortedKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// journalFiles is every revocation journal file under roots.
func journalFiles(roots ...string) []string {
	var files []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), "revocations.journal") {
				files = append(files, p)
			}
			return nil
		})
	}
	return files
}

// TestStorageReset_OnAFlippedStore_TheNextBootAppliesItAndServes: a full
// `storage reset --confirm RESET --kind store` staged on a flipped store through
// the cobra wrapper, then applied by the next serve boot. Whatever the reset
// does to identity state, it must leave a store the service serves without a
// broken revocation journal: the pre-reset admin no longer signs in, the boot
// writes a fresh bootstrap token, nothing reports revocation_journal_broken,
// and a second plain boot serves too. The journal's line kinds before and after
// are logged, so the PR states what the reset journals.
func TestStorageReset_OnAFlippedStore_TheNextBootAppliesItAndServes(t *testing.T) {
	stateDir, dbPath := isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(stateDir, ".bootstrap-token")
	var user, pw string
	serveFlipped(t, func(h http.Handler) {
		raw, err := os.ReadFile(tokenPath)
		if err != nil {
			t.Fatalf("the boot wrote no bootstrap token: %v", err)
		}
		rec := callReady(t, h, http.MethodPost, "/api/core/v1/auth/bootstrap", map[string]string{"token": strings.TrimSpace(string(raw))}, nil)
		var res struct {
			GeneratedPassword string `json:"generated_password"`
			User              struct {
				Username string `json:"username"`
			} `json:"user"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.GeneratedPassword == "" {
			t.Fatalf("bootstrap = %d %s", rec.Code, rec.Body.String())
		}
		user, pw = res.User.Username, res.GeneratedPassword
	})
	_ = os.Remove(tokenPath)
	journalBefore := journalKinds(t, stateDir, filepath.Dir(dbPath))

	out, err := offlineRun(t, dbPath, "storage", "reset", "--confirm", "RESET", "--kind", "store")
	if undeclared(err) {
		t.Fatalf("storage reset is refused for the declaration: %v", err)
	}
	if err != nil || !strings.Contains(out, "Staged the store reset") {
		t.Fatalf("storage reset = %v\n%s", err, out)
	}
	t.Logf("revocation journal before the reset: %v; journal files after staging: %v", journalBefore, journalFiles(stateDir, filepath.Dir(dbPath)))

	var log1 syncBuffer
	serveFlippedLogged(t, &log1, func(h http.Handler) {
		if rec := callReady(t, h, http.MethodPost, "/api/core/v1/auth/login", map[string]string{"username": user, "password": pw}, nil); rec.Code == http.StatusOK {
			t.Errorf("the pre-reset admin still signs in after the store reset: %s", rec.Body.String())
		}
	})
	if _, err := os.Stat(tokenPath); err != nil {
		t.Errorf("the boot after the reset wrote no fresh bootstrap token: %v", err)
	}
	if j := journalFiles(stateDir, filepath.Dir(dbPath)); len(j) > 0 {
		t.Logf("revocation journal after the reset boot: %v", journalKinds(t, stateDir, filepath.Dir(dbPath)))
	} else {
		t.Logf("no revocation journal after the reset boot")
	}
	for _, bad := range []string{"revocation_journal_broken", "revocation journal is broken", "journal_foreign"} {
		if strings.Contains(log1.String(), bad) {
			t.Errorf("the boot after the reset reports %q:\n%s", bad, grepLines(log1.String(), "journal"))
		}
	}

	var log2 syncBuffer
	serveFlippedLogged(t, &log2, func(h http.Handler) {})
	for _, bad := range []string{"revocation_journal_broken", "revocation journal is broken", "journal_foreign"} {
		if strings.Contains(log2.String(), bad) {
			t.Errorf("the second boot after the reset reports %q:\n%s", bad, grepLines(log2.String(), "journal"))
		}
	}
}

// grepLines is the lines of s that contain sub.
func grepLines(s, sub string) string {
	var b strings.Builder
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// TestRestoreOffline_OnAPreFlipServedStore_OpensAsItDidBeforeTheDeclaration:
// prod's shape between the deploy and its first identity serve is a store the
// pre-flip release served, and its first offline restore after the deploy runs
// with the identity owners on the kernel's owner list (storageOwners), which
// every restore-offline open takes: the live store's read-only open for its
// install ID (core/kernel/restore.go restoreInPlace, where a failed open is only
// a warning), the source's verify open and the swap's. The same
// `storage restore-offline --archive` runs on two clones of one pre-flip store,
// with books' real offline options and with the options as they were before the
// declaration; the declaration must change neither the outcome nor whether the
// live store opened.
func TestRestoreOffline_OnAPreFlipServedStore_OpensAsItDidBeforeTheDeclaration(t *testing.T) {
	stateDir, dbPath := preFlipStore(t)
	archive := legacyArchive(t)
	declared := runRestoreOffline(t, stateDir, dbPath, archive)
	withoutDeclaration(t)
	before := runRestoreOffline(t, stateDir, dbPath, archive)
	t.Logf("pre-flip restore-offline: declared err=%v warned=%v; before the declaration err=%v warned=%v",
		declared.err, declared.warned, before.err, before.warned)
	if (declared.err == nil) != (before.err == nil) || declared.warned != before.warned {
		t.Errorf("the declaration changes restore-offline on a pre-flip store: declared err=%v warned=%v, before err=%v warned=%v\ndeclared:\n%s",
			declared.err, declared.warned, before.err, before.warned, declared.allLogs)
	}
	if declared.err != nil {
		t.Errorf("restore-offline on a pre-flip store = %v", declared.err)
	}
	if declared.warned {
		t.Errorf("restore-offline on a pre-flip store did not open the live store read-only:\n%s", grepLines(declared.allLogs, "read-only"))
	}

	// The swap rewrites the restored store's sidecars from the owner list
	// (storage.RewriteSidecars): with the declaration, the identity owners are on
	// it. The sidecars beside the restored store must be the same bytes either
	// way, so the declaration adds no level entry a later reader could trip on.
	ds, bs := storeSidecars(t, declared.db), storeSidecars(t, before.db)
	t.Logf("sidecars after the declared restore: %v", sidecarSummary(ds))
	// Positive control: the swap always writes the level sidecar, so an empty
	// set means the comparison below read the wrong directory.
	if _, ok := ds["storage-levels"]; !ok {
		t.Fatalf("no .storage-levels beside the restored store %s; found %v", declared.db, sidecarSummary(ds))
	}
	for name, raw := range ds {
		if b, ok := bs[name]; !ok {
			t.Errorf("the declared restore wrote a sidecar %s the undeclared one did not: %q", name, raw)
		} else if !bytes.Equal(raw, b) {
			t.Errorf("sidecar %s differs with the declaration:\ndeclared: %q\nbefore:   %q", name, raw, b)
		}
	}
	for name := range bs {
		if _, ok := ds[name]; !ok {
			t.Errorf("the declared restore left out the sidecar %s", name)
		}
	}

	// The rollback target is the pre-flip release, whose opener is the books
	// standalone open: the store the declared restore placed must open there.
	s, err := database.OpenStandalone(declared.db, database.StandaloneOptions{})
	if err != nil {
		t.Fatalf("the pre-flip opener refuses the store the declared restore placed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// storeSidecars is every file beside the store at dbPath whose name is the
// store's name plus a suffix (<db>.storage-levels, the legacy projections), by
// that suffix, with its bytes.
func storeSidecars(t *testing.T, dbPath string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Base(dbPath) + "."
	out := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), base) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(dbPath), e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimPrefix(e.Name(), base)] = raw
	}
	return out
}

func sidecarSummary(m map[string][]byte) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = strings.TrimSpace(string(v))
	}
	return out
}

// ------------------------------------------------- read-only commands write nothing

// watchDir records every create, remove and rename of an entry of dir (not of
// what is under it) until the returned func is called, which returns them as
// "OP name". inotify sees an entry created and removed again; kqueue (macOS)
// can miss one, which dirState's modification time still catches.
func watchDir(t *testing.T, dir string) func() []string {
	t.Helper()
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Add(dir); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	var (
		mu  sync.Mutex
		got []string
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				if ev.Has(fsnotify.Create) || ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
					mu.Lock()
					got = append(got, ev.Op.String()+" "+filepath.Base(ev.Name))
					mu.Unlock()
				}
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			}
		}
	}()
	return func() []string {
		_ = w.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// dirState is a directory's entries (names, sorted) and its modification time,
// which moves when an entry is created or removed, even one created and removed
// again between two reads.
func dirState(t *testing.T, dir string) string {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return fmt.Sprintf("mtime=%s entries=%v", fi.ModTime().Format(time.RFC3339Nano), names)
}

// readOnlyOfflineCommands is every core offline command whose ReadOnly is true
// for its offlineCommandArgs row, with that row: the commands the two pins
// below run. It fails the test when the set is smaller than the four this
// build declares, so a pin that iterates nothing cannot pass.
func readOnlyOfflineCommands(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, c := range app.OfflineCommands(app.Options{AppID: books.AppID}, books.Module()) {
		args, ok := offlineCommandArgs[c.Name]
		if !ok {
			t.Fatalf("%q has no row in offlineCommandArgs", c.Name)
		}
		if c.ReadOnly != nil && c.ReadOnly(args) {
			out[c.Name] = args
		}
	}
	for _, want := range []string{"config check", "storage quarantine list", "storage quarantine export", "storage cutover-blockers"} {
		if _, ok := out[want]; !ok {
			t.Fatalf("%q is not read-only with its offlineCommandArgs row %q: the pins would not run it", want, offlineCommandArgs[want])
		}
	}
	return out
}

// readOnlyPinStores returns the store each read-only pin runs a command on.
// Every command runs on the served, flipped store, except cutover-blockers:
// there every hook step is done, so it refuses by design ("there are no
// cutover blockers to list") and a pin run on it would prove nothing. It runs
// on a store before the flip (preFlipStore: written by HEAD, no core boot has
// run), where list succeeds: the owner's deploy-day input. That store has no
// sidecars yet, so a read-write open would be seen creating them.
func readOnlyPinStores(t *testing.T) func(name string) (stateDir, dbPath string) {
	t.Helper()
	preState, preDB := preFlipStore(t)
	flipState, flipDB := flippedStore(t)
	return func(name string) (string, string) {
		if name == "storage cutover-blockers" {
			return preState, preDB
		}
		return flipState, flipDB
	}
}

// servedStateDir makes stateDir what a release that served the store leaves:
// the directory, 0700, holding the swap lock, taken and released through
// storage.LockSwapShared, the call every kernel open makes. The release that
// served prod's store before the flip has the swap lock (restorejournal's
// SwapLockName predates fa28ccf1d), so on the owner's store both exist. A
// read-only command refuses a missing state directory rather than create it
// (kernel.ResolveStorageReadOnly).
func servedStateDir(t *testing.T, stateDir string) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := storage.LockSwapShared(vfs.Default, stateDir)
	if err != nil {
		t.Fatalf("take the swap lock in %s: %v", stateDir, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

// runReadOnly runs a read-only command on its own copy of the store it is
// given and returns the copy's paths with the command's output and error.
// {dir} in its arguments is a scratch directory outside the store's parent
// and the state directory.
func runReadOnly(t *testing.T, stateDir, dbPath, name string, args []string, around func(state, db string) func()) (string, error) {
	t.Helper()
	state, db := cloneFlippedStore(t, stateDir, dbPath)
	scratch := t.TempDir()
	full := strings.Fields(name)
	for _, a := range args {
		full = append(full, strings.ReplaceAll(a, "{dir}", scratch))
	}
	after := around(state, db)
	out, err := offlineRun(t, db, full...)
	after()
	return out, err
}

// TestReadOnlyOfflineCommands_CreateNothingBesideTheStoreOrInTheStateDir: pin
// (b) of app.Command.ReadOnly. Every command declared read-only for its
// arguments, run through the real cobra wrapper on a store where it succeeds
// (readOnlyPinStores: the served, flipped store, whose serve boot made its
// swap lock and sidecars, or for cutover-blockers the store before the flip),
// creates and removes no entry of the store directory, of its parent (a
// dataset root on prod) or of the state directory, and leaves the three
// directories' modification times alone. The killed shapes: a validator's CreateTemp
// probe, an unguarded MkdirAll of the database or playlist directory, and a
// read-only verb that opens read-write (whose kernel open writes the state
// directory's sidecars).
//
// The kernel's read-only open does open Pebble with ReadOnly, but Pebble v2
// still takes its directory LOCK (LockDirectory opens the LOCK file
// read-write, creating it when absent) unless Options.Lock supplies one
// (F4-08-RO-OPEN, todo.d). On a served store the LOCK file already exists, so
// the open creates no entry, but taking the lock is why the command still
// fails on a read-only mount (pin (c) chmods the parent only).
func TestReadOnlyOfflineCommands_CreateNothingBesideTheStoreOrInTheStateDir(t *testing.T) {
	storeFor := readOnlyPinStores(t)
	for name, args := range readOnlyOfflineCommands(t) {
		t.Run(name, func(t *testing.T) {
			stateDir, dbPath := storeFor(name)
			var parentBefore, stateBefore, storeBefore, parentAfter, stateAfter, storeAfter string
			var parentEv, stateEv, storeEv []string
			out, err := runReadOnly(t, stateDir, dbPath, name, args, func(state, db string) func() {
				parent := filepath.Dir(db)
				parentBefore, stateBefore, storeBefore = dirState(t, parent), dirState(t, state), dirState(t, db)
				// A coarse filesystem clock would hide an entry made and removed
				// within the tick the directory was copied in.
				time.Sleep(20 * time.Millisecond)
				stopParent, stopState, stopStore := watchDir(t, parent), watchDir(t, state), watchDir(t, db)
				return func() {
					parentEv, stateEv, storeEv = stopParent(), stopState(), stopStore()
					parentAfter, stateAfter, storeAfter = dirState(t, parent), dirState(t, state), dirState(t, db)
				}
			})
			t.Logf("%s %v -> err=%v\n%s", name, args, err, out)
			// A refused command creates nothing because it opened nothing:
			// the pin holds only for a run that did its work.
			if err != nil {
				t.Fatalf("%s %v failed on its pin store, so the pin proves nothing: %v\n%s", name, args, err, out)
			}
			if parentAfter != parentBefore || len(parentEv) != 0 {
				t.Errorf("%s changed the store's parent directory:\nbefore: %s\nafter:  %s\nevents: %v", name, parentBefore, parentAfter, parentEv)
			}
			if stateAfter != stateBefore || len(stateEv) != 0 {
				t.Errorf("%s changed the state directory:\nbefore: %s\nafter:  %s\nevents: %v", name, stateBefore, stateAfter, stateEv)
			}
			if storeAfter != storeBefore || len(storeEv) != 0 {
				t.Errorf("%s changed the store directory:\nbefore: %s\nafter:  %s\nevents: %v", name, storeBefore, storeAfter, storeEv)
			}
		})
	}
}

// TestReadOnlyOfflineCommands_RunWithTheStoreParentReadOnly: pin (c). Every
// command declared read-only for its arguments succeeds on its pin store
// (readOnlyPinStores) with the store's parent writable, and still succeeds
// with that parent at mode 0500: nothing it does needs to write beside the
// store. (The store directory itself stays writable: a ReadOnly Pebble open
// still takes the directory LOCK, F4-08-RO-OPEN.) Root writes through any
// mode, so the cell skips as root.
func TestReadOnlyOfflineCommands_RunWithTheStoreParentReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through mode 0500: this cell needs an unprivileged user")
	}
	storeFor := readOnlyPinStores(t)
	for name, args := range readOnlyOfflineCommands(t) {
		t.Run(name, func(t *testing.T) {
			stateDir, dbPath := storeFor(name)
			wantOut, wantErr := runReadOnly(t, stateDir, dbPath, name, args, func(string, string) func() { return func() {} })
			// The writable run must succeed: two refusals agree for a reason
			// that has nothing to do with the parent's mode, and their texts
			// name each clone's own paths.
			if wantErr != nil {
				t.Fatalf("%s %v failed with the store's parent writable, so the cell proves nothing: %v\n%s", name, args, wantErr, wantOut)
			}
			out, err := runReadOnly(t, stateDir, dbPath, name, args, func(_, db string) func() {
				parent := filepath.Dir(db)
				if err := os.Chmod(parent, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
				return func() {}
			})
			t.Logf("%s %v with the parent at 0500 -> err=%v\n%s", name, args, err, out)
			if err != nil {
				t.Errorf("%s with the store's parent at 0500 = %v, with it writable it succeeds: the command needs to write beside the store\n%s", name, err, out)
			}
		})
	}
}

// TestReadOnlyOfflineCommands_MissingStateDirRefusesAndCreatesNothing: every
// command declared read-only for its arguments, run through the real cobra
// wrapper on its pin store with ABO_CORE_PATHS_STATE_DIR naming a directory
// that does not exist, refuses with the way out and creates nothing: not the
// state directory (kernel.ResolveStorageReadOnly), not the swap lock, nothing
// beside the store. config check opens no store, so it is not refused, and
// creates nothing either.
func TestReadOnlyOfflineCommands_MissingStateDirRefusesAndCreatesNothing(t *testing.T) {
	storeFor := readOnlyPinStores(t)
	for name, args := range readOnlyOfflineCommands(t) {
		t.Run(name, func(t *testing.T) {
			stateDir, dbPath := storeFor(name)
			missing := filepath.Join(t.TempDir(), "batcave")
			var beside string
			out, err := runReadOnly(t, stateDir, dbPath, name, args, func(_, db string) func() {
				t.Setenv(config.SecureStateDirEnv, filepath.Join(missing, "state"))
				config.ResetStateDirForTest()
				beside = dirState(t, filepath.Dir(db))
				return func() {
					if after := dirState(t, filepath.Dir(db)); after != beside {
						t.Errorf("%s changed the store's parent: before %s, after %s", name, beside, after)
					}
				}
			})
			t.Logf("%s %v with the state directory missing -> err=%v\n%s", name, args, err, out)
			if name != "config check" && (err == nil || !strings.Contains(err.Error(), "no state directory exists")) {
				t.Errorf("%s %v with the state directory missing = %v; want the refusal", name, args, err)
			}
			if _, serr := os.Lstat(missing); !os.IsNotExist(serr) {
				t.Errorf("%s %v created %s (or under it): %v", name, args, missing, serr)
			}
		})
	}
}

// TestReadOnlyOfflineCommand_MissingDatabaseDirFailsAndCreatesNothing: a
// read-only command pointed at a database directory that does not exist says
// so and creates nothing (initConfig created the directory for every command
// before ReadOnly). A command that writes still gets the directory, as
// before: the positive control that the path is the one initConfig reads.
func TestReadOnlyOfflineCommand_MissingDatabaseDirFailsAndCreatesNothing(t *testing.T) {
	isolateStateDir(t)
	restoreRootFlags(t)
	root := t.TempDir()
	missing := filepath.Join(root, "arkham", "books.pebble")
	t.Setenv("ABO_CORE_STORAGE_PATH", missing)
	out, err := offlineRun(t, missing, "storage", "cutover-blockers", "list")
	if err == nil || !strings.Contains(err.Error(), "the database directory "+filepath.Dir(missing)+" does not exist") {
		t.Fatalf("cutover-blockers list on a missing database directory = %v, want it named as missing\n%s", err, out)
	}
	if _, serr := os.Stat(filepath.Dir(missing)); !os.IsNotExist(serr) {
		t.Errorf("the read-only command created %s (stat: %v)", filepath.Dir(missing), serr)
	}
	out, err = offlineRun(t, missing, "storage", "quarantine", "purge", "--step", "no-such-step", "--confirm")
	t.Logf("quarantine purge (writes) on the missing directory -> err=%v\n%s", err, out)
	if fi, serr := os.Stat(filepath.Dir(missing)); serr != nil || !fi.IsDir() {
		t.Errorf("a command that writes no longer gets its database directory created: %v", serr)
	}
}
