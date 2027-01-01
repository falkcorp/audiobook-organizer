// file: internal/organizer/organizer_test.go
// guid: 8b9c0d1e-2f3a-4b5c-6d7e-8f9a0b1c2d3e

package organizer

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// collisionCall records a single OnCollision invocation for test assertions.
type collisionCall struct{ bookID, occupant string }

// testOrganizeHooks implements OrganizeHooks for tests.
type testOrganizeHooks struct{ calls []collisionCall }

func (h *testOrganizeHooks) OnCollision(bookID, occupant string) {
	h.calls = append(h.calls, collisionCall{bookID, occupant})
}

// stringPtr is now defined in rename.go (same package)

// Retargeted from the deleted sanitizeFilename. The expectations for ':' and
// '?' changed with it: the surviving sanitizer writes ':' as " -" and drops '?'
// rather than turning both into '_'. Nothing on the organize path saw the old
// behaviour anyway — BuildPath had already replaced those characters before
// sanitizeFilename ever ran.
func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"valid filename", "My Audiobook", "My Audiobook"},
		{"invalid chars", "Book:Title?", "Book -Title"},
		{"multiple spaces", "Book  Title", "Book Title"},
		{"long filename", strings.Repeat("a", 250), strings.Repeat("a", 200)},
		{"control chars stripped", "hello\x00world\x01test", "helloworldtest"},
		{"brackets preserved", "Book [Unabridged]", "Book [Unabridged]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := SanitizePathComponent(tt.input)
			if tt.name == "long filename" {
				if len(result) != 200 {
					t.Errorf("expected length 200, got %d", len(result))
				}
			} else if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestExpandPattern(t *testing.T) {
	org := &Organizer{
		config: &config.Config{
			FolderNamingPattern: "{title}",
			FileNamingPattern:   "{title}",
		},
	}

	book := &database.Book{
		Title:    "The Hobbit",
		Narrator: new("Rob Inglis"),
	}

	result, err := org.expandPattern("{title}", book)
	if err != nil {
		t.Fatalf("expand pattern: %v", err)
	}
	expected := "The Hobbit"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}

	// Test with narrator
	result, err = org.expandPattern("{title} - {narrator}", book)
	if err != nil {
		t.Fatalf("expand pattern: %v", err)
	}
	expected = "The Hobbit - Rob Inglis"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestRemoveEmptySegment(t *testing.T) {
	tests := []struct {
		name        string
		pattern     string
		placeholder string
		expected    string
	}{
		{
			"remove dash segment",
			"Title - {narrator}",
			"{narrator}",
			"Title",
		},
		{
			"remove parentheses",
			"Title ({series})",
			"{series}",
			"Title ", // Note: removeEmptySegment doesn't trim, cleanupPattern does
		},
		{
			"keep filled segment",
			"Title - Narrator",
			"{empty}",
			"Title - Narrator",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := removeEmptySegment(tt.pattern, tt.placeholder)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestGenerateTargetPath(t *testing.T) {
	tmpDir := t.TempDir()

	libroot.SetForTest(t, tmpDir)
	org := &Organizer{
		config: &config.Config{
			FolderNamingPattern: "books",
			FileNamingPattern:   "{title}",
		},
	}

	book := &database.Book{
		Title:    "The Hobbit",
		FilePath: "/source/hobbit.m4b",
	}

	targetPath, err := org.generateTargetPath(book)
	if err != nil {
		t.Fatalf("failed to generate target path: %v", err)
	}

	expected := filepath.Join(tmpDir, "books", "The Hobbit.m4b")
	if targetPath != expected {
		t.Errorf("expected %q, got %q", expected, targetPath)
	}
}

func TestCopyFile(t *testing.T) {
	tmpDir := t.TempDir()

	// Create source file
	srcPath := filepath.Join(tmpDir, "source.txt")
	content := []byte("test content")
	if err := os.WriteFile(srcPath, content, 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	// Copy file
	org := &Organizer{config: &config.Config{}}
	dstPath := filepath.Join(tmpDir, "dest.txt")
	if err := org.copyFile(srcPath, dstPath); err != nil {
		t.Fatalf("failed to copy file: %v", err)
	}

	// Verify
	dstContent, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("failed to read destination file: %v", err)
	}
	if string(dstContent) != string(content) {
		t.Errorf("content mismatch: expected %q, got %q", content, dstContent)
	}
}

func TestHardlinkFile(t *testing.T) {
	tmpDir := t.TempDir()

	// Create source file
	srcPath := filepath.Join(tmpDir, "source.txt")
	if err := os.WriteFile(srcPath, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	// Create hardlink
	org := &Organizer{config: &config.Config{}}
	dstPath := filepath.Join(tmpDir, "hardlink.txt")
	if err := org.hardlinkFile(srcPath, dstPath); err != nil {
		t.Skipf("hardlink not supported on this system: %v", err)
	}

	// Verify hardlink exists
	if _, err := os.Stat(dstPath); os.IsNotExist(err) {
		t.Error("hardlink was not created")
	}
}

func TestSymlinkFile(t *testing.T) {
	tmpDir := t.TempDir()

	// Create source file
	srcPath := filepath.Join(tmpDir, "source.txt")
	if err := os.WriteFile(srcPath, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	// Create symlink
	org := &Organizer{config: &config.Config{}}
	dstPath := filepath.Join(tmpDir, "symlink.txt")
	if err := org.symlinkFile(srcPath, dstPath); err != nil {
		t.Skipf("symlink not supported on this system: %v", err)
	}

	// Verify symlink exists
	if _, err := os.Lstat(dstPath); os.IsNotExist(err) {
		t.Error("symlink was not created")
	}
}

func TestNewOrganizer(t *testing.T) {
	libroot.SetForTest(t, "/test")
	cfg := &config.Config{}

	org := NewOrganizer(cfg, nil)
	if org == nil {
		t.Fatal("NewOrganizer returned nil")
	}
	if org.config != cfg {
		t.Error("config not set correctly")
	}
}

func TestOrganizeBook_NilBook(t *testing.T) {
	org := NewOrganizer(&config.Config{}, nil)
	_, _, err := org.OrganizeBook(nil)
	if err == nil {
		t.Fatal("expected error for nil book")
	}
	if !strings.Contains(err.Error(), "book is nil") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestOrganizeBook_EmptyFilePath(t *testing.T) {
	org := NewOrganizer(&config.Config{}, nil)
	book := &database.Book{}
	_, _, err := org.OrganizeBook(book)
	if err == nil {
		t.Fatal("expected error for empty file path")
	}
	if !strings.Contains(err.Error(), "file_path is empty") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestOrganizeBook_NoOpSamePathMissingFile is the regression test for SF-01:
// the FilePath==targetPath fast-path (organizer.go, "Check if source and
// target are the same path") returned success with no os.Stat, so a book row
// whose file was deleted, corrupted, or moved out from under it between the
// last scan and this organize call was still reported organized.
func TestOrganizeBook_NoOpSamePathMissingFile(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")

	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("failed to create source dir: %v", err)
	}

	srcFile := filepath.Join(srcDir, "book.m4b")
	content := []byte("audio content")
	if err := os.WriteFile(srcFile, content, 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "copy",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
		Author:   &database.Author{Name: "Test Author"},
	}

	targetPath, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Fatalf("OrganizeBook failed: %v", err)
	}

	// Simulate a stale DB row: FilePath already equals the computed target
	// (e.g. after a prior successful organize), but the file at that path
	// is gone -- deleted, corrupted, or moved out from under the row before
	// this call runs.
	book.FilePath = targetPath
	if err := os.Remove(targetPath); err != nil {
		t.Fatalf("failed to remove target file to simulate a missing file: %v", err)
	}

	if newPath, _, err := org.OrganizeBook(book); err == nil {
		t.Fatalf("expected OrganizeBook to fail when book.FilePath == targetPath but the file no longer exists; got success with path %q", newPath)
	}
}

func TestOrganizeBook_Copy(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")

	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("failed to create source dir: %v", err)
	}

	// Create source file
	srcFile := filepath.Join(srcDir, "book.m4b")
	content := []byte("audio content")
	if err := os.WriteFile(srcFile, content, 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "copy",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
		Author:   &database.Author{Name: "Test Author"},
	}

	targetPath, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Fatalf("OrganizeBook failed: %v", err)
	}

	// Verify file was copied
	dstContent, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("failed to read destination: %v", err)
	}
	if string(dstContent) != string(content) {
		t.Error("content mismatch")
	}

	// Verify re-organize is idempotent: production updates book.FilePath
	// to the new path after a successful organize, so the next call hits
	// the source==target fast-path and returns the same path.
	book.FilePath = targetPath
	targetPath2, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Fatalf("second OrganizeBook failed: %v", err)
	}
	if targetPath != targetPath2 {
		t.Errorf("expected same path, got %s vs %s", targetPath, targetPath2)
	}
}

func TestOrganizeBook_Hardlink(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")

	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("failed to create source dir: %v", err)
	}

	srcFile := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "hardlink",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
		Author:   &database.Author{Name: "Test Author"},
	}

	targetPath, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Skipf("hardlink not supported: %v", err)
	}

	if _, err := os.Stat(targetPath); err != nil {
		t.Errorf("hardlink was not created: %v", err)
	}
}

func TestOrganizeBook_Symlink(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")

	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("failed to create source dir: %v", err)
	}

	srcFile := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "symlink",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
		Author:   &database.Author{Name: "Test Author"},
	}

	targetPath, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	if _, err := os.Lstat(targetPath); err != nil {
		t.Errorf("symlink was not created: %v", err)
	}
}

func TestOrganizeBook_Auto(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")

	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("failed to create source dir: %v", err)
	}

	srcFile := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "auto",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
		Author:   &database.Author{Name: "Test Author"},
	}

	targetPath, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Fatalf("OrganizeBook with auto failed: %v", err)
	}

	if _, err := os.Stat(targetPath); err != nil {
		t.Errorf("auto strategy did not create file: %v", err)
	}
}

func TestOrganizeBook_UnknownStrategy(t *testing.T) {
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "book.m4b")
	if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, tmpDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{title}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "invalid_strategy",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
	}

	_, _, err := org.OrganizeBook(book)
	if err == nil {
		t.Fatal("expected error for unknown strategy")
	}
	if !strings.Contains(err.Error(), "unknown organization strategy") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestOrganizeBook_MkdirError(t *testing.T) {
	// Use a path that can't have subdirs created
	libroot.SetForTest(t, "/dev/null/impossible")
	cfg := &config.Config{
		FolderNamingPattern:  "{title}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "copy",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: "/tmp/test.m4b",
	}

	_, _, err := org.OrganizeBook(book)
	if err == nil {
		t.Fatal("expected error when creating impossible directory")
	}
	if !strings.Contains(err.Error(), "failed to create target directory") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestExpandPattern_WithSeries(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	seriesNum := 2
	book := &database.Book{
		Title:          "The Two Towers",
		Author:         &database.Author{Name: "J.R.R. Tolkien"},
		Series:         &database.Series{Name: "The Lord of the Rings"},
		SeriesSequence: &seriesNum,
	}

	result, err := org.expandPattern("{author}/{series}/{series_number} - {title}", book)
	if err != nil {
		t.Fatalf("expand pattern failed: %v", err)
	}

	expected := "J.R.R. Tolkien/The Lord of the Rings/2 - The Two Towers"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestExpandPattern_WithAllFields(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	printYear := 2020
	bitrate := 128
	book := &database.Book{
		Title:     "Complete Book",
		Author:    &database.Author{Name: "Author Name"},
		Narrator:  new("Narrator Name"),
		Publisher: new("Publisher Name"),
		Language:  new("English"),
		Edition:   new("First"),
		PrintYear: &printYear,
		ISBN10:    new("1234567890"),
		ISBN13:    new("1234567890123"),
		Bitrate:   &bitrate,
		Codec:     new("AAC"),
		Quality:   new("High"),
	}

	result, err := org.expandPattern("{author} - {title} ({year}) - {narrator}", book)
	if err != nil {
		t.Fatalf("expand pattern failed: %v", err)
	}

	expected := "Author Name - Complete Book (2020) - Narrator Name"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestExpandPattern_EmptyFields(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	book := &database.Book{
		Title: "Book",
	}

	result, err := org.expandPattern("{author} - {title}", book)
	if err != nil {
		t.Fatalf("expand pattern failed: %v", err)
	}

	expected := "Unknown Author - Book"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestExpandPattern_UnresolvedPlaceholder(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	book := &database.Book{
		Title: "Book",
	}

	// Test with a placeholder that won't be resolved
	_, err := org.expandPattern("{title} - {unknown_field}", book)
	if err == nil {
		t.Fatal("expected error for unresolved placeholder")
	}
	if !strings.Contains(err.Error(), "unresolved placeholders") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestExpandPattern_EmptyTitle(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	book := &database.Book{
		Title: "   ",
	}

	result, err := org.expandPattern("{title}", book)
	if err != nil {
		t.Fatalf("expand pattern failed: %v", err)
	}

	if result != defaultTitle {
		t.Errorf("expected %q, got %q", defaultTitle, result)
	}
}

// TestExpandPattern_EmptyNarrator previously asserted that a blank narrator was
// substituted with the literal string "narrator" (defaultNarrator). That default
// was the production bug — it wrote the word "narrator" into real filenames — so
// the test now pins the opposite: a blank narrator expands to nothing.
func TestExpandPattern_EmptyNarrator(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	emptyStr := "   "
	book := &database.Book{
		Title:    "Book",
		Narrator: &emptyStr,
	}

	result, err := org.expandPattern("{narrator}", book)
	if err != nil {
		t.Fatalf("expand pattern failed: %v", err)
	}

	if result != "" {
		t.Errorf("expected an empty expansion, got %q", result)
	}

	// And in a realistic pattern the connector words go with it.
	result, err = org.expandPattern("{title} - read by {narrator}", book)
	if err != nil {
		t.Fatalf("expand pattern failed: %v", err)
	}
	if result != "Book" {
		t.Errorf("expected %q, got %q", "Book", result)
	}
}

// TestExpandPattern_EmptySegmentDropsConnectorWords covers the production bug
// where a book with no narrator was organized to a path containing the literal
// word "narrator".
//
// CORRECTION (2026-08-12): this comment used to cite "2,611 of 3,194
// occupied-path organize failures contained 'read by narrator'", which reads as
// if the narrator literal CAUSED those collisions. It did not. Comparing the
// same colliding target across the fix on production shows the pileup unchanged:
//
//	pre-fix   .../Unknown Title - Unknown Author - read by narrator.mp3   x852
//	post-fix  .../Unknown Title - Unknown Author.mp3                      x848
//
// The literal was correlated with the collisions only because both are symptoms
// of the same missing metadata. The collisions are distinct books (128 rows
// share the title "Clarke, Susanna", 176 share "nobody103 (Jack Voraces)")
// expanding to one identical path, and they need their own fix — see
// todo.d/20260812-organize-collision-anatomy.md. Neither the 3,194 nor the 2,611
// could be reproduced from the logs; do not reuse those numbers.
//
// This test is still correct and still worth keeping: a path containing the
// literal word "narrator" is wrong on its own terms.
//
// The requirement is stronger than "don't substitute a default": with the
// default pattern `{title} - {author} - read by {narrator}`, blanking the
// narrator alone leaves a dangling literal "read by". The whole " - "-delimited
// segment has to go — but only when EVERY placeholder in that segment is empty.
func TestExpandPattern_EmptySegmentDropsConnectorWords(t *testing.T) {
	const defaultPattern = "{title} - {author} - read by {narrator}"

	blank := "   "
	tests := []struct {
		name     string
		pattern  string
		book     *database.Book
		expected string
	}{
		{
			name:    "narrator present is kept with its connector words",
			pattern: defaultPattern,
			book: &database.Book{
				Title:    "Time Pebbles",
				Author:   &database.Author{Name: "Jerry Merritt"},
				Narrator: new("Rob Inglis"),
			},
			expected: "Time Pebbles - Jerry Merritt - read by Rob Inglis",
		},
		{
			name:    "narrator nil drops the whole read-by segment",
			pattern: defaultPattern,
			book: &database.Book{
				Title:  "Time Pebbles",
				Author: &database.Author{Name: "Jerry Merritt"},
			},
			expected: "Time Pebbles - Jerry Merritt",
		},
		{
			name:    "narrator whitespace-only drops the whole read-by segment",
			pattern: defaultPattern,
			book: &database.Book{
				Title:    "Reality Alternatives",
				Author:   &database.Author{Name: "Lesley L. Smith"},
				Narrator: &blank,
			},
			expected: "Reality Alternatives - Lesley L. Smith",
		},
		{
			name:    "empty placeholder mid-string drops only that segment",
			pattern: "{title} - read by {narrator} - {author}",
			book: &database.Book{
				Title:  "Time Pebbles",
				Author: &database.Author{Name: "Jerry Merritt"},
			},
			expected: "Time Pebbles - Jerry Merritt",
		},
		{
			name:    "segment with two placeholders keeps the segment when one is filled",
			pattern: "{title} - {series} {series_number}",
			book: &database.Book{
				Title:  "Book Title",
				Author: &database.Author{Name: "Author Name"},
				Series: &database.Series{Name: "Series Name"},
			},
			expected: "Book Title - Series Name",
		},
		{
			name:    "segment with two placeholders is dropped only when both are empty",
			pattern: "{title} - {series} {series_number}",
			book: &database.Book{
				Title:  "Book Title",
				Author: &database.Author{Name: "Author Name"},
			},
			expected: "Book Title",
		},
		{
			name:    "literal-only segments are never dropped",
			pattern: "{title} - Audiobook - read by {narrator}",
			book: &database.Book{
				Title: "Book Title",
			},
			expected: "Book Title - Audiobook",
		},
		{
			name:    "empty placeholder in parentheses still drops the parens",
			pattern: "{title} ({print_year}) - read by {narrator}",
			book: &database.Book{
				Title: "Book Title",
			},
			expected: "Book Title",
		},
		{
			// The segment split runs on the RAW pattern, never on substituted
			// text — otherwise a title containing " - " would be torn apart.
			name:    "title containing the segment separator survives intact",
			pattern: defaultPattern,
			book: &database.Book{
				Title:    "Foundation - Part 1",
				Author:   &database.Author{Name: "Isaac Asimov"},
				Narrator: new("Scott Brick"),
			},
			expected: "Foundation - Part 1 - Isaac Asimov - read by Scott Brick",
		},
		{
			name:    "title containing the separator survives a dropped sibling segment",
			pattern: defaultPattern,
			book: &database.Book{
				Title:  "Foundation - Part 1",
				Author: &database.Author{Name: "Isaac Asimov"},
			},
			expected: "Foundation - Part 1 - Isaac Asimov",
		},
		{
			name:    "folder pattern with empty series collapses the path component",
			pattern: "{author}/{series}/{title}",
			book: &database.Book{
				Title:  "Book Title",
				Author: &database.Author{Name: "Author Name"},
			},
			expected: "Author Name/Book Title",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			org := &Organizer{config: &config.Config{}}
			result, err := org.expandPattern(tt.pattern, tt.book)
			if err != nil {
				t.Fatalf("expand pattern failed: %v", err)
			}
			if result != tt.expected {
				t.Errorf("pattern %q:\n  expected: %q\n  got:      %q", tt.pattern, tt.expected, result)
			}
			if strings.Contains(strings.ToLower(result), "read by") && tt.book.Narrator == nil {
				t.Errorf("pattern %q leaked a dangling connector: %q", tt.pattern, result)
			}
		})
	}
}

// TestExpandPattern_UnknownPlaceholderIsNotEmpty pins the discriminating case
// for dropEmptyPatternSegments: an unknown placeholder must NOT be treated as
// empty. If it were, a typo'd pattern would have its segment silently deleted
// instead of raising the unresolved-placeholder error.
func TestExpandPattern_UnknownPlaceholderIsNotEmpty(t *testing.T) {
	org := &Organizer{config: &config.Config{}}
	book := &database.Book{
		Title:  "Book Title",
		Author: &database.Author{Name: "Author Name"},
	}

	// {narrator} is empty and {unknown_field} is unknown — they share a
	// segment, so the segment must survive and the error must still fire.
	if _, err := org.expandPattern("{title} - read by {narrator} {unknown_field}", book); err == nil {
		t.Fatal("expected an unresolved-placeholder error, got nil")
	} else if !strings.Contains(err.Error(), "unresolved placeholders") {
		t.Errorf("unexpected error: %v", err)
	}

	// Same, with the unknown placeholder alone in its own segment.
	if _, err := org.expandPattern("{title} - read by {narrator} - {unknown_field}", book); err == nil {
		t.Fatal("expected an unresolved-placeholder error for a lone unknown placeholder, got nil")
	}
}

// TestGenerateTargetPath_EmptyStemFallsBackToTitle covers the new failure mode
// created by dropping empty segments: a pattern that expands to nothing would
// otherwise produce a bare dotfile (".m4b") that every narrator-less book
// collides on.
func TestGenerateTargetPath_EmptyStemFallsBackToTitle(t *testing.T) {
	tmpDir := t.TempDir()
	libroot.SetForTest(t, tmpDir)
	org := &Organizer{
		config: &config.Config{
			FolderNamingPattern: "{author}",
			FileNamingPattern:   "read by {narrator}",
		},
	}

	book := &database.Book{
		Title:    "Time Pebbles",
		Author:   &database.Author{Name: "Jerry Merritt"},
		FilePath: "/source/time-pebbles.m4b",
	}

	got, err := org.generateTargetPath(book)
	if err != nil {
		t.Fatalf("generate target path: %v", err)
	}
	want := filepath.Join(tmpDir, "Jerry Merritt", "Time Pebbles.m4b")
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

func TestCleanupPattern(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"multiple spaces", "Book  Title", "Book Title"},
		{"empty parens", "Book ( )", "Book"},
		{"leading dash", "- Book", "Book"},
		{"trailing dash", "Book -", "Book"},
		{"multiple slashes", "path//to///file", "path/to/file"},
		{"combined", "  Book  ( ) - ", "Book"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cleanupPattern(tt.input)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestSanitizePath(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"simple path", "author/book", "author/book"},
		// Per-component rules now come from SanitizePathComponent: ':' → " -",
		// '<' dropped. The "/" separators are structure and survive.
		{"invalid chars in parts", "auth:or/bo<ok", "auth -or/book"},
		{"multiple parts", "a/b/c", "a/b/c"},
		{"brackets survive in a component", "author/book [Unabridged]", "author/book [Unabridged]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sanitizePath(tt.input)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestStringOrEmpty(t *testing.T) {
	tests := []struct {
		name     string
		input    *string
		expected string
	}{
		{"nil pointer", nil, ""},
		{"empty string", new(""), ""},
		{"non-empty", new("test"), "test"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stringOrEmpty(tt.input)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestCopyFile_ErrorCases(t *testing.T) {
	tmpDir := t.TempDir()
	org := &Organizer{config: &config.Config{}}

	t.Run("source does not exist", func(t *testing.T) {
		err := org.copyFile("/nonexistent/file.txt", filepath.Join(tmpDir, "dest.txt"))
		if err == nil {
			t.Fatal("expected error for nonexistent source")
		}
		if !strings.Contains(err.Error(), "cannot read source file") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("destination path invalid", func(t *testing.T) {
		srcPath := filepath.Join(tmpDir, "source.txt")
		if err := os.WriteFile(srcPath, []byte("test"), 0644); err != nil {
			t.Fatalf("failed to create source: %v", err)
		}

		err := org.copyFile(srcPath, "/dev/null/impossible/dest.txt")
		if err == nil {
			t.Fatal("expected error for invalid destination")
		}
		if !strings.Contains(err.Error(), "cannot create destination file") {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestSymlinkFile_ErrorPath(t *testing.T) {
	org := &Organizer{config: &config.Config{}}

	// Test with invalid source path that has issues with Abs
	err := org.symlinkFile(string([]byte{0x00}), "/tmp/link")
	if err == nil {
		t.Fatal("expected error for invalid source path")
	}
}

func TestGenerateTargetPath_PatternError(t *testing.T) {
	libroot.SetForTest(t, "/tmp")
	org := &Organizer{
		config: &config.Config{
			FolderNamingPattern: "{unknown_placeholder}",
			FileNamingPattern:   "{title}",
		},
	}

	book := &database.Book{
		Title:    "Test",
		FilePath: "/test.m4b",
	}

	_, err := org.generateTargetPath(book)
	if err == nil {
		t.Fatal("expected error for invalid folder pattern")
	}
	if !strings.Contains(err.Error(), "folder pattern") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestGenerateTargetPath_FilePatternError(t *testing.T) {
	libroot.SetForTest(t, "/tmp")
	org := &Organizer{
		config: &config.Config{
			FolderNamingPattern: "{title}",
			FileNamingPattern:   "{unknown_placeholder}",
		},
	}

	book := &database.Book{
		Title:    "Test",
		FilePath: "/test.m4b",
	}

	_, err := org.generateTargetPath(book)
	if err == nil {
		t.Fatal("expected error for invalid file pattern")
	}
	if !strings.Contains(err.Error(), "file pattern") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestOrganizeBook_Reflink(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")

	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("failed to create source dir: %v", err)
	}

	srcFile := filepath.Join(srcDir, "book.m4b")
	if err := os.WriteFile(srcFile, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source file: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "reflink",
	}

	org := NewOrganizer(cfg, nil)
	book := &database.Book{
		Title:    "Test Book",
		FilePath: srcFile,
		Author:   &database.Author{Name: "Test Author"},
	}

	targetPath, _, err := org.OrganizeBook(book)
	if err != nil {
		t.Skipf("reflink not supported: %v", err)
	}

	if _, err := os.Stat(targetPath); err != nil {
		t.Errorf("reflink was not created: %v", err)
	}
}

func TestCopyFile_IOCopyError(t *testing.T) {
	tmpDir := t.TempDir()
	org := &Organizer{config: &config.Config{}}

	// Create a directory with the destination name to cause io.Copy error
	srcPath := filepath.Join(tmpDir, "source.txt")
	if err := os.WriteFile(srcPath, []byte("test"), 0644); err != nil {
		t.Fatalf("failed to create source: %v", err)
	}

	// Create a file, then try to copy to a path where a directory exists
	dstPath := filepath.Join(tmpDir, "subdir", "dest.txt")
	if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		t.Fatalf("failed to create dest dir: %v", err)
	}

	// On some systems, trying to create a file in a read-only directory will fail
	// Let's create the file first and make it read-only after opening
	destFile, err := os.Create(dstPath)
	if err != nil {
		t.Fatalf("failed to create dest: %v", err)
	}
	destFile.Close()

	// Change destination to read-only
	if err := os.Chmod(dstPath, 0444); err != nil {
		t.Skipf("failed to make dest read-only: %v", err)
	}
	defer os.Chmod(dstPath, 0644) // restore permissions for cleanup

	// Now try to copy - should fail on write
	err = org.copyFile(srcPath, dstPath)
	if err == nil {
		t.Log("Expected error for read-only destination, but got none (may be OS-specific)")
	}
}

// TestOrganizeBook_TargetOccupiedByDifferentFilePreservesBothFiles verifies
// that two different files with the same metadata receive deterministic,
// distinct targets instead of overwriting or abandoning the second file.
func TestOrganizeBook_TargetOccupiedByDifferentFilePreservesBothFiles(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("mkdir source: %v", err)
	}

	// Two DIFFERENT source files with the same metadata.
	srcA := filepath.Join(srcDir, "a.m4b")
	srcB := filepath.Join(srcDir, "b.m4b")
	if err := os.WriteFile(srcA, []byte("content A"), 0644); err != nil {
		t.Fatalf("write A: %v", err)
	}
	if err := os.WriteFile(srcB, []byte("content B - totally different"), 0644); err != nil {
		t.Fatalf("write B: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "copy",
	}
	org := NewOrganizer(cfg, nil)

	bookA := &database.Book{
		ID:       "book-a",
		Title:    "Foundation",
		FilePath: srcA,
		Author:   &database.Author{Name: "Asimov"},
	}
	bookB := &database.Book{
		ID:       "book-b",
		Title:    "Foundation",
		FilePath: srcB,
		Author:   &database.Author{Name: "Asimov"},
	}

	// Organize A - should succeed.
	targetA, _, err := org.OrganizeBook(bookA)
	if err != nil {
		t.Fatalf("OrganizeBook(A) failed: %v", err)
	}
	if _, err := os.Stat(targetA); err != nil {
		t.Fatalf("target A missing after organize: %v", err)
	}

	// Organize B - target is now A's file, different inode. The source must
	// receive a suffix rather than overwrite A or return an unusable collision.
	targetB, _, err := org.OrganizeBook(bookB)
	if err != nil {
		t.Fatalf("OrganizeBook(B) failed: %v", err)
	}
	wantTargetB := filepath.Join(dstDir, "Asimov", "Foundation_copy1.m4b")
	if targetB != wantTargetB {
		t.Errorf("OrganizeBook(B) target = %q, want %q", targetB, wantTargetB)
	}

	// B's source file must still exist and be unchanged.
	bContent, err := os.ReadFile(srcB)
	if err != nil {
		t.Fatalf("read B source: %v", err)
	}
	if string(bContent) != "content B - totally different" {
		t.Errorf("B source was modified: %q", bContent)
	}

	// Target A's content must still be A's, not B's.
	aContent, err := os.ReadFile(targetA)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(aContent) != "content A" {
		t.Errorf("target was overwritten by B: %q", aContent)
	}

	// B's organized copy must contain B's bytes under the suffixed name.
	bTargetContent, err := os.ReadFile(targetB)
	if err != nil {
		t.Fatalf("read target B: %v", err)
	}
	if string(bTargetContent) != "content B - totally different" {
		t.Errorf("target B content = %q", bTargetContent)
	}
}

// TestOrganizeBook_NameCollisionDoesNotCreateDedupCandidate verifies that two
// different files sharing metadata are stored at distinct names rather than
// reported as content duplicates.
func TestOrganizeBook_NameCollisionDoesNotCreateDedupCandidate(t *testing.T) {
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "source")
	dstDir := filepath.Join(tmpDir, "output")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("mkdir source: %v", err)
	}

	srcA := filepath.Join(srcDir, "a.m4b")
	srcB := filepath.Join(srcDir, "b.m4b")
	if err := os.WriteFile(srcA, []byte("A"), 0644); err != nil {
		t.Fatalf("write A: %v", err)
	}
	if err := os.WriteFile(srcB, []byte("B"), 0644); err != nil {
		t.Fatalf("write B: %v", err)
	}

	libroot.SetForTest(t, dstDir)
	cfg := &config.Config{
		FolderNamingPattern:  "{author}",
		FileNamingPattern:    "{title}",
		OrganizationStrategy: "copy",
	}
	org := NewOrganizer(cfg, nil)

	th := &testOrganizeHooks{}
	org.SetHooks(th)
	t.Cleanup(func() { org.SetHooks(nil) })

	bookA := &database.Book{
		ID: "book-a", Title: "Foundation", FilePath: srcA,
		Author: &database.Author{Name: "Asimov"},
	}
	bookB := &database.Book{
		ID: "book-b", Title: "Foundation", FilePath: srcB,
		Author: &database.Author{Name: "Asimov"},
	}

	if _, _, err := org.OrganizeBook(bookA); err != nil {
		t.Fatalf("OrganizeBook(A): %v", err)
	}
	if len(th.calls) != 0 {
		t.Errorf("hook fired for successful organize: %v", th.calls)
	}

	targetB, _, err := org.OrganizeBook(bookB)
	if err != nil {
		t.Fatalf("OrganizeBook(B): %v", err)
	}
	if !strings.HasSuffix(targetB, "Foundation_copy1.m4b") {
		t.Errorf("OrganizeBook(B) target = %q, want ...Foundation_copy1.m4b", targetB)
	}
	if len(th.calls) != 0 {
		t.Errorf("name collision created false dedup hook: %v", th.calls)
	}
}
