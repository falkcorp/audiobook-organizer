// file: internal/books/roots/config.go
// guid: 4a7d2e91-0c6b-4f3e-a85d-2b9f61c7e043

package roots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/storage"
)

// KeyRoots is the core key books' roots are stored in (05-library 5L.7).
const KeyRoots coreconfig.Path = "core.library.roots"

// Owner is the storage owner books' roots carry.
const Owner storage.Owner = "books"

// libraryQuarantine is the quarantine directory books keeps (HEAD's .failed),
// as M6 writes the books-library entry.
const libraryQuarantine = ".failed"

// ErrBadRootPath is a root path that is not absolute or holds a NUL.
var ErrBadRootPath = errors.New("roots: a root path must be an absolute path")

// ErrDuplicateRootPath is a new root on a path another root already has.
var ErrDuplicateRootPath = errors.New("roots: another root has that path")

// ConfigStore is the part of the core config store the writer uses: books'
// Deps.Config (or the appconfig Engine's store) satisfies it.
type ConfigStore interface {
	Lookup(p coreconfig.Path) (coreconfig.KeyState, bool)
	Apply(ctx context.Context, p coreconfig.Patch, a coreconfig.Actor) (coreconfig.Result, error)
}

// DecodeRoots is the stored core.library.roots list; empty JSON is no roots.
func DecodeRoots(raw json.RawMessage) ([]library.RootSpec, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var specs []library.RootSpec
	if err := json.Unmarshal(raw, &specs); err != nil {
		return nil, fmt.Errorf("roots: decoding %s: %w", KeyRoots, err)
	}
	return specs, nil
}

// CurrentRoots reads the effective core.library.roots list.
func CurrentRoots(acc ConfigStore) ([]library.RootSpec, error) {
	st, ok := acc.Lookup(KeyRoots)
	if !ok {
		return nil, fmt.Errorf("roots: %s is not registered", KeyRoots)
	}
	return DecodeRoots(st.Effective)
}

func validRootPath(p string) error {
	if strings.TrimSpace(p) == "" || strings.ContainsRune(p, 0) || !filepath.IsAbs(p) {
		return fmt.Errorf("%w: %q", ErrBadRootPath, p)
	}
	return nil
}

// WithLibraryRoot is specs with the books-library root at path: its Path
// replaced when the entry exists, a new entry shaped as M6 writes HEAD's
// root_dir otherwise. An empty path removes the entry (HEAD's blank root_dir
// was "no library root").
func WithLibraryRoot(specs []library.RootSpec, path string) ([]library.RootSpec, error) {
	out := slices.Clone(specs)
	i := slices.IndexFunc(out, func(s library.RootSpec) bool { return s.ID == BooksLibraryRoot })
	if strings.TrimSpace(path) == "" {
		if i >= 0 {
			out = slices.Delete(out, i, i+1)
		}
		return out, nil
	}
	if err := validRootPath(path); err != nil {
		return nil, err
	}
	if i >= 0 {
		out[i].Path = path
		return out, nil
	}
	return append(out, library.RootSpec{
		ID: BooksLibraryRoot, Path: path, Role: library.RoleLibrary, Owner: Owner,
		Watch: library.WatchOff, Sentinel: library.SentinelBootstrap, MinFree: 0,
		Quarantine: libraryQuarantine, AppDir: library.DefaultAppDir,
	}), nil
}

// WithImportRoot is specs with a new import root import-<n> at path, shaped as
// M6 writes HEAD's import paths: watched when enabled.
func WithImportRoot(specs []library.RootSpec, n int, path, name string, enabled bool) ([]library.RootSpec, error) {
	if err := validRootPath(path); err != nil {
		return nil, err
	}
	id := RootIDFor(n)
	clean := filepath.Clean(path)
	for _, s := range specs {
		if s.ID == id {
			return nil, fmt.Errorf("roots: %s already exists", id)
		}
		if filepath.Clean(s.Path) == clean {
			return nil, fmt.Errorf("%w (%s)", ErrDuplicateRootPath, s.ID)
		}
	}
	watch := library.WatchOff
	if enabled {
		watch = library.WatchAuto
	}
	return append(slices.Clone(specs), library.RootSpec{
		ID: id, Name: name, Path: path, Role: library.RoleImport, Owner: Owner,
		Watch: watch, Sentinel: library.SentinelBootstrap, MinFree: library.MinFreeDefault,
	}), nil
}

// WithoutRoot is specs without the root id, and whether it was there.
func WithoutRoot(specs []library.RootSpec, id library.RootID) ([]library.RootSpec, bool) {
	i := slices.IndexFunc(specs, func(s library.RootSpec) bool { return s.ID == id })
	if i < 0 {
		return specs, false
	}
	return slices.Delete(slices.Clone(specs), i, i+1), true
}

// RootsPatch is the patch that stores specs as core.library.roots.
func RootsPatch(specs []library.RootSpec) (coreconfig.Patch, error) {
	if specs == nil {
		specs = []library.RootSpec{}
	}
	raw, err := json.Marshal(specs)
	if err != nil {
		return coreconfig.Patch{}, fmt.Errorf("roots: encoding %s: %w", KeyRoots, err)
	}
	return coreconfig.Patch{Set: map[coreconfig.Path]json.RawMessage{KeyRoots: raw}}, nil
}

// Writer changes books' roots in core.library.roots (ruling R19): books, not
// the SPA, writes the key, and library's Bind reloads the registry on the
// commit.
type Writer struct {
	acc ConfigStore
}

// NewWriter is a Writer over acc.
func NewWriter(acc ConfigStore) *Writer { return &Writer{acc: acc} }

func (w *Writer) update(ctx context.Context, a coreconfig.Actor, f func([]library.RootSpec) ([]library.RootSpec, error)) error {
	if w == nil || w.acc == nil {
		return ErrNotInstalled
	}
	specs, err := CurrentRoots(w.acc)
	if err != nil {
		return err
	}
	next, err := f(specs)
	if err != nil {
		return err
	}
	p, err := RootsPatch(next)
	if err != nil {
		return err
	}
	_, err = w.acc.Apply(ctx, p, a)
	return err
}

// AddImportRoot stores a new import root import-<n>.
func (w *Writer) AddImportRoot(ctx context.Context, a coreconfig.Actor, n int, path, name string, enabled bool) error {
	return w.update(ctx, a, func(s []library.RootSpec) ([]library.RootSpec, error) {
		return WithImportRoot(s, n, path, name, enabled)
	})
}

// RemoveRoot deletes the root id; ErrNoSuchRoot when there is none.
func (w *Writer) RemoveRoot(ctx context.Context, a coreconfig.Actor, id library.RootID) error {
	return w.update(ctx, a, func(s []library.RootSpec) ([]library.RootSpec, error) {
		next, ok := WithoutRoot(s, id)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchRoot, id)
		}
		return next, nil
	})
}

// SetLibraryRoot points the books-library root at path (WithLibraryRoot).
func (w *Writer) SetLibraryRoot(ctx context.Context, a coreconfig.Actor, path string) error {
	return w.update(ctx, a, func(s []library.RootSpec) ([]library.RootSpec, error) {
		return WithLibraryRoot(s, path)
	})
}
