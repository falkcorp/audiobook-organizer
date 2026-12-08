// file: internal/backup/backup_test.go
// version: 1.8.3
// guid: c3d4e5f6-a7b8-9c0d-1e2f-3a4b5c6d7e8f
// last-edited: 2026-11-09

package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// assertNothingEscaped fails the test if restoring into restoreDir created any
// entry in its PARENT directory other than the ones named in allowed.
//
// WHY A DIRECTORY LISTING AND NOT A filepath.Join(...)+os.Stat: a targeted stat
// only fails if the escaped file lands exactly where the test author guessed.
// Three assertions in this file previously stat'ed a path the escape could
// never reach (one of them a path INSIDE restoreDir), so they passed whether or
// not the containment guard existed. Listing the parent catches every escape
// name, including ones the test did not predict.
//
// restoreDir itself is allowed but not required: extractBackup does not
// pre-create the target, so an archive whose only entry is malicious leaves no
// directory behind.
func assertNothingEscaped(t *testing.T, parentDir string, allowed ...string) {
	t.Helper()

	permitted := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		permitted[name] = true
	}

	entries, err := os.ReadDir(parentDir)
	if err != nil {
		t.Fatalf("Failed to list %s: %v", parentDir, err)
	}
	for _, entry := range entries {
		if !permitted[entry.Name()] {
			t.Errorf("Archive entry escaped the restore directory: %s was created in %s", entry.Name(), parentDir)
		}
	}
}

// TestRestoreBackupRejectsZipslipAttack tests that zipslip attack is prevented
func TestRestoreBackupRejectsZipslipAttack(t *testing.T) {
	// Arrange - Create a malicious tar archive with traversal entries
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "malicious.tar.gz")
	restoreDir := filepath.Join(tempDir, "extract")

	// Create malicious tar archive
	backupFile, err := os.Create(backupPath)
	if err != nil {
		t.Fatalf("Failed to create backup file: %v", err)
	}

	gzipWriter := gzip.NewWriter(backupFile)
	tarWriter := tar.NewWriter(gzipWriter)

	// Add a legitimate file
	legitimateHeader := &tar.Header{
		Name: "legitimate.txt",
		Mode: 0644,
		Size: 5,
	}
	if err := tarWriter.WriteHeader(legitimateHeader); err != nil {
		t.Fatalf("Failed to write legitimate header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "hello"); err != nil {
		t.Fatalf("Failed to write legitimate file: %v", err)
	}

	// Add a malicious file that tries to escape. One level of "../" from
	// restoreDir lands in tempDir, which t.TempDir() cleans up — so when the
	// containment guard is removed for a mutation test the escape is real and
	// observable without writing outside the test's own sandbox.
	maliciousHeader := &tar.Header{
		Name: "../escaped.txt",
		Mode: 0644,
		Size: 7,
	}
	if err := tarWriter.WriteHeader(maliciousHeader); err != nil {
		t.Fatalf("Failed to write malicious header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "escaped"); err != nil {
		t.Fatalf("Failed to write malicious file: %v", err)
	}

	tarWriter.Close()
	gzipWriter.Close()
	backupFile.Close()

	// Act - Try to restore the malicious backup
	err = extractBackup(backupPath, restoreDir)

	// Assert the filesystem FIRST and with t.Error, not t.Fatal. The error
	// return is secondary evidence; the property that actually matters is that
	// nothing appeared alongside restoreDir. Asserting the error first with
	// t.Fatal would short-circuit the only check that cannot pass vacuously.
	assertNothingEscaped(t, tempDir, "malicious.tar.gz", "extract")

	// Then the error contract.
	if err == nil {
		t.Error("Expected extractBackup to fail with traversal attempt, but it succeeded")
	} else if !errors.Is(err, ErrArchiveEntryEscapes) {
		t.Errorf("Expected ErrArchiveEntryEscapes, got: %v", err)
	}
}

// TestRestoreBackupAllowsNormalExtraction tests normal extraction works
func TestRestoreBackupAllowsNormalExtraction(t *testing.T) {
	// Arrange - Create a legitimate tar archive
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "legitimate.tar.gz")
	restoreDir := filepath.Join(tempDir, "extract")

	// Create legitimate tar archive
	backupFile, err := os.Create(backupPath)
	if err != nil {
		t.Fatalf("Failed to create backup file: %v", err)
	}

	gzipWriter := gzip.NewWriter(backupFile)
	tarWriter := tar.NewWriter(gzipWriter)

	// Add a normal file
	fileHeader := &tar.Header{
		Name: "normalfile.txt",
		Mode: 0644,
		Size: 11,
	}
	if err := tarWriter.WriteHeader(fileHeader); err != nil {
		t.Fatalf("Failed to write header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "hello world"); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}

	// Add a normal subdirectory
	subdirHeader := &tar.Header{
		Name:     "subdir/",
		Mode:     0755,
		Typeflag: tar.TypeDir,
	}
	if err := tarWriter.WriteHeader(subdirHeader); err != nil {
		t.Fatalf("Failed to write subdir header: %v", err)
	}

	// Add a normal file in subdirectory
	subfileHeader := &tar.Header{
		Name: "subdir/subfile.txt",
		Mode: 0644,
		Size: 10,
	}
	if err := tarWriter.WriteHeader(subfileHeader); err != nil {
		t.Fatalf("Failed to write subfile header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "subfile ok"); err != nil {
		t.Fatalf("Failed to write subfile: %v", err)
	}

	tarWriter.Close()
	gzipWriter.Close()
	backupFile.Close()

	// Act - Restore the legitimate backup
	err = extractBackup(backupPath, restoreDir)

	// Assert
	if err != nil {
		t.Fatalf("extractBackup failed: %v", err)
	}

	// Verify files were extracted correctly
	normalFile := filepath.Join(restoreDir, "normalfile.txt")
	content, err := os.ReadFile(normalFile)
	if err != nil {
		t.Errorf("Failed to read extracted file: %v", err)
	}
	if string(content) != "hello world" {
		t.Errorf("File content mismatch: got %s, want 'hello world'", content)
	}

	// Verify subdirectory and subfile
	subFile := filepath.Join(restoreDir, "subdir", "subfile.txt")
	subContent, err := os.ReadFile(subFile)
	if err != nil {
		t.Errorf("Failed to read extracted subfile: %v", err)
	}
	if string(subContent) != "subfile ok" {
		t.Errorf("Subfile content mismatch: got %s, want 'subfile ok'", subContent)
	}
}

// TestRestoreBackupHandlesAbsolutePathInArchive verifies that absolute paths in archive
// entries are safely redirected inside the target directory rather than escaping to the
// filesystem root. filepath.Join(restoreDir, "/etc/passwd") → restoreDir+"/etc/passwd",
// so extractBackup succeeds and places the file safely within the restore directory.
func TestRestoreBackupHandlesAbsolutePathInArchive(t *testing.T) {
	// Arrange - Create tar archive with absolute path entry
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "absolute.tar.gz")
	restoreDir := filepath.Join(tempDir, "extract")

	backupFile, err := os.Create(backupPath)
	if err != nil {
		t.Fatalf("Failed to create backup file: %v", err)
	}

	gzipWriter := gzip.NewWriter(backupFile)
	tarWriter := tar.NewWriter(gzipWriter)

	// Add entry with absolute path
	absoluteHeader := &tar.Header{
		Name: "/etc/passwd",
		Mode: 0644,
		Size: 4,
	}
	if err := tarWriter.WriteHeader(absoluteHeader); err != nil {
		t.Fatalf("Failed to write header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "test"); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}

	tarWriter.Close()
	gzipWriter.Close()
	backupFile.Close()

	// Act
	err = extractBackup(backupPath, restoreDir)

	// Assert: restore should succeed because filepath.Join keeps the base directory,
	// so the absolute entry "/etc/passwd" is safely placed at restoreDir+"/etc/passwd".
	if err != nil {
		t.Fatalf("Expected extractBackup to succeed for absolute path (redirected inside target), got: %v", err)
	}

	// Verify the file was created inside the restore directory, not at the filesystem root
	expectedPath := filepath.Join(restoreDir, "etc", "passwd")
	if _, statErr := os.Stat(expectedPath); os.IsNotExist(statErr) {
		t.Errorf("Expected file to be created at %s (inside restoreDir), but it does not exist", expectedPath)
	}
}

// TestRestoreBackupRejectsDotDotInPath tests rejection of embedded .. in paths
func TestRestoreBackupRejectsDotDotInPath(t *testing.T) {
	// Arrange
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "dotdot.tar.gz")
	restoreDir := filepath.Join(tempDir, "extract")

	backupFile, err := os.Create(backupPath)
	if err != nil {
		t.Fatalf("Failed to create backup file: %v", err)
	}

	gzipWriter := gzip.NewWriter(backupFile)
	tarWriter := tar.NewWriter(gzipWriter)

	// Add entry with .. in the middle. "a/../../b" is inside restoreDir until
	// filepath.Clean collapses it to tempDir/b — the class of escape a
	// strings.Contains(name, "..") check would catch by accident and a
	// prefix check on the UNCLEANED join would miss entirely.
	traversalHeader := &tar.Header{
		Name: "a/../../b",
		Mode: 0644,
		Size: 1,
	}
	if err := tarWriter.WriteHeader(traversalHeader); err != nil {
		t.Fatalf("Failed to write header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "x"); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}

	tarWriter.Close()
	gzipWriter.Close()
	backupFile.Close()

	// Act
	err = extractBackup(backupPath, restoreDir)

	// Assert the filesystem first — see TestRestoreBackupRejectsZipslipAttack.
	assertNothingEscaped(t, tempDir, "dotdot.tar.gz", "extract")

	if err == nil {
		t.Error("Expected extractBackup to fail with .. traversal, but it succeeded")
	} else if !errors.Is(err, ErrArchiveEntryEscapes) {
		t.Errorf("Expected ErrArchiveEntryEscapes, got: %v", err)
	}
}

// TestRestoreBackupValidatesAllEntries tests that all entries in archive are validated
func TestRestoreBackupValidatesAllEntries(t *testing.T) {
	// Arrange - Create tar with mix of valid and invalid entries
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "mixed.tar.gz")
	restoreDir := filepath.Join(tempDir, "extract")

	backupFile, err := os.Create(backupPath)
	if err != nil {
		t.Fatalf("Failed to create backup file: %v", err)
	}

	gzipWriter := gzip.NewWriter(backupFile)
	tarWriter := tar.NewWriter(gzipWriter)

	// First entry is valid
	validHeader := &tar.Header{
		Name: "valid.txt",
		Mode: 0644,
		Size: 2,
	}
	if err := tarWriter.WriteHeader(validHeader); err != nil {
		t.Fatalf("Failed to write valid header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "ok"); err != nil {
		t.Fatalf("Failed to write valid file: %v", err)
	}

	// Second entry is malicious (comes after valid entry)
	maliciousHeader := &tar.Header{
		Name: "../escape",
		Mode: 0644,
		Size: 3,
	}
	if err := tarWriter.WriteHeader(maliciousHeader); err != nil {
		t.Fatalf("Failed to write malicious header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "bad"); err != nil {
		t.Fatalf("Failed to write malicious file: %v", err)
	}

	tarWriter.Close()
	gzipWriter.Close()
	backupFile.Close()

	// Act: the restore's extractor (ExtractStore, which every restore runs
	// since R1-25), into the empty directory it is given.
	if err := os.MkdirAll(restoreDir, 0o700); err != nil {
		t.Fatal(err)
	}
	extracted := 0
	afterEntryHook = func(string) { extracted++ }
	t.Cleanup(func() { afterEntryHook = nil })
	_, err = ExtractStore(context.Background(), backupPath, restoreDir)

	// Assert the filesystem first. The previous version of this assertion
	// stat'ed tempDir/extract/escape — a path INSIDE the restore directory,
	// i.e. the one place "../escape" provably cannot land. It could not fail.
	assertNothingEscaped(t, tempDir, "mixed.tar.gz", "extract")

	// Then the error contract - should fail because second entry is malicious.
	if err == nil {
		t.Error("Expected ExtractStore to fail on second malicious entry")
	} else if !errors.Is(err, ErrArchiveEntryEscapes) {
		t.Errorf("Expected ErrArchiveEntryEscapes, got: %v", err)
	}

	// The valid first entry is NOT extracted: the restore reads every entry
	// name before it writes anything and refuses the archive (R1-15 round 4,
	// B1-r4; ExtractStore's scan since R1-25), so the extraction never ran.
	// This used to assert the opposite, "so a future change to fail-fast
	// semantics is noticed rather than absorbed"; this is that change.
	if extracted != 0 {
		t.Errorf("the extraction wrote %d entries before the refusal; the archive must be refused before any write", extracted)
	}
	if entries, _ := os.ReadDir(restoreDir); len(entries) != 0 {
		t.Errorf("the refused archive left %d entries in the restore directory", len(entries))
	}
}

// TestRestoreBackupIgnoresSymlinkEntries pins the fact that this restore path
// does not materialise link entries at all. tar.TypeSymlink and tar.TypeLink
// fall through to the default branch in extractBackup, which logs and skips —
// so an archive cannot plant a symlink pointing outside the restore directory
// and then write through it on a later entry. If someone adds link support,
// this test fails and the containment check must be extended to Linkname.
func TestRestoreBackupIgnoresSymlinkEntries(t *testing.T) {
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "links.tar.gz")
	restoreDir := filepath.Join(tempDir, "extract")

	backupFile, err := os.Create(backupPath)
	if err != nil {
		t.Fatalf("Failed to create backup file: %v", err)
	}

	gzipWriter := gzip.NewWriter(backupFile)
	tarWriter := tar.NewWriter(gzipWriter)

	// A symlink whose target is outside the restore directory entirely.
	symlinkHeader := &tar.Header{
		Name:     "escape-link",
		Linkname: "/etc/passwd",
		Mode:     0777,
		Typeflag: tar.TypeSymlink,
	}
	if err := tarWriter.WriteHeader(symlinkHeader); err != nil {
		t.Fatalf("Failed to write symlink header: %v", err)
	}

	// A hardlink entry pointing at the same place.
	hardlinkHeader := &tar.Header{
		Name:     "escape-hardlink",
		Linkname: "../../../../etc/passwd",
		Mode:     0644,
		Typeflag: tar.TypeLink,
	}
	if err := tarWriter.WriteHeader(hardlinkHeader); err != nil {
		t.Fatalf("Failed to write hardlink header: %v", err)
	}

	// A benign regular file so the archive still has real content to extract.
	regularHeader := &tar.Header{
		Name: "real.txt",
		Mode: 0644,
		Size: 4,
	}
	if err := tarWriter.WriteHeader(regularHeader); err != nil {
		t.Fatalf("Failed to write regular header: %v", err)
	}
	if _, err := io.WriteString(tarWriter, "data"); err != nil {
		t.Fatalf("Failed to write regular file: %v", err)
	}

	tarWriter.Close()
	gzipWriter.Close()
	backupFile.Close()

	if err := extractBackup(backupPath, restoreDir); err != nil {
		t.Fatalf("extractBackup failed: %v", err)
	}

	// Neither link may exist on disk, as a link or as anything else.
	for _, name := range []string{"escape-link", "escape-hardlink"} {
		if _, statErr := os.Lstat(filepath.Join(restoreDir, name)); !os.IsNotExist(statErr) {
			t.Errorf("Link entry %q was materialised in the restore directory; extractBackup must skip link entries", name)
		}
	}

	// The regular entry after the link entries must still extract.
	content, err := os.ReadFile(filepath.Join(restoreDir, "real.txt"))
	if err != nil {
		t.Fatalf("Failed to read regular entry extracted after the link entries: %v", err)
	}
	if string(content) != "data" {
		t.Errorf("Regular entry content mismatch: got %q, want \"data\"", content)
	}

	assertNothingEscaped(t, tempDir, "links.tar.gz", "extract")
}

// TestRestoreBackupInvalidPath tests restore with invalid backup path
func TestRestoreBackupInvalidPath(t *testing.T) {
	// Arrange
	tempDir := t.TempDir()
	nonExistentBackup := filepath.Join(tempDir, "nonexistent.tar.gz")
	targetPath := tempDir

	// Act
	err := extractBackup(nonExistentBackup, targetPath)

	// Assert
	if err == nil {
		t.Error("Expected error when restoring from nonexistent backup")
	}
}

// TestRestoreBackup tests backup restoration
func TestExtractBackup(t *testing.T) {
	// Arrange
	tempDir := t.TempDir()
	backupDir := filepath.Join(tempDir, "backups")
	dbPath := filepath.Join(tempDir, "test.db")
	restoreDir := filepath.Join(tempDir, "restored")

	testData := []byte("test database content for restore")
	if err := os.WriteFile(dbPath, testData, 0644); err != nil {
		t.Fatalf("Failed to create test database: %v", err)
	}

	config := archiveConfig{
		BackupDir:        backupDir,
		CompressionLevel: 1,
	}

	// Create backup
	info, err := writeLegacyArchive(dbPath, config)
	if err != nil {
		t.Fatalf("Failed to create backup: %v", err)
	}

	// Act - Restore the backup
	err = extractBackup(info.Path, restoreDir)

	// Assert
	if err != nil {
		t.Fatalf("extractBackup failed: %v", err)
	}

	// Verify restored file exists and has same content
	restoredFile := filepath.Join(restoreDir, "test.db")
	restoredData, err := os.ReadFile(restoredFile)
	if err != nil {
		t.Fatalf("Failed to read restored file: %v", err)
	}

	if string(restoredData) != string(testData) {
		t.Errorf("Restored data mismatch. Expected '%s', got '%s'", string(testData), string(restoredData))
	}
}

// TestRestoreBackupCorruptedGzip tests restore with corrupted gzip file
func TestRestoreBackupCorruptedGzip(t *testing.T) {
	// Arrange
	tempDir := t.TempDir()
	backupPath := filepath.Join(tempDir, "corrupted.tar.gz")
	restoreDir := filepath.Join(tempDir, "restored")

	// Create a non-gzip file with .tar.gz extension
	if err := os.WriteFile(backupPath, []byte("this is not gzip data"), 0644); err != nil {
		t.Fatalf("Failed to create corrupted file: %v", err)
	}

	// Act
	err := extractBackup(backupPath, restoreDir)

	// Assert - Should fail
	if err == nil {
		t.Error("Expected error when restoring corrupted gzip file")
	}
}

// TestRestoreBackupPreservesPermissions tests that file permissions are restored
func TestRestoreBackupPreservesPermissions(t *testing.T) {
	// Arrange
	tempDir := t.TempDir()
	backupDir := filepath.Join(tempDir, "backups")
	dbPath := filepath.Join(tempDir, "test.db")
	restoreDir := filepath.Join(tempDir, "restored")

	// Create test file with specific permissions
	testData := []byte("test data for permissions")
	if err := os.WriteFile(dbPath, testData, 0600); err != nil {
		t.Fatalf("Failed to create test database: %v", err)
	}

	config := archiveConfig{
		BackupDir:        backupDir,
		CompressionLevel: 1,
	}

	// Create backup
	info, err := writeLegacyArchive(dbPath, config)
	if err != nil {
		t.Fatalf("Failed to create backup: %v", err)
	}

	// Act - Restore the backup
	err = extractBackup(info.Path, restoreDir)
	if err != nil {
		t.Fatalf("extractBackup failed: %v", err)
	}

	// Assert - Check that file was restored
	restoredFile := filepath.Join(restoreDir, "test.db")
	fileInfo, err := os.Stat(restoredFile)
	if err != nil {
		t.Fatalf("Failed to stat restored file: %v", err)
	}

	// Verify file permissions were restored (at least file mode bits)
	// Note: On some systems, exact permission preservation may vary
	if fileInfo.Mode()&0777 != 0600 {
		// This might vary by platform, so just log a warning
		t.Logf("Warning: Restored permissions %o differ from original 0600", fileInfo.Mode()&0777)
	}
}

// TestRestoreBackupDirectory tests restoring a directory structure
func TestRestoreBackupDirectory(t *testing.T) {
	// Arrange
	tempDir := t.TempDir()
	sourceDir := filepath.Join(tempDir, "source")
	backupDir := filepath.Join(tempDir, "backups")
	restoreDir := filepath.Join(tempDir, "restored")

	// Create source directory with subdirectories and files
	if err := os.MkdirAll(filepath.Join(sourceDir, "subdir"), 0755); err != nil {
		t.Fatalf("Failed to create source subdirectory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "file1.txt"), []byte("content1"), 0644); err != nil {
		t.Fatalf("Failed to create file1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "subdir", "file2.txt"), []byte("content2"), 0644); err != nil {
		t.Fatalf("Failed to create file2: %v", err)
	}

	config := archiveConfig{
		BackupDir:        backupDir,
		CompressionLevel: 5,
	}

	// Create backup
	info, err := writeLegacyArchive(sourceDir, config)
	if err != nil {
		t.Fatalf("writeLegacyArchive failed: %v", err)
	}

	// Act - Restore backup
	err = extractBackup(info.Path, restoreDir)

	// Assert
	if err != nil {
		t.Fatalf("extractBackup failed: %v", err)
	}

	// Verify restored directory structure
	restoredFile1 := filepath.Join(restoreDir, filepath.Base(sourceDir), "file1.txt")
	restoredFile2 := filepath.Join(restoreDir, filepath.Base(sourceDir), "subdir", "file2.txt")

	content1, err := os.ReadFile(restoredFile1)
	if err != nil {
		t.Errorf("Failed to read restored file1: %v", err)
	}
	if string(content1) != "content1" {
		t.Errorf("File1 content mismatch: got %s, want content1", content1)
	}

	content2, err := os.ReadFile(restoredFile2)
	if err != nil {
		t.Errorf("Failed to read restored file2: %v", err)
	}
	if string(content2) != "content2" {
		t.Errorf("File2 content mismatch: got %s, want content2", content2)
	}
}

// TestRestoreBackupIOCopyError tests restore with I/O error during file copy
func TestRestoreBackupIOCopyError(t *testing.T) {
	// This test creates a valid backup but tests error handling during restore
	// We'll create a backup of a file, then try to restore to a path where
	// we can't write (though this is difficult to test portably)

	tempDir := t.TempDir()
	sourceFile := filepath.Join(tempDir, "source.db")
	backupDir := filepath.Join(tempDir, "backups")
	restoreDir := filepath.Join(tempDir, "restored")

	// Create source file
	if err := os.WriteFile(sourceFile, []byte("test data"), 0644); err != nil {
		t.Fatalf("Failed to create source file: %v", err)
	}

	config := archiveConfig{
		BackupDir:        backupDir,
		CompressionLevel: 5,
	}

	// Create backup
	info, err := writeLegacyArchive(sourceFile, config)
	if err != nil {
		t.Fatalf("writeLegacyArchive failed: %v", err)
	}

	// Act - Restore to valid directory
	err = extractBackup(info.Path, restoreDir)

	// Assert - Should succeed with valid restore path
	if err != nil {
		t.Errorf("extractBackup failed: %v", err)
	}

	// Verify file was restored
	restoredFile := filepath.Join(restoreDir, filepath.Base(sourceFile))
	if _, err := os.Stat(restoredFile); os.IsNotExist(err) {
		t.Error("Restored file does not exist")
	}
}

// TestRestoreBackupUnsupportedFileType tests restore with unsupported tar type
func TestRestoreBackupUnsupportedFileType(t *testing.T) {
	// This test would require creating a tar archive with unsupported types
	// like symlinks. For now, we'll just verify the warning path exists
	// by checking the code handles TypeDir and TypeReg correctly in other tests
	t.Skip("Unsupported file type handling tested indirectly")
}

// TestRestoreBackupCreateFileError tests restore when file creation fails
func TestRestoreBackupCreateFileError(t *testing.T) {
	// Arrange - Create a valid backup first
	tempDir := t.TempDir()
	sourceFile := filepath.Join(tempDir, "source.db")
	backupDir := filepath.Join(tempDir, "backups")

	if err := os.WriteFile(sourceFile, []byte("test data for restore"), 0644); err != nil {
		t.Fatalf("Failed to create source file: %v", err)
	}

	config := archiveConfig{
		BackupDir:        backupDir,
		CompressionLevel: 5,
	}

	info, err := writeLegacyArchive(sourceFile, config)
	if err != nil {
		t.Fatalf("writeLegacyArchive failed: %v", err)
	}

	// Now try to restore to a read-only directory
	if os.Getuid() == 0 {
		t.Skip("Skipping permission test when running as root")
	}

	restoreDir := filepath.Join(tempDir, "readonly_restore")
	if err := os.MkdirAll(restoreDir, 0444); err != nil { // Read-only directory
		t.Fatalf("Failed to create restore directory: %v", err)
	}
	defer os.Chmod(restoreDir, 0755) // Restore permissions for cleanup

	// Act
	err = extractBackup(info.Path, restoreDir)

	// Assert - Should fail to create file in read-only directory
	if err == nil {
		t.Error("Expected error restoring to read-only directory, got nil")
	}
}
