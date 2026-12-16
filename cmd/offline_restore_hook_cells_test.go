// file: cmd/offline_restore_hook_cells_test.go
// guid: 5d2a9e17-3b84-4c60-a1f7-9e0c6b4d8a35

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/auth/password"
	"github.com/falkcorp/mediacore/httpapi"
)

// rhOfflineRun runs one offline command through rootCmd the way an operator's
// command line does: the command's own arguments, then the root's --config and
// --db after them.
func rhOfflineRun(t *testing.T, dbPath string, args ...string) (string, error) {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	origCfgFile, origDB, origConfig := cfgFile, databasePath, config.Snapshot()
	var out bytes.Buffer
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		config.SetForTest(func(c *config.Config) { cfgFile, databasePath, *c = origCfgFile, origDB, origConfig })
	})
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs(append(append([]string{}, args...), "--config", cfg, "--db", dbPath))
	err := rootCmd.Execute()
	return out.String(), err
}

// cloneFlippedStore copies a flipped store and its state directory to a fresh
// pair of directories and points the process at them (the environment layers
// the offline commands resolve their store from), so a command that changes the

// rhServe boots the real serve composition over dbPath (books.Options,
// app.New, Attach, Run on a loopback port), runs fn against its root handler,
// then stops it the way serve does so the same store can be opened offline and
// booted again.
func rhServe(t *testing.T, fn func(h http.Handler)) {
	t.Helper()
	rhServeLogged(t, io.Discard, fn)
}

// rhServeLogged is rhServe with the app's log written to logOut, so a
// cell can read what the boot said (the classifier's verdict, the hooks' line).
func rhServeLogged(t *testing.T, logOut io.Writer, fn func(h http.Handler)) {
	t.Helper()
	t.Setenv("ABO_CORE_HTTP_LISTEN", "127.0.0.1:0")
	t.Setenv("ABO_CORE_HTTP_BASIC_GATE_ENABLED", "false")
	config.SetForTest(func(c *config.Config) { c.EnableAuth = true })
	cfg := server.GetDefaultServerConfig()
	mod := books.Module()
	opts, err := books.Options(mod, books.ServeInputs{Server: cfg, Telemetry: config.Snapshot(), LogOut: logOut})
	if err != nil {
		t.Fatalf("serve options: %v", err)
	}
	// The kernel opens the listener after every start hook has returned (start
	// step 7), so the address arriving here is the signal that Run has finished
	// starting. fn must not run, and the stop must not cancel, before it: a cancel
	// during books.server's start aborts it and Run returns that error.
	addrs := make(chan net.Addr, 1)
	listen := opts.R1Listen
	opts.R1Listen = func(lo httpapi.ListenOptions, h http.Handler, l *slog.Logger) (app.R1Server, error) {
		srv, err := listen(lo, h, l)
		if err == nil {
			addrs <- srv.Addr()
		}
		return srv, err
	}
	a, err := app.New(context.Background(), opts, mod)
	if err != nil {
		if a != nil {
			books.Release(mod)
		}
		t.Fatalf("app.New: %v", err)
	}
	restore, err := app.InstallProcessDefaults(a)
	if err != nil {
		t.Fatalf("process defaults: %v", err)
	}
	if err := books.Attach(mod, a); err != nil {
		t.Fatalf("attach: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- a.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case err := <-ran:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(60 * time.Second):
			t.Error("Run did not return after its context was cancelled")
		}
		restore()
		books.Release(mod)
		database.SetGlobalStore(nil)
		scanner.SetStore(nil)
	}
	defer stop()
	select {
	case <-addrs:
	case err := <-ran:
		ran <- err // stop reports it
		t.Fatalf("Run returned before the listener opened: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("the App never opened its listener")
	}
	fn(a.Handler())
}

// call sends one request through h, from a documentation address.
func rhCall(h http.Handler, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// rhCallReady is call, repeated while the app answers 425 (it reports ready after
// Run has opened its listener).
func rhCallReady(t *testing.T, h http.Handler, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		rec := rhCall(h, method, path, body, cookie)
		if rec.Code != http.StatusTooEarly || time.Now().After(deadline) {
			return rec
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// rhSessionCookie is the session cookie a sign-in set.
func rhSessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if strings.HasSuffix(c.Name, "session_id") {
			return c
		}
	}
	return nil
}

type rhSyncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *rhSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *rhSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rhJournalLine is one revocation journal line as the file stores it (the MAC is
// not read: cmd has no keyring).
type rhJournalLine struct {
	Kind   string   `json:"kind"`
	Detail []string `json:"detail"`
}

func rhReadJournalLines(t *testing.T, roots ...string) []rhJournalLine {
	t.Helper()
	var files []string
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), "revocations.journal") {
				files = append(files, p)
			}
			return nil
		})
	}
	if len(files) != 1 {
		t.Fatalf("want exactly one revocation journal under %v, found %v", roots, files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var out []rhJournalLine
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var l rhJournalLine
		if json.Unmarshal([]byte(line), &l) == nil && l.Kind != "" {
			out = append(out, l)
		}
	}
	return out
}

// rhRestoreObs is what one real boot over a restored store showed.
type rhRestoreObs struct {
	class, why   string
	hookRuns     int             // "audit restore hook done" lines: one per hook run
	restoreLines []rhJournalLine // the journal's restore lines
	journal      []rhJournalLine
	oldSession   int               // /me with the session the store held before the restore
	login        int               // sign-in with the account's password
	keys         map[string]string // API key name -> status
	audit        map[string]int    // core.restore.* audit records by action
}

var (
	classRE = regexp.MustCompile(`classified the store.*class=(\S+) why="([^"]*)"`)
	hookRE  = regexp.MustCompile(`audit restore hook done`)
)

// rhObserveBoot boots the identity composition over the store at (stateDir, dbPath),
// signs in as user, and reads what the boot left: the classifier's verdict from
// its log, the hooks' effects through core's own API, and the journal file.
func rhObserveBoot(t *testing.T, stateDir, dbPath, user, pw string, old *http.Cookie) rhRestoreObs {
	t.Helper()
	var logs rhSyncBuffer
	obs := rhRestoreObs{keys: map[string]string{}, audit: map[string]int{}}
	rhServeLogged(t, &logs, func(h http.Handler) {
		rec := rhCallReady(t, h, http.MethodPost, "/api/core/v1/auth/login", map[string]string{"username": user, "password": pw}, nil)
		obs.login = rec.Code
		if old != nil {
			obs.oldSession = rhCall(h, http.MethodGet, "/api/core/v1/me", nil, old).Code
		}
		ck := rhSessionCookie(rec)
		if ck == nil {
			return
		}
		var keys struct {
			Items []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"items"`
		}
		if rec := rhCall(h, http.MethodGet, "/api/core/v1/api-keys", nil, ck); json.Unmarshal(rec.Body.Bytes(), &keys) == nil {
			for _, k := range keys.Items {
				obs.keys[k.Name] = k.Status
			}
		}
		var page struct {
			Items []struct {
				Action string `json:"action"`
			} `json:"items"`
		}
		if rec := rhCall(h, http.MethodGet, "/api/core/v1/audit?action=core.restore", nil, ck); json.Unmarshal(rec.Body.Bytes(), &page) == nil {
			for _, it := range page.Items {
				obs.audit[it.Action]++
			}
		}
	})
	if m := classRE.FindStringSubmatch(logs.String()); m != nil {
		obs.class, obs.why = m[1], m[2]
	}
	obs.hookRuns = len(hookRE.FindAllString(logs.String(), -1))
	obs.journal = rhReadJournalLines(t, stateDir, filepath.Dir(dbPath))
	for _, l := range obs.journal {
		if l.Kind == "restore" {
			obs.restoreLines = append(obs.restoreLines, l)
		}
	}
	t.Logf("boot: class=%s (%s) hookRuns=%d restoreLines=%v old=%d login=%d keys=%v audit=%v", obs.class, obs.why, obs.hookRuns, obs.restoreLines, obs.oldSession, obs.login, obs.keys, obs.audit)
	return obs
}

// adminOf runs one serve boot, redeems the bootstrap token, signs the admin in,
// creates the named API keys, and returns the admin's credentials, the session
// cookie and the keys' IDs by name.
func rhSeedAdmin(t *testing.T, stateDir string, keyNames ...string) (user, pw string, session *http.Cookie, keyIDs map[string]string) {
	t.Helper()
	keyIDs = map[string]string{}
	rhServe(t, func(h http.Handler) {
		raw, err := os.ReadFile(filepath.Join(stateDir, ".bootstrap-token"))
		if err != nil {
			t.Fatalf("no bootstrap token: %v", err)
		}
		rec := rhCallReady(t, h, http.MethodPost, "/api/core/v1/auth/bootstrap", map[string]string{"token": strings.TrimSpace(string(raw))}, nil)
		var res struct {
			GeneratedPassword string `json:"generated_password"`
			User              struct {
				Username string `json:"username"`
			} `json:"user"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &res) != nil {
			t.Fatalf("bootstrap = %d %s", rec.Code, rec.Body.String())
		}
		user, pw = res.User.Username, res.GeneratedPassword
		rec = rhCall(h, http.MethodPost, "/api/core/v1/auth/login", map[string]string{"username": user, "password": pw}, nil)
		if session = rhSessionCookie(rec); session == nil {
			t.Fatalf("sign-in = %d %s", rec.Code, rec.Body.String())
		}
		for _, name := range keyNames {
			rec := rhCall(h, http.MethodPost, "/api/core/v1/me/api-keys", map[string]any{"name": name, "scopes": []string{"core:self"}}, session)
			var kc struct {
				APIKey struct {
					ID string `json:"id"`
				} `json:"api_key"`
			}
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &kc) != nil {
				t.Fatalf("create key %s = %d %s", name, rec.Code, rec.Body.String())
			}
			keyIDs[name] = kc.APIKey.ID
		}
	})
	return user, pw, session, keyIDs
}

// rhLegacyArchive is HEAD's own archive of the closed store at dbPath, the format
// this build's operators have (core's backup routes are not mounted).
func rhLegacyArchive(t *testing.T, dbPath string) string {
	t.Helper()
	info, err := legacybackup.CreateBackup(dbPath, "pebble", legacybackup.BackupConfig{BackupDir: t.TempDir(), MaxBackups: 1})
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	return info.Path
}

// rhArchiveCell is cells (i) and (i-b): an archive restored offline onto a
// flipped store, then the identity boot. The spec for what that boot owes: the
// store reads as replaced, the boot journals exactly one external restore line
// and runs the restore hooks once (every session gone, every key held for
// confirmation, the journal's revocations re-applied, the audit log records the
// run), and a second plain boot classifies the store as the same one and runs
// nothing. revokeAfterArchive says whether the Batwing key is revoked (journaled)
// after the archive was taken (true) or before it (false: the archive is the
// store as the last journaled event left it).
func rhArchiveCell(t *testing.T, revokeAfterArchive bool) {
	stateDir, dbPath := isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	user, pw, session, keyIDs := rhSeedAdmin(t, stateDir, "batmobile", "batwing")
	revoke := func() {
		rhServe(t, func(h http.Handler) {
			if rec := rhCallReady(t, h, http.MethodDelete, "/api/core/v1/api-keys/"+keyIDs["batwing"], nil, session); rec.Code != http.StatusNoContent {
				t.Fatalf("revoke = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
	var archive string
	if revokeAfterArchive {
		archive = rhLegacyArchive(t, dbPath)
		revoke()
	} else {
		revoke()
		archive = rhLegacyArchive(t, dbPath)
	}
	out, err := rhOfflineRun(t, dbPath, "storage", "restore-offline", "--archive", archive, "--accept-loss")
	if err != nil {
		t.Fatalf("restore-offline = %v\n%s", err, out)
	}

	first := rhObserveBoot(t, stateDir, dbPath, user, pw, session)
	// The class is context, not the contract: hooks are driven by the owed
	// restore, and the fix may report this boot as replaced (journal evidence)
	// or restore_boot (the restore journal's own record). What must hold is the
	// behaviour below. "relocated" (no evidence of a restore at all) is what
	// main does today, and it is wrong.
	if first.class != "replaced" && first.class != "restore_boot" {
		t.Errorf("first boot class = %q (%s), want replaced or restore_boot", first.class, first.why)
	}
	if len(first.restoreLines) != 1 {
		t.Errorf("want exactly one restore line, got %v", first.restoreLines)
	}
	if first.hookRuns != 1 {
		t.Errorf("the restore hooks ran %d times, want once", first.hookRuns)
	}
	if first.login != http.StatusOK {
		t.Errorf("the admin cannot sign in after the restore: %d", first.login)
	}
	if first.oldSession != http.StatusUnauthorized {
		t.Errorf("the session from before the restore answers %d, want 401 (sessions deleted)", first.oldSession)
	}
	if first.keys["batmobile"] != "needs_confirmation" {
		t.Errorf("batmobile key is %q, want needs_confirmation", first.keys["batmobile"])
	}
	if first.keys["batwing"] != "revoked" {
		t.Errorf("batwing key is %q, want revoked (the journal's revocation re-applied)", first.keys["batwing"])
	}
	if first.audit["core.restore.revoke"] != 1 || first.audit["core.restore.apply"] != 1 {
		t.Errorf("audit records of the run = %v, want one core.restore.revoke and one core.restore.apply", first.audit)
	}

	second := rhObserveBoot(t, stateDir, dbPath, user, pw, nil)
	// Context for the no-hooks check below: a plain boot after the hooks ran
	// sees its own store.
	if second.class != "same" {
		t.Errorf("second boot class = %q (%s), want same", second.class, second.why)
	}
	if second.hookRuns != 0 {
		t.Errorf("a plain second boot ran the restore hooks %d times", second.hookRuns)
	}
	if len(second.restoreLines) != len(first.restoreLines) || len(second.journal) != len(first.journal) {
		t.Errorf("the second boot changed the journal: %v -> %v", first.journal, second.journal)
	}
	if second.audit["core.restore.revoke"] != first.audit["core.restore.revoke"] || second.audit["core.restore.apply"] != first.audit["core.restore.apply"] {
		t.Errorf("the second boot changed the restore audit records: %v -> %v", first.audit, second.audit)
	}
	if second.keys["batmobile"] != first.keys["batmobile"] || second.keys["batwing"] != first.keys["batwing"] {
		t.Errorf("the keys changed on the second boot: %v -> %v", first.keys, second.keys)
	}
}

// TestRestoreOffline_ArchiveTakenAfterTheLastJournaledEvent_NextBootRunsTheHooksOnce
// (deploy gate cell i): nothing is journaled after the archive, so the restored
// store is, journal-wise, the one that was running. The restore must still be
// recognised as a restore.
func TestRestoreOffline_ArchiveTakenAfterTheLastJournaledEvent_NextBootRunsTheHooksOnce(t *testing.T) {
	rhArchiveCell(t, false)
}

// TestRestoreOffline_ArchiveWithJournalActivityAfterIt_NextBootRunsTheHooksOnce
// (cell i, variant): a revocation is journaled after the archive was taken, so
// the restored store is older than the journal and reads as replaced.
func TestRestoreOffline_ArchiveWithJournalActivityAfterIt_NextBootRunsTheHooksOnce(t *testing.T) {
	rhArchiveCell(t, true)
}

// TestRestoreOffline_PreFloorArchive_RefusedByTheUpgradeFloor: an archive a
// pre-flip build took holds a store below books' R3 upgrade floor (the R2
// cutover has not run on it), so restoring it with this build is refused at
// the source store's verify open, naming the release to install first, and
// the live store is left as it was: every key unchanged, and the next boot
// serves it with no restore hook run. (The flip-boot restore cells this
// replaces, checkpoint ii/ii' and the pre-flip cell iii, restored a store the
// floor now refuses at boot.)
func TestRestoreOffline_PreFloorArchive_RefusedByTheUpgradeFloor(t *testing.T) {
	stateDir, dbPath := isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	user, pw, session, _ := rhSeedAdmin(t, stateDir, "batmobile")

	pre := filepath.Join(t.TempDir(), "books.pebble")
	s, err := database.OpenStandalone(pre, database.StandaloneOptions{})
	if err != nil {
		t.Fatalf("open the pre-flip store: %v", err)
	}
	algo, hash, err := rhHashHeadPassword()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("bruce.wayne", "bruce.wayne@wayne-enterprises.example.test", algo, hash, []string{"admin"}, "active"); err != nil {
		t.Fatalf("seed the HEAD account: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	belowFloor(t, pre)
	archive := rhLegacyArchive(t, pre)

	before := rawKeys(t, dbPath)
	out, err := rhOfflineRun(t, dbPath, "storage", "restore-offline", "--archive", archive, "--accept-loss")
	if err == nil || !strings.Contains(err.Error(), "below its upgrade floor") || !strings.Contains(err.Error(), "install v0.233.0 first") {
		t.Fatalf("restore-offline of a pre-floor archive = %v, want the upgrade floor refusal naming v0.233.0\n%s", err, out)
	}
	if after := rawKeys(t, dbPath); !maps.EqualFunc(before, after, bytes.Equal) {
		t.Errorf("the refused restore changed the live store: added %v", newKeys(before, after))
	}

	obs := rhObserveBoot(t, stateDir, dbPath, user, pw, session)
	if obs.login != http.StatusOK || obs.oldSession != http.StatusOK {
		t.Errorf("the live store does not serve as before the refused restore: sign-in %d, session %d", obs.login, obs.oldSession)
	}
	if obs.hookRuns != 0 || len(obs.restoreLines) != 0 || len(obs.audit) != 0 {
		t.Errorf("a refused restore ran hooks: runs %d, restore lines %v, audit %v", obs.hookRuns, obs.restoreLines, obs.audit)
	}
	if obs.keys["batmobile"] != "active" {
		t.Errorf("key batmobile is %q, want active", obs.keys["batmobile"])
	}
}

// TestRestoreOffline_JournalWithoutHooksOwed_NextBootRunsNoHooks (cell iii, on a
// flipped store since the R3 floor): an offline restore journal in the shape a
// pre-flip build wrote has no hooks_owed field on its applied_offline record.
// A boot must read the absent field as "no hooks owed", whatever a later build
// calls it.
func TestRestoreOffline_JournalWithoutHooksOwed_NextBootRunsNoHooks(t *testing.T) {
	stateDir, dbPath := isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	user, pw, _, _ := rhSeedAdmin(t, stateDir)
	archive := rhLegacyArchive(t, dbPath)
	out, err := rhOfflineRun(t, dbPath, "storage", "restore-offline", "--archive", archive, "--accept-loss")
	if err != nil {
		t.Fatalf("restore-offline = %v\n%s", err, out)
	}
	rhPinPreFlipRestoreJournal(t, stateDir)
	obs := rhObserveBoot(t, stateDir, dbPath, user, pw, nil)
	if obs.hookRuns != 0 || len(obs.restoreLines) != 0 || len(obs.audit) != 0 {
		t.Errorf("a journal without hooks_owed ran hooks: runs %d, restore lines %v, audit %v", obs.hookRuns, obs.restoreLines, obs.audit)
	}
	if obs.login != http.StatusOK {
		t.Errorf("sign-in %d after the restore", obs.login)
	}
}

// rhHeadPassword is the password of the HEAD account a pre-flip store holds.
const rhHeadPassword = "correct-horse-battery-staple-gotham"

func rhHashHeadPassword() (algo, hash string, err error) {
	return password.New(password.Options{}).Hash(rhHeadPassword)
}

// rhPreFlipRestoreSteps are the steps a pre-flip build's offline restore journals,
// in order, as this build's `storage restore-offline --archive` wrote them on a
// HEAD store before any identity boot: the staged record carries note "archive",
// and the closing applied_offline record carries no hooks_owed key (and no other
// key beyond at, step and actor).
var rhPreFlipRestoreSteps = []string{"staged", "rechecked", "previous_moved", "staged_moved", "sidecars", "swapped", "applied_offline"}

// rhPinPreFlipRestoreJournal replaces the journal the restore-offline just wrote
// with the pre-flip shape byte for byte: the same seven records, each exactly
// {"at","step","actor"} ("staged" also "note":"archive"), with no field a later
// build adds to the applied_offline record. A fix that records whether a
// revocation journal existed at apply time must read an absent field as "no
// hooks owed", and this cell is what holds it to that whatever the field is
// called. Before replacing it, it asserts the journal the command wrote has the
// same steps (so the pin is the shape this build writes, not an invention).
func rhPinPreFlipRestoreJournal(t *testing.T, stateDir string) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(stateDir, "restore", "*", "journal.json"))
	if len(matches) != 1 {
		t.Fatalf("want exactly one restore journal after the offline restore, found %v", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec struct {
			Step string `json:"step"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			t.Fatalf("undecodable journal line %q", line)
		}
		steps = append(steps, rec.Step)
	}
	if strings.Join(steps, ",") != strings.Join(rhPreFlipRestoreSteps, ",") {
		t.Fatalf("the offline restore journalled steps %v, want %v", steps, rhPreFlipRestoreSteps)
	}
	var b strings.Builder
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for i, step := range rhPreFlipRestoreSteps {
		rec := map[string]string{"at": at.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano), "step": step, "actor": "core/kernel"}
		if step == "staged" {
			rec["note"] = "archive"
		}
		line, _ := json.Marshal(rec)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(matches[0], []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// rhPreFlipRewriteSteps are the steps of the M8 store-rewrite journal a boot
// writes while it flips a HEAD store (restorejournal.KindRewrite): the first is
// "staged" with note "rewrite", step_id, attempt and db_path, the rest carry only
// at, step and actor, and the last is "applied". It has no marker_written, no
// applied_offline and no hooks_owed. F3-07 found exactly this as the only
// restore directory on the prod copy.
var rhPreFlipRewriteSteps = []string{"staged", "previous_moved", "staged_moved", "sidecars", "swapped", "opened", "applied"}

// TestRestoreOffline_AppliedRewriteJournalOfTheFlip_NextBootRunsNoHooks (deploy
// gate cell iii'): a flipped store with a signed-in session and two API keys,
// whose restore directory holds the M8 kind-rewrite journal in the shape above,
// ending in "applied" with nothing owed. The identity boot must not read that as
// a restore: no restore line, no hook run, no core.restore audit record, the
// session still answers and the keys are still active. It pins that "the journal
// ends in applied" is not enough to owe hooks (cell i ends in applied_offline and
// does owe them, for the restore's kind), and that "a revocation journal exists"
// is not enough either (it exists here).
func TestRestoreOffline_AppliedRewriteJournalOfTheFlip_NextBootRunsNoHooks(t *testing.T) {
	stateDir, dbPath := isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	user, pw, session, _ := rhSeedAdmin(t, stateDir, "batmobile", "batwing")
	dir := filepath.Join(stateDir, "restore", "rewrite-20261101T120000.000000000Z")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var b strings.Builder
	for i, step := range rhPreFlipRewriteSteps {
		rec := map[string]string{"at": at.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano), "step": step, "actor": "core/kernel"}
		if step == "staged" {
			rec["note"] = "rewrite"
			rec["step_id"] = "books.rewrite"
			rec["attempt"] = "20261101T115958Z-0a1b2c3d"
			rec["db_path"] = dbPath
		}
		line, _ := json.Marshal(rec)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "journal.json"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	obs := rhObserveBoot(t, stateDir, dbPath, user, pw, session)
	if obs.hookRuns != 0 || len(obs.restoreLines) != 0 || len(obs.audit) != 0 {
		t.Errorf("an applied rewrite journal ran hooks: runs %d, restore lines %v, audit %v", obs.hookRuns, obs.restoreLines, obs.audit)
	}
	// Context for the no-hooks check above: an applied rewrite journal is not
	// evidence of a restore.
	if obs.class == "replaced" || obs.class == "restore_boot" {
		t.Errorf("the store read as %s (%s)", obs.class, obs.why)
	}
	if obs.oldSession != http.StatusOK {
		t.Errorf("the session from before the boot answers %d, want 200 (sessions untouched)", obs.oldSession)
	}
	for _, k := range []string{"batmobile", "batwing"} {
		if obs.keys[k] != "active" {
			t.Errorf("key %s is %q, want active (keys untouched)", k, obs.keys[k])
		}
	}
}
