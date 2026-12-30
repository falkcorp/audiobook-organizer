// file: internal/metadata/file_description_test.go
// guid: e7a54adb-7a60-44b0-8eb8-31c8b4098170

package metadata

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testBlurb = "A stranded princess and a very patient blacksmith cross three kingdoms to return a borrowed crown, and learn on the way that nobody at home wants it back."

func TestBookDescription(t *testing.T) {
	long := testBlurb + " " + testBlurb
	cut := (long + " " + testBlurb)[:255]
	require.False(t, endsSentence(cut), "fixture: the cut text must end mid-sentence")
	hex := strings.Repeat(" 00000A2B 0000BEEF 00FACADE", 12)
	for name, tc := range map[string]struct {
		m    Metadata
		want string
	}{
		"comment":                      {Metadata{Comments: testBlurb}, testBlurb},
		"long description wins":        {Metadata{Comments: testBlurb, AllTags: map[string]string{"ldes": long}}, long},
		"cut atom, whole text beside":  {Metadata{Comments: cut, AllTags: map[string]string{"LONGDESCRIPTION": long}}, long},
		"cut atom alone":               {Metadata{Comments: cut}, ""},
		"ellipsis":                     {Metadata{Comments: strings.TrimSuffix(testBlurb, ".") + "..."}, ""},
		"short ripper note":            {Metadata{Comments: "Ripped with care"}, ""},
		"iTunes volume data":           {Metadata{Comments: hex}, ""},
		"html":                         {Metadata{Comments: "<p>" + testBlurb + "</p><p>Tom &amp; Ann</p>"}, testBlurb + "\n\nTom & Ann"},
		"a tag that is no description": {Metadata{AllTags: map[string]string{"LYRICS": long}}, ""},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, tc.want, tc.m.BookDescription()) })
	}
}

// The tag names come from the real readers, so a real file is what proves them.
func TestBookDescription_RealFile(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	for name, args := range map[string][]string{
		"m4b description":      {"book.m4b", "-metadata", "description=" + testBlurb},
		"m4b long description": {"book.m4b", "-metadata", "synopsis=" + testBlurb},
		"m4b comment":          {"book.m4b", "-metadata", "comment=" + testBlurb},
		"mp3 comment":          {"book.mp3", "-metadata", "comment=" + testBlurb},
		"mp3 description":      {"book.mp3", "-metadata", "description=" + testBlurb},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), args[0])
			cmd := append([]string{"-v", "error", "-f", "lavfi", "-i", "anullsrc=r=22050:cl=mono", "-t", "1"}, args[1:]...)
			out, err := exec.Command(ff, append(cmd, path)...).CombinedOutput()
			require.NoError(t, err, string(out))
			m, err := ExtractMetadata(path, nil)
			require.NoError(t, err)
			require.Equal(t, testBlurb, m.BookDescription(), "tags: %v", m.AllTags)
			bm, err := AssembleBookMetadataWith(filepath.Dir(path), path, 1, 0, NameEvidence{})
			require.NoError(t, err)
			require.Equal(t, testBlurb, bm.Description)
		})
	}
}
