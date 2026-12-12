// file: cmd/root_test.go
// guid: 7eae8d0c-7fda-4f45-8f73-5d1e0c7c9f1a

package cmd

import (
	"bytes"
	"context"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// TestRemovedSQLiteFlag_AcceptedWithDeprecationWarning pins the #3268
// follow-up: a command line that still carries the removed
// --enable-sqlite3-i-know-the-risks flag must parse through the real Execute
// path (before this, cobra failed startup with "unknown flag"), print the
// deprecation warning, and stay out of --help.
func TestRemovedSQLiteFlag_AcceptedWithDeprecationWarning(t *testing.T) {
	flag := rootCmd.PersistentFlags().Lookup(removedSQLiteFlag)
	if flag == nil {
		t.Fatalf("--%s is not registered; a command line that passes it fails with unknown flag", removedSQLiteFlag)
	}
	if !flag.Hidden {
		t.Errorf("--%s is not hidden", removedSQLiteFlag)
	}
	if flag.Deprecated != removedSQLiteFlagMessage {
		t.Errorf("--%s Deprecated = %q, want %q", removedSQLiteFlag, flag.Deprecated, removedSQLiteFlagMessage)
	}

	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	// --help stops cobra before initConfig and the command body, so this
	// exercises flag parsing and help rendering without starting a server.
	rootCmd.SetArgs([]string{"serve", "--" + removedSQLiteFlag, "--help"})
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		_ = flag.Value.Set("false")
		flag.Changed = false
		if help := serveCmd.Flags().Lookup("help"); help != nil {
			_ = help.Value.Set("false")
			help.Changed = false
		}
	})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("Execute with --%s returned %v; the removed flag must never break startup", removedSQLiteFlag, err)
	}

	got := out.String()
	wantWarning := "Flag --" + removedSQLiteFlag + " has been deprecated, " + removedSQLiteFlagMessage
	if !strings.Contains(got, wantWarning) {
		t.Errorf("output does not contain the deprecation warning %q:\n%s", wantWarning, got)
	}
	if !strings.Contains(got, "--db-type") {
		t.Fatalf("serve --help output did not list the global flags; the hidden-flag check below would be vacuous:\n%s", got)
	}
	// The warning line is the only mention: the help listing omits the flag.
	if n := strings.Count(got, removedSQLiteFlag); n != 1 {
		t.Errorf("--%s appears %d times in the output, want 1 (the warning only, not the help listing):\n%s", removedSQLiteFlag, n, got)
	}
	if strings.Contains(rootCmd.UsageString(), removedSQLiteFlag) {
		t.Errorf("root usage lists --%s", removedSQLiteFlag)
	}
}

func TestFormatMetadataValue(t *testing.T) {
	if got := formatMetadataValue("  "); got != "(empty)" {
		t.Fatalf("expected empty placeholder, got %q", got)
	}
	if got := formatMetadataValue("Title"); got != "Title" {
		t.Fatalf("expected value passthrough, got %q", got)
	}
}

// isolateInitConfig gives initConfig a process with no operator settings: a
// temporary HOME (no HEAD home file) and state directory, the root flags
// unset, and AppConfig and the store tunables restored afterwards.
func isolateInitConfig(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.SecureStateDirEnv, filepath.Join(t.TempDir(), "state"))
	t.Chdir(t.TempDir())
	origCfgFile, origDBPath, origPlaylistDir, origRootDir := cfgFile, databasePath, playlistDir, rootDir
	orig := config.Snapshot()
	t.Cleanup(func() {
		cfgFile, databasePath, playlistDir, rootDir = origCfgFile, origDBPath, origPlaylistDir, origRootDir
		for _, name := range []string{"config", "db", "dir", "playlists", "log-level"} {
			if fl := rootCmd.PersistentFlags().Lookup(name); fl != nil {
				_ = fl.Value.Set(fl.DefValue)
				fl.Changed = false
			}
		}
		config.Project(orig)
		config.SetOperatorRootDir("")
		database.SetEnabledSortIndexes(nil)
	})
	playlistDir, databasePath = "", ""
}

// setRootFlag sets a root persistent flag as the command line would.
func setRootFlag(t *testing.T, name, value string) {
	t.Helper()
	if err := rootCmd.PersistentFlags().Set(name, value); err != nil {
		t.Fatal(err)
	}
}

// TestInitConfig_ProjectsTheOperatorLayers (F3-07 slice 3): AppConfig is the
// projection of the operator layers: the canonical environment, the flags set
// (--log-level as core.log.level, --dir as the library root), an operator
// secret through its kept ecosystem name, and the defaults for the rest.
func TestInitConfig_ProjectsTheOperatorLayers(t *testing.T) {
	isolateInitConfig(t)
	t.Setenv("ABO_BOOKS_PLAYLIST_DIR", "/srv/gotham/playlists")
	t.Setenv("OPENAI_API_KEY", "sk-joker-test")
	setRootFlag(t, "log-level", "debug")
	setRootFlag(t, "dir", "/srv/gotham/library")

	if err := initConfig(); err != nil {
		t.Fatal(err)
	}
	got := config.Snapshot()
	if got.PlaylistDir != "/srv/gotham/playlists" {
		t.Errorf("PlaylistDir = %q, want the environment's", got.PlaylistDir)
	}
	if got.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want --log-level's debug", got.LogLevel)
	}
	if got.OpenAIAPIKey != "sk-joker-test" {
		t.Errorf("OpenAIAPIKey not projected from OPENAI_API_KEY (len %d)", len(got.OpenAIAPIKey))
	}
	if libroot.Dir() != "/srv/gotham/library" {
		t.Errorf("RootDir = %q, want --dir", libroot.Dir())
	}
	if v, ok := config.RootDirOverride(); !ok || v != "/srv/gotham/library" {
		t.Errorf("RootDirOverride = %q, %v; want --dir", v, ok)
	}
	if got.DatabaseType != "pebble" {
		t.Errorf("DatabaseType = %q, want the base's pebble", got.DatabaseType)
	}
}

// TestInitConfig_NoOperatorRootIsNoOverride: with no layer naming a root, the
// offline reset plan keeps the stored one.
func TestInitConfig_NoOperatorRootIsNoOverride(t *testing.T) {
	isolateInitConfig(t)
	config.SetOperatorRootDir("/stale")
	if err := initConfig(); err != nil {
		t.Fatal(err)
	}
	if v, ok := config.RootDirOverride(); ok {
		t.Errorf("RootDirOverride = %q with no operator root", v)
	}
}

// TestInitConfig_RefusesARetiredName: a retired name that refuses the boot
// refuses initConfig, naming it, before any directory is created.
func TestInitConfig_RefusesARetiredName(t *testing.T) {
	isolateInitConfig(t)
	t.Setenv("PLAYLIST_DIR", "/srv/gotham/playlists")
	playlistDir = "made-by-init"
	err := initConfig()
	if err == nil || !strings.Contains(err.Error(), "PLAYLIST_DIR") {
		t.Fatalf("initConfig = %v, want a refusal naming PLAYLIST_DIR", err)
	}
	if _, serr := os.Stat("made-by-init"); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("a refused initConfig created the playlist directory (%v)", serr)
	}
}

// TestConfigCheck_ReportsWhatInitConfigRefuses: config check does not run the
// config load, so a boot-refusing retired name is reported, not hidden behind
// the load's refusal.
func TestConfigCheck_ReportsWhatInitConfigRefuses(t *testing.T) {
	isolateInitConfig(t)
	t.Setenv("PLAYLIST_DIR", "/srv/gotham/playlists")
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs([]string{"config", "check"})
	t.Cleanup(func() { rootCmd.SetArgs(nil); rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
	err := rootCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "would stop the service from starting") {
		t.Fatalf("config check = %v, want its own refusal count\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "PLAYLIST_DIR") || !strings.Contains(out.String(), "ABO_BOOKS_PLAYLIST_DIR") {
		t.Errorf("config check did not report PLAYLIST_DIR and its successor:\n%s", out.String())
	}
	if _, serr := os.Stat(os.Getenv(config.SecureStateDirEnv)); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("config check created the state directory (%v)", serr)
	}
	// No filesystem side effect at all: HEAD's initConfig made ./playlists
	// (rehearsal finding 4).
	ents, rerr := os.ReadDir(".")
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, e := range ents {
		t.Errorf("config check created %q in the working directory", e.Name())
	}
}

// runConfigCheck runs `config check` with the given extra arguments and returns
// the error and everything it printed.
func runConfigCheck(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs(append([]string{"config", "check"}, args...))
	t.Cleanup(func() { rootCmd.SetArgs(nil); rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
	err := rootCmd.Execute()
	return out.String() + errString(err), err
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestConfigCheck_RefusesWhatTheBootRefuses (round-1 F2 of #5080): core's retired
// list cannot hold the old openai path or the metadata credentials family, so the
// books boot refuses them itself (books.RefuseRetiredOperatorSettings). config
// check ran only core's check and exited 0 on a host the boot would stop, while
// docs/configuration.md promises it exits non-zero when a name would stop the
// server. Each cell sets one thing the boot refuses, by every spelling, and wants
// a non-zero exit, the key named, and no value printed. Mutant: drop the books
// check from the config-check path.
func TestConfigCheck_RefusesWhatTheBootRefuses(t *testing.T) {
	const sentinel = "sentinel-gotham-3d8e.invalid"
	for _, c := range []struct{ name, env string }{
		{"the old openai path by env", "ABO_INTEGRATIONS_AI_OPENAI_BASE_URL"},
		{"the old openai path as a file", "ABO_INTEGRATIONS_AI_OPENAI_BASE_URL_FILE"},
		{"a metadata credential by env", "ABO_INTEGRATIONS_METADATA_HARDCOVER_CREDENTIALS_API_TOKEN"},
		{"a metadata credential as a file", "ABO_INTEGRATIONS_METADATA_GOOGLE_BOOKS_CREDENTIALS_API_KEY_FILE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			isolateInitConfig(t)
			t.Setenv(c.env, "/srv/"+sentinel)
			out, err := runConfigCheck(t)
			if err == nil {
				t.Fatalf("config check exited 0 on %s\n%s", c.env, out)
			}
			if !strings.Contains(out, c.env) {
				t.Errorf("config check does not name %s:\n%s", c.env, out)
			}
			if strings.Contains(out, sentinel) {
				t.Errorf("config check printed the value:\n%s", out)
			}
		})
	}
	t.Run("the old openai env names the env spelling of the replacement", func(t *testing.T) {
		isolateInitConfig(t)
		t.Setenv("ABO_INTEGRATIONS_AI_OPENAI_BASE_URL", sentinel)
		out, _ := runConfigCheck(t)
		if !strings.Contains(out, "ABO_INTEGRATIONS_AI_OPENAI_URL") {
			t.Errorf("config check does not name the env spelling of the replacement:\n%s", out)
		}
	})
	t.Run("a key of the operator file", func(t *testing.T) {
		isolateInitConfig(t)
		file := filepath.Join(t.TempDir(), "gotham.yaml")
		doc := "integrations:\n  ai:\n    openai:\n      base_url: https://" + sentinel + "\n  metadata:\n    hardcover:\n      credentials:\n        api_token: " + sentinel + "\n"
		if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runConfigCheck(t, "--config", file)
		if err == nil {
			t.Fatalf("config check exited 0 on an operator file with retired keys\n%s", out)
		}
		for _, key := range []string{"integrations.ai.openai.base_url", "integrations.metadata.hardcover.credentials.api_token"} {
			if !strings.Contains(out, key) {
				t.Errorf("config check does not name %s:\n%s", key, out)
			}
		}
		if strings.Contains(out, sentinel) {
			t.Errorf("config check printed a value:\n%s", out)
		}
	})
	t.Run("core's own report is not hidden behind it", func(t *testing.T) {
		isolateInitConfig(t)
		t.Setenv("PLAYLIST_DIR", "/srv/gotham/playlists")
		t.Setenv("ABO_INTEGRATIONS_AI_OPENAI_BASE_URL", sentinel)
		out, err := runConfigCheck(t)
		if err == nil || !strings.Contains(out, "ABO_BOOKS_PLAYLIST_DIR") || !strings.Contains(out, "ABO_INTEGRATIONS_AI_OPENAI_BASE_URL") {
			t.Errorf("config check = %v; want core's report of PLAYLIST_DIR and the books refusal of the openai name\n%s", err, out)
		}
	})
	t.Run("the settings to use are accepted", func(t *testing.T) {
		isolateInitConfig(t)
		t.Setenv("ABO_INTEGRATIONS_AI_OPENAI_URL", "https://"+sentinel)
		if out, err := runConfigCheck(t); err != nil {
			t.Fatalf("config check = %v\n%s", err, out)
		}
	})
}

// TestConfigCheck_RefusesTheRetiredWebhookSecret (F7-09 D6 of #5080): the rename
// table marks PLUGINS.WEBHOOK.SETTINGS.SECRET refuse, and core's retiredJudge now
// honours that for a name with no canonical key, so config check exits non-zero
// on it as the boot does, naming it and never printing the value. Mutant: restore
// the old case order in retiredJudge and the env cell fails.
func TestConfigCheck_RefusesTheRetiredWebhookSecret(t *testing.T) {
	const sentinel = "sentinel-gotham-7a1c.invalid"
	t.Run("as a file", func(t *testing.T) {
		isolateInitConfig(t)
		t.Setenv("PLUGINS.WEBHOOK.SETTINGS.SECRET_FILE", "/srv/"+sentinel)
		out, err := runConfigCheck(t)
		if err == nil {
			t.Fatalf("config check exited 0 on PLUGINS.WEBHOOK.SETTINGS.SECRET_FILE\n%s", out)
		}
		if !strings.Contains(out, "PLUGINS.WEBHOOK.SETTINGS.SECRET_FILE") {
			t.Errorf("config check does not name the variable:\n%s", out)
		}
		if strings.Contains(out, sentinel) {
			t.Errorf("config check printed the path:\n%s", out)
		}
	})
	t.Run("a warn row's _FILE form exits 0", func(t *testing.T) {
		isolateInitConfig(t)
		t.Setenv("PLUGINS.WEBHOOK_FILE", "/srv/"+sentinel)
		if out, err := runConfigCheck(t); err != nil {
			t.Fatalf("config check = %v\n%s", err, out)
		}
	})
	t.Run("by env", func(t *testing.T) {
		isolateInitConfig(t)
		t.Setenv("PLUGINS.WEBHOOK.SETTINGS.SECRET", sentinel)
		out, err := runConfigCheck(t)
		if err == nil {
			t.Fatalf("config check exited 0 on PLUGINS.WEBHOOK.SETTINGS.SECRET\n%s", out)
		}
		if !strings.Contains(out, "PLUGINS.WEBHOOK.SETTINGS.SECRET") {
			t.Errorf("config check does not name the variable:\n%s", out)
		}
		if strings.Contains(out, sentinel) {
			t.Errorf("config check printed the value:\n%s", out)
		}
	})
}

// TestConfigCheck_RefusesHEADFlatKeysOfTheOperatorFile (F7-09 D6 of #5080): the
// boot refuses a --config file that holds HEAD's flat keys (books
// refuseHEADKeyedConfigFile), and config check ran only core's report, which
// calls such a key "ignored (a warning at start)" and exits 0. It now runs the
// same refusal: non-zero exit, the file and the key named, no value printed.
// The nested webhook secret sits under the flat key plugins, and playlist_dir
// is another flat key the boot refuses. The same file read at 1ae27fe00 is
// green by the same code path (core warns a retired file key with no canonical).
// Mutant: drop RefuseOperatorLayers' flat-key call and each cell fails.
func TestConfigCheck_RefusesHEADFlatKeysOfTheOperatorFile(t *testing.T) {
	const sentinel = "sentinel-gotham-4b9d.invalid"
	for _, c := range []struct{ name, doc, key string }{
		{"the nested webhook secret", "plugins:\n  webhook:\n    settings:\n      secret: " + sentinel + "\n", "plugins"},
		{"another flat key", "playlist_dir: /srv/" + sentinel + "\n", "playlist_dir"},
	} {
		t.Run(c.name, func(t *testing.T) {
			isolateInitConfig(t)
			file := filepath.Join(t.TempDir(), "gotham.yaml")
			if err := os.WriteFile(file, []byte(c.doc), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runConfigCheck(t, "--config", file)
			if err == nil {
				t.Fatalf("config check exited 0 on an operator file with HEAD's %s key\n%s", c.key, out)
			}
			if !strings.Contains(out, "HEAD's flat key names ("+c.key+")") || !strings.Contains(out, file) {
				t.Errorf("config check does not name the file and %s:\n%s", c.key, out)
			}
			if strings.Contains(out, sentinel) {
				t.Errorf("config check printed a value:\n%s", out)
			}
		})
	}
	t.Run("a canonical key is accepted", func(t *testing.T) {
		isolateInitConfig(t)
		file := filepath.Join(t.TempDir(), "gotham.yaml")
		if err := os.WriteFile(file, []byte("integrations:\n  ai:\n    openai:\n      url: https://"+sentinel+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := runConfigCheck(t, "--config", file); err != nil {
			t.Fatalf("config check = %v\n%s", err, out)
		}
	})
}

// TestConfigCheck_RefusesTheHEADHomeFile (F7-09 D6 r3 item 1): the boot refuses
// while a HEAD settings file sits at ~/.audiobook-organizer.yaml (books
// refuseHEADHomeFile), and config check, which says it runs every refusal the boot
// makes over the operator layers, was green. It now runs the one function the
// boot runs (books.RefuseOperatorLayers): non-zero exit with no --config, the file
// named, and no value of it printed. Mutant: drop refuseHEADHomeFile from
// RefuseOperatorLayers and this cell fails.
func TestConfigCheck_RefusesTheHEADHomeFile(t *testing.T) {
	const sentinel = "sentinel-gotham-7c1e.invalid"
	for _, name := range []string{".audiobook-organizer.yaml", ".audiobook-organizer.yml"} {
		t.Run(name, func(t *testing.T) {
			isolateInitConfig(t)
			home := os.Getenv("HOME")
			p := filepath.Join(home, name)
			if err := os.WriteFile(p, []byte("root_dir: /srv/"+sentinel+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runConfigCheck(t)
			if err == nil {
				t.Fatalf("config check exited 0 with a HEAD settings file at %s\n%s", p, out)
			}
			if !strings.Contains(out, p) {
				t.Errorf("config check does not name the home file %s:\n%s", p, out)
			}
			if strings.Contains(out, sentinel) {
				t.Errorf("config check printed a value of the file:\n%s", out)
			}
		})
	}
}

// TestConfigCheck_CleanLayersCreateNothing: with nothing retired set, config
// check passes and still creates nothing in the working directory.
func TestConfigCheck_CleanLayersCreateNothing(t *testing.T) {
	isolateInitConfig(t)
	playlistDir = "playlists"
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs([]string{"config", "check"})
	t.Cleanup(func() { rootCmd.SetArgs(nil); rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("config check = %v\n%s", err, out.String())
	}
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		t.Errorf("config check created %q in the working directory", e.Name())
	}
}

// enabled_sort_indexes is boot-only, so what GET /api/v1/config reports must
// be the set the store builds: initConfig writes back the accepted names, with
// an unknown entry dropped rather than reported as an enabled index.
func TestInitConfigReportsTheBuiltSortIndexSet(t *testing.T) {
	isolateInitConfig(t)
	t.Setenv("ABO_BOOKS_SEARCH_ENABLED_SORT_INDEXES", `["Year","bogus","created_at","year"]`)
	if err := initConfig(); err != nil {
		t.Fatal(err)
	}
	got := config.Snapshot().EnabledSortIndexes
	if strings.Join(got, ",") != "year,created_at" {
		t.Fatalf("AppConfig.EnabledSortIndexes = %#v, want [year created_at] (the built set)", got)
	}
	if !database.CanPushDownSort("created_at") || !database.CanPushDownSort("year") {
		t.Fatal("year and created_at should be push-downable after initConfig")
	}
}

func TestInitConfigCreatesDirectories(t *testing.T) {
	isolateInitConfig(t)
	tempDir := t.TempDir()
	databasePath = filepath.Join(tempDir, "db", "test.db")
	playlistDir = filepath.Join(tempDir, "playlists")

	if err := initConfig(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(databasePath)); err != nil {
		t.Fatalf("expected database directory to exist: %v", err)
	}
	if _, err := os.Stat(playlistDir); err != nil {
		t.Fatalf("expected playlist directory to exist: %v", err)
	}
}

// TestInitConfigRefusesTheHEADHomeFile: HEAD read ~/.audiobook-organizer.yaml
// by default; nothing reads it now, so its settings would be dropped without
// a word. initConfig refuses, naming the file.
func TestInitConfigRefusesTheHEADHomeFile(t *testing.T) {
	isolateInitConfig(t)
	home := os.Getenv("HOME")
	if err := os.WriteFile(filepath.Join(home, ".audiobook-organizer.yaml"), []byte("root_dir: /tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := initConfig(); err == nil || !strings.Contains(err.Error(), ".audiobook-organizer.yaml") {
		t.Fatalf("initConfig = %v, want a refusal naming the home file", err)
	}
}

func TestPrintMetadataField(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	origStdout := os.Stdout
	os.Stdout = w
	defer func() {
		os.Stdout = origStdout
	}()

	printMetadataField("Title", "")
	_ = w.Close()

	output, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("failed to read output: %v", err)
	}
	if got := string(output); got == "" {
		t.Fatal("expected output to be written")
	}
}

func TestScanCommandMissingRootDir(t *testing.T) {
	tempDir := t.TempDir()
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get cwd: %v", err)
	}
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	defer func() {
		_ = os.Chdir(origDir)
	}()

	origConfig := config.Snapshot()
	defer func() {
		config.ReplaceForTest(origConfig)
	}()

	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("") })

	if err := scanCmd.RunE(scanCmd, nil); err == nil {
		t.Fatal("expected error when root directory is missing")
	}
}

func TestMetadataInspectRequiresFile(t *testing.T) {
	if err := metadataInspectCmd.RunE(metadataInspectCmd, nil); err == nil {
		t.Fatal("expected error when file is missing")
	}
}

// TestScanAndOrganizeLogToStdoutAtLogLevel: scan and organize have no App, so
// slog's stock default (standard error, info) would take their lines. They
// install a text handler on standard output at log_level for the length of the
// command, and put the previous default back.
func TestScanAndOrganizeLogToStdoutAtLogLevel(t *testing.T) {
	stubCommandDeps(t)
	processBooks = func([]scanner.Book, logger.Logger) error {
		slog.Debug("joker debug line")
		slog.Info("penguin info line")
		return nil
	}
	origConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(origConfig) })
	cowV1 := t.TempDir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(cowV1) })
	cowV2 := t.TempDir()
	config.SetForTest(func(c *config.Config) { c.PlaylistDir = cowV2 })
	cowV3 := filepath.Join(t.TempDir(), "db")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV3 })

	for _, tc := range []struct {
		name      string
		run       func() error
		level     string
		wantDebug bool
	}{
		{"scan at debug", func() error { return scanCmd.RunE(scanCmd, nil) }, "debug", true},
		{"scan at info", func() error { return scanCmd.RunE(scanCmd, nil) }, "info", false},
		{"scan with a level slog does not know", func() error { return scanCmd.RunE(scanCmd, nil) }, "loud", false},
		{"organize at debug", func() error { return organizeCmd.RunE(organizeCmd, nil) }, "debug", true},
		{"organize at info", func() error { return organizeCmd.RunE(organizeCmd, nil) }, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.SetForTest(func(c *config.Config) { c.LogLevel = tc.level })
			prev := slog.Default()

			origStdout := os.Stdout
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stdout = w
			runErr := tc.run()
			os.Stdout = origStdout
			_ = w.Close()
			out, _ := io.ReadAll(r)

			if runErr != nil {
				t.Fatalf("command failed: %v", runErr)
			}
			if !strings.Contains(string(out), "penguin info line") {
				t.Errorf("the command's info line is not on standard output:\n%s", out)
			}
			if got := strings.Contains(string(out), "joker debug line"); got != tc.wantDebug {
				t.Errorf("debug line on stdout = %v, want %v at log_level %q", got, tc.wantDebug, tc.level)
			}
			if slog.Default() != prev {
				t.Error("the command did not restore the previous default logger")
			}
		})
	}
}

// TestServeStartupLinesGoToStdoutBeforeTheApp: the lines logged before app.New
// installs the log pipeline at P5 (the kernel's store open, checkpoint and
// migrations at P2 to P4b, R1-23) go to standard output at log_level, not to
// slog's stock default on standard error, and the previous default is back
// when serve returns. The stubbed runApp stands in for app.New, and so for
// those phases: nothing installs a pipeline here, so the handler its lines
// meet is the one serve itself installed.
func TestServeStartupLinesGoToStdoutBeforeTheApp(t *testing.T) {
	stubCommandDeps(t)
	origConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(origConfig) })
	tempDir := t.TempDir()
	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV4 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV4 })
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(tempDir) })
	cowV5 := filepath.Join(tempDir, "playlists")
	config.SetForTest(func(c *config.Config) { c.PlaylistDir = cowV5 })
	config.SetForTest(func(c *config.Config) { c.LogLevel = "debug" })

	runApp = func(context.Context, books.ServeInputs) error {
		slog.Debug("two-face debug line")
		slog.Info("catwoman store line")
		slog.Info("riddler app line")
		return nil
	}
	prev := slog.Default()

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := serveCmd.RunE(serveCmd, nil)
	os.Stdout = origStdout
	_ = w.Close()
	out, _ := io.ReadAll(r)

	if runErr != nil {
		t.Fatalf("serve failed: %v", runErr)
	}
	for _, want := range []string{"two-face debug line", "catwoman store line", "riddler app line"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("%q is not on standard output:\n%s", want, out)
		}
	}
	if slog.Default() != prev {
		t.Error("serve did not restore the previous default logger")
	}
}

// TestConfigCheck_RunsTheBootsProjection (F7-09 D6 r4 M1): a passthrough value
// the boot's projection cannot read (a non-number where a setting is a whole
// number) stops serve at initConfig, but no refusal row and no core check judges
// it, so config check was green. It now runs the projection the boot runs
// (books.ProjectOperatorSettings) once nothing else stopped the load: non-zero
// exit, the variable named, the value never printed. Mutant: drop the projection
// from the config-check path and this cell fails.
func TestConfigCheck_RunsTheBootsProjection(t *testing.T) {
	const sentinel = "penguin-gotham-5b2f"
	const env = "ABO_INTEGRATIONS_NOTIFY_EMAIL_PORT"
	isolateInitConfig(t)
	t.Setenv(env, sentinel)
	out, err := runConfigCheck(t)
	if err == nil {
		t.Fatalf("config check exited 0 on %s=<non-number>\n%s", env, out)
	}
	if !strings.Contains(out, env) {
		t.Errorf("config check does not name %s:\n%s", env, out)
	}
	if strings.Contains(out, sentinel) {
		t.Errorf("config check printed the value:\n%s", out)
	}
	// The boot's own load refuses the same value (so the cell is not asserting
	// something serve accepts).
	if ierr := initConfig(); ierr == nil {
		t.Errorf("initConfig accepted %s=<non-number>: config check and the boot disagree", env)
	}
}
