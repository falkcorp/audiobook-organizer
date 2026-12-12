// file: cmd/commands_test.go
// guid: 6f5b7d78-11d8-4c1a-a150-96d2c4a1a885

package cmd

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server"
)

func stubCommandDeps(t *testing.T) {
	t.Helper()

	origOpen := openCLIStore
	origScan := scanDirectory
	origProcess := processBooks
	origPlaylists := generatePlaylists
	origTags := updateSeriesTags
	origNewServer := newServer
	origDefaultCfg := getDefaultServerConfig
	origRunApp := runApp

	openCLIStore = func(context.Context, bool) (cliStore, func(), error) {
		// Command tests only need GlobalStore to be non-nil for the
		// startup sequence to proceed. The only store method the
		// startup path actually touches is GetAllImportPaths (in
		// root.go — it prints the import path count). We register
		// it as .Maybe() so the mock tolerates both "called" and
		// "not called". If new startup code calls additional Store
		// methods, add them here and the test will tell you which.
		ms := mocks.NewMockStore(t)
		ms.EXPECT().GetAllImportPaths().Return(nil, nil).Maybe()
		database.SetGlobalStore(ms)
		return ms, func() { database.SetGlobalStore(nil) }, nil
	}
	scanDirectory = func(_ context.Context, rootDir string, _ logger.Logger) ([]scanner.Book, error) {
		return []scanner.Book{}, nil
	}
	processBooks = func(books []scanner.Book, _ logger.Logger) error {
		return nil
	}
	generatePlaylists = func() error {
		return nil
	}
	updateSeriesTags = func() error {
		return nil
	}
	newServer = func(_ database.Store, _ ...server.ServerOption) (*server.Server, error) {
		return &server.Server{}, nil
	}
	getDefaultServerConfig = func() server.ServerConfig {
		return server.ServerConfig{Host: "localhost", Port: "8484"}
	}
	runApp = func(context.Context, books.ServeInputs) error { return nil }

	t.Cleanup(func() {
		openCLIStore = origOpen
		scanDirectory = origScan
		processBooks = origProcess
		generatePlaylists = origPlaylists
		updateSeriesTags = origTags
		newServer = origNewServer
		getDefaultServerConfig = origDefaultCfg
		runApp = origRunApp
		database.SetGlobalStore(nil)
	})
}

func TestCommandsRunWithStubs(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to get cwd: %v", err)
	}
	if err := os.Chdir(tempDir); err != nil {
		t.Fatalf("failed to chdir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origDir)
	})

	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV1 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV1 })
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(tempDir) })
	cowV2 := filepath.Join(tempDir, "playlists")
	config.SetForTest(func(c *config.Config) { c.PlaylistDir = cowV2 })

	if err := scanCmd.RunE(scanCmd, nil); err != nil {
		t.Fatalf("scanCmd failed: %v", err)
	}
	if err := playlistCmd.RunE(playlistCmd, nil); err != nil {
		t.Fatalf("playlistCmd failed: %v", err)
	}
	if err := tagCmd.RunE(tagCmd, nil); err != nil {
		t.Fatalf("tagCmd failed: %v", err)
	}
	if err := organizeCmd.RunE(organizeCmd, nil); err != nil {
		t.Fatalf("organizeCmd failed: %v", err)
	}
	if err := serveCmd.RunE(serveCmd, nil); err != nil {
		t.Fatalf("serveCmd failed: %v", err)
	}
}

func TestScanCommandErrorPaths(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV3 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV3 })
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(tempDir) })

	scanDirectory = func(_ context.Context, rootDir string, _ logger.Logger) ([]scanner.Book, error) {
		return nil, fmt.Errorf("scan failed")
	}
	if err := scanCmd.RunE(scanCmd, nil); err == nil {
		t.Fatal("expected scan command error")
	}

	scanDirectory = func(_ context.Context, rootDir string, _ logger.Logger) ([]scanner.Book, error) {
		return []scanner.Book{{FilePath: filepath.Join(tempDir, "book.m4b")}}, nil
	}
	processBooks = func(books []scanner.Book, _ logger.Logger) error {
		return fmt.Errorf("process failed")
	}
	if err := scanCmd.RunE(scanCmd, nil); err == nil {
		t.Fatal("expected processBooks error")
	}
}

func TestServeCommandErrorPaths(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV4 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV4 })

	// The encryption init's failure is books' now (internal/books
	// TestSettingsBoot_StepFailuresAreFatal); serve returns the composition
	// root's error.
	runApp = func(context.Context, books.ServeInputs) error {
		return fmt.Errorf("start failed")
	}
	if err := serveCmd.RunE(serveCmd, nil); err == nil {
		t.Fatal("expected serve command to fail on start error")
	}
}

func TestPlaylistCommandError(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV5 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV5 })
	cowV6 := filepath.Join(tempDir, "playlists")
	config.SetForTest(func(c *config.Config) { c.PlaylistDir = cowV6 })

	generatePlaylists = func() error {
		return fmt.Errorf("playlist generation failed")
	}
	if err := playlistCmd.RunE(playlistCmd, nil); err == nil {
		t.Fatal("expected playlist command error")
	}
}

func TestTagCommandError(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV7 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV7 })

	updateSeriesTags = func() error {
		return fmt.Errorf("tag update failed")
	}
	if err := tagCmd.RunE(tagCmd, nil); err == nil {
		t.Fatal("expected tag command error")
	}
}

func TestOrganizeCommandError(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV8 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV8 })

	scanDirectory = func(_ context.Context, rootDir string, _ logger.Logger) ([]scanner.Book, error) {
		return nil, fmt.Errorf("scan failed in organize")
	}
	if err := organizeCmd.RunE(organizeCmd, nil); err == nil {
		t.Fatal("expected organize command error")
	}
}

func TestStoreInitializationError(t *testing.T) {
	stubCommandDeps(t)

	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() {
		config.ReplaceForTest(origConfig)
	})

	config.SetForTest(func(c *config.Config) { c.DatabaseType = "sqlite" })
	cowV9 := filepath.Join(tempDir, "db.sqlite")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV9 })

	openCLIStore = func(context.Context, bool) (cliStore, func(), error) {
		return nil, nil, fmt.Errorf("store init failed")
	}

	if err := scanCmd.RunE(scanCmd, nil); err == nil {
		t.Fatal("expected scan command to fail on store init error")
	}
}

// serveWithStubs runs serveCmd against stubbed deps and reports whether
// runApp (the composition root, where the listeners are bound) was reached,
// and with what inputs.
func serveWithStubs(t *testing.T) (started bool, in books.ServeInputs, err error) {
	t.Helper()
	tempDir := t.TempDir()
	origConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(origConfig) })
	config.SetForTest(func(c *config.Config) { c.DatabaseType = "pebble" })
	cowV10 := filepath.Join(tempDir, "db.pebble")
	config.SetForTest(func(c *config.Config) { c.DatabasePath = cowV10 })
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(tempDir) })
	runApp = func(_ context.Context, got books.ServeInputs) error {
		started, in = true, got
		return nil
	}
	err = serveCmd.RunE(serveCmd, nil)
	return started, in, err
}

// serve runs no startup step of its own (06 §6.4.3, R1-23): the kernel opens
// the store at P2, and books runs the key guard, the encryption init and
// config.Validate in Register. serve hands the composition
// root its listener flags and the telemetry settings as HEAD's InitOTEL read
// them, before any stored setting applies (the settings boot runs inside
// app.New, after this snapshot), as it did for HEAD (R1-15).
func TestServe_RunsNoStartupStepOfItsOwn(t *testing.T) {
	stubCommandDeps(t)
	openCLIStore = func(context.Context, bool) (cliStore, func(), error) {
		t.Error("serve opened the store itself; the kernel opens it at P2")
		return nil, nil, fmt.Errorf("serve must not open the store")
	}
	origConfig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(origConfig) })
	config.SetForTest(func(c *config.Config) { c.OTelExporterOTLPEndpoint = "http://192.0.2.9:4317" })

	started, in, err := serveWithStubs(t)
	if err != nil {
		t.Fatalf("serve failed: %v", err)
	}
	if !started {
		t.Fatal("serve never reached the composition root")
	}
	if in.Server.StartupSteps != nil {
		t.Fatal("serve made a startup table; the kernel builds it (books takes it as Deps.Startup)")
	}
	if in.Server.Port == "" {
		t.Fatal("serve did not hand its listener flags to the composition root")
	}
	if got := in.Telemetry.OTelExporterOTLPEndpoint; got != "http://192.0.2.9:4317" {
		t.Fatalf("telemetry endpoint = %q, want the pre-settings snapshot's", got)
	}
}

// serve hands books the pre-freeze tag main embedded (cmd.SetFromRelease), as
// ServeInputs.FromRelease; unset it is empty (09 §9.2.1).
func TestServe_PassesTheEmbeddedPrefreezeTag(t *testing.T) {
	stubCommandDeps(t)
	orig := fromRelease
	t.Cleanup(func() { fromRelease = orig })
	for _, tag := range []string{"", "v0.232.0"} {
		SetFromRelease(tag)
		_, in, err := serveWithStubs(t)
		if err != nil {
			t.Fatal(err)
		}
		if in.FromRelease != tag {
			t.Fatalf("ServeInputs.FromRelease = %q, want %q", in.FromRelease, tag)
		}
	}
}
