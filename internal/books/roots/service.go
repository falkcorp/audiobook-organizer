// file: internal/books/roots/service.go
// guid: 0b6f3c2a-8e41-4d97-b5a2-7f19c04e6d38

package roots

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/library"
)

// ErrNotInstalled is returned by a Service write when books has not installed
// one (a process that never booted books, or a bare unit test).
var ErrNotInstalled = errors.New("roots: no import-root service is installed")

// ErrDuplicatePath is an import root added on a path an import root already
// has (HEAD's CreateImportPath refused the same way).
var ErrDuplicatePath = errors.New("roots: an import root with that path already exists")

// Service is books' import roots as HEAD's ImportPathStore callers used them
// (ruling R19): the reads are Reader's, a scan's statistics are ScanStore's
// rootscan:<root ID> row, and an add or a remove writes core.library.roots
// through Writer. Every method is safe on a nil *Service: a read answers no
// roots and a write ErrNotInstalled, so a caller in a process that never
// booted books reads what HEAD read before any import path was added.
type Service struct {
	reader *Reader
	scans  *ScanStore
	writer *Writer
	// paths resolves a host path to the root it is under (books' Scope); nil
	// refuses every path.
	paths PathSource
	// listHook, when set, runs before every List and fails it with a non-nil
	// answer (tests only: TestRoots.FailListForTest, OnListForTest).
	listHook func() error
	// visible is how long an add or a remove waits for library's registry to
	// show it: core's Bind reloads the registry on its own goroutine after the
	// commit, and HEAD's caller listed the new path straight after creating it.
	visible time.Duration
}

// NewService builds a Service. An add or a remove names its writer: the
// request's actor (core.library.roots is protect admin, and the config
// commit's audit record names the request's user), never the process.
func NewService(r *Reader, s *ScanStore, w *Writer, paths PathSource) *Service {
	return &Service{reader: r, scans: s, writer: w, paths: paths, visible: 5 * time.Second}
}

// AllowedPath is the gate for a host path a request or a stored row names
// (HEAD's fileops.ValidateUserPath): the path, cleaned, when it is under a
// root books may read, and an error wrapping ErrPathNotAllowed otherwise. A
// nil Service refuses every path (fail closed).
func (s *Service) AllowedPath(abs string) (string, error) {
	if s == nil || s.paths == nil {
		if abs == "" {
			return "", errors.New("path is required")
		}
		return "", fmt.Errorf("%w: no library roots are registered", ErrPathNotAllowed)
	}
	if _, err := AllowedPath(s.paths, abs); err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

// StatAllowed gates abs as AllowedPath does and then stats it through its
// root's confined filesystem (library.RootFS), never os.Stat on the request's
// path: the cleaned path and its FileInfo, or an error wrapping
// ErrPathNotAllowed for a path under no root, or the stat's error (fs.ErrNotExist
// when nothing is there). A nil Service refuses every path (fail closed).
func (s *Service) StatAllowed(abs string) (string, fs.FileInfo, error) {
	if s == nil || s.paths == nil {
		_, err := s.AllowedPath(abs)
		return "", nil, err
	}
	p, err := AllowedPath(s.paths, abs)
	if err != nil {
		return "", nil, err
	}
	fsys, err := s.paths.FS(p.Root)
	if err != nil {
		return "", nil, err
	}
	fi, err := fsys.Stat(statName(p))
	if err != nil {
		return "", nil, err
	}
	return filepath.Clean(abs), fi, nil
}

// IsAllowed is AllowedPath as a bool.
func (s *Service) IsAllowed(abs string) bool {
	_, err := s.AllowedPath(abs)
	return err == nil
}

// Paths is the PathSource the service resolves through (books' Scope), nil on
// a nil Service: the exclusion marker calls (CreateExclusion,
// RemoveExclusion, Excluded) take it.
func (s *Service) Paths() PathSource {
	if s == nil {
		return nil
	}
	return s.paths
}

var installed atomic.Pointer[Service]

// Install makes s the process's import-root service and returns the func that
// puts the previous one back. Books installs it once per boot, beside the
// class-i readers; nil uninstalls.
func Install(s *Service) (restore func()) {
	prev := installed.Swap(s)
	return func() { installed.Store(prev) }
}

// Installed is the process's import-root service, nil when none is installed
// (every method of a nil Service is safe).
func Installed() *Service { return installed.Load() }

// List is every import root, sorted as HEAD sorted import paths. A nil
// Service lists none.
func (s *Service) List(ctx context.Context) ([]ImportRoot, error) {
	if s == nil {
		return nil, nil
	}
	if s.listHook != nil {
		if err := s.listHook(); err != nil {
			return nil, err
		}
	}
	return s.reader.ImportRoots(ctx)
}

// ByID is the import root HEAD numbered n; ErrNoSuchRoot when there is none.
func (s *Service) ByID(ctx context.Context, n int) (ImportRoot, error) {
	if s == nil {
		return ImportRoot{}, fmt.Errorf("%w: %s", ErrNoSuchRoot, RootIDFor(n))
	}
	return s.reader.ImportRootByLegacyID(ctx, n)
}

// ByRootID is the import root library registered as id; ErrNoSuchRoot when
// there is none.
func (s *Service) ByRootID(ctx context.Context, id library.RootID) (ImportRoot, error) {
	if s == nil {
		return ImportRoot{}, fmt.Errorf("%w: %s", ErrNoSuchRoot, id)
	}
	return s.reader.ImportRoot(ctx, id)
}

// Watcher builds the import roots' watcher (it replaced HEAD's
// internal/watcher.Supervisor): o's Source is books' Scope and its Desired
// Reader.WatchRoots, re-read on every reconcile so a root added, enabled or
// removed at runtime is picked up. The caller fills Handler and the tuning.
func (s *Service) Watcher(o WatcherOptions) (*Watcher, error) {
	if s == nil {
		return nil, ErrNotInstalled
	}
	src, ok := s.paths.(WatchSource)
	if !ok {
		return nil, errors.New("roots: the service's scope cannot watch")
	}
	o.Source = src
	o.Desired = s.reader.WatchRoots
	return NewWatcher(o)
}

// ByPath is the import root at path; ErrNoSuchRoot when there is none.
func (s *Service) ByPath(ctx context.Context, path string) (ImportRoot, error) {
	if s == nil {
		return ImportRoot{}, fmt.Errorf("%w: %s", ErrNoSuchRoot, path)
	}
	return s.reader.ImportRootByPath(ctx, path)
}

// Add registers a new import root import-<n> at path, n above every root and
// rootscan row, with its scan row created now and enabled as asked. A path an
// import root already has is refused with ErrDuplicatePath. actor is who
// writes core.library.roots: the request's (an admin-protected key, so a
// caller that is not an interactive admin is refused by config).
func (s *Service) Add(ctx context.Context, actor coreconfig.Actor, path, name string, enabled bool) (ImportRoot, error) {
	if s == nil {
		return ImportRoot{}, ErrNotInstalled
	}
	if _, err := s.reader.ImportRootByPath(ctx, path); err == nil {
		return ImportRoot{}, fmt.Errorf("%w: %s", ErrDuplicatePath, path)
	} else if !errors.Is(err, ErrNoSuchRoot) {
		return ImportRoot{}, err
	}
	n, err := s.reader.NextImportN(ctx)
	if err != nil {
		return ImportRoot{}, err
	}
	id := RootIDFor(n)
	// The scan row first: a row with no root is harmless (NextImportN counts
	// it, so its n is never handed out again), a root with no row reads as
	// never scanned with library's Enabled.
	if err := s.scans.Create(ctx, id); err != nil {
		return ImportRoot{}, err
	}
	if !enabled {
		if err := s.scans.SetEnabled(ctx, id, false); err != nil {
			return ImportRoot{}, err
		}
	}
	if err := s.writer.AddImportRoot(ctx, actor, n, path, name, enabled); err != nil {
		return ImportRoot{}, err
	}
	s.await(ctx, func(all []ImportRoot) bool {
		return slices.ContainsFunc(all, func(ir ImportRoot) bool { return ir.RootID == id })
	})
	if ir, err := s.reader.ImportRoot(ctx, id); err == nil {
		return ir, nil
	}
	// The registry has not shown it yet; answer what was stored.
	st, _, _ := s.scans.Get(ctx, id)
	return ImportRoot{ID: n, RootID: id, Path: filepath.Clean(path), Name: name, Enabled: enabled,
		CreatedAt: st.CreatedAt, HasScan: true}, nil
}

// Remove deletes the import root HEAD numbered n from core.library.roots and
// its scan row; ErrNoSuchRoot when no root has that ID. actor is who writes
// core.library.roots, as for Add.
func (s *Service) Remove(ctx context.Context, actor coreconfig.Actor, n int) error {
	if s == nil {
		return ErrNotInstalled
	}
	id := RootIDFor(n)
	if err := s.writer.RemoveRoot(ctx, actor, id); err != nil {
		return err
	}
	if err := s.scans.Delete(ctx, id); err != nil {
		return err
	}
	s.await(ctx, func(all []ImportRoot) bool {
		return !slices.ContainsFunc(all, func(ir ImportRoot) bool { return ir.RootID == id })
	})
	return nil
}

// RecordScan records a scan of the import root HEAD numbered n: its book count
// and when, the two fields HEAD's scanner and autoscan op wrote back.
func (s *Service) RecordScan(ctx context.Context, n int, bookCount int, at time.Time) error {
	if s == nil {
		return ErrNotInstalled
	}
	return s.scans.RecordScan(ctx, RootIDFor(n), bookCount, at)
}

// await polls the reader until ok holds of the import roots or the visible
// window ends; a reader error ends it early (the caller's next read reports
// it).
func (s *Service) await(ctx context.Context, ok func([]ImportRoot) bool) {
	deadline := time.Now().Add(s.visible)
	for {
		all, err := s.reader.ImportRoots(ctx)
		if err != nil || ok(all) || time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
