// file: internal/tagger/keep_tags_test.go
// guid: 10a0b34d-cc9c-423b-828e-898247d1f348

package tagger

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/stretchr/testify/require"
	taglib "go.senan.xyz/taglib"
)

// flaggedMP3 is an MP3 with what TagLib loses: an artist and length with the
// ID3v2.3 flags C0 00, "discard this frame when the tag or the audio is altered",
// a people list without a role, and a volume setting ID3v2.4 has no frame for.
func flaggedMP3(t *testing.T) string {
	t.Helper()
	path := taggedMP3(t, []id3TestFrame{
		{"TIT2", "\x00Batman", "\x00\x00"}, {"TPE1", "\x00Bob Kane", "\xC0\x00"}, {"TLEN", "\x005000", "\xC0\x00"},
		{"IPLS", "\x00\x00Bill Finger", "\x00\x00"}, {"RVAD", "\x00\x10\x01\x02", "\x00\x00"},
		{"PRIV", "owner\x00data", "\x80\x00"},
	})
	tags, err := taglib.ReadTags(path)
	require.NoError(t, err)
	require.Equal(t, []string{"Bob Kane"}, tags["ARTIST"])
	return path
}

type id3TestFrame struct{ id, body, flags string }

// taggedMP3 is an MP3 whose ID3v2.3 tag holds frames and nothing else.
func taggedMP3(t *testing.T, tagged []id3TestFrame) string {
	t.Helper()
	path := copyFixture(t, "test_sample.mp3")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	if string(data[:3]) == "ID3" {
		data = data[10+int(data[6])<<21+int(data[7])<<14+int(data[8])<<7+int(data[9]):]
	}
	var frames []byte
	for _, f := range tagged {
		frames = append(frames, f.id+"\x00\x00\x00"+string(rune(len(f.body)))+f.flags+f.body...)
	}
	require.Less(t, len(frames), 128*128)
	head := []byte{'I', 'D', '3', 3, 0, 0, 0, 0, byte(len(frames) >> 7), byte(len(frames) & 127)}
	require.NoError(t, os.WriteFile(path, append(append(head, frames...), data...), 0o600))
	return path
}

func TestWriteKeepsFramesTagLibLoses(t *testing.T) {
	for name, write := range map[string]func(path string) error{
		"tags": func(path string) error {
			return WriteTagsSafe(context.Background(), path, map[string][]string{"SERIES": {"Detective Comics"}}, 0, SafeWriteDeps{})
		},
		"a write after a write": func(path string) error {
			return errors.Join(
				WriteTagsSafe(context.Background(), path, map[string][]string{"SERIES": {"x"}}, 0, SafeWriteDeps{}),
				WriteTagsSafe(context.Background(), path, map[string][]string{"NARRATOR": {"y"}}, 0, SafeWriteDeps{}))
		},
		"cover": func(path string) error {
			return WriteImageSafe(context.Background(), path, []byte("\x89PNG\r\n\x1a\n"), SafeWriteDeps{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := flaggedMP3(t)
			require.NoError(t, write(path))
			tags, err := taglib.ReadTags(path)
			require.NoError(t, err)
			require.Equal(t, []string{"Batman"}, tags["TITLE"])
			require.Equal(t, []string{"Bob Kane"}, tags["ARTIST"])
			require.Equal(t, []string{"5000"}, tags["LENGTH"])

			ids, err := audioutil.ID3Frames(path)
			require.NoError(t, err)
			require.Subset(t, ids, []string{"TIPL", "RVAD", "PRIV"})
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Contains(t, string(data), "Bill Finger")
		})
	}
}

// Whatever the reason, a write that takes out a tag nobody named is refused.
func TestWriteKeepingTagsRefusesALoss(t *testing.T) {
	path := flaggedMP3(t)
	drop := func() error { return taglib.WriteTags(path, map[string][]string{"ARTIST": nil}, 0) }
	err := WriteKeepingTags(path, map[string][]string{"series": {"x"}}, drop)
	require.ErrorIs(t, err, ErrTagsLost)
	require.ErrorContains(t, err, "ARTIST")

	path = flaggedMP3(t)
	require.NoError(t, WriteKeepingTags(path, map[string][]string{"artist": nil}, drop), "a tag the write was to remove")
}

// TagLib shows no tag for such a frame, so only the frames tell that it went.
func TestWriteKeepingTagsRefusesTheLossOfAFrame(t *testing.T) {
	path := flaggedMP3(t)
	unprepared := func() error {
		require.NoError(t, audioutil.RestoreID3(path))
		return taglib.WriteTags(path, map[string][]string{"SERIES": {"x"}}, 0)
	}
	err := WriteKeepingTags(path, map[string][]string{"SERIES": {"x"}}, unprepared)
	require.ErrorIs(t, err, ErrTagsLost)
	require.ErrorContains(t, err, "ID3 TIPL")
}

// Issue 6127: TagLib drops a comment without text when it saves, which loses nothing.
func TestWriteGoesThroughWithEmptyFrames(t *testing.T) {
	plain := "\x00\x00"
	title := id3TestFrame{"TIT2", "\x00Batman", plain}
	note := id3TestFrame{"COMM", "\x00eng\x00Read by Kevin", plain}
	for name, c := range map[string]struct {
		frames  []id3TestFrame
		comment []string
	}{
		"comment":                 {[]id3TestFrame{title, {"COMM", "\x00eng\x00", plain}}, nil},
		"lyrics beside full ones": {[]id3TestFrame{title, {"USLT", "\x00eng\x00", plain}, {"USLT", "\x00eng\x00la la", plain}}, nil},
		"comment beside a full":   {[]id3TestFrame{title, {"COMM", "\x00eng\x00", plain}, note}, []string{"Read by Kevin"}},
		"lyrics":                  {[]id3TestFrame{title, {"USLT", "\x00eng\x00", plain}}, nil},
		"own field":               {[]id3TestFrame{title, {"TXXX", "\x00NOTE\x00", plain}}, nil},
		"own link":                {[]id3TestFrame{title, {"WXXX", "\x00\x00", plain}}, nil},
		"text":                    {[]id3TestFrame{title, {"TPE2", "\x00", plain}}, nil},
	} {
		for kind, write := range map[string]func(path string) error{
			"tags": func(path string) error {
				return WriteTagsSafe(context.Background(), path, map[string][]string{"TITLE": {"Robin"}, "SERIES": {"x"}}, 0, SafeWriteDeps{})
			},
			"cover": func(path string) error {
				return WriteImageSafe(context.Background(), path, []byte("\x89PNG\r\n\x1a\n"), SafeWriteDeps{})
			},
		} {
			t.Run(name+", "+kind, func(t *testing.T) {
				path := taggedMP3(t, c.frames)
				require.NoError(t, write(path))
				tags, err := taglib.ReadTags(path)
				require.NoError(t, err)
				want := "Batman"
				if kind == "tags" {
					want = "Robin"
				}
				require.Equal(t, []string{want}, tags["TITLE"])
				if c.comment != nil {
					require.Equal(t, c.comment, tags["COMMENT"])
					ids, err := audioutil.ID3Frames(path)
					require.NoError(t, err)
					require.Contains(t, ids, "COMM")
				}
			})
		}
	}

	path := taggedMP3(t, []id3TestFrame{title, {"COMM", "\x00eng\x00", plain}, note})
	drop := func() error { return taglib.WriteTags(path, map[string][]string{"COMMENT": nil}, 0) }
	require.ErrorIs(t, WriteKeepingTags(path, map[string][]string{"SERIES": {"x"}}, drop), ErrTagsLost, "a comment with text")
}

// Issue 6132: TagLib drops a track or year of 0 when it saves.
func TestWriteGoesThroughWithZeroNumbers(t *testing.T) {
	plain := "\x00\x00"
	file := func(id, value string) string {
		return taggedMP3(t, []id3TestFrame{{"TIT2", "\x00Batman", plain}, {id, "\x00" + value, plain}})
	}
	write := func(path string) error {
		return WriteTagsSafe(context.Background(), path, map[string][]string{"TITLE": {"Robin"}, "SERIES": {"x"}}, 0, SafeWriteDeps{})
	}
	for _, f := range [][2]string{{"TRCK", "0/0"}, {"TRCK", "0"}, {"TPOS", "0/0"}, {"TYER", "0"}, {"TYER", "0000"}} {
		t.Run(f[0]+" "+f[1], func(t *testing.T) {
			path := file(f[0], f[1])
			require.NoError(t, write(path))
			tags, err := taglib.ReadTags(path)
			require.NoError(t, err)
			require.Equal(t, []string{"Robin"}, tags["TITLE"])
			require.Equal(t, []string{"x"}, tags["SERIES"])
		})
	}
	for _, f := range [][3]string{{"TRCK", "3/0", "TRACKNUMBER"}, {"TRCK", "3/12", "TRACKNUMBER"}, {"TPOS", "1/0", "DISCNUMBER"}, {"TYER", "2000", "DATE"}} {
		t.Run(f[0]+" "+f[1], func(t *testing.T) {
			path := file(f[0], f[1])
			require.NoError(t, write(path))
			tags, err := taglib.ReadTags(path)
			require.NoError(t, err)
			require.Equal(t, []string{f[1]}, tags[f[2]])
			for _, left := range [][]string{nil, {"0/0"}} {
				path = file(f[0], f[1])
				drop := func() error { return taglib.WriteTags(path, map[string][]string{f[2]: left}, 0) }
				require.ErrorIs(t, WriteKeepingTags(path, map[string][]string{"SERIES": {"x"}}, drop), ErrTagsLost)
			}
		})
	}
	require.ErrorIs(t, write(file("TRCK", "0/12")), ErrTagsLost, "TagLib would drop the 12")
}
