// file: internal/transcode/publish.go
// guid: 6ecf73e6-94d4-477c-8873-78dc21f30bf0

package transcode

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	ulid "github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// scratchMark is in the name of every scratch file of a transcode.
// CleanupStaleTempFiles and internal/sweep recognise an orphan by it.
const scratchMark = "-transcode.tmp.m4b"

// linkFile is os.Link, replaced by tests of a filesystem without hardlinks.
var linkFile = os.Link

// checkAudioKept is audioutil.CheckNoAudioLost, replaced by tests whose fake
// ffmpeg writes no real audio.
var checkAudioKept = audioutil.CheckNoAudioLost

// scratchPath is a scratch file in dir for one run on book bookID. The name is
// unique to the run, so no run writes to or deletes another's, and starts with
// the book's id, so the book's next run can clear what a killed one left.
func scratchPath(dir, bookID string) string {
	return filepath.Join(dir, bookID+"-"+ulid.Make().String()+scratchMark)
}

// removeLeftoverScratch removes the scratch files in dir that a killed run on
// bookID left. The caller holds the book's lock (libraryTranscodeCore), so no
// other run on the book is writing one.
func removeLeftoverScratch(dir, bookID string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.WarnCtx(context.Background(), "transcode could not look for leftover scratch files", "dir", dir, "err", err)
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), bookID+"-") || !strings.Contains(e.Name(), scratchMark) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			logger.InfoCtx(context.Background(), "transcode removed a killed run's scratch file", "file", e.Name(), "dir", dir)
		}
	}
}

// publishOutput gives the finished scratch file tmp its final name and returns
// that name: planned, or the first free <planned>_copyN when planned is taken.
//
// It never replaces a file. A taken name is another book's audio, another
// edition's, or the very .m4b that was converted, and nothing about the name
// says which. Each name is claimed by an exclusive create (a hardlink, or an
// O_EXCL copy where the filesystem has none), so a file that appears between
// two attempts is kept as well. A stat followed by os.Rename would not do that.
func publishOutput(tmp, planned string) (string, error) {
	useLink := true
	for n := 0; ; {
		name := outputName(planned, n)
		var err error
		if useLink {
			err = linkFile(tmp, name)
			if err != nil && !errors.Is(err, fs.ErrExist) {
				logger.DebugCtx(context.Background(), "transcode hardlink refused, copying the output instead", "name", name, "err", err)
				useLink = false
				continue // same name, by copy
			}
		} else {
			err = fileops.CopyFileExclusive(tmp, name)
		}
		switch {
		case err == nil:
			if rerr := os.Remove(tmp); rerr != nil {
				logger.WarnCtx(context.Background(), "transcode could not remove its scratch file", "file", tmp, "err", rerr)
			}
			return name, nil
		case !errors.Is(err, fs.ErrExist):
			return "", err
		}
		n++
	}
}

// outputName is the nth name tried for an output planned at planned: planned
// itself, then organize's _copyN names.
func outputName(planned string, n int) string {
	if n == 0 {
		return planned
	}
	ext := filepath.Ext(planned)
	return strings.TrimSuffix(planned, ext) + "_copy" + strconv.Itoa(n) + ext
}

// IsOutputName reports whether path is a name publishOutput could have given an
// output planned at planned. It says nothing about who wrote the file there.
func IsOutputName(planned, path string) bool {
	if path == planned {
		return true
	}
	ext := filepath.Ext(planned)
	digits, ok := strings.CutPrefix(path, strings.TrimSuffix(planned, ext)+"_copy")
	if !ok {
		return false
	}
	digits, ok = strings.CutSuffix(digits, ext)
	if !ok {
		return false
	}
	n, err := strconv.Atoi(digits)
	return err == nil && n > 0 && outputName(planned, n) == path
}
