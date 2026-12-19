// file: internal/organizer/library_clone.go
// guid: ce0b2528-7016-47e2-b4f2-dbceb9a44449

package organizer

import (
	"fmt"
	"os"
	"path/filepath"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// CloneFile fixes the destination and its ownership before the first write.
// Apply must never turn an exclusive create into an unrecorded adoption.
type CloneFile struct {
	Source           database.BookFile
	Destination      string
	Adopted          bool
	srcInfo, dstInfo os.FileInfo
}

// SafeCloneDestination checks both the destination spelling and the parent
// on disk. A library folder may itself be a symlink into the iTunes tree.
func SafeCloneDestination(dst, root string) bool {
	if !pathutil.IsUnderRoot(root, dst) || pathutil.UnderFrozenITunesTree(dst) {
		return false
	}
	base, err := pathutil.ResolveExistingPrefix(root)
	if err != nil {
		return false
	}
	dir, err := pathutil.ResolveExistingPrefix(filepath.Dir(dst))
	if err != nil {
		return false
	}
	resolved := filepath.Join(dir, filepath.Base(dst))
	return pathutil.IsUnderRoot(base, resolved) && !pathutil.UnderFrozenITunesTree(resolved)
}

// PlanCloneFiles resolves occupied paths without changing any files. Compare
// whole files even for large books, where the row digest samples only the ends.
func PlanCloneFiles(files []database.BookFile, paths []string, root string) ([]CloneFile, error) {
	if len(files) == 0 || len(files) != len(paths) {
		return nil, fmt.Errorf("clone: %d files for %d paths", len(files), len(paths))
	}
	plan := make([]CloneFile, len(files))
	used := map[string]bool{}
	sources := map[string]bool{}
	for i, f := range files {
		if sources[f.FilePath] {
			return nil, fmt.Errorf("duplicate source path in clone: %s", f.FilePath)
		}
		sources[f.FilePath] = true
		dst := filepath.Clean(paths[i])
		if !SafeCloneDestination(dst, root) {
			return nil, fmt.Errorf("unsafe clone destination %s", dst)
		}
		src, err := os.Stat(f.FilePath)
		if err != nil {
			return nil, err
		}
		if !src.Mode().IsRegular() {
			return nil, fmt.Errorf("not a regular file: %s", f.FilePath)
		}
		cf := CloneFile{Source: f, Destination: dst, srcInfo: src}
		other, err := os.Lstat(dst)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if other != nil && other.Mode().IsRegular() && !used[dst] && src.Size() == other.Size() && !os.SameFile(src, other) {
			a, as, err := fileops.ComputeFileHashAndSize(f.FilePath)
			if err != nil {
				return nil, err
			}
			b, bs, err := fileops.ComputeFileHashAndSize(dst)
			if err != nil {
				return nil, err
			}
			if a == b && as == bs {
				cf.Adopted, cf.dstInfo = true, other
			}
		}
		if !cf.Adopted && (other != nil || used[dst]) {
			cf.Destination, err = nextUnreservedTargetPath(dst, used)
			if err != nil {
				return nil, err
			}
		}
		used[cf.Destination] = true
		plan[i] = cf
	}
	return plan, nil
}

func unchangedCloneFile(path string, planned os.FileInfo) bool {
	now, err := os.Lstat(path)
	return err == nil && planned != nil && os.SameFile(now, planned) && now.Size() == planned.Size() && now.ModTime().Equal(planned.ModTime())
}

// LandCloneFiles runs an exact plan. Only successful exclusive reflinks
// enter Created, the cleanup list shared with CreateOrganizedVersion.
func LandCloneFiles(plan []CloneFile, reflink func(string, string) error, log logger.Logger) (*Landing, error) {
	if len(plan) == 0 {
		return nil, fmt.Errorf("empty clone plan")
	}
	l := &Landing{Path: plan[0].Destination, cloneSources: map[string]string{}}
	if len(plan) > 1 {
		l.Path = filepath.Dir(l.Path)
		l.Files = map[string]string{}
	}
	for _, f := range plan {
		src, dst := f.Source.FilePath, f.Destination
		if !SafeCloneDestination(dst, libroot.Dir()) || !unchangedCloneFile(src, f.srcInfo) || (f.Adopted && !unchangedCloneFile(dst, f.dstInfo)) {
			RemoveCreated(l, f.Source.BookID, log)
			return nil, fmt.Errorf("clone plan changed: %s to %s", src, dst)
		}
		if !f.Adopted {
			err := os.MkdirAll(filepath.Dir(dst), 0o755)
			if err == nil {
				err = reflink(src, dst)
			}
			if err != nil {
				RemoveCreated(l, f.Source.BookID, log)
				return nil, fmt.Errorf("reflink %s: %w", src, err)
			}
			l.Created = append(l.Created, dst)
		}
		if l.Files != nil {
			l.Files[src] = dst
		}
		l.cloneSources[f.Source.ID] = src
	}
	return l, nil
}
