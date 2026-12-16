// file: core/internal/cmd/coredoc/main.go
// guid: 8e2f6a14-3b7c-4d59-b1e0-9c4a7f2d6e83

// Command coredoc writes core's generated reference (12 SC6): every config
// key, permission, storage owner, task kind, event topic, metric family and
// route core registers, one Markdown file each under core/docs/reference/.
//
// It boots core in process with zero modules and every core switch on
// (identity, tasks, integrations, backup and a shipped updater whose mode is
// off), over an in-memory store and a temporary state directory, then reads
// the registries back through kernel.Contributions. Nothing listens, nothing
// runs, and no network call is made.
//
//	go run ./internal/cmd/coredoc          # rewrite core/docs/reference/
//	go run ./internal/cmd/coredoc -check   # exit 1 when the files differ
//
// Run it from the core module root (make -C core coredoc, coredoc-check).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/updater/github"
)

// refDir is the reference directory, relative to the core module root.
const refDir = "docs/reference"

func main() {
	check := flag.Bool("check", false, "compare instead of write; exit 1 when the reference is stale")
	dir := flag.String("dir", refDir, "the reference directory")
	flag.Parse()
	if err := run(context.Background(), *dir, *check, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "coredoc:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, dir string, check bool, out io.Writer) error {
	stateDir, err := os.MkdirTemp("", "coredoc-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stateDir) }()
	c, err := contributions(ctx, stateDir)
	if err != nil {
		return err
	}
	files := render(c, stateDir)
	if check {
		return compare(dir, files, out)
	}
	return write(dir, files, out)
}

// contributions boots core with zero modules and reads its registries.
// stateDir is the boot's temporary state directory, which the caller removes.
func contributions(ctx context.Context, stateDir string) (_ kernel.Contributions, err error) {
	mem := vfs.NewMem()
	mem.TestingSetDiskUsage(vfs.DiskUsage{AvailBytes: 1 << 40, TotalBytes: 1 << 41, UsedBytes: 1 << 40})

	var rows []tasks.StartCoRequirement
	for _, k := range app.CoreTaskKinds() {
		rows = append(rows, tasks.StartCoRequirement{Kind: k, None: "coredoc: the reference app floors no kind"})
	}
	var k *kernel.Kernel
	ctx = bootseam.With(ctx, &bootseam.Seams{Built: func(v any) { k, _ = v.(*kernel.Kernel) }})
	a, err := app.New(ctx, app.Options{
		AppID:                   "app",
		DisplayName:             "App",
		Version:                 "0.0.0",
		StateDir:                stateDir,
		Args:                    []string{},
		Env:                     []string{},
		Logger:                  slog.New(slog.DiscardHandler),
		StorageFS:               storage.FSOf(mem),
		IdentityBoot:            true,
		TasksBoot:               true,
		IntegrationsBoot:        true,
		BackupBoot:              true,
		TaskStartCoRequirements: rows,
		Updater: &updater.Options{
			AppID: "app", BinaryName: "app", DefaultMode: updater.ModeOff,
			Source: github.New("example", "app"),
		},
	})
	if err != nil {
		return kernel.Contributions{}, fmt.Errorf("boot: %w", err)
	}
	defer func() { err = errors.Join(err, a.Close(context.Background())) }()
	if k == nil {
		return kernel.Contributions{}, errors.New("app.New did not hand coredoc its kernel (bootseam.Seams.Built)")
	}
	return k.Contributions(), nil
}

// write replaces the reference with files, removing generated files it no
// longer produces.
func write(dir string, files map[string][]byte, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	stale, err := existing(dir)
	if err != nil {
		return err
	}
	for _, name := range stale {
		if _, ok := files[name]; !ok {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "coredoc: wrote %d files to %s\n", len(files), dir)
	return err
}

// compare reports every file that differs, is missing or is extra.
func compare(dir string, files map[string][]byte, out io.Writer) error {
	var bad []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		got, err := os.ReadFile(filepath.Join(dir, name))
		switch {
		case errors.Is(err, os.ErrNotExist):
			bad = append(bad, name+" is missing")
		case err != nil:
			return err
		case !bytes.Equal(got, files[name]):
			bad = append(bad, name+" differs from what core registers")
		}
	}
	have, err := existing(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range have {
		if _, ok := files[name]; !ok {
			bad = append(bad, name+" is no longer generated")
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the reference is stale (run `make -C core coredoc` and commit the result):\n  %s/%s",
			dir, strings.Join(bad, "\n  "+dir+"/"))
	}
	_, err = fmt.Fprintf(out, "coredoc: %s matches what core registers (%d files)\n", dir, len(files))
	return err
}

// existing lists the generated files in dir (every *.md coredoc owns).
func existing(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".md" {
			out = append(out, e.Name())
		}
	}
	return out, nil
}
