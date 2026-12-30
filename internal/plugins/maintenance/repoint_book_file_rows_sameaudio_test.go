// file: internal/plugins/maintenance/repoint_book_file_rows_sameaudio_test.go
// guid: 1a072abe-2369-4ee7-90a9-854faee0e2ba

package maintenance

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// rbfMP3 is a small MP3: an ID3v2 tag of tagLen bytes filled with fill, then
// MPEG-1 Layer III frames (128 kbit/s, 44.1 kHz: 417 bytes) carrying audio.
func rbfMP3(tagLen int, fill, audio byte) []byte {
	out := []byte{'I', 'D', '3', 3, 0, 0, 0, 0, byte(tagLen >> 7), byte(tagLen & 0x7f)}
	out = append(out, bytes.Repeat([]byte{fill}, tagLen)...)
	for range 40 {
		out = append(out, 0xFF, 0xFB, 0x90, 0x00)
		out = append(out, bytes.Repeat([]byte{audio}, 413)...)
	}
	return out
}

// newRBFITunesFixture is a book whose row plays a good file under books/itunes,
// while newPath holds library.
func newRBFITunesFixture(t *testing.T, itunes, library []byte) (rbfFixture, rbfRepoint, string) {
	t.Helper()
	f := newRBFFixture(t, int64(len(itunes)), "")
	path := filepath.Join(f.root, "books", "itunes", "Author", "01.mp3")
	writeRBFFile(t, path, itunes)
	writeRBFFile(t, f.newPath, library)
	_, err := f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error {
		r.FilePath, r.Missing, r.ITunesPath, r.FileHash = path, false, "file://localhost/01.mp3", "recorded-before-a-tag-edit"
		return nil
	})
	require.NoError(t, err)
	it := f.item()
	it.SameAudioCopy = true
	return f, it, path
}

func TestRepointSameAudio_LeavesITunesKeepsMeasurementsAndUndoes(t *testing.T) {
	for name, tc := range map[string]struct {
		library []byte
		proof   string
	}{
		"same bytes": {rbfMP3(20, 'a', 0x55), rbfSameBytes},
		"other tags": {rbfMP3(90, 'b', 0x55), rbfSameAudioOnly},
	} {
		t.Run(name, func(t *testing.T) {
			itunes := rbfMP3(20, 'a', 0x55)
			f, it, path := newRBFITunesFixture(t, itunes, tc.library)
			before := f.storedRow(t)

			rep := runRBF(t, f.s, false, nil, it)
			require.Equal(t, 1, rep.Planned, rep.Repoints[0].Reason)
			require.Equal(t, tc.proof, rep.Repoints[0].SameAudio)
			require.Equal(t, path, f.storedRow(t).FilePath, "a preview writes nothing")

			rep = runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it)
			require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Reason+rep.Repoints[0].Error)
			row := f.storedRow(t)
			require.Equal(t, f.newPath, row.FilePath)
			require.Equal(t, rep.Repoints[0].DiskHash, row.FileHash)
			require.EqualValues(t, len(tc.library), row.FileSize)
			require.Equal(t, before.Duration, row.Duration, "the audio is the same, so its length stays")
			require.Equal(t, before.ITunesPath, row.ITunesPath, "stored iTunes data stays")
			kept, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, itunes, kept, "the iTunes file is not touched")

			rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row)
			require.Equal(t, 1, rep.Undone, rep.Repoints[0].Reason+rep.Repoints[0].Error)
			back := f.storedRow(t)
			require.Equal(t, path, back.FilePath)
			require.Equal(t, before.FileHash, back.FileHash)
			require.Equal(t, before.FileSize, back.FileSize)
		})
	}
}

func TestRepointSameAudio_Refusals(t *testing.T) {
	good := rbfMP3(20, 'a', 0x55)
	for name, tc := range map[string]struct {
		library []byte
		change  func(t *testing.T, f rbfFixture, it *rbfRepoint, itunes string)
		reason  string
	}{
		"other audio, same size":           {library: rbfMP3(20, 'a', 0x56), reason: "not proven to hold the same audio"},
		"cut short":                        {library: good[:len(good)-417*3], reason: "not proven to hold the same audio"},
		"a kind of file it cannot compare": {library: []byte("no audio here"), reason: "not proven to hold the same audio"},
		"not asked for": {library: good, reason: "present on disk",
			change: func(_ *testing.T, _ rbfFixture, it *rbfRepoint, _ string) { it.SameAudioCopy = false }},
		"with another option": {library: good, reason: "does not combine",
			change: func(_ *testing.T, _ rbfFixture, it *rbfRepoint, _ string) { it.AllowHashMismatch = true }},
		"iTunes file missing": {library: good, reason: "it is missing",
			change: func(t *testing.T, _ rbfFixture, _ *rbfRepoint, itunes string) { require.NoError(t, os.Remove(itunes)) }},
		"row outside iTunes": {library: good, reason: "only for a row under the iTunes tree",
			change: func(t *testing.T, f rbfFixture, _ *rbfRepoint, _ string) {
				writeRBFFile(t, f.oldPath, good)
				_, err := f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error { r.FilePath = f.oldPath; return nil })
				require.NoError(t, err)
			}},
		"target inside iTunes": {library: good, reason: "itunes-path",
			change: func(t *testing.T, _ rbfFixture, it *rbfRepoint, itunes string) {
				it.NewPath = filepath.Join(filepath.Dir(itunes), "02.mp3")
				writeRBFFile(t, it.NewPath, good)
			}},
		"a symlink to the iTunes file": {library: good, reason: "under another name",
			change: func(t *testing.T, f rbfFixture, _ *rbfRepoint, itunes string) {
				require.NoError(t, os.Remove(f.newPath))
				require.NoError(t, os.Symlink(itunes, f.newPath))
			}},
		"a symlink to another file in iTunes": {library: good, reason: "under another name",
			change: func(t *testing.T, f rbfFixture, _ *rbfRepoint, itunes string) {
				other := filepath.Join(filepath.Dir(itunes), "03.mp3")
				writeRBFFile(t, other, good)
				require.NoError(t, os.Remove(f.newPath))
				require.NoError(t, os.Symlink(other, f.newPath))
			}},
		"a hard link to the iTunes file": {library: good, reason: "under another name",
			change: func(t *testing.T, f rbfFixture, _ *rbfRepoint, itunes string) {
				require.NoError(t, os.Remove(f.newPath))
				require.NoError(t, os.Link(itunes, f.newPath))
			}},
		"owned by another row": {library: good, reason: "owned by row",
			change: func(t *testing.T, f rbfFixture, _ *rbfRepoint, _ string) {
				_, err := f.s.ModifyBookFile(f.book, f.sibling, func(r *database.BookFile) error { r.FilePath = f.newPath; return nil })
				require.NoError(t, err)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			f, it, itunes := newRBFITunesFixture(t, good, tc.library)
			if tc.change != nil {
				tc.change(t, f, &it, itunes)
			}
			before := f.storedRow(t)
			rep := runRBF(t, f.s, true, nil, it)
			require.Equal(t, 1, rep.Refused)
			require.Contains(t, rep.Repoints[0].Reason, tc.reason)
			require.Equal(t, before, f.storedRow(t))
		})
	}
}

// The library file changes between the plan and the write: nothing is written.
func TestRepointSameAudio_ApplyTimeRecheck(t *testing.T) {
	good := rbfMP3(20, 'a', 0x55)
	f, it, itunes := newRBFITunesFixture(t, good, good)
	setRBFHashHook(t, func() { writeRBFFile(t, f.newPath, rbfMP3(20, 'a', 0x56)) })
	rep := runRBF(t, f.s, true, nil, it)
	require.Equal(t, 1, rep.Failed)
	require.Contains(t, rep.Repoints[0].Error, "apply-time re-check")
	require.Equal(t, itunes, f.storedRow(t).FilePath)
}
