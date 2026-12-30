// file: internal/scanner/import_layouts_test.go
// guid: d84ab1de-a5b4-4502-9467-93f8c72b8f93

package scanner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// layoutFileSize keeps an MP3 small: its duration reader walks every byte of a
// file with no audio frames in it.
const layoutFileSize = 4096

// layoutFile is one file of an import layout: its path under the import root
// and what its tags say.
type layoutFile struct {
	path                        string
	title, artist, album, track string
	series, number              string // the SERIES and SERIES_INDEX tags
	sec                         int
	size                        int64  // corpusFileSize when 0
	audioOf                     string // the path whose audio it holds, its own when ""
}

// id3Tags is an ID3v2.3 tag holding f's non-empty tags, nil when it has none.
func id3Tags(f layoutFile) []byte {
	var body []byte
	for _, t := range [][2]string{{"TIT2", f.title}, {"TPE1", f.artist}, {"TALB", f.album}, {"TRCK", f.track},
		{"TXXX", "SERIES\x00" + f.series}, {"TXXX", "SERIES_INDEX\x00" + f.number}} {
		if t[1] == "" || strings.HasSuffix(t[1], "\x00") {
			continue
		}
		frame := make([]byte, 11, 11+len(t[1])) // header, then encoding 0
		copy(frame, t[0])
		binary.BigEndian.PutUint32(frame[4:], uint32(1+len(t[1])))
		body = append(body, append(frame, t[1]...)...)
	}
	if body == nil {
		return nil
	}
	n := len(body)
	return append([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 127), byte(n >> 14 & 127), byte(n >> 7 & 127), byte(n & 127)}, body...)
}

// layoutImport is an empty library and an import folder to lay files out in.
type layoutImport struct {
	t     *testing.T
	store *database.PebbleStore
	root  string
	secs  map[string]int
}

func newLayoutImport(t *testing.T) *layoutImport {
	t.Helper()
	store, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	store.WaitForWarmup()
	useScannerStore(t, store)
	old := config.Get().SupportedExtensions
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.SupportedExtensions = old }) })
	config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3", ".m4b"} })
	ignoreMissingAudio(t)
	// What stands for the audio follows the tags.
	t.Cleanup(organizer.SetLateAudioHashForTesting(func(_ context.Context, path string) (string, error) {
		data, err := os.ReadFile(path)
		_, audio, _ := bytes.Cut(data, []byte("audio of "))
		return string(bytes.TrimRight(audio, "\x00")), err
	}))
	li := &layoutImport{t: t, store: store, root: filepath.Join(t.TempDir(), "import"), secs: map[string]int{}}
	stubChapterDurations(t, 0, li.secs)
	return li
}

func (li *layoutImport) add(files ...layoutFile) {
	li.t.Helper()
	for _, f := range files {
		p := filepath.Join(li.root, f.path)
		require.NoError(li.t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(li.t, os.WriteFile(p, append(id3Tags(f), "audio of "+cmp.Or(f.audioOf, f.path)...), 0o644))
		size := f.size
		if size == 0 {
			size = layoutFileSize
		}
		require.NoError(li.t, os.Truncate(p, size))
		li.secs[p] = f.sec
	}
}

// scan runs one scan of the import folder: a walk of the whole tree, or, with
// perFolder, one queued folder at a time, the way the pending queue does.
func (li *layoutImport) scan(perFolder bool) {
	li.t.Helper()
	ctx, folders := context.Background(), []string{li.root}
	if perFolder {
		ctx, folders = context.WithValue(ctx, pendingDirectOnly{}, true), nil
		for p := range li.secs {
			folders = append(folders, filepath.Dir(p))
		}
		slices.Sort(folders)
		folders = slices.Compact(folders)
	}
	for _, f := range folders {
		books, err := ScanDirectoryParallel(ctx, f, 2, logger.New("test"))
		require.NoError(li.t, err)
		require.NoError(li.t, ProcessBooksParallel(ctx, books, 2, nil, logger.New("test")))
	}
}

// layoutBook is what a scan stored: the title, the author, and the files in
// play order as "disc.track name", relative to the import folder.
type layoutBook struct {
	Title, Author string
	Files         []string
}

func (li *layoutImport) books() []layoutBook {
	li.t.Helper()
	all, err := li.store.GetAllBooksCore(0, 0)
	require.NoError(li.t, err)
	var out []layoutBook
	for _, b := range all {
		rows, err := li.store.GetBookFiles(b.ID)
		require.NoError(li.t, err)
		database.SortBookFilesForPlay(rows)
		lb := layoutBook{Title: b.Title}
		if b.AuthorID != nil {
			a, err := li.store.GetAuthorByID(*b.AuthorID)
			require.NoError(li.t, err)
			lb.Author = a.Name
		}
		for _, r := range rows {
			rel, err := filepath.Rel(li.root, r.FilePath)
			require.NoError(li.t, err)
			lb.Files = append(lb.Files, strconv.Itoa(r.DiscNumber)+"."+strconv.Itoa(r.TrackNumber)+" "+rel)
		}
		out = append(out, lb)
	}
	slices.SortFunc(out, func(a, b layoutBook) int { return slices.Compare(a.Files, b.Files) })
	return out
}

// bothScans runs f for a whole-tree scan and for a folder-at-a-time one.
func bothScans(t *testing.T, name string, f func(t *testing.T, perFolder bool)) {
	t.Run(name+"/tree", func(t *testing.T) { f(t, false) })
	t.Run(name+"/queued folders", func(t *testing.T) { f(t, true) })
}
