// file: internal/books/shaped_r2_support_test.go
// version: 0.1.0
// guid: 5d0b7e94-3a61-4c2f-9e18-b47a60d3c5f2
// last-edited: 2026-11-28

package books

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/storage"
)

// The production-shaped store is the frozen R2 fixture (testdata/r2store, the
// store the R2 release leaves behind) grown to the P1 counts and sizes by
// scripts/r2corpus/shapedr2. It is laid out exactly as the fixture is, db/ beside
// state/, with store_manifest.json and shaped_report.json beside both. This file
// holds what the shaped-store tests (the boot-time measurement and the scale
// invariants) share. They depend on the floor-surviving helpers (r2store_fixture_test.go,
// composed_test.go, shapedReady) and on nothing of the cutover or the R0 corpus:
// R3-02e-1 deletes those with the R0 shaped-store job, and these tests stay. The
// store copy, the manifest check and the boot-phase reader are therefore this
// file's own, not production_shaped_test.go's and r2corpus_manifest_test.go's.

const (
	// shapedBuildDir is the directory the R2 fixture's generator built under: the
	// paths the store holds name it (r2StoreBuildDir, which lives in a regen-tagged
	// file this one cannot name).
	shapedBuildDir = "/tmp/r2store-generator"
	// shapedR2StoreManifest is the file list the generator writes beside the store.
	shapedR2StoreManifest = "store_manifest.json"
	// shapedReportFile is the generator's counts-only report, written beside
	// store_manifest.json; the invariants test reads the scale and the per-family
	// counts the generator claims from it and checks them against the store.
	shapedReportFile = "shaped_report.json"
)

// shapedBootConfig returns the config edit and options that boot the composition
// on a copy of the shaped store at work as serve boots a store R2 left: on disk,
// the copy's own key, the ABS settings the stored settings say, and the
// directories core config names (playlists, the OpenLibrary dumps, which M2
// moved into core config and which name the generator's build directory)
// pointed at the copy through the environment layer, which outranks the store.
// root_dir has no environment name: R2 leaves it in the settings blob, and the
// booted projection reads it from there (shapedRepointRoot points the blob at
// the copy before the first boot), as in production.
func shapedBootConfig(t *testing.T, work string) (func(*config.Config), func(*app.Options)) {
	t.Helper()
	stateDir := r2StoreState(work)
	key, err := os.ReadFile(database.EncryptionKeyPath(stateDir))
	require.NoError(t, err, "the shaped store holds no settings key")
	playlists := filepath.Join(work, "playlists")
	dumps := filepath.Join(work, "library", "openlibrary-dumps")
	t.Setenv("ABO_BOOKS_PLAYLIST_DIR", playlists)
	t.Setenv("ABO_BOOKS_OPENLIBRARY_DUMP_DIR", dumps)
	edit := func(c *config.Config) {
		c.DatabasePath = r2StoreDB(work)
		c.PlaylistDir = playlists
		c.OpenLibraryDumpDir = dumps
		c.ABSAPIEnabled = true
		c.ABSAuthModes = "jwt"
		c.ABSJWTSecret = "synthetic-shaped-store-secret-0123456789abcdef"
	}
	opt := func(o *app.Options) {
		o.StorageFS = storage.FS{}
		// sandboxStateDirAt wrote a fixed key; the store's secrets are sealed
		// under its own.
		require.NoError(t, os.WriteFile(database.EncryptionKeyPath(stateDir), key, 0o600))
	}
	return edit, opt
}

// shapedRepointRoot rewrites the settings blob's root_dir, which names the
// generator's build directory, to the copy at work. It is done offline, once,
// before the first boot opens the store: the Engine projects the blob before any
// composed-boot hook runs, so a hook's edit would land after the boot had used
// the generator's root. The opener is the one R2 serves a store with
// (StandaloneOptions), so it admits the level the fixture is at.
func shapedRepointRoot(t *testing.T, work string) {
	t.Helper()
	r2StoreSeed(t, work, func(st *database.PebbleStore) {
		s, err := st.GetSetting("config_blob")
		require.NoError(t, err)
		require.NotNil(t, s, "the shaped store holds no settings blob")
		require.Contains(t, s.Value, shapedBuildDir, "the settings blob does not name the generator's build directory")
		require.NoError(t, st.SetSetting("config_blob", strings.ReplaceAll(s.Value, shapedBuildDir, work), s.Type, false))
	})
}

// shapedR2ManifestEntry is one row of store_manifest.json, the list the
// generator writes beside the store: every file but itself, with size and sha256.
type shapedR2ManifestEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// shapedR2VerifyStore asserts that the regular files under dir are exactly
// entries: none missing, none extra, each with the listed size and sha256.
func shapedR2VerifyStore(t *testing.T, dir string, entries []shapedR2ManifestEntry) {
	t.Helper()
	want := make(map[string]shapedR2ManifestEntry, len(entries))
	for _, e := range entries {
		_, dup := want[e.Path]
		require.Falsef(t, dup, "%s listed twice", e.Path)
		want[e.Path] = e
	}
	var onDisk []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		onDisk = append(onDisk, filepath.ToSlash(rel))
		return nil
	}))
	sort.Strings(onDisk)
	seen := make(map[string]bool, len(onDisk))
	for _, rel := range onDisk {
		seen[rel] = true
		e, ok := want[rel]
		if !assert.Truef(t, ok, "%s is on disk but not in the manifest", rel) {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(rel))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equalf(t, e.Size, info.Size(), "%s size", rel)
		f, err := os.Open(path)
		require.NoError(t, err)
		h := sha256.New()
		_, err = io.Copy(h, f)
		require.NoError(t, errors.Join(err, f.Close()))
		assert.Equalf(t, e.SHA256, hex.EncodeToString(h.Sum(nil)), "%s sha256", rel)
	}
	for path := range want {
		assert.Truef(t, seen[path], "%s is in the manifest but not on disk", path)
	}
}

// shapedR2CopyStore copies the generated store at src into dst for a boot,
// without store_manifest.json (the manifest lists every file except itself, so a
// copy holding it would not match). Pebble never rewrites a table in place, so
// tables (.sst, .blob) are hard linked when the filesystem allows it: a
// production-sized store is copied once, not once per copy. Every other file
// (WAL, MANIFEST, OPTIONS, the settings key, the search index) is a real copy a
// boot may write to. The state directory and the key files take the modes a
// serving install has: core refuses a keyring or key file others can read.
func shapedR2CopyStore(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if rel == shapedR2StoreManifest || !d.Type().IsRegular() {
			return nil
		}
		if ext := filepath.Ext(rel); ext == ".sst" || ext == ".blob" {
			if os.Link(path, target) == nil {
				return nil
			}
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	}))
	state := r2StoreState(dst)
	require.NoError(t, os.Chmod(state, 0o700))
	for _, name := range []string{".encryption_key", "secrets.keyring"} {
		require.NoError(t, os.Chmod(filepath.Join(state, name), 0o600))
	}
}

// shapedR2Phase is one sample of <namespace>_kernel_boot_phase_seconds: step ""
// is the phase total, any other step is one migration step inside the phase.
type shapedR2Phase struct {
	Phase   string  `json:"phase"`
	Step    string  `json:"step"`
	Seconds float64 `json:"seconds"`
}

// shapedR2BootTime is boot_time.json, in the format the R0 job's test writes:
// Phases and ReadySeconds are the first boot, SteadyReadySeconds a second boot of
// the same store.
type shapedR2BootTime struct {
	Phases             []shapedR2Phase `json:"phases"`
	ReadySeconds       float64         `json:"ready_seconds"`
	SteadyReadySeconds float64         `json:"steady_ready_seconds"`
}

// shapedR2BootPhases is every kernel_boot_phase_seconds sample the app serves,
// in phase order then step order.
func shapedR2BootPhases(t *testing.T, a *app.App) []shapedR2Phase {
	t.Helper()
	mfs, err := a.Metrics().Gatherer().Gather()
	require.NoError(t, err)
	var out []shapedR2Phase
	for _, mf := range mfs {
		if !strings.HasSuffix(mf.GetName(), "_kernel_boot_phase_seconds") {
			continue
		}
		for _, m := range mf.GetMetric() {
			var p shapedR2Phase
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "phase":
					p.Phase = l.GetValue()
				case "step":
					p.Step = l.GetValue()
				}
			}
			p.Seconds = m.GetGauge().GetValue()
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b shapedR2Phase) int {
		if c := strings.Compare(a.Phase, b.Phase); c != 0 {
			return c
		}
		return strings.Compare(a.Step, b.Step)
	})
	return out
}
