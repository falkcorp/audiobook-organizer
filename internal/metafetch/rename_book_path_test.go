// file: internal/metafetch/rename_book_path_test.go
// guid: 6c3b9e7b-43cb-4180-9c77-931068bc6c96

package metafetch

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// Both rename pipelines, on a book renamed into a folder that already holds
// another book (issue 5682): the book's path must not become that folder.
func TestRename_SharedFolderIsNotTheBooksPath(t *testing.T) {
	pipelines := map[string]func(*Service, *database.Book) error{
		"apply": func(s *Service, b *database.Book) error {
			_, err := s.runApplyPipeline(context.Background(), "b1", b, "b1", Unattended, true, true, nil)
			return err
		},
		"rename only": func(s *Service, b *database.Book) error {
			return s.RunApplyPipelineRenameOnly(context.Background(), "b1", b, Unattended)
		},
	}
	for name, run := range pipelines {
		for _, files := range []int{1, 2} {
			t.Run(name+map[int]string{1: ", one file", 2: ", two files"}[files], func(t *testing.T) {
				fx, svc := newRenameFixture(t)
				if files == 1 {
					fx.files = fx.files[:1]
					fx.stored.FilePath = fx.files[0].FilePath
					config.SetForTest(func(c *config.Config) { c.FileNamingPattern = "{title}" })
				}
				neighbor := filepath.Join(libroot.Dir(), "Some Author", "Some Book", "Neighbor.mp3")
				writeFile(t, neighbor, "other")
				svc.db.(*database.MockStore).BookFilesAtPathFunc = func(p string) ([]database.BookFile, error) {
					if p == neighbor {
						return []database.BookFile{{ID: "n1", BookID: "b2", FilePath: p}}, nil
					}
					return nil, nil
				}

				st := fx.stored
				require.NoError(t, run(svc, &st))
				require.Equal(t, filepath.Dir(neighbor), filepath.Dir(fx.files[0].FilePath), "fixture: the book must land beside the neighbor")
				require.Equal(t, fx.files[0].FilePath, fx.stored.FilePath)
			})
		}
	}
}
