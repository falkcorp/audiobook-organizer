// file: core/app/offline_open.go
// version: 1.0.3
// guid: 03c6ad3e-f450-45b0-af00-36a0b6576dd6
// last-edited: 2026-11-19

package app

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/module"
)

// OpenOffline is kernel.OpenOffline under the app's identity (06 §6.4.6;
// R7-4, DATA7-11): the guard-aware open an app's offline subcommands use
// instead of opening the store themselves. It refuses a staged or in-flight
// swap, an empty store and a store a serve boot would migrate, and every
// store a serve boot refuses. readOnly opens Pebble read-only and writes
// nothing. Logs go to standard error: standard output is the command's.
func OpenOffline(ctx context.Context, opts Options, readOnly bool, mods ...module.Module) (*Offline, error) {
	c, err := offlineConfig(ctx, opts, mods, readWriteOwner(readOnly), readOnly)
	if err != nil {
		return nil, err
	}
	o, err := kernel.OpenOffline(ctx, c, readOnly)
	if err != nil {
		return nil, err
	}
	return &Offline{o: o}, nil
}

// Offline is one offline open. Storage returns a module's handles as P4c
// builds them. Close commits the session's last batch and closes storage.
type Offline struct{ o *kernel.Offline }

// Storage is module id's StorageHandles.
func (o *Offline) Storage(id module.ID) (module.StorageHandles, error) { return o.o.Storage(id) }

// Close closes the store, once.
func (o *Offline) Close() error { return o.o.Close() }

// offlineConfig is the kernel's view of opts for an offline command: New's,
// with the store path and the state directory, the R1 swap seams, and logs
// on standard error instead of the service's stream or file. owner is
// kernel.ResolveStorage's: the command's name, as the kernel's own
// storage.RefuseNotStateDirOwner check reports it, for a command that writes
// the store or the state directory, "" for a read-only one or a dry run.
// readOnly is the command's Command.ReadOnly for its arguments: such an open
// creates no state directory (resolveOffline).
func offlineConfig(ctx context.Context, opts Options, mods []module.Module, owner string, readOnly bool) (kernel.Config, error) {
	c, err := kernelConfig(opts, mods)
	if err != nil {
		return kernel.Config{}, err
	}
	c.StorageFS = opts.StorageFS
	if c.StoragePath, c.StateDir, err = resolveOffline(ctx, c, owner, readOnly); err != nil {
		return kernel.Config{}, err
	}
	if c.WantsStore() {
		if c.StorageClaimsShadow, err = claimsShadow(opts); err != nil {
			return kernel.Config{}, err
		}
		c.StorageStateFiles = opts.StorageStateFiles
	}
	if opts.Logger == nil {
		c.LogOutput = os.Stderr
		if c.Log != nil && c.Log.Output == "file" {
			c.Log.Output = "stderr"
		}
	}
	c.Listen = nil
	c.BeforeSwap, c.ArchiveExtract = opts.R1BeforeSwap, opts.R1ArchiveExtract
	if c.ArchiveExtract == nil {
		c.ArchiveExtract = backup.ExtractStore
	}
	return c, nil
}

// parseFlags parses args into fl as storage prune-checkpoints parses its
// own: the flag package writes nothing, a parse error is returned with the
// command's name, an argument is refused, and -h/--help writes the usage
// line, long and the flag defaults to stdout (help is true, and a failed
// write is the error).
func parseFlags(fl *flag.FlagSet, args []string, stdout io.Writer, usage, long string) (help bool, err error) {
	fl.SetOutput(io.Discard)
	fl.Usage = func() {}
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			var defaults bytes.Buffer
			fl.SetOutput(&defaults)
			fl.PrintDefaults()
			_, err := fmt.Fprintf(stdout, "Usage: %s\n\n%s\n\nFlags:\n%s", usage, long, defaults.String())
			return true, err
		}
		return false, fmt.Errorf("%s: %w", fl.Name(), err)
	}
	if fl.NArg() > 0 {
		return false, fmt.Errorf("%s: unexpected arguments %q", fl.Name(), fl.Args())
	}
	return false, nil
}

// absPath is p made absolute, "" for "".
func absPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	return filepath.Abs(p)
}

// ResolveStorage is the store path and the state directory a boot of mods
// over opts opens, resolved before anything boots (05-config section 1.7, step
// 0): the ones kernel.ResolveStorage reads over the operator layers (the
// environment, opts.ConfigFlags and the operator file), so an app that must
// name the store before New (its state-file table, its swap check) agrees with
// the boot by construction, not by re-deriving the rule. Both are "" for mods
// that declare no storage. It creates the state directory when it is absent,
// as the boot would. owner is the offline commands' (see offlineConfig): ""
// for a boot, which checks nothing before it creates.
func ResolveStorage(ctx context.Context, opts Options, mods []module.Module, owner string) (dbPath, stateDir string, err error) {
	c, err := kernelConfig(opts, mods)
	if err != nil {
		return "", "", err
	}
	return kernel.ResolveStorage(ctx, c, owner)
}

// ResolveStorageReadOnly is ResolveStorage for an app whose command only
// reads the store (kernel.ResolveStorageReadOnly): it creates no state
// directory and refuses where none exists, so an app that names the store
// before a read-only command's open creates nothing the open would not.
func ResolveStorageReadOnly(ctx context.Context, opts Options, mods []module.Module) (dbPath, stateDir string, err error) {
	c, err := kernelConfig(opts, mods)
	if err != nil {
		return "", "", err
	}
	return kernel.ResolveStorageReadOnly(ctx, c)
}

// LookupStorage is the store path and the state directory ResolveStorage
// names, creating nothing and refusing nothing of its own
// (kernel.LookupStorage): for an app that only needs the path, after its
// command has resolved the storage the way its open will.
func LookupStorage(ctx context.Context, opts Options, mods []module.Module) (dbPath, stateDir string, err error) {
	c, err := kernelConfig(opts, mods)
	if err != nil {
		return "", "", err
	}
	return kernel.LookupStorage(ctx, c)
}

// resolveOffline is kernel.ResolveStorage for an offline command, the one
// place each command's open mode passes through: owner is "" for a read-only
// open and the command's name for one that writes (see offlineConfig). It
// reports owner to the context's test seam (bootseam.OfflineResolved), which
// is how a test pins that Command.ReadOnly declares the mode each command
// already opens with.
//
// A read-only open (readOnly) resolves through kernel.ResolveStorageReadOnly:
// it creates no state directory, and refuses where none exists.
func resolveOffline(ctx context.Context, c kernel.Config, owner string, readOnly bool) (dbPath, stateDir string, err error) {
	bootseam.OfflineResolved(ctx, owner)
	if readOnly {
		return kernel.ResolveStorageReadOnly(ctx, c)
	}
	return kernel.ResolveStorage(ctx, c, owner)
}

// readWriteOwner is offlineConfig's owner for an open that writes only when
// it is not read-only: the kernel's own check's name for it.
func readWriteOwner(readOnly bool) string {
	if readOnly {
		return ""
	}
	return "a read-write offline open"
}
