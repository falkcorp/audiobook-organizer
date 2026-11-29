// file: cmd/offline_identity_deploy_paths_test.go
// version: 0.1.0
// guid: 9c2d5e71-3f8a-4b06-a1d4-7e5b0c93f286
// last-edited: 2026-11-28

package cmd

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/auth/password"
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
