// file: internal/server/server_library_clone.go
// guid: 3f7c2a91-5d4e-4b8a-9c61-0e2d7f4a8b35

package server

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// This file implements maintenance.LibraryCloner on *Server: the
// itunes-clone-into-library op clones an iTunes-only book into the library
// root as a new organized version, through the same organize service every
// other version-making path uses (CreateOrganizedVersion: new row, book_file
// rows with the iTunes PID moved onto them, source demoted to
// organized_source, versionprimary hand-off).
//
// The one difference from a normal organize is the transfer: REFLINK ONLY.
// organizer's "reflink" strategy has no fallback, so a clone that the
// filesystem cannot make fails instead of becoming a full copy (which
// copy_file_range does silently across datasets) or a hardlink (which would
// share the iTunes file's inode, so a later tag write would mutate it).

var libraryCloneLog = logger.New("server.library-clone")

// reflinkOrganizer is an Organizer over a copy of the live config with the
// strategy forced to reflink.
func (s *Server) reflinkOrganizer() *organizer.Organizer {
	cfg := config.AppConfig
	cfg.OrganizationStrategy = "reflink"
	org := organizer.NewOrganizer(&cfg)
	org.SetStore(s.storeForWiring())
	return org
}

// singleFileBook returns book with FilePath set to its one active file, or
// nil when it has more than one. book.file_path is stale on renamed books,
// so the single-file organize is driven from the book_file row.
func singleFileBook(book *database.Book, files []database.BookFile) *database.Book {
	if len(files) != 1 {
		return nil
	}
	b := *book
	b.FilePath = files[0].FilePath
	return &b
}

// PlanLibraryClone implements maintenance.LibraryCloner: the library paths the
// clone of book's active files would land at. Nothing is written.
func (s *Server) PlanLibraryClone(book *database.Book, files []database.BookFile) ([]string, error) {
	org := s.reflinkOrganizer()
	if b := singleFileBook(book, files); b != nil {
		p, err := org.GenerateTargetPath(b)
		if err != nil {
			return nil, err
		}
		return []string{p}, nil
	}
	planned, err := org.PlanFilePaths(book, files)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(planned))
	for _, f := range files {
		if p, ok := planned[f.FilePath]; ok {
			out = append(out, p)
		}
	}
	if len(out) != len(files) {
		return nil, fmt.Errorf("planner placed %d of %d file(s)", len(out), len(files))
	}
	return out, nil
}

// CloneBookIntoLibrary executes the exact destinations and adoption choices
// the maintenance operation will record for rollback.
func (s *Server) CloneBookIntoLibrary(book *database.Book, files []organizer.CloneFile, opID string) (string, error) {
	if s.organizeService == nil {
		return "", fmt.Errorf("organize service is not wired")
	}
	landing, err := organizer.LandCloneFiles(files, fileops.Reflink, libraryCloneLog)
	if err != nil {
		return "", err
	}
	src := *book
	if len(files) == 1 {
		src.FilePath = files[0].Source.FilePath
	}
	created, err := s.organizeService.CreateOrganizedVersion(&src, landing, opID, libraryCloneLog)
	if err != nil {
		return "", err
	}
	return created.ID, nil
}

// LibraryITunesPath implements maintenance.LibraryCloner: the iTunes path the
// organize service records for a library file.
func (s *Server) LibraryITunesPath(path string) string {
	if s.organizeService == nil || s.organizeService.ComputeITunesPath == nil {
		return ""
	}
	return s.organizeService.ComputeITunesPath(path)
}
