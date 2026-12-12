// file: internal/books/operator_config.go
// guid: 2c7e4a91-6f38-4b05-8d1a-9e3f5c0b7d26

package books

import (
	"sync/atomic"

	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"os"

	"github.com/falkcorp/audiobook-organizer/internal/books/appconfig"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/module"
)

// OperatorAppConfig is HEAD's flat Config as boot's operator layers alone give
// it (F3-07 slice 3): ABO's compiled defaults, the operator file, the
// environment and boot.Flags, loaded by core as a boot loads them
// (app.OperatorConfig) and projected through the rename table by the same
// Engine the books module installs, with no stored value. It opens no store,
// reads no boot record and creates no directory.
//
// It is what config.AppConfig holds before serve's Facade is installed and in
// every command that never boots the App (cmd's initConfig projects it). The
// class-i inputs (library roots, metadata sources, AI endpoints, plugins) are
// not Config fields since the F7-09 flip; the library root an operator layer
// names in core.library.roots (ABO_CORE_LIBRARY_ROOTS or the operator file) is
// OperatorLibraryRoot after this returns. A retired name
// that would refuse the boot refuses here, naming it, and so do the HEAD-era
// settings files ResolveBootPaths refuses.
func OperatorAppConfig(ctx context.Context, mod module.Module, boot BootInputs) (config.Config, error) {
	if err := RefuseOperatorLayers(boot.ConfigFile, os.Environ()); err != nil {
		return config.Config{}, err
	}
	return ProjectOperatorSettings(ctx, mod, boot)
}

// ProjectOperatorSettings is OperatorAppConfig after the refusals: core's load of
// the operator layers and the Engine's projection of them into HEAD's Config. It
// is the one body the boot's initConfig (through OperatorAppConfig) and config
// check both run, so a value this cannot project (a passthrough setting that is
// not a whole number, a malformed list) stops config check as it stops serve. The
// error names the variable or key and never the value. It does not run
// RefuseOperatorLayers: config check reports those refusals itself, joined, before
// calling this.
func ProjectOperatorSettings(ctx context.Context, mod module.Module, boot BootInputs) (_ config.Config, err error) {
	opts := bootOptions(boot)
	opts.CoreDefaults = coreDefaults
	acc, err := app.OperatorConfig(ctx, opts, []module.Module{mod})
	if err != nil {
		return config.Config{}, err
	}
	defer func() {
		// The projection is returned only if the accessor also closes: a
		// failed close is reported, not dropped (it never hides an earlier
		// error).
		if cerr := acc.Close(context.WithoutCancel(ctx)); cerr != nil && err == nil {
			err = fmt.Errorf("books: closing the operator settings: %w", cerr)
		}
	}()
	var dbPath string
	if ks, ok := acc.Lookup(storagePathKey); ok && len(ks.Effective) > 0 {
		if err := json.Unmarshal(ks.Effective, &dbPath); err != nil {
			return config.Config{}, fmt.Errorf("books: %s: %w", storagePathKey, err)
		}
	}
	eng := appconfig.New(acc, nil,
		appconfig.WithBase(func() config.Config { return appConfigBase(dbPath) }))
	if err := eng.Rebuild(ctx); err != nil {
		return config.Config{}, fmt.Errorf("books: projecting the operator settings: %w", err)
	}
	root := ""
	if st, ok := acc.Lookup(roots.KeyRoots); ok && st.LockedBy != "" {
		specs, err := roots.DecodeRoots(st.Effective)
		if err != nil {
			return config.Config{}, fmt.Errorf("books: %s (set by %s): %w", roots.KeyRoots, st.LockedBy, err)
		}
		for _, sp := range specs {
			if sp.ID == roots.BooksLibraryRoot {
				root = sp.Path
			}
		}
	}
	operatorLibraryRoot.Store(&root)
	return eng.Snapshot(), nil
}

// operatorLibraryRoot is the books-library root path the operator layers name,
// as the last ProjectOperatorSettings read it.
var operatorLibraryRoot atomic.Pointer[string]

// OperatorLibraryRoot is the library root the operator layers name in
// core.library.roots (the books-library entry), "" for none: what the last
// OperatorAppConfig or ProjectOperatorSettings found.
func OperatorLibraryRoot() string {
	if p := operatorLibraryRoot.Load(); p != nil {
		return *p
	}
	return ""
}

// storagePathKey is core.storage.path, the store the operator layers name ("" =
// step 0's default under the state directory, which this does not resolve:
// resolving creates the directory).
const storagePathKey = "core.storage.path"
