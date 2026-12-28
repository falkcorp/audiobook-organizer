// file: internal/plugins/deluge/centralization_test.go
// guid: d4e5f6a7-b8c9-4d0e-9f1a-2b3c4d5e6f7a

package deluge

import (
	"context"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	delugeclient "github.com/falkcorp/audiobook-organizer/internal/deluge"
)

// --- test reporter (mirrors internal/plugins/acoustid/lsh_backfill_test.go) --

type centralizationTestReporter struct{}

func (r *centralizationTestReporter) UpdateProgress(int, int, string) error { return nil }
func (r *centralizationTestReporter) Log(slog.Level, string, ...slog.Attr) error {
	return nil
}
func (r *centralizationTestReporter) Logger() *slog.Logger { return slog.Default() }
func (r *centralizationTestReporter) Checkpoint(any) error { return nil }
func (r *centralizationTestReporter) IsCanceled() bool     { return false }
func (r *centralizationTestReporter) RunPhase(ctx context.Context, _ string, fn func(context.Context, taskkit.Reporter) error) error {
	return fn(ctx, r)
}
func (r *centralizationTestReporter) Trigger(context.Context, string, any) error { return nil }
func (r *centralizationTestReporter) SetCurrentItem(string)                      {}

// progressCapturingReporter keeps the last progress message: runCentralization
// ends with its summary there.
type progressCapturingReporter struct {
	centralizationTestReporter
	last string
}

func (r *progressCapturingReporter) UpdateProgress(_, _ int, msg string) error {
	r.last = msg
	return nil
}

// TestRunCentralization_HydratesBeforeWriteback is a regression test for
// STOREFID PR-D: GetBookFilesNeedingDelugeImportCore returns a memdb-slim
// BookFileCore, and centralization used to write that struct straight back
// via UpdateBookFile, silently wiping the fingerprint diagnostic fields.
// This asserts a pre-set FingerprintDiagnosticJSON survives the centralize
// pass — it fails on the pre-fix code (bare Core-to-Book write) because the
// value would arrive at UpdateBookFile as nil.
func TestRunCentralization_HydratesBeforeWriteback(t *testing.T) {
	root := t.TempDir()
	// srcPath lives outside root so the centralize pass computes a distinct
	// destDir (== root) instead of hitting the srcPath == dest skip path.
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "book.mp3")
	if err := os.WriteFile(srcPath, []byte("test data"), 0o644); err != nil {
		t.Fatalf("write src file: %v", err)
	}

	origRoot := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
	defer func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(origRoot) }) }()

	diagJSON := `{"reason":"low_confidence"}`

	fullFile := &database.BookFile{
		ID:                        "f1",
		BookID:                    "b1",
		FilePath:                  srcPath,
		FingerprintDiagnosticJSON: &diagJSON,
	}

	var updated *database.BookFile
	store := &database.MockStore{
		GetBookFilesNeedingDelugeImportCoreFunc: func() ([]database.BookFileCore, error) {
			return []database.BookFileCore{fullFile.Core()}, nil
		},
		GetBookFileByIDFunc: func(bookID, fileID string) (*database.BookFile, error) {
			if bookID == fullFile.BookID && fileID == fullFile.ID {
				return fullFile, nil
			}
			return nil, nil
		},
		UpdateBookFileFunc: func(id string, file *database.BookFile) error {
			updated = file
			return nil
		},
	}

	p := &headPlugin{store: store}
	r := &centralizationTestReporter{}

	if err := p.runCentralization(context.Background(), nil, r); err != nil {
		t.Fatalf("runCentralization returned error: %v", err)
	}

	if updated == nil {
		t.Fatal("UpdateBookFile was never called")
	}
	if updated.FingerprintDiagnosticJSON == nil {
		t.Fatal("FingerprintDiagnosticJSON was wiped on writeback (PR-D regression)")
	}
	if *updated.FingerprintDiagnosticJSON != diagJSON {
		t.Errorf("FingerprintDiagnosticJSON = %q, want %q", *updated.FingerprintDiagnosticJSON, diagJSON)
	}
}

// centralize copies through deluge.ImportToLibraryWith, whose copy step
// refuses an existing destination with other bytes, so a file already at
// RootDir/<basename> (another book's, or one a torrent seeds from the library
// root) is never overwritten: the row is counted an error, left pending, and
// the file keeps its bytes.
func TestRunCentralization_ExistingDestinationNeverOverwritten(t *testing.T) {
	root := t.TempDir()
	srcPath := filepath.Join(t.TempDir(), "book.mp3")
	if err := os.WriteFile(srcPath, []byte("test data"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "book.mp3")
	if err := os.WriteFile(dest, []byte("another book's bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	origRoot := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
	defer func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(origRoot) }) }()

	row := database.BookFile{ID: "f1", BookID: "b1", FilePath: srcPath}
	store := &database.MockStore{
		GetBookFilesNeedingDelugeImportCoreFunc: func() ([]database.BookFileCore, error) {
			return []database.BookFileCore{row.Core()}, nil
		},
		GetBookFileByIDFunc: func(string, string) (*database.BookFile, error) { return &row, nil },
		UpdateBookFileFunc: func(string, *database.BookFile) error {
			t.Error("UpdateBookFile called: the row must stay pending when its destination is taken")
			return nil
		},
	}
	if err := (&headPlugin{store: store}).runCentralization(context.Background(), nil, &centralizationTestReporter{}); err != nil {
		t.Fatalf("runCentralization: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "another book's bytes" {
		t.Errorf("destination holds %q (err %v): it was overwritten", got, err)
	}
}

// A pending row that is its own library destination is marked imported in
// place only when its path is not protected. A path under
// config.ProtectedPaths, or under the save_path of a torrent seeding from
// inside the library (the plugin's ProtectedPathCache), is left pending with
// nothing written -- what /discovery/import's ImportToLibraryWith does
// (tagger.ErrProtectedPathWrite). The control case shows the row would be
// marked otherwise.
func TestRunCentralization_InPlaceProtectedLeftPending(t *testing.T) {
	cases := []struct {
		name      string
		protected func(dir string) []string // config.ProtectedPaths
		seeding   bool                      // a torrent seeds from the row's directory
		unloaded  bool                      // Deluge is configured but cannot be reached
		wantMark  bool
	}{
		{name: "unprotected control", wantMark: true},
		{name: "config protected path", protected: func(dir string) []string { return []string{dir} }},
		{name: "torrent seeding from the library", seeding: true},
		// A configured Deluge that has never answered: the cache would call
		// every seeding file unprotected, so nothing is marked.
		{name: "protected list not loaded", unloaded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "Example Author", "Example Book")
			origRoot, origProt := libroot.Dir(), libroot.ProtectedPathList()
			config.SetForTest(func(c *config.Config) { libroot.SetProtectedPathListForTest(nil); libroot.SetDirForTest(root) })
			if tc.protected != nil {
				cowV1 := tc.protected(dir)
				config.SetForTest(func(c *config.Config) { libroot.SetProtectedPathListForTest(cowV1) })
			}
			t.Cleanup(func() {
				config.SetForTest(func(c *config.Config) { libroot.SetProtectedPathListForTest(origProt); libroot.SetDirForTest(origRoot) })
			})

			row := database.BookFile{ID: "bf-1", BookID: "book-1", FilePath: filepath.Join(dir, "01.mp3"), DelugeHash: linkTorrentID(1)}
			modifies := 0
			store := &database.MockStore{
				GetBookFilesNeedingDelugeImportCoreFunc: func() ([]database.BookFileCore, error) {
					return []database.BookFileCore{row.Core()}, nil
				},
				ModifyBookFileFunc: func(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
					modifies++
					cp := row
					if err := fn(&cp); err != nil {
						return &row, nil
					}
					row = cp
					return &row, nil
				},
				UpdateBookFileFunc: func(string, *database.BookFile) error {
					t.Error("UpdateBookFile called: an in-place row is never rewritten whole")
					return nil
				},
			}
			p := &headPlugin{store: store}
			if tc.seeding {
				tor := delugeclient.TorrentDetail{Hash: linkTorrentID(1), SavePath: dir}
				_, client := newFakeDelugeClient(t, tor)
				p.client = client
				p.cache = delugeclient.NewProtectedPathCache(client, libroot.ProtectedPathList())
			}
			if tc.unloaded {
				down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "down", http.StatusServiceUnavailable)
				}))
				t.Cleanup(down.Close)
				client, err := delugeclient.New(down.URL, "test-password")
				if err != nil {
					t.Fatal(err)
				}
				p.client = client
				p.cache = delugeclient.NewProtectedPathCache(client, libroot.ProtectedPathList())
			}

			rep := &progressCapturingReporter{}
			if err := p.runCentralization(context.Background(), nil, rep); err != nil {
				t.Fatalf("runCentralization: %v", err)
			}
			// An unloaded list is counted on its own, not as protected:
			// Deluge being down is no verdict on the file.
			wantSummary := "1 protected (left pending), 0 left pending (Deluge protected list not loaded)"
			switch {
			case tc.wantMark:
				wantSummary = "0 protected (left pending), 0 left pending (Deluge protected list not loaded)"
			case tc.unloaded:
				wantSummary = "0 protected (left pending), 1 left pending (Deluge protected list not loaded)"
			}
			if !strings.Contains(rep.last, wantSummary) {
				t.Errorf("summary %q, want it to contain %q", rep.last, wantSummary)
			}
			if marked := row.ImportedFromDelugeAt != nil; marked != tc.wantMark {
				t.Errorf("marked imported = %v, want %v", marked, tc.wantMark)
			}
			if !tc.wantMark && modifies != 0 {
				t.Errorf("ModifyBookFile called %d time(s) for a protected row; want none", modifies)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("centralize created the row's directory (stat err %v)", err)
			}
		})
	}
}

// A failed hydrate or a failed row update leaves no copy in the library. The
// copy used to come before the hydrate, and nothing removed it when the row
// update failed, so the orphan at RootDir/<basename> refused every later run
// with EEXIST (a different-content check would not even apply: it was the
// row's own bytes, stranded with nothing naming it). Now the hydrate comes
// first and ImportToLibraryWith removes the copy it made, so the next run
// imports the file.
func TestRunCentralization_FailureLeavesNoOrphanCopy(t *testing.T) {
	setup := func(t *testing.T) (dest string, row *database.BookFile) {
		root := t.TempDir()
		src := filepath.Join(t.TempDir(), "book.mp3")
		if err := os.WriteFile(src, []byte("test data"), 0o644); err != nil {
			t.Fatal(err)
		}
		origRoot := libroot.Dir()
		config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
		t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(origRoot) }) })
		return filepath.Join(root, "book.mp3"), &database.BookFile{ID: "f1", BookID: "b1", FilePath: src}
	}
	assertNoDest := func(t *testing.T, dest string) {
		t.Helper()
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			t.Errorf("a copy was left at %s (lstat err %v)", dest, err)
		}
	}

	t.Run("hydrate fails", func(t *testing.T) {
		dest, row := setup(t)
		store := &database.MockStore{
			GetBookFilesNeedingDelugeImportCoreFunc: func() ([]database.BookFileCore, error) {
				return []database.BookFileCore{row.Core()}, nil
			},
			GetBookFileByIDFunc: func(string, string) (*database.BookFile, error) { return nil, errors.New("read failed") },
		}
		if err := (&headPlugin{store: store}).runCentralization(context.Background(), nil, &centralizationTestReporter{}); err != nil {
			t.Fatalf("runCentralization: %v", err)
		}
		assertNoDest(t, dest)
	})
	t.Run("row update fails, then the next run imports it", func(t *testing.T) {
		dest, row := setup(t)
		fail := true
		var updated *database.BookFile
		store := &database.MockStore{
			GetBookFilesNeedingDelugeImportCoreFunc: func() ([]database.BookFileCore, error) {
				return []database.BookFileCore{row.Core()}, nil
			},
			GetBookFileByIDFunc: func(string, string) (*database.BookFile, error) { cp := *row; return &cp, nil },
			UpdateBookFileFunc: func(_ string, f *database.BookFile) error {
				if fail {
					return errors.New("write failed")
				}
				updated = f
				return nil
			},
		}
		p := &headPlugin{store: store}
		if err := p.runCentralization(context.Background(), nil, &centralizationTestReporter{}); err != nil {
			t.Fatalf("runCentralization: %v", err)
		}
		assertNoDest(t, dest)

		fail = false
		if err := p.runCentralization(context.Background(), nil, &centralizationTestReporter{}); err != nil {
			t.Fatalf("second runCentralization: %v", err)
		}
		if updated == nil || updated.FilePath != dest {
			t.Fatalf("the retry did not import the file: updated=%+v", updated)
		}
		if got, err := os.ReadFile(dest); err != nil || string(got) != "test data" {
			t.Errorf("dest holds %q (err %v)", got, err)
		}
	})
}

// A source under a static protected prefix (config.ProtectedPaths here; the
// iTunes library is the same rule) is never copied out and repointed, as
// /discovery/import's ImportToLibraryWith refuses it. centralize used to copy
// it: its own description is "moves Deluge-sourced audiobooks from protected
// paths", and only a Deluge save path may be.
func TestRunCentralization_StaticProtectedSourceNotCopied(t *testing.T) {
	root := t.TempDir()
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "book.mp3")
	if err := os.WriteFile(src, []byte("test data"), 0o644); err != nil {
		t.Fatal(err)
	}
	origRoot, origProt := libroot.Dir(), libroot.ProtectedPathList()
	config.SetForTest(func(c *config.Config) {
		libroot.SetProtectedPathsForTest(t, []string{srcDir}...)
		libroot.SetForTest(t, root)
	})
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) { libroot.SetProtectedPathListForTest(origProt); libroot.SetDirForTest(origRoot) })
	})

	row := database.BookFile{ID: "f1", BookID: "b1", FilePath: src}
	store := &database.MockStore{
		GetBookFilesNeedingDelugeImportCoreFunc: func() ([]database.BookFileCore, error) {
			return []database.BookFileCore{row.Core()}, nil
		},
		GetBookFileByIDFunc: func(string, string) (*database.BookFile, error) { cp := row; return &cp, nil },
		UpdateBookFileFunc: func(string, *database.BookFile) error {
			t.Error("UpdateBookFile called: a static protected source must stay pending")
			return nil
		},
	}
	if err := (&headPlugin{store: store}).runCentralization(context.Background(), nil, &centralizationTestReporter{}); err != nil {
		t.Fatalf("runCentralization: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "book.mp3")); !os.IsNotExist(err) {
		t.Errorf("a static protected source was copied into the library (lstat err %v)", err)
	}
}
