// file: cmd/offline_identity_flipped_test.go
// guid: 4b7e1c93-5a0d-4f2e-9c86-d3a1f5e07b28

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/mediacore/storage"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/auth/password"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/httpapi"
)

// The offline commands on a store under core identity (F4-08: every identity
// command refused with "this app has not declared the identity boot" after the
// flip, because books.OfflineOptions did not declare it). Both tests run
// through the real cobra wrapper (addOfflineCommands) with books' real offline
// options, on a store the real serve boot flipped.

// undeclared reports whether err is an app refusing a command because it did
// not declare a capability the command needs: core's kernel.ErrIdentityNotDeclared
// (matched by its text, since cmd does not import kernel) or any refusal worded
// the same way. TestOfflineRefusalMatcher_RecognisesTheKernelsSentence proves the
// matcher against the real refusal.
func undeclared(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "has not declared") || strings.Contains(msg, "did not declare")
}

// offlineRun runs one offline command through rootCmd the way an operator's
// command line does: the command's own arguments, then the root's --config and
// --db after them.
func offlineRun(t *testing.T, dbPath string, args ...string) (string, error) {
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
// store (secrets rotate-derive, storage reset) never changes another's.
//
// The copy keeps every directory's and file's mode (copyTreeKeepingModes): the
// state directory the boot made is 0700, and the swap lock refuses one that
// group or others can write. os.CopyFS alone creates directories 0777 before
// umask, so under a umask of 0002 (GitHub's runners) the clone was 0775 and
// every offline command refused it, while under 0022 the same test passed.
func cloneFlippedStore(t *testing.T, stateDir, dbPath string) (newState, newDB string) {
	t.Helper()
	root := t.TempDir()
	newState, newDB = filepath.Join(root, "state"), filepath.Join(root, "db", "books.pebble")
	if _, err := os.Stat(stateDir); os.IsNotExist(err) {
		// A store no boot has touched has no state directory yet.
		if err := os.MkdirAll(newState, 0o700); err != nil {
			t.Fatal(err)
		}
	} else if err := copyTreeKeepingModes(newState, stateDir); err != nil {
		t.Fatalf("copy the state directory: %v", err)
	}
	if err := copyTreeKeepingModes(filepath.Dir(newDB), filepath.Dir(dbPath)); err != nil {
		t.Fatalf("copy the store: %v", err)
	}
	t.Setenv(config.SecureStateDirEnv, newState)
	config.ResetStateDirForTest()
	t.Cleanup(config.ResetStateDirForTest)
	t.Setenv("ABO_CORE_STORAGE_PATH", newDB)
	config.SetForTest(func(c *config.Config) { c.DatabaseType, c.DatabasePath = "pebble", newDB })
	return newState, newDB
}

// copyTreeKeepingModes copies the tree at src to dst (which must not exist) and
// then gives every copied directory and file the permission bits its source
// has. os.CopyFS's modes depend on the process umask (directories 0777, files
// 0666 plus execute, both before umask), so a clone made with it is not the
// tree the boot made, and a mode check on the clone tests the umask instead.
func copyTreeKeepingModes(dst, src string) error {
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		return os.Chmod(filepath.Join(dst, rel), info.Mode().Perm())
	})
}

// offlineCommandArgs is the minimum arguments that get each core offline
// command past its argument parsing, so it reaches its capability check and its
// store open. A command MUST have a row: a new command in app.OfflineCommands
// fails TestEveryOfflineCommandRunsOnAFlippedStore until it gets one, because an
// empty argument list would stop at "username is required" and prove nothing.
// {dir} is a scratch directory. Each command runs on its own copy of the store
// (cloneFlippedStore), so the ones that mutate it are harmless here.
var offlineCommandArgs = map[string][]string{
	"storage prune-checkpoints": nil,
	"storage restore-offline":   {"--checkpoint", "20260101T000000Z-batcave"},
	// A wrong confirmation: the reset is refused, not staged.
	"storage reset":             {"--confirm", "not-RESET"},
	"secrets export-keyring":    {"--out", "{dir}/keyring.json"},
	"secrets rotate-derive":     nil,
	"secrets set-install-id":    {"--install-id", "install-arkham-asylum"},
	"config check":              nil,
	"storage migrate":           {"--dry-run"},
	"storage quarantine list":   nil,
	"storage quarantine export": {"--out", "{dir}/quarantine.json"},
	"storage quarantine purge":  {"--step", "no-such-step", "--confirm"},
	"storage cutover-blockers":  {"list"},
	// No arguments: the command refuses for the missing --version before it
	// reaches the network, and it opens no store.
	"updater fetch-release": nil,
	"users reset-password":  {"tim.drake"},
	"storage journal-queue": {"list"},
}

// flippedStore is a store the real serve boot flipped (core identity, the
// level step and the cutover's data steps run), closed, with the process
// pointed at it.
func flippedStore(t *testing.T) (stateDir, dbPath string) {
	t.Helper()
	stateDir, dbPath = isolateCLIStore(t)
	restoreRootFlags(t)
	seedStarted(t, dbPath)
	return stateDir, dbPath
}

// runEveryOfflineCommand runs each command of app.OfflineCommands, enumerated
// from it, through the real cobra wrapper on its own copy of the store at
// (stateDir, dbPath), and returns each command's output and error by name. A
// command that is refused for a capability the app did not declare fails the
// test.
func runEveryOfflineCommand(t *testing.T, stateDir, dbPath string, tolerateUndeclared bool) map[string]offlineResult {
	t.Helper()
	cmds := app.OfflineCommands(app.Options{AppID: books.AppID}, books.Module())
	if len(cmds) == 0 {
		t.Fatal("app.OfflineCommands lists nothing")
	}
	results := map[string]offlineResult{}
	for _, c := range cmds {
		t.Run(c.Name, func(t *testing.T) {
			args, ok := offlineCommandArgs[c.Name]
			if !ok {
				t.Fatalf("%q is a core offline command with no row in offlineCommandArgs: add the arguments that reach its capability check", c.Name)
			}
			_, db := cloneFlippedStore(t, stateDir, dbPath)
			scratch := t.TempDir()
			full := strings.Fields(c.Name)
			for _, a := range args {
				full = append(full, strings.ReplaceAll(a, "{dir}", scratch))
			}
			out, err := offlineRun(t, db, full...)
			t.Logf("%s -> err=%v", strings.Join(full, " "), err)
			results[c.Name] = offlineResult{out: out, err: err}
			if undeclared(err) && !tolerateUndeclared {
				t.Fatalf("%s refused because the app did not declare a capability: %v\n%s", c.Name, err, out)
			}
		})
	}
	for name := range offlineCommandArgs {
		found := false
		for _, c := range cmds {
			found = found || c.Name == name
		}
		if !found {
			t.Errorf("offlineCommandArgs has a row for %q, which app.OfflineCommands no longer lists", name)
		}
	}
	return results
}

// offlineResult is one command's output and error.
type offlineResult struct {
	out string
	err error
}

// TestEveryOfflineCommandRunsOnAFlippedStore: every core offline command, run
// through the real cobra wrapper with books' real offline options on a flipped
// store, is never refused for a capability the app did not declare.
//
// Scope, stated plainly: eleven of the fifteen commands reach the store open (or
// the identity check before it) with the arguments in offlineCommandArgs. Four do
// not: `storage restore-offline --checkpoint` stops at "no pointer beside the
// store" (this store has no checkpoint; restore-offline of an archive on a
// flipped store is TestRestoreOffline_OnAFlippedStoreOpensTheLiveStoreAndKeepsItsInstallID),
// `storage reset --confirm not-RESET`
// stops at the confirmation, `updater fetch-release` at "--version is required",
// and `config check` runs on its own config options and opens no store. For those
// four the test proves only that nothing refuses at parse time on the declaration;
// it is not evidence about their store open. Whatever
// else a command answers (a missing account, a refused confirmation) is its own
// business; the refusal this test names is the one that stranded the operator's
// way back in. The two identity commands also reach the kernel (the positive
// control: a test that passes because every command stops at argument parsing
// proves nothing).
func TestEveryOfflineCommandRunsOnAFlippedStore(t *testing.T) {
	stateDir, dbPath := flippedStore(t)
	res := runEveryOfflineCommand(t, stateDir, dbPath, false)
	if r := res["users reset-password"]; r.err == nil || !strings.Contains(r.err.Error(), `no user named "tim.drake"`) {
		t.Errorf("users reset-password did not reach the kernel's account lookup: %v\n%s", r.err, r.out)
	}
	if r := res["storage journal-queue"]; r.err != nil {
		t.Errorf("storage journal-queue list = %v\n%s", r.err, r.out)
	}
}

// TestOfflineRefusalMatcher_RecognisesTheKernelsSentence: the matcher above
// catches the real refusal, not a sentence it guessed. The store is the same
// flipped one, and the options are books' with the declaration taken off.
func TestOfflineRefusalMatcher_RecognisesTheKernelsSentence(t *testing.T) {
	stateDir, dbPath := flippedStore(t)
	_, db := cloneFlippedStore(t, stateDir, dbPath)
	orig := offlineOptions
	t.Cleanup(func() { offlineOptions = orig })
	offlineOptions = func(readOnly bool) (app.Options, error) {
		o, err := orig(readOnly)
		o.IdentityBoot = false
		return o, err
	}
	for _, args := range [][]string{{"users", "reset-password", "tim.drake"}, {"storage", "journal-queue", "list"}} {
		out, err := offlineRun(t, db, args...)
		if !undeclared(err) {
			t.Errorf("%v without the declaration = %v (%s), want the not-declared refusal", args, err, out)
		}
	}
}

// ---------------------------------------------------------------- the reset cell

// serveFlipped boots the real serve composition over dbPath (books.Options,
// app.New, Attach, Run on a loopback port), runs fn against its root handler,
// then stops it the way serve does so the same store can be opened offline and
// booted again.
func serveFlipped(t *testing.T, fn func(h http.Handler)) {
	t.Helper()
	serveFlippedLogged(t, io.Discard, fn)
}

// serveFlippedLogged is serveFlipped with the app's log written to logOut, so a
// cell can read what the boot said (the classifier's verdict, the hooks' line).
func serveFlippedLogged(t *testing.T, logOut io.Writer, fn func(h http.Handler)) {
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
func call(h http.Handler, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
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

// callReady is call, repeated while the app answers 425 (it reports ready after
// Run has opened its listener).
func callReady(t *testing.T, h http.Handler, method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		rec := call(h, method, path, body, cookie)
		if rec.Code != http.StatusTooEarly || time.Now().After(deadline) {
			return rec
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sessionCookie is the session cookie a sign-in set.
func sessionCookie(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if strings.HasSuffix(c.Name, "session_id") {
			return c
		}
	}
	return nil
}

// journalKinds counts the lines of each kind in the revocation journal files
// under roots. The lines are read without their MACs: cmd has no keyring, so
// this counts what the command wrote and does not check that the chain verifies.
// That is proven where the keyring is available: core/kernel/offline_users_test.go
// (journalLines) reads the journal back with the keyring and fails on a broken
// chain, which covers the reset's two lines. The second boot's sign-in proves
// nothing about the chain: a boot on a broken chain stays open with coverage
// closed and reports revocation_journal_broken (core/backup/journal/file.go).
func journalKinds(t *testing.T, roots ...string) map[string]int {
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
	kinds := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var l struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Kind != "" {
			kinds[l.Kind]++
		}
	}
	return kinds
}

// TestResetPassword_OnAFlippedStoreSignsInJournalsAndAudits: the operator's way
// back in (05-authn 4.14). A real serve boot flips a fresh store and mints the
// bootstrap admin; the service stops; `users reset-password` runs through the
// cobra wrapper with books' real offline options; a second serve boot then
// signs the admin in with the printed password (and refuses the old one), the
// revocation journal holds the reset's two lines, and the audit log holds the
// offline record.
func TestResetPassword_OnAFlippedStoreSignsInJournalsAndAudits(t *testing.T) {
	stateDir, dbPath := isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}

	var user, userID, oldPassword string
	serveFlipped(t, func(h http.Handler) {
		raw, err := os.ReadFile(filepath.Join(stateDir, ".bootstrap-token"))
		if err != nil {
			t.Fatalf("the boot wrote no bootstrap token: %v", err)
		}
		rec := callReady(t, h, http.MethodPost, "/api/core/v1/auth/bootstrap", map[string]string{"token": strings.TrimSpace(string(raw))}, nil)
		var res struct {
			GeneratedPassword string `json:"generated_password"`
			User              struct {
				ID       string `json:"id"`
				Username string `json:"username"`
			} `json:"user"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.GeneratedPassword == "" {
			t.Fatalf("bootstrap = %d %s", rec.Code, rec.Body.String())
		}
		user, userID, oldPassword = res.User.Username, res.User.ID, res.GeneratedPassword
		if rec := call(h, http.MethodPost, "/api/core/v1/auth/login", map[string]string{"username": user, "password": oldPassword}, nil); rec.Code != http.StatusOK {
			t.Fatalf("the bootstrap admin cannot sign in before the reset: %d %s", rec.Code, rec.Body.String())
		}
	})

	before := journalKinds(t, stateDir, filepath.Dir(dbPath))
	out, err := offlineRun(t, dbPath, "users", "reset-password", user)
	if err != nil {
		t.Fatalf("users reset-password = %v\n%s", err, out)
	}
	if strings.Contains(out, "WARNING") {
		t.Fatalf("the reset reports a problem:\n%s", out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	newPassword := lines[len(lines)-1]
	if newPassword == "" || newPassword == oldPassword || !strings.Contains(out, "New password") {
		t.Fatalf("the command's last line is not a new password:\n%s", out)
	}

	after := journalKinds(t, stateDir, filepath.Dir(dbPath))
	for _, k := range []string{"password.changed", "credential_epoch.bumped"} {
		if after[k] != before[k]+1 {
			t.Errorf("revocation journal %q lines %d -> %d, want +1 (before %v, after %v)", k, before[k], after[k], before, after)
		}
	}

	serveFlipped(t, func(h http.Handler) {
		rec := callReady(t, h, http.MethodPost, "/api/core/v1/auth/login", map[string]string{"username": user, "password": newPassword}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("the new password does not sign in: %d %s", rec.Code, rec.Body.String())
		}
		cookie := sessionCookie(rec)
		if cookie == nil {
			t.Fatal("the sign-in set no session cookie")
		}
		if rec := call(h, http.MethodPost, "/api/core/v1/auth/login", map[string]string{"username": user, "password": oldPassword}, nil); rec.Code == http.StatusOK {
			t.Errorf("the old password still signs in: %s", rec.Body.String())
		}
		rec = call(h, http.MethodGet, "/api/core/v1/audit?action=core.user.reset_password", nil, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("audit query = %d %s", rec.Code, rec.Body.String())
		}
		var page struct {
			Items []struct {
				Action  string `json:"action"`
				Outcome string `json:"outcome"`
				Actor   struct {
					Method string `json:"method"`
				} `json:"actor"`
				Target struct {
					ID string `json:"id"`
				} `json:"target"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("audit page: %v: %s", err, rec.Body.String())
		}
		found := 0
		for _, it := range page.Items {
			if it.Actor.Method == "offline" && it.Outcome == "success" && it.Target.ID == userID {
				found++
			}
		}
		if found != 1 {
			t.Errorf("want exactly 1 offline success record of the reset in the audit log, found %d in %s", found, rec.Body.String())
		}
	})
}

// ---------------------------------------------------------------- a store before the flip

// preFlipStore is a store HEAD wrote and the flip has not run on: a standalone
// open (no serve boot, so no level step and no cutover data step has run) holding
// one HEAD account, which M3 would import. Its state directory exists and
// holds the swap lock, as the release that served it before the flip leaves
// it (servedStateDir): a read-only command refuses a missing state directory.
func preFlipStore(t *testing.T) (stateDir, dbPath string) {
	t.Helper()
	stateDir, dbPath = isolateCLIStore(t)
	restoreRootFlags(t)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := database.OpenStandalone(dbPath, database.StandaloneOptions{})
	if err != nil {
		t.Fatalf("open the HEAD store: %v", err)
	}
	algo, hash, err := password.New(password.Options{}).Hash("correct-horse-battery-staple-gotham")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("bruce.wayne", "bruce.wayne@wayne-enterprises.example.test", algo, hash, []string{"admin"}, "active"); err != nil {
		t.Fatalf("seed the HEAD account: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	belowFloor(t, dbPath)
	servedStateDir(t, stateDir)
	return stateDir, dbPath
}

// belowFloor turns the closed store at dbPath, which a standalone open
// installed, into one below books' upgrade floor: the done records of the R2
// cutover steps deleted, as on a store the release before the flip served.
// A standalone open's fresh install records them done (books' spec declares
// the floor), so a store HEAD wrote has to be made this way now.
func belowFloor(t *testing.T, dbPath string) {
	t.Helper()
	db, err := pebble.Open(dbPath, &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range flipshape.CutoverStepIDs {
		if err := db.Delete(append([]byte("c/storage/"), storage.DataMigrationKey(id)...), pebble.Sync); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// withoutDeclaration makes offlineOptions what books.OfflineOptions was before
// the declaration moved into it: no IdentityBoot and no identity pins.
func withoutDeclaration(t *testing.T) {
	t.Helper()
	orig := offlineOptions
	t.Cleanup(func() { offlineOptions = orig })
	offlineOptions = func(readOnly bool) (app.Options, error) {
		o, err := orig(readOnly)
		o.IdentityBoot = false
		flags := make(map[coreconfig.Path]string, len(o.ConfigFlags))
		for k, v := range o.ConfigFlags {
			flags[k] = v
		}
		delete(flags, "core.auth.session.cookie_name")
		o.ConfigFlags = flags
		return o, err
	}
}

// TestEveryOfflineCommandOnAPreFlipStore: declaring the identity boot offline
// changes nothing for a store the flip has not run on. Every command is run
// through the wrapper on a pre-flip store with books' real offline options and
// with the options as they were before the declaration; the thirteen commands
// that do not read the declaration answer the same (same error, same output,
// the plan a `storage migrate --dry-run` prints included), and the two that do
// are refused for the store's state, not for an undeclared capability.
func TestEveryOfflineCommandOnAPreFlipStore(t *testing.T) {
	stateDir, dbPath := preFlipStore(t)
	var declared, old map[string]offlineResult
	t.Run("declared", func(t *testing.T) { declared = runEveryOfflineCommand(t, stateDir, dbPath, false) })
	t.Run("before the declaration", func(t *testing.T) {
		withoutDeclaration(t)
		old = runEveryOfflineCommand(t, stateDir, dbPath, true)
	})
	norm := func(s string) string {
		// Each command ran on its own copy: the temporary directories differ.
		for _, d := range []string{stateDir, filepath.Dir(dbPath)} {
			s = strings.ReplaceAll(s, d, "<dir>")
		}
		s = tookRE.ReplaceAllString(s, "took=<t>")
		return tmpPathRE.ReplaceAllString(s, "<tmp>")
	}
	for name, d := range declared {
		o := old[name]
		de, oe := "", ""
		if d.err != nil {
			de = norm(d.err.Error())
		}
		if o.err != nil {
			oe = norm(o.err.Error())
		}
		if name == "users reset-password" || name == "storage journal-queue" {
			if undeclared(d.err) || !undeclared(o.err) {
				t.Errorf("%s on a pre-flip store: declared err %q, before %q; want the state refusal now and the undeclared one before", name, de, oe)
			}
			continue
		}
		if de != oe || norm(d.out) != norm(o.out) {
			t.Errorf("%s answers differently on a pre-flip store once the identity boot is declared:\ndeclared err %q out %q\nbefore   err %q out %q", name, de, norm(d.out), oe, norm(o.out))
		}
	}
}

// tookRE matches the wall-clock durations a dry run prints ("took=36ms",
// "took 1.212s;"), which differ between two runs of the same plan.
var tookRE = regexp.MustCompile(`took[= ][0-9.]+(?:ms|s|m[0-9.]*s?)`)

var tmpPathRE = regexp.MustCompile(`/[^\s"']*/TestEveryOfflineCommandOnAPreFlipStore[^\s"']*?/\d+`)

// ---------------------------------------------------------------- restore-offline

// legacyArchive is an archive in HEAD's format (the format `storage
// restore-offline --archive` takes, legacybackup) of a store of its own that a
// serve boot started: a post-floor store. An archive of a pre-flip store is
// below the R3 upgrade floor and its restore is refused
// (TestRestoreOffline_PreFloorArchive_RefusedByTheUpgradeFloor).
func legacyArchive(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "books.pebble")
	// seedStarted points the process at the store it seeds; point it back.
	live, hadLive := os.LookupEnv("ABO_CORE_STORAGE_PATH")
	seedStarted(t, src)
	if hadLive {
		t.Setenv("ABO_CORE_STORAGE_PATH", live)
	} else if err := os.Unsetenv("ABO_CORE_STORAGE_PATH"); err != nil {
		t.Fatal(err)
	}
	info, err := legacybackup.CreateBackup(src, "pebble", legacybackup.BackupConfig{BackupDir: t.TempDir(), MaxBackups: 1})
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	return info.Path
}

// restoreEvidence is what one restore-offline run on a flipped store left.
type restoreEvidence struct {
	live    string   // the live store's install ID
	err     error    // the command's error
	warned  bool     // the live store did not open read-only (kernel's WARN)
	inRun   []string // files under <state>/restore/ that name the live ID
	state   string   // the clone's state directory the restore ran in
	db      string   // the clone's store path the restore ran on
	allLogs string
}

// restoreOfflineOnFlipped runs `storage restore-offline --archive ... --accept-loss`
// through the wrapper on a clone of the flipped store and reports whether the
// kernel opened the live store to learn its install ID and whether the restore's
// own record carries that ID. restore-offline needs no identity capability, but
// its opens take the kernel's owner list, which holds the identity owners when
// the app declares the identity boot (storageOwners): restoreInPlace opens the
// live store read-only for the ID, and a failed open there is only a warning
// (core/kernel/restore.go:265).
func restoreOfflineOnFlipped(t *testing.T, stateDir, dbPath string) restoreEvidence {
	t.Helper()
	archive := legacyArchive(t)
	// The live install ID: set-install-id refuses a value that is not the live
	// store's marker and names the marker it found.
	_, db := cloneFlippedStore(t, stateDir, dbPath)
	out, err := offlineRun(t, db, "secrets", "set-install-id", "--install-id", "install-arkham-asylum")
	m := installIDRE.FindStringSubmatch(fmt.Sprint(err) + out)
	if m == nil {
		t.Fatalf("could not read the live install ID from set-install-id: err=%v\n%s", err, out)
	}
	ev := runRestoreOffline(t, stateDir, dbPath, archive)
	ev.live = m[1]
	ev.inRun = filesNaming(ev.state, ev.live)
	t.Logf("restore-offline: live=%s recordNamingIt=%v", ev.live, ev.inRun)
	return ev
}

// runRestoreOffline runs `storage restore-offline --archive <archive> --accept-loss`
// through the wrapper on a clone of (stateDir, dbPath) and returns the command's
// error, everything it logged on every stream, and whether the kernel warned that
// the live store did not open read-only. The positive control fails the test if
// the kernel's own pre-swap warning never reached the capture.
func runRestoreOffline(t *testing.T, stateDir, dbPath, archive string) restoreEvidence {
	t.Helper()
	// books' offline options carry a logger of their own, bound to the stderr
	// handle open at its init, so the process-stream capture below cannot see the
	// kernel's warning; give the options a buffer to write to (the only field
	// this changes) and read the warning from there.
	var logBuf syncBuffer
	orig := offlineOptions
	t.Cleanup(func() { offlineOptions = orig })
	offlineOptions = func(readOnly bool) (app.Options, error) {
		o, err := orig(readOnly)
		o.Logger = slog.New(slog.NewTextHandler(&logBuf, nil))
		return o, err
	}

	var ev restoreEvidence
	state, db := cloneFlippedStore(t, stateDir, dbPath)
	ev.state, ev.db = state, db
	var out, stdout, stderr string
	stdout, stderr = captureProcessOutput(t, func() {
		out, ev.err = offlineRun(t, db, "storage", "restore-offline", "--archive", archive, "--accept-loss")
	})
	ev.allLogs = out + stdout + stderr + logBuf.String()
	// Positive control: the kernel's own warning that precedes the swap is in what
	// was captured, so an absent "does not open read-only" line means the open
	// succeeded and not that the log was never read.
	if !strings.Contains(ev.allLogs, "restoring; every write made since the source was taken is discarded") {
		t.Fatalf("the kernel's log did not reach the capture; nothing below proves anything:\n%s", ev.allLogs)
	}
	ev.warned = strings.Contains(ev.allLogs, "does not open read-only") || strings.Contains(ev.allLogs, "without its install ID")
	t.Logf("restore-offline: err=%v warned=%v\n%s", ev.err, ev.warned, ev.allLogs)
	return ev
}

// filesNaming is every file under <state>/restore/ that contains id, relative to
// state. The offline restore applies the swap before it returns, so the intent is
// no longer pending: its journal under <state>/restore/<id>/ is where what it
// carried is left.
func filesNaming(state, id string) []string {
	var found []string
	_ = filepath.WalkDir(filepath.Join(state, "restore"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if raw, rerr := os.ReadFile(path); rerr == nil && strings.Contains(string(raw), id) {
			rel, _ := filepath.Rel(state, path)
			found = append(found, rel)
		}
		return nil
	})
	return found
}

// TestRestoreOffline_OnAFlippedStoreOpensTheLiveStoreAndKeepsItsInstallID:
// through the wrapper, with books' real options, the live flipped store opens
// (no "does not open read-only" warning on any stream) and the restore's own
// record names the live install ID.
func TestRestoreOffline_OnAFlippedStoreOpensTheLiveStoreAndKeepsItsInstallID(t *testing.T) {
	stateDir, dbPath := flippedStore(t)
	ev := restoreOfflineOnFlipped(t, stateDir, dbPath)
	if ev.err != nil {
		t.Fatalf("restore-offline = %v\n%s", ev.err, ev.allLogs)
	}
	if ev.warned {
		t.Errorf("the live store did not open read-only; the restore went on without its install ID:\n%s", ev.allLogs)
	}
	if len(ev.inRun) == 0 {
		t.Errorf("no file of the restore's own record names the live install ID %s", ev.live)
	}
}

// TestRestoreOffline_DoesNotNeedTheDeclaration: the same run with the options as
// they were before the declaration. restore-offline's read-only open of the live
// flipped store does not depend on the identity owners being declared, so the
// old options open it and keep the install ID too: this command was never
// stranded by the missing declaration, and the fix changes nothing for it. The
// cell pins that finding so a kernel change that makes the open depend on it is
// seen here.
func TestRestoreOffline_DoesNotNeedTheDeclaration(t *testing.T) {
	stateDir, dbPath := flippedStore(t)
	withoutDeclaration(t)
	ev := restoreOfflineOnFlipped(t, stateDir, dbPath)
	if ev.err != nil || ev.warned || len(ev.inRun) == 0 {
		t.Errorf("restore-offline on the old options: err=%v warned=%v record=%v\n%s", ev.err, ev.warned, ev.inRun, ev.allLogs)
	}
}

// installIDRE reads the live marker out of set-install-id's refusal ("... has
// install ID "<id>" (move the set-aside store back first)").
var installIDRE = regexp.MustCompile(`has install ID "([0-9a-f]+)"`)

// syncBuffer is a bytes.Buffer safe for a logger's writes beside a read.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
