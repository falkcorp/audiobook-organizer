// file: internal/books/roots/testing.go
// guid: 5c1e9a74-2d38-4f60-8b17-e93a6f0d4c25

package roots

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"bytes"
	"context"
	"encoding/json"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/falkcorp/mediacore/library"
	"iter"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/storage"
)

// TestRoots is an import-root service for tests of HEAD's import-path
// callers: a real library.Manager over an in-memory store, its
// core.library.roots in memory (reloaded synchronously on every write, each
// existing root's sentinel written so it is enabled), the rootscan rows in
// memory, and books' Scope. It is what InstallForTest installs.
type TestRoots struct {
	*Service
	cfg  *memConfigForTest
	rows *memRowsForTest
	// Scope is books' Scope over the test roots.
	Scope library.Scope
}

// TestActor is an interactive owner-admin that holds every permission: the
// writer the test service's fixtures write core.library.roots as.
var TestActor = coreconfig.Actor{Subject: "test", Interactive: true, Owner: true, Can: func(string) bool { return true }}

// InstallForTest installs an empty test import-root service for the rest of
// the test and returns it; the previous service is put back on cleanup. Tests
// that use it must not run in parallel with each other (it is the process's
// service). Test binaries only.
func InstallForTest(t testing.TB) *TestRoots {
	t.Helper()
	if !testing.Testing() {
		panic("roots.InstallForTest called outside a test binary")
	}
	tr := newRootsForTest(t)
	restore := Install(tr.Service)
	prev := testInstalled.Swap(tr)
	t.Cleanup(func() {
		testInstalled.Store(prev)
		restore()
	})
	return tr
}

const testLibOwner storage.Owner = "core/library"

func newRootsForTest(t testing.TB) *TestRoots {
	t.Helper()
	ctx := context.Background()
	o, err := storage.Open(ctx, storage.OpenOptions{
		Path:            "/roots-test/main.pebble",
		Owners:          []storage.OwnerSpec{{Owner: testLibOwner, Spec: storage.Spec{Keyspace: true}, Enabled: true}},
		Build:           "booksroots+test",
		FreeSpaceMargin: 1,
		FS:              storage.FSOf(vfs.NewMem()),
	})
	if err != nil {
		t.Fatalf("roots: open the test store: %v", err)
	}
	db, err := o.Prepare(ctx)
	if err == nil {
		err = db.Migrate(ctx)
	}
	if err != nil {
		_ = o.Close()
		t.Fatalf("roots: boot the test store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ks, ok := db.Keyspace(testLibOwner)
	if !ok {
		t.Fatal("roots: no library keyspace")
	}
	cfg := &memConfigForTest{}
	m, err := library.New(library.Options{Keyspace: ks, Config: cfg, InstallID: "install-roots-test"})
	if err != nil {
		t.Fatalf("roots: library.New: %v", err)
	}
	t.Cleanup(func() {
		if c, ok := m.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	})
	cfg.reload = func(ctx context.Context, specs []library.RootSpec) error {
		if err := m.(library.Reloader).Reload(ctx); err != nil {
			return err
		}
		for _, sp := range specs {
			if _, err := os.Stat(sp.Path); err != nil {
				continue
			}
			err := m.(library.SentinelWriter).WriteSentinel(ctx, sp.ID)
			if errors.Is(err, fs.ErrExist) {
				// A directory an earlier test's service registered under another
				// root: the test owns it, so its stale sentinel is replaced.
				appDir := sp.AppDir
				if appDir == "" {
					appDir = library.DefaultAppDir
				}
				_ = os.Remove(filepath.Join(sp.Path, appDir, "root.json"))
				err = m.(library.SentinelWriter).WriteSentinel(ctx, sp.ID)
			}
			// Any other refusal (a protected system directory, an overlap) leaves
			// the root registered and disabled, as library leaves it in
			// production: the test reads that state.
			_ = err
		}
		return m.(library.Reloader).Reload(ctx)
	}
	if err := cfg.reload(ctx, nil); err != nil {
		t.Fatalf("roots: reload: %v", err)
	}
	scope, err := library.NewScope(m, Owner)
	if err != nil {
		t.Fatalf("roots: scope: %v", err)
	}
	rows := &memRowsForTest{m: map[string][]byte{}}
	scans := NewScanStore(rows)
	svc := NewService(NewReader(scope, scans), scans, NewWriter(cfg), scope)
	svc.visible = 0
	return &TestRoots{Service: svc, cfg: cfg, rows: rows, Scope: scope}
}

// SetLibraryRootForTest points the books-library root at dir (made absolute),
// failing the test on an error.
func (tr *TestRoots) SetLibraryRootForTest(t testing.TB, dir string) {
	t.Helper()
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("roots: %v", err)
	}
	if err := tr.writer.SetLibraryRoot(context.Background(), TestActor, abs); err != nil {
		t.Fatalf("roots: set the library root %s: %v", dir, err)
	}
}

// AddForTest adds an enabled import root at path (made absolute and clean),
// fails the test on an error, and returns it.
func (tr *TestRoots) AddForTest(t testing.TB, path, name string) ImportRoot {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("roots: %v", err)
	}
	ir, err := tr.Add(context.Background(), TestActor, abs, name, true)
	if err != nil {
		t.Fatalf("roots: add %s: %v", path, err)
	}
	return ir
}

// SetScanForTest sets the root's scan state outright (book count, last scan,
// enabled), as a fixture of HEAD's import_path row would.
func (tr *TestRoots) SetScanForTest(t testing.TB, n int, st ScanState) {
	t.Helper()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("roots: %v", err)
	}
	tr.rows.set(string(scanKey(RootIDFor(n))), raw)
}

// memConfigForTest is core.library.roots in memory: the one key the Writer reads
// and writes, and library's ConfigSource. reload runs after every write.
type memConfigForTest struct {
	mu     sync.Mutex
	val    json.RawMessage
	reload func(ctx context.Context, specs []library.RootSpec) error
}

func (c *memConfigForTest) raw() json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.val)
}

func (c *memConfigForTest) Lookup(p coreconfig.Path) (coreconfig.KeyState, bool) {
	if p != KeyRoots {
		// library reads its other keys (mappings, protected paths) through the
		// same source: registered and unset.
		return coreconfig.KeyState{Path: p}, strings.HasPrefix(string(p), "core.library.")
	}
	return coreconfig.KeyState{Path: p, Effective: c.raw()}, true
}

func (c *memConfigForTest) Apply(ctx context.Context, p coreconfig.Patch, a coreconfig.Actor) (coreconfig.Result, error) {
	v, ok := p.Set[KeyRoots]
	if !ok {
		return coreconfig.Result{}, nil
	}
	// core.library.roots is protect admin (core/kernel/core_sections.go):
	// config refuses an actor that is not an interactive admin, and so does
	// the test store, so a caller that writes as the wrong actor fails here.
	if !a.Interactive || a.Can == nil || !a.Can("core:admin") {
		return coreconfig.Result{}, &coreconfig.ProtectedError{Path: KeyRoots, Need: coreconfig.ProtectAdmin}
	}
	specs, err := DecodeRoots(v)
	if err != nil {
		return coreconfig.Result{}, err
	}
	c.mu.Lock()
	c.val = slices.Clone(v)
	c.mu.Unlock()
	if c.reload != nil {
		if err := c.reload(ctx, specs); err != nil {
			return coreconfig.Result{}, err
		}
	}
	return coreconfig.Result{Applied: []coreconfig.Path{KeyRoots}}, nil
}

// memRowsForTest is the rootscan rows in memory.
type memRowsForTest struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (r *memRowsForTest) set(k string, v []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[k] = slices.Clone(v)
}

func (r *memRowsForTest) Get(_ context.Context, key []byte) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.m[string(key)]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return slices.Clone(v), nil
}

func (r *memRowsForTest) Set(_ context.Context, key, value []byte) error {
	r.set(string(key), value)
	return nil
}

func (r *memRowsForTest) Delete(_ context.Context, key []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, string(key))
	return nil
}

func (r *memRowsForTest) Scan(_ context.Context, o storage.ScanOptions) iter.Seq2[storage.KV, error] {
	r.mu.Lock()
	var kvs []storage.KV
	for k, v := range r.m {
		if (o.Start == nil || bytes.Compare([]byte(k), o.Start) >= 0) && (o.End == nil || bytes.Compare([]byte(k), o.End) < 0) {
			kvs = append(kvs, storage.KV{Key: []byte(k), Value: slices.Clone(v)})
		}
	}
	r.mu.Unlock()
	slices.SortFunc(kvs, func(a, b storage.KV) int { return bytes.Compare(a.Key, b.Key) })
	return func(yield func(storage.KV, error) bool) {
		for _, kv := range kvs {
			if !yield(kv, nil) {
				return
			}
		}
	}
}

var (
	_ ConfigStore = (*memConfigForTest)(nil)
	_ Rows        = (*memRowsForTest)(nil)
)

// FailListForTest makes every read of the service fail with err, as an
// unreadable store made HEAD's GetAllImportPaths fail.
func (tr *TestRoots) FailListForTest(err error) *TestRoots {
	return tr.OnListForTest(func() error { return err })
}

// OnListForTest runs fn before every List of the service; a non-nil answer
// fails that List, as a store read that failed made HEAD's GetAllImportPaths
// fail. A test counts reads, or fails some and not others, with it. nil
// removes the hook.
func (tr *TestRoots) OnListForTest(fn func() error) *TestRoots {
	tr.listHook = fn
	return tr
}

// SeedForTest installs a test service holding entries, each an import root
// with HEAD's import-path fields: ID (0 takes the next free n), Path (made
// absolute), Name (the root ID when empty), Enabled, CreatedAt, LastScan and
// BookCount, which land in its rootscan row. It is the replacement for a
// fixture that stubbed GetAllImportPaths or created import_path rows.
func SeedForTest(t testing.TB, entries ...ImportRoot) *TestRoots {
	t.Helper()
	tr := InstallForTest(t)
	for _, e := range entries {
		tr.SeedOneForTest(t, e)
	}
	return tr
}

// SeedOneForTest adds one import root as SeedForTest does and returns it as
// the service lists it.
func (tr *TestRoots) SeedOneForTest(t testing.TB, e ImportRoot) ImportRoot {
	t.Helper()
	ctx := context.Background()
	n := e.ID
	if n == 0 {
		next, err := tr.reader.NextImportN(ctx)
		if err != nil {
			t.Fatalf("roots: %v", err)
		}
		n = next
	}
	abs, err := filepath.Abs(e.Path)
	if err != nil {
		t.Fatalf("roots: %v", err)
	}
	name := e.Name
	if name == "" {
		name = string(RootIDFor(n))
	}
	if err := tr.writer.AddImportRoot(ctx, TestActor, n, abs, name, e.Enabled); err != nil {
		t.Fatalf("roots: seed %s: %v", e.Path, err)
	}
	created := e.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	raw, err := json.Marshal(ScanState{Enabled: e.Enabled, CreatedAt: created, LastScan: e.LastScan, BookCount: e.BookCount})
	if err != nil {
		t.Fatalf("roots: %v", err)
	}
	tr.rows.set(string(scanKey(RootIDFor(n))), raw)
	ir, err := tr.reader.ImportRootByLegacyID(ctx, n)
	if err != nil {
		t.Fatalf("roots: seeded %s not listed: %v", e.Path, err)
	}
	return ir
}

// AddImportRootForTest adds an enabled import root at path to the installed
// test service, installing one first when the installed service is not a
// test service: the replacement for a fixture's CreateImportPath. Returns the
// root as listed.
func AddImportRootForTest(t testing.TB, path, name string) ImportRoot {
	t.Helper()
	return EnsureForTest(t).AddForTest(t, path, name)
}

// EnsureForTest is the installed test service, installing one when the
// installed service is not a test service.
func EnsureForTest(t testing.TB) *TestRoots {
	t.Helper()
	if tr := testInstalled.Load(); tr != nil && Installed() == tr.Service {
		return tr
	}
	tr := InstallForTest(t)
	return tr
}

var testInstalled atomic.Pointer[TestRoots]
