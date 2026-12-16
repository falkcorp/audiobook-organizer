// file: internal/books/legacy_file_cleanup.go
// guid: 5b0e7c3a-2f91-4d68-a4e7-93c1d6b8f025

package books

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/module"
)

// The crash-matrix labels of legacy-file-cleanup's two writers (06 §6.5.1's
// writer table, "Run 2 (R3+)"; 05-storage §5S.3.8).
const (
	legacyKeyLabel   = "books.legacy-file-cleanup.encryption_key"
	legacyIndexLabel = "books.legacy-file-cleanup.library_bleve"
)

// legacyIndexName is HEAD's Bleve index directory, which the F7-09 flip
// stopped writing (books' index is core's, <db parent>/index/books/books.bleve);
// legacyIndexMarker is the rebuild marker HEAD kept beside it.
const (
	legacyIndexName   = "library.bleve"
	legacyIndexMarker = legacyIndexName + ".rebuilding"
)

// legacyCleanup is what the legacy-file-cleanup start hook deletes and with
// what. stateDir is core.paths.state_dir; dbPath the store core opened. Both
// are the roots Deps.State confines a deletion to.
type legacyCleanup struct {
	state            module.StateFS
	keyringExported  func() bool
	stateDir, dbPath string
	log              *slog.Logger
}

// legacyCleanupHook is books' start-hook step legacy-file-cleanup (R3-03;
// 05-storage §5S.3.8; 06 §6.5.2 start order step 2). At every boot it
// deletes what HEAD left that nothing reads since R3:
//
//   - HEAD's settings key, .encryption_key, where HEAD's boot read it: the
//     state directory, and the store's directory (HEAD's <root_dir>/.appdata,
//     where production's key sat until 2026-09-09). Only once core's keyring is
//     exported (Deps.SecretsKeyringExported): while core.secrets raises
//     secrets_keyring_not_exported the key is kept, logged, and retried at the
//     next boot, so the host never loses its only local copy of a key before
//     the keyring that replaced it has an off-host copy.
//   - HEAD's library.bleve and its .rebuilding marker, in the store's
//     directory and in the state directory (an install whose search index path
//     sat there), whatever the keyring says.
//
// Every deletion goes through Deps.State under its crash label, so the boot
// crash matrix breaks it. An absent file is done. The hook never fails the
// boot: an I/O error is logged and the next boot retries it.
func legacyCleanupHook(c legacyCleanup) module.Hook {
	return module.Hook{
		Name:  string(ID) + ".legacy-file-cleanup",
		Start: func(ctx context.Context) error { c.run(ctx); return nil },
	}
}

// roots are the directories HEAD's files may sit in, the store's first, with
// duplicates (a store whose directory is the state directory) dropped.
func (c legacyCleanup) roots() []string {
	var out []string
	for _, d := range []string{filepath.Dir(c.dbPath), c.stateDir} {
		if d == "" || d == "." || !filepath.IsAbs(d) {
			continue
		}
		d = filepath.Clean(d)
		if len(out) == 0 || out[0] != d {
			out = append(out, d)
		}
	}
	return out
}

func (c legacyCleanup) run(ctx context.Context) {
	for _, dir := range c.roots() {
		for _, p := range []string{filepath.Join(dir, legacyIndexName), filepath.Join(dir, legacyIndexMarker)} {
			present := c.exists(ctx, p)
			if c.remove(ctx, legacyIndexLabel, p, true) && present {
				c.log.Info("legacy-file-cleanup: deleted HEAD's search index file", "path", p)
			}
		}
	}
	exported := c.keyringExported != nil && c.keyringExported()
	for _, dir := range c.roots() {
		key := database.EncryptionKeyPath(dir)
		if !exported {
			if c.exists(ctx, key) {
				c.log.Info("legacy-file-cleanup: HEAD's settings key kept: core's keyring has not been exported (secrets_keyring_not_exported); the next boot after an export deletes it",
					"path", key)
			}
			continue
		}
		if c.remove(ctx, legacyKeyLabel, key, false) {
			c.log.Info("legacy-file-cleanup: deleted HEAD's settings key; the off-host .encryption_key taken before R2 is now the only copy",
				"path", key)
		}
	}
}

// remove deletes p (a tree when all) and reports whether the call succeeded
// (for RemoveAll, also over an absent tree).
// An absent path is done: RemoveAll succeeds on it and Remove answers
// fs.ErrNotExist, both with no labelled operation (module.StateFS).
func (c legacyCleanup) remove(ctx context.Context, label, p string, all bool) bool {
	var err error
	if all {
		err = c.state.RemoveAll(ctx, label, p)
	} else {
		err = c.state.Remove(ctx, label, p)
	}
	switch {
	case err == nil:
		return true
	case errors.Is(err, fs.ErrNotExist):
		return false
	default:
		c.log.Warn("legacy-file-cleanup: not deleted; the next boot retries", "path", p, "label", label, "err", err)
		return false
	}
}

// exists is a read-only probe for the "key kept" log line alone: the
// deletions need none. A probe error counts as present.
func (c legacyCleanup) exists(ctx context.Context, p string) bool {
	if ctx.Err() != nil {
		return false
	}
	_, err := os.Lstat(p)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}
