// file: internal/books/operator_config.go
// version: 0.1.0
// guid: 2c7e4a91-6f38-4b05-8d1a-9e3f5c0b7d26
// last-edited: 2026-11-20

package books

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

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
// fields only the store holds (the class-i residual: library roots, metadata
// sources, AI endpoints, plugins) are zero here, except a residual field an
// operator layer sets through its passthrough name (the Deluge connection)
// and the library root an operator layer names in core.library.roots
// (ABO_CORE_LIBRARY_ROOTS, which the projection overlays on root_dir and
// path_aliases), which are the operator's values, as the booted Facade has
// them. A retired name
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
func ProjectOperatorSettings(ctx context.Context, mod module.Module, boot BootInputs) (config.Config, error) {
	cfg, _, err := ProjectOperatorSettingsLocked(ctx, mod, boot)
	return cfg, err
}

// ProjectOperatorSettingsLocked is ProjectOperatorSettings and, with the
// projection, the settings an operator layer sets (Engine.Locks: HEAD setting
// name to the layer that sets it). config check judges the projection's
// problems for those settings alone (OperatorProblems).
func ProjectOperatorSettingsLocked(ctx context.Context, mod module.Module, boot BootInputs) (_ config.Config, _ map[string]string, err error) {
	opts := bootOptions(boot)
	opts.CoreDefaults = coreDefaults
	acc, err := app.OperatorConfig(ctx, opts, []module.Module{mod})
	if err != nil {
		return config.Config{}, nil, err
	}
	defer func() {
		// The projection is returned only if the accessor also closes: a
		// failed close is reported, not dropped (it never hides an earlier
		// error).
		if cerr := acc.Close(context.WithoutCancel(ctx)); cerr != nil && err == nil {
			err = fmt.Errorf("books: closing the operator settings: %w", cerr)
		}
	}()
	var dbPath, dbPathBy string
	if ks, ok := acc.Lookup(storagePathKey); ok && len(ks.Effective) > 0 {
		if err := json.Unmarshal(ks.Effective, &dbPath); err != nil {
			return config.Config{}, nil, fmt.Errorf("books: %s: %w", storagePathKey, err)
		}
		dbPathBy = ks.LockedBy
	}
	eng := appconfig.New(acc, nil,
		appconfig.WithBase(func() config.Config { return appConfigBase(dbPath) }),
		appconfig.WithResidual(operatorResidual{}))
	if err := eng.Rebuild(ctx); err != nil {
		return config.Config{}, nil, fmt.Errorf("books: projecting the operator settings: %w", err)
	}
	locks := eng.Locks()
	if dbPathBy != "" {
		// database_path reaches Config through the base (no row stores it), so the
		// Engine records no lock for it; the layer that names the store is the one
		// that sets it.
		locks["database_path"] = dbPathBy
	}
	return eng.Snapshot(), locks, nil
}

// storagePathKey is core.storage.path, the store the operator layers name ("" =
// step 0's default under the state directory, which this does not resolve:
// resolving creates the directory).
const storagePathKey = "core.storage.path"

// errOperatorResidualReadOnly is operatorResidual's refusal of a write.
var errOperatorResidualReadOnly = errors.New("books: the operator settings hold no stored values; a write needs the booted App")

// operatorResidual is the empty class-i store of an operator-only projection:
// nothing is stored, so every residual field is unset and the Engine overlays
// the operator values of the ones that have a passthrough name.
type operatorResidual struct{}

func (operatorResidual) Load(context.Context, []string) (map[string]json.RawMessage, error) {
	return map[string]json.RawMessage{}, nil
}

func (operatorResidual) Save(context.Context, map[string]json.RawMessage, []string) error {
	return errOperatorResidualReadOnly
}

func (operatorResidual) Redact(_ string, v json.RawMessage) json.RawMessage { return v }

// OperatorProblems is what the boot's config.NormalizeAndValidate would refuse
// ("invalid configuration"), restricted to the settings an operator layer sets
// (locks, from ProjectOperatorSettingsLocked): cfg is the operator layers alone,
// so a problem on a setting only the store holds, or one that needs a stored value
// beside the operator's, is not seen here and is judged at start. Each message
// leads with its setting's name (appconfig.ProblemHead), which decides whether
// that setting is one the operator sets: a name that is an ancestor or a
// descendant of a locked one counts (dedup.signals and its band rows).
//
// The messages are config.Problems' own. None can carry a secret field's value:
// the fields Problems reads are paths, names, numbers and patterns, and
// TestOperatorProblems_NeverFormatsASecretValue sets every secret field of
// Config and reads them.
func OperatorProblems(cfg config.Config, locks map[string]string) []string {
	// Problems reads the filesystem for the two path settings (it stats the parent
	// directory and, for database_path, creates and removes a probe file in it). A
	// path no operator layer sets is the default's, and is judged at start; it is
	// blanked here so config check does not touch the state directory for a setting
	// it is not judging. A path an operator does set is probed, as the start does.
	for head, field := range map[string]*string{"database_path": &cfg.DatabasePath, "playlist_dir": &cfg.PlaylistDir} {
		if _, set := locks[head]; !set {
			*field = ""
		}
	}
	var out []string
	for _, m := range cfg.Problems() {
		head := appconfig.ProblemHead(m)
		for locked := range locks {
			if headsRelated(head, locked) {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

// headsRelated reports whether two dotted setting names are the same or one is
// an ancestor of the other.
func headsRelated(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
}
