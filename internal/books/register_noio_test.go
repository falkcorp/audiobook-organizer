// file: internal/books/register_noio_test.go
// guid: 8d0009c0-df3f-4ea4-acab-bfe299891d21

package books

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/module"
)

// TestDescribeOverBooksDoesNoIO: app.Describe over books (06 §6.4.5) runs
// Register without a store (P2 to P4 skipped), so books opens nothing, builds
// no server and leaves no store on disk, and it returns books' OpenAPI
// document.
func TestDescribeOverBooksDoesNoIO(t *testing.T) {
	restoreConfigForTest(t)
	sandboxStateDir(t)
	dbPath := filepath.Join(tempDir(t), "books.pebble")
	config.AppConfig.DatabasePath = dbPath
	t.Setenv(storagePathEnv, dbPath)
	mod := Module()
	opts, err := Options(mod, ServeInputs{Server: server.GetDefaultServerConfig(), Telemetry: config.Snapshot()})
	require.NoError(t, err)
	d, err := app.Describe(t.Context(), opts, mod)
	require.NoError(t, err)
	require.NotEmpty(t, d.OpenAPI[string(ID)], "Describe returned no books document")
	m, err := asBooks(mod)
	require.NoError(t, err)
	require.Nil(t, m.store.Load(), "Describe opened books' store")
	require.Nil(t, m.srv.Load(), "Describe built HEAD's server")
	_, statErr := os.Stat(dbPath)
	require.ErrorIs(t, statErr, fs.ErrNotExist, "Describe created the store")
}

// TestRegisterDoesNoIO: in a real boot books' Register keeps 06 §6.4.1's
// side-effect rule. Around Register alone (a wrapping module), it starts no
// goroutine of ABO's code and changes no file under the boot's directories,
// and the HNSW clean-stop marker it used to take is still on disk when
// Register returns; the first start hook takes it.
//
// The exemptions are I/O through a Deps handle, which the rule allows: the
// full-text index books opens through Deps.Storage.Indexes (core's index
// engine writes its directory beside the store and runs bleve's goroutines),
// the log lines Register writes through Deps.Log, and reads through the
// store's LegacyRange.
func TestRegisterDoesNoIO(t *testing.T) {
	var (
		goBefore, goAfter     map[string]string
		treeBefore, treeAfter map[string]string
		markerAtEnd           error
		roots                 []string
		marker                string
	)
	probe := func(inner module.Module) module.Module {
		return &registerProbe{Module: inner, before: func() {
			m, err := asBooks(inner)
			require.NoError(t, err)
			dir := database.HNSWSnapshotDir(m.dbPath)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			plantCleanStop(t, dir)
			marker = filepath.Join(dir, "hnsw.clean-stop")
			roots = []string{m.stateDir, filepath.Dir(m.dbPath)}
			treeBefore = fileTree(t, roots)
			goBefore = abosGoroutines()
		}, after: func() {
			goAfter = abosGoroutines()
			treeAfter = fileTree(t, roots)
			_, markerAtEnd = os.Lstat(marker)
		}}
	}
	c := runComposedWith(t, nil, nil, nil, nil, probe)
	require.NotNil(t, c.srv, "the boot built no server: the probe proves nothing")

	for id, g := range goAfter {
		if _, ok := goBefore[id]; !ok {
			t.Errorf("Register started a goroutine:\n%s", g)
		}
	}
	require.Equal(t, treeBefore, treeAfter, "Register changed files under %q", roots)
	require.NoError(t, markerAtEnd, "Register took the HNSW clean-stop marker")
	cleanStopGone(t, filepath.Dir(marker), "after the start hooks ran")
}

// registerProbe wraps books' module and runs before and after around its
// Register. Every other method is the inner module's.
type registerProbe struct {
	module.Module
	before, after func()
}

func (p *registerProbe) Register(r *module.Registrar) error {
	p.before()
	defer p.after()
	return p.Module.Register(r)
}

// abosGoroutines are the live goroutines with a frame in ABO's own code
// (internal/), by goroutine ID. bleve's index goroutines, which core's index
// engine starts for the Deps.Storage.Indexes open, have none.
func abosGoroutines() map[string]string {
	buf := make([]byte, 64<<20)
	buf = buf[:runtime.Stack(buf, true)]
	out := map[string]string{}
	for _, g := range strings.Split(string(buf), "\n\n") {
		id := goroutineID.FindStringSubmatch(g)
		if id != nil && strings.Contains(g, "audiobook-organizer/internal/") {
			out[id[1]] = g
		}
	}
	return out
}

var goroutineID = regexp.MustCompile(`^goroutine (\d+) `)

// fileTree is every path under roots, each file with its mode, size and
// modification time, skipping the full-text index's directory (a
// Deps.Storage.Indexes write) and the log directory (the log pipeline,
// Deps.Log).
func fileTree(t *testing.T, roots []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if d.IsDir() && (d.Name() == "index" || d.Name() == "logs") {
				return filepath.SkipDir
			}
			if d.IsDir() {
				// A directory's own time moves when the index directory is
				// made in it; its entries are what is compared.
				out[path] = "dir"
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			out[path] = fmt.Sprintf("%s %d %s", info.Mode(), info.Size(), info.ModTime())
			return nil
		})
		require.NoError(t, err)
	}
	return out
}
