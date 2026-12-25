// file: internal/fileops/audio_intact_misnamed_test.go
// guid: 643fcb21-dfaa-4026-9781-d64e7566034f

package fileops

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// An MP4 file called .mp3 is saved by TagLib as MPEG: it looks for an ID3 tag
// ahead of the first frame, and in AAC data both can turn up by chance. The new
// tag then replaces sound in the middle of the file. Four library books were
// damaged that way before the audio check existed.
func TestWriteTagsSafe_RefusesATagWrittenIntoTheSoundOfAnMP4CalledMP3(t *testing.T) {
	tag := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0x10, 0}, make([]byte, 2048)...)

	for name, write := range map[string]func([]byte) []byte{
		"grows the file": func(b []byte) []byte {
			at := len(b) / 2
			return append(append(append([]byte{}, b[:at]...), tag...), b[at:]...)
		},
		"same size": func(b []byte) []byte {
			out := bytes.Clone(b)
			copy(out[len(b)/2:], tag)
			return out
		},
		"ahead of the file": func(b []byte) []byte { return append(bytes.Clone(tag), b...) },
	} {
		for layout, codec := range map[string][]string{
			"index last":  {"-c:a", "aac", "-f", "ipod"},
			"index first": {"-c:a", "aac", "-movflags", "+faststart", "-f", "ipod"},
		} {
			t.Run(name+", "+layout, func(t *testing.T) {
				path := noiseFile(t, "book.mp3", codec...)
				want, err := os.ReadFile(path)
				require.NoError(t, err)

				_, _, err = WriteTagsSafe(path, func(tmp string) error {
					return os.WriteFile(tmp, write(want), 0o600)
				}, WriteTagsSafeOptions{})

				require.ErrorIs(t, err, ErrAudioChanged)
				requireUntouched(t, path, want)
			})
		}
	}
}

// The same with the real writer and an "ID3" planted in the sound, whether or
// not TagLib falls for it.
func TestWriteTagsSafe_RealTagWriteNeverHarmsAnMP4CalledMP3(t *testing.T) {
	path := noiseFile(t, "book.mp3", "-c:a", "aac", "-f", "ipod")
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	planted := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 1, 0}, make([]byte, 128)...)
	copy(want[4096:], planted)
	require.NoError(t, os.WriteFile(path, want, 0o600))

	_, _, err = WriteTagsSafe(path, bigTag, WriteTagsSafeOptions{})
	t.Logf("result: %v", err)
	require.Error(t, err)
	requireUntouched(t, path, want)
}
