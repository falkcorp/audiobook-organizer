// file: internal/books/identity_authoptions_test.go
// guid: 8e3b6d12-4f95-4a70-b1c8-6d2a9f07e534

package books

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/legacybackup"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/storage"
)

// F4-08 B10v: the four values books hands core that make the identity boot admit
// what HEAD admitted. Each is pinned against HEAD's own behaviour (the citations
// are on identityAuthOptions and archivePrefix), and the ones that decide who
// gets in or where a request lands are proved through a real composed boot.
// Every name is Batman's, every address on the documentation range.

// TestIdentityAuthOptions_AreHEADsAndOnlyUnderTheFlip pins the values by their
// literals, so a change fails here and not on an owner's key.
func TestIdentityAuthOptions_AreHEADsAndOnlyUnderTheFlip(t *testing.T) {
	got := identityAuthOptions()
	require.Equal(t, []string{"abk_"}, got.ImportedKeyPrefixes, "HEAD's API key prefix (store.GenerateAPIKeyToken)")
	require.Equal(t, "/api/v1/auth/oauth", got.OIDCCallbackBase, "HEAD's OAuth callback base (wire_auth_routes.go)")
	require.True(t, got.DefaultDisabledAllowRemote, "HEAD only warns for auth off on a remote-reachable listener")
	require.Equal(t, ".bootstrap-token", got.BootstrapTokenFile)
	require.Equal(t, 720*time.Hour, got.InviteSessionTTL, "HEAD's accept-invite session is 30 days (handlers/user.go:380)")

	t.Run("on", func(t *testing.T) {
		_, o, _ := composedOptions(t, false, "", nil, nil)
		require.Equal(t, got, o.Auth)
		require.Equal(t, "audiobooks_pebble_", o.ArchivePrefix)
	})
}

// TestArchivePrefix_IsWhatHEADsWriterNames: HEAD's backup writer names an archive
// audiobooks_<type>_<YYYYMMDD_HHMMSS><ext>, and core's catalogue lists and prunes
// only files that carry Options.ArchivePrefix and whose remainder is a timestamp
// and an archive extension. The archive here is written by HEAD's real writer, so
// the constant is tied to what is on disk in an install's backup directory and
// not to a second copy of the format. Serve and the offline commands name the
// same value. (Core's catalogue is not mounted at boot yet, F8-04, so "listed
// and restorable" is core/backup's own test over this prefix; the boot half is
// the journal's name, TestIdentityBoot_ArchivePrefixNamesTheJournal.)
func TestArchivePrefix_IsWhatHEADsWriterNames(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "books.pebble")
	require.NoError(t, os.MkdirAll(db, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(db, "CURRENT"), []byte("MANIFEST-000001\n"), 0o600))
	info, err := legacybackup.CreateBackup(db, "pebble", legacybackup.BackupConfig{BackupDir: filepath.Join(dir, "backups"), MaxBackups: 5, CompressionLevel: 1})
	require.NoError(t, err)

	rest, ok := strings.CutPrefix(info.Filename, archivePrefix)
	require.Truef(t, ok, "HEAD's writer named %q, which does not start with %q: core would not recognise it", info.Filename, archivePrefix)
	// core/backup's archiveExt, which is unexported.
	require.Regexp(t, regexp.MustCompile(`^\d{8}_\d{6}(\.tar|\.tar\.gz|\.tar\.zst)$`), rest)

	// An offline command resolves its store path before it builds options.
	books := filepath.Join(tempDir(t), "books.pebble")
	withConfig(t, config.Config{DatabaseType: "pebble", DatabasePath: books})
	t.Setenv(storagePathEnv, books)
	opts, err := OfflineOptions(BootInputs{}, false)
	require.NoError(t, err)
	require.Equal(t, archivePrefix, opts.ArchivePrefix, "an offline command would name a different journal than serve")
	_, o, _ := composedOptions(t, false, "", nil, nil)
	require.Equal(t, opts.ArchivePrefix, o.ArchivePrefix)
}

// ---------------------------------------------------------------- a fresh install

// identityFixture is an empty store on disk (a fresh install, which passes books'
// R3 upgrade floor) with the state directory and key that seal it, so a test can
// boot the same store twice. Accounts, roles and keys are created on the running
// app through core's routes (seedIdentity), never written into the store first:
// nothing imports HEAD rows any more.
type identityFixture struct {
	root, stateDir, dbDir, dbPath string
	key                           []byte
	// env is more of the boot's environment (NAME=value), beside what
	// bootIdentityStore always sets.
	env []string
}

func newIdentityFixture(t *testing.T) *identityFixture {
	t.Helper()
	root := tempDir(t)
	fx := &identityFixture{
		root: root, stateDir: filepath.Join(root, "state"), dbDir: filepath.Join(root, "db"),
		key: bytes.Repeat([]byte{7}, 32),
	}
	fx.dbPath = filepath.Join(fx.dbDir, "books.pebble")
	require.NoError(t, os.MkdirAll(fx.stateDir, 0o700))
	require.NoError(t, os.MkdirAll(fx.dbDir, 0o700))
	return fx
}

// bootIdentityStore runs the composition over fx's store with sign-in required
// and the ABS surface on in its token mode (the one a key rides), and waits for
// ready.
func bootIdentityStore(t *testing.T, fx *identityFixture) *runningApp {
	t.Helper()
	// o.Env below is the whole environment core's config reads, so the ABS
	// settings (environment-authoritative, errABSFlagDrift) ride on the fixture.
	env := append([]string{
		"ABO_CORE_HTTP_LISTEN=127.0.0.1:0",
		"ABO_CORE_HTTP_BASIC_GATE_ENABLED=false",
		"ABO_BOOKS_ABS_API_ENABLED=true",
		"ABO_BOOKS_ABS_AUTH_MODES=jwt",
		"ABO_BOOKS_ABS_JWT_SECRET=synthetic-composed-app-secret-0123456789abcdef",
	}, fx.env...)
	r := runComposedIn(t, fx.stateDir, func(c *config.Config) {
		c.DatabasePath = fx.dbPath
		libroot.SetForTest(t, fx.dbDir)
		c.EnableAuth = true
		c.ABSAPIEnabled = true
		c.ABSJWTSecret = "synthetic-composed-app-secret-0123456789abcdef"
		c.ABSAuthModes = "jwt"
	}, nil, func(o *app.Options) {
		o.StorageFS = storage.FS{}
		o.StateDir = fx.stateDir
		o.Env = append([]string{storagePathEnv + "=" + fx.dbPath}, env...)
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(fx.stateDir), fx.key, 0o600))
	}, nil)
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ready, err := shapedReady(r.composed)
		require.NoError(t, err)
		if ready {
			break
		}
		require.True(t, time.Now().Before(deadline), "/health never reported ready")
		time.Sleep(50 * time.Millisecond)
	}
	return r
}

// bootFreshIdentity is bootIdentityStore over a new empty store.
func bootFreshIdentity(t *testing.T) *runningApp {
	t.Helper()
	return bootIdentityStore(t, newIdentityFixture(t))
}

// bootstrapIn redeems the bootstrap token core wrote under stateDir and signs the
// generated administrator in. It returns the administrator's name and session.
func bootstrapIn(t *testing.T, r *runningApp, stateDir string) (string, *coreAdmin) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, ".bootstrap-token"))
	require.NoError(t, err, "core wrote no bootstrap token")
	var rec *httptest.ResponseRecorder
	require.Eventually(t, func() bool {
		rec = post(t, r.app.Handler(), "/api/core/v1/auth/bootstrap", map[string]string{"token": strings.TrimSpace(string(raw))}, false)
		return rec.Code != http.StatusTooEarly
	}, 30*time.Second, 50*time.Millisecond, "the app never became ready")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var res struct {
		GeneratedPassword string `json:"generated_password"`
		User              struct {
			Username string `json:"username"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res), rec.Body.String())
	return res.User.Username, loginCoreAdmin(t, r, res.User.Username, res.GeneratedPassword)
}

// createCoreUser has admin invite username at email with role, and the invitee
// accept with password, through core's routes. It returns the new user's id.
func createCoreUser(t *testing.T, r *runningApp, admin *coreAdmin, username, email, role, password string) string {
	t.Helper()
	h := r.app.Handler()
	rec := doJSON(t, h, http.MethodPost, "/api/core/v1/users/invites",
		map[string]string{"username": username, "email": email, "role": role}, admin.cookie)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created struct {
		Link string `json:"link"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created), rec.Body.String())
	_, token, ok := strings.Cut(created.Link, "#token=")
	require.True(t, ok, "invite link has no token fragment: %q", created.Link)
	acc := doJSON(t, h, http.MethodPost, "/api/core/v1/auth/invites/accept", map[string]string{"token": token, "password": password}, nil)
	require.Equal(t, http.StatusOK, acc.Code, acc.Body.String())
	var opened struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(acc.Body.Bytes(), &opened), acc.Body.String())
	require.NotEmpty(t, opened.User.ID, acc.Body.String())
	return opened.User.ID
}

// seededKeys is what seedIdentity creates: every account's password, and two keys
// minted on HEAD's /api/v1/auth/api-keys route.
type seededKeys struct {
	// bootAdmin is the bootstrap administrator's name.
	bootAdmin string
	password  string
	bruceUser string

	// full is lucius's key with no scope list (the owner's whole set); limited is
	// bruce's key scoped to the one atom library.view.
	full, limited seededKey
}

type seededKey struct {
	raw, id string
}

const wayne = "bruce.wayne"

// seedIdentity creates through core's routes on the running app an
// administrator who can sign in (bruce), an editor owning an unscoped key
// (lucius), the administrator's one-atom key and a viewer who has since been
// disabled (harvey).
func seedIdentity(t *testing.T, r *runningApp, stateDir string) *seededKeys {
	t.Helper()
	out := &seededKeys{password: "correct-horse-battery-staple-gotham"}
	var boot *coreAdmin
	out.bootAdmin, boot = bootstrapIn(t, r, stateDir)
	out.bruceUser = createCoreUser(t, r, boot, wayne, "bruce.wayne@wayne-enterprises.example.test", "admin", out.password)
	createCoreUser(t, r, boot, "lucius.fox", "lucius.fox@wayne-enterprises.example.test", "editor", out.password)
	harvey := createCoreUser(t, r, boot, "harvey.dent", "harvey.dent@gcpd.example.test", "viewer", out.password)
	rec := doJSON(t, r.app.Handler(), http.MethodPost, "/api/core/v1/users/"+harvey+"/disable", nil, boot.cookie)
	require.Less(t, rec.Code, 300, rec.Body.String())

	bruce := loginCoreAdmin(t, r, wayne, out.password)
	lucius := loginCoreAdmin(t, r, "lucius.fox", out.password)
	full := mustCreate(t, r, map[string]any{"name": "batcomputer"}, lucius, "")
	out.full = seededKey{raw: full.Token, id: full.ID}
	limited := mustCreate(t, r, map[string]any{"name": "batsignal", "scopes": []string{"library.view"}}, bruce, "")
	out.limited = seededKey{raw: limited.Token, id: limited.ID}
	return out
}

// withKey is one request with raw as the bearer credential.
func withKey(r *runningApp, method, path, raw string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.RemoteAddr = "192.0.2.10:41000"
	req.Header.Set("Authorization", "Bearer "+raw)
	rec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(rec, req)
	return rec
}

// bodyOf is a response's body, for an assertion message.
func bodyOf(rec *httptest.ResponseRecorder) string { return rec.Body.String() }

// ---------------------------------------------------------------- core's side

type coreKey struct {
	ID       string   `json:"id"`
	Status   string   `json:"status"`
	Imported bool     `json:"imported"`
	Scopes   []string `json:"scopes"`
}

// loginCoreAdmin signs in through core's route (plain HTTP) and returns the session.
func loginCoreAdmin(t *testing.T, r *runningApp, user, pass string) *coreAdmin {
	t.Helper()
	rec := post(t, r.app.Handler(), "/api/core/v1/auth/login", map[string]string{"username": user, "password": pass}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	a := &coreAdmin{t: t, r: r}
	for _, ck := range rec.Result().Cookies() {
		if strings.HasSuffix(ck.Name, "session_id") {
			a.cookie = ck
		}
	}
	require.NotNil(t, a.cookie, "no session cookie")
	return a
}

func (a *coreAdmin) get(path string) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.do(http.MethodGet, path)
}

// keys is every API key core holds, as the administrator sees them.
func (a *coreAdmin) keys() []coreKey {
	a.t.Helper()
	rec := a.get("/api/core/v1/api-keys")
	require.Equal(a.t, http.StatusOK, rec.Code, rec.Body.String())
	var env struct {
		Items []coreKey `json:"items"`
	}
	require.NoError(a.t, json.Unmarshal(rec.Body.Bytes(), &env), rec.Body.String())
	require.NotEmpty(a.t, env.Items, "core holds no key: %s", rec.Body.String())
	return env.Items
}

// mintKey creates a key for the signed-in user and returns the raw key and its ID.
func (a *coreAdmin) mintKey(name string, scopes []string) (raw, id string) {
	a.t.Helper()
	body, err := json.Marshal(map[string]any{"name": name, "scopes": scopes})
	require.NoError(a.t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/core/v1/me/api-keys", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	req.AddCookie(a.cookie)
	rec := httptest.NewRecorder()
	a.r.app.Handler().ServeHTTP(rec, req)
	require.Equal(a.t, http.StatusCreated, rec.Code, rec.Body.String())
	var res struct {
		Key    string  `json:"key"`
		APIKey coreKey `json:"api_key"`
	}
	require.NoError(a.t, json.Unmarshal(rec.Body.Bytes(), &res), rec.Body.String())
	return res.Key, res.APIKey.ID
}

// ---------------------------------------------------------------- the OAuth paths

// TestIdentityBoot_OAuthStartAndCallbackAreCoresAtHEADsPaths: HEAD's two OAuth
// paths are core's routes under the flip, so a redirect URI an identity provider
// holds still lands, and the books mount no longer owns either. The route table
// names the owner; a request with no provider configured is answered by core's
// flow (its "no such provider" body), which is not what a path nobody serves
// answers.
func TestIdentityBoot_OAuthStartAndCallbackAreCoresAtHEADsPaths(t *testing.T) {
	c := bootIdentity(t, nil)
	owners := map[string][]string{}
	for ri := range c.app.Routes() {
		owners[ri.Method+" "+ri.Pattern] = append(owners[ri.Method+" "+ri.Pattern], ri.Owner)
	}
	for _, p := range []string{"GET /api/v1/auth/oauth/{provider}/callback", "GET /api/v1/auth/oauth/{provider}/start"} {
		require.Equalf(t, []string{"core"}, owners[p], "%s is not served by core alone", p)
	}
	// HEAD's provider list stays books': core serves only the two exact paths.
	require.NotContains(t, owners, "GET /api/v1/auth/oauth/{provider}/other")

	for _, path := range []string{"/api/v1/auth/oauth/google/callback?code=x&state=y", "/api/v1/auth/oauth/google/start"} {
		rec := c.serve(http.MethodGet, path, nil)
		require.Equalf(t, http.StatusNotFound, rec.Code, "%s: %s", path, rec.Body.String())
		require.Containsf(t, rec.Body.String(), "no such provider", "%s was not answered by core's OIDC flow: %s", path, rec.Body.String())
	}
}

// ---------------------------------------------------------------- auth off

// TestIdentityBoot_AuthOffRemoteAdmitsAsHEADDid: with auth off on a listener a
// remote caller can reach, HEAD warned and served; core's own default would refuse
// to boot. Under the flip books' default admits, health says so (degraded with
// auth_disabled_remote), and an operator who sets
// core.auth.disabled_allow_remote=false still gets core's refusal. Nothing here
// sets the key in the admitting case, so the assertion is on the default.
func TestIdentityBoot_AuthOffRemoteAdmitsAsHEADDid(t *testing.T) {
	remote := func(o *app.Options) {
		o.ConfigFlags["core.auth.mode"] = "disabled"
		o.ConfigFlags["core.http.listen"] = "0.0.0.0:0"
	}
	t.Run("the default admits and health reports it", func(t *testing.T) {
		r := runComposedWith(t, nil, nil, remote, nil)
		require.Eventually(t, func() bool {
			return slices.Contains(statusDegradedOrNil(t, r.composed), "auth_disabled_remote")
		}, 30*time.Second, 50*time.Millisecond, "an auth-off install a remote caller reaches did not report auth_disabled_remote")
	})
	t.Run("an operator's explicit false still refuses the boot", func(t *testing.T) {
		mod, opts, _ := composedOptions(t, false, "", nil, nil)
		remote(&opts)
		opts.ConfigFlags["core.auth.disabled_allow_remote"] = "false"
		err := bootFails(t, mod, opts)
		require.ErrorContains(t, err, "disabled_allow_remote")
	})
}

// statusDegradedOrNil is statusDegraded that answers nil while the status route
// is not yet 200, for a poll.
func statusDegradedOrNil(t *testing.T, c *composed) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
	req.RemoteAddr = "127.0.0.1:41000"
	c.app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return nil
	}
	var body struct {
		Data struct {
			Degraded []string `json:"degraded"`
		} `json:"data"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		return nil
	}
	return body.Data.Degraded
}

// ---------------------------------------------------------------- the archive prefix

// TestIdentityBoot_ArchivePrefixNamesTheJournal: what a full boot reads of
// Options.ArchivePrefix today is the revocation journal's file, which sits in the
// backup directory under the prefix, so the journal and the archives an install
// already holds share one name space and a restore finds both.
func TestIdentityBoot_ArchivePrefixNamesTheJournal(t *testing.T) {
	r := runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, nil, nil, nil)
	dir := filepath.Join(filepath.Dir(config.Snapshot().DatabasePath), "backups")
	require.FileExists(t, filepath.Join(dir, "audiobooks_pebble_revocations.journal"), "the journal does not carry HEAD's archive prefix")
	require.NoFileExists(t, filepath.Join(dir, AppID+"_revocations.journal"), "core's default prefix named a journal beside HEAD's archives")
	_ = r
}
