// file: internal/importer/folder_plan.go
// guid: 682a5cf5-606f-4177-a6c6-561a5536fdfc

package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// FolderPlan is the book ImportFolder would make of a folder now.
type FolderPlan struct {
	Folder string // resolved
	Files  []string
	Bytes  int64

	Title, Author, Series, Narrator string
	SeriesNumber                    int

	// Print stands for the files, their sizes and times (ImportFolderRequest.Expect).
	Print string
}

// PlanFolder makes the checks of ImportFolder that are quick and writes
// nothing. It does not read the files through: that one is damaged, or is a
// hard link to a file the library has, shows only when it is imported, which
// then refuses the folder before anything is created.
func (is *ImportService) PlanFolder(ctx context.Context, path string) (*FolderPlan, error) {
	absDir, realDir, err := openFolder(path)
	if err != nil {
		return nil, err
	}
	files, err := folderFiles(ctx, realDir, logger.New("importer"))
	if err != nil {
		return nil, err
	}
	if err := is.checkFolderUnclaimed(absDir, realDir, files, nil); err != nil {
		return nil, err
	}
	size, print, err := folderPrint(realDir, files)
	if err != nil {
		return nil, err
	}
	files, _ = scanner.GroupFolderFiles(ctx, files)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	meta, err := folderMeta(realDir, files)
	if err != nil {
		return nil, err
	}
	plan := &FolderPlan{Folder: realDir, Bytes: size, Print: print,
		Title: meta.Title, Author: meta.Artist, Series: meta.Series, SeriesNumber: meta.SeriesIndex, Narrator: meta.Narrator}
	for _, f := range files {
		plan.Files = append(plan.Files, filepath.Base(f))
	}
	return plan, nil
}

// folderPrint is the size of files and a print of the folder and of each
// file's name, size and time.
func folderPrint(realDir string, files []string) (size int64, print string, err error) {
	sum := sha256.New()
	sum.Write(fmt.Appendf(nil, "%q\n", realDir))
	for _, f := range slices.Sorted(slices.Values(files)) {
		info, err := os.Lstat(f)
		if err != nil {
			return 0, "", fmt.Errorf("could not stat %s: %w", filepath.Base(f), err)
		}
		size += info.Size()
		sum.Write(fmt.Appendf(nil, "%q %d %d\n", filepath.Base(f), info.Size(), info.ModTime().UnixNano()))
	}
	return size, hex.EncodeToString(sum.Sum(nil)), nil
}
