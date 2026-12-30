// file: internal/books/store/bookfile_name_order_test.go
// guid: 2c97ff83-6be4-476c-8eaf-022a390c280a

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSortBookFilesForPlay_WhenNumbersContradict(t *testing.T) {
	f := func(disc, track int, path string) BookFile {
		return BookFile{DiscNumber: disc, TrackNumber: track, FilePath: path}
	}
	cases := []struct {
		name string
		in   []BookFile
		want []string
	}{
		{"tens tagged track 1", []BookFile{
			f(0, 1, "/b/001.mp3"), f(0, 1, "/b/010.mp3"), f(0, 1, "/b/011.mp3"), f(0, 2, "/b/002.mp3"), f(0, 2, "/b/020.mp3"),
		}, []string{"/b/001.mp3", "/b/002.mp3", "/b/010.mp3", "/b/011.mp3", "/b/020.mp3"}},
		{"disc in the name only", []BookFile{
			f(0, 1, "/b/101.mp3"), f(0, 1, "/b/201.mp3"), f(0, 2, "/b/102.mp3"), f(0, 2, "/b/202.mp3"),
		}, []string{"/b/101.mp3", "/b/102.mp3", "/b/201.mp3", "/b/202.mp3"}},
		{"disc folders, no disc stored", []BookFile{
			f(0, 1, "/b/CD 1/01.mp3"), f(0, 1, "/b/CD 2/01.mp3"), f(0, 2, "/b/CD 1/02.mp3"), f(0, 2, "/b/CD 2/02.mp3"),
		}, []string{"/b/CD 1/01.mp3", "/b/CD 1/02.mp3", "/b/CD 2/01.mp3", "/b/CD 2/02.mp3"}},
		{"leading numbers, different titles", []BookFile{
			f(0, 1, "/b/01 - Dawn.mp3"), f(0, 1, "/b/10 - Dusk.mp3"), f(0, 2, "/b/02 - Noon.mp3"),
		}, []string{"/b/01 - Dawn.mp3", "/b/02 - Noon.mp3", "/b/10 - Dusk.mp3"}},
		{"unnumbered names keep the stored numbers", []BookFile{
			f(0, 1, "/b/Prologue.mp3"), f(0, 2, "/b/Middle.mp3"), f(0, 2, "/b/Later.mp3"), f(0, 3, "/b/Epilogue.mp3"),
		}, []string{"/b/Prologue.mp3", "/b/Later.mp3", "/b/Middle.mp3", "/b/Epilogue.mp3"}},
		{"consistent numbers win over names", []BookFile{
			f(0, 1, "/b/3.mp3"), f(0, 2, "/b/1.mp3"), f(0, 3, "/b/2.mp3"),
		}, []string{"/b/3.mp3", "/b/1.mp3", "/b/2.mp3"}},
		{"real discs are not a contradiction", []BookFile{
			f(1, 1, "/b/2.mp3"), f(1, 2, "/b/4.mp3"), f(2, 1, "/b/1.mp3"), f(2, 2, "/b/3.mp3"),
		}, []string{"/b/2.mp3", "/b/4.mp3", "/b/1.mp3", "/b/3.mp3"}},
		{"several rows at one path", []BookFile{
			f(0, 1, "/b/9.mp3"), f(0, 2, "/b/3.mp3"), f(0, 2, "/b/3.mp3"),
		}, []string{"/b/9.mp3", "/b/3.mp3", "/b/3.mp3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for shift := range tc.in {
				in := append(append([]BookFile{}, tc.in[shift:]...), tc.in[:shift]...)
				cores := make([]BookFileCore, len(in))
				for i := range in {
					cores[i] = BookFileCore{DiscNumber: in[i].DiscNumber, TrackNumber: in[i].TrackNumber, FilePath: in[i].FilePath}
				}
				SortBookFilesForPlay(in)
				SortRowsForPlay(cores, func(c *BookFileCore) (int, int, string) { return c.DiscNumber, c.TrackNumber, c.FilePath })
				var got, gotCore []string
				for i := range in {
					got = append(got, in[i].FilePath)
					gotCore = append(gotCore, cores[i].FilePath)
				}
				require.Equal(t, tc.want, got)
				require.Equal(t, tc.want, gotCore)
			}
		})
	}
}
