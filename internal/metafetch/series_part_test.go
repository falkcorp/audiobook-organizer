// file: internal/metafetch/series_part_test.go
// guid: 23894ade-bf57-4bc7-a625-0f27adc883dc

package metafetch

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// probedTags is what ffprobe shows of a file's tags, names in lower case. It is
// how Audiobookshelf reads a file.
func probedTags(t *testing.T, path string) map[string]string {
	t.Helper()
	out, err := exec.Command(tooltest.Require(t, "ffprobe"), "-v", "error", "-show_format", "-show_streams", "-of", "json", path).Output()
	require.NoError(t, err)
	var doc struct {
		Format  struct{ Tags map[string]string }
		Streams []struct{ Tags map[string]string }
	}
	require.NoError(t, json.Unmarshal(out, &doc))
	tags := map[string]string{}
	for _, s := range doc.Streams {
		for k, v := range s.Tags {
			tags[strings.ToLower(k)] = v
		}
	}
	for k, v := range doc.Format.Tags {
		tags[strings.ToLower(k)] = v
	}
	return tags
}

// Issue 6186: the number goes out as series-part too, in every format, with no
// movement tag; a file from before gets it with its next write and not by
// itself; clearing the number clears both names.
func TestWriteBack_SeriesNumberUnderTheNameAudiobookshelfReads(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	for name, codec := range map[string]string{"b.mp3": "libmp3lame", "b.m4b": "aac", "b.opus": "libopus"} {
		t.Run(name, func(t *testing.T) {
			f := newEditedBookFixture(t)
			metadata.SetMetadataExtractor(nil)
			f.svc.fileTagWrite = nil
			path := filepath.Join(f.dir, name)
			out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
				"-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono", "-t", "1", "-c:a", codec, path).CombinedOutput()
			require.NoError(t, err, string(out))
			b := f.book(t, "The Landing", name)
			series, err := f.store.CreateSeries("Dawn", nil)
			require.NoError(t, err)
			set := func(fn func(*database.Book)) {
				t.Helper()
				_, err := f.store.ModifyBook(b.ID, func(r *database.Book) error { fn(r); return nil })
				require.NoError(t, err)
			}
			write := func(want int) {
				t.Helper()
				n, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
				require.NoError(t, err)
				require.Equal(t, want, n)
			}
			set(func(r *database.Book) { r.SeriesID, r.SeriesSequence = &series.ID, new(3) })

			write(1)
			tags := probedTags(t, path)
			require.Equal(t, "3", tags["series-part"])
			require.Equal(t, "Dawn", tags["series"])
			for _, k := range []string{"mvin", "mvnm", "movementnumber", "movementname", "movement"} {
				require.NotContains(t, tags, k)
			}
			write(0)

			// As the app wrote it before.
			require.NoError(t, metadata.WriteMetadataToFileAtomic(path, map[string]any{
				metadata.RemovePropertiesKey: []string{metadata.TagSeriesPart}},
				fileops.OperationConfig{}, fileops.WriteTagsSafeOptions{}, tagger.SafeWriteDeps{}))
			require.NotContains(t, probedTags(t, path), "series-part")
			write(0)
			set(func(r *database.Book) { r.Publisher = new("Another Publisher") })
			write(1)
			require.Equal(t, "3", probedTags(t, path)["series-part"])

			raw, err := metadata.ReadRawTags(path)
			require.NoError(t, err)
			require.Equal(t, []string{"SERIES-PART", "SERIES_INDEX"}, metadata.ClearedProperties(raw, []string{"series_index"}))
		})
	}
}
