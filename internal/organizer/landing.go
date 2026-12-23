// file: internal/organizer/landing.go
// guid: 5c1e9a3b-7d42-4f6e-9b8a-2e0c4d7f1a35

package organizer

// Landing is what an organize physically produced for one book: the answer to
// "where DID the files go", as distinct from a plan's "where WOULD they go".
//
// It exists because the two used to be conflated. OrganizeBookDirectory copied
// files and returned a source->destination map, OrganizeDirectoryBook threw
// the map away and returned only the directory, and CreateOrganizedVersion then
// RECOMPUTED the plan and adopted whatever file existed at each planned target.
// When two books planned the same target — same title, same author pattern —
// the loser's organize skipped the occupied path, and CreateOrganizedVersion
// pointed the loser's book_file row at the winner's audio, counted as success.
// Threading the landing through instead of re-deriving it removes the seam.
type Landing struct {
	// cloneSources pins the exact source row IDs and paths for a partial
	// library clone. Ordinary organizes still require a full landing.
	cloneSources map[string]string

	// planned is book_file id -> FilePath for the rows that were present when
	// a directory organize was planned. createOrganizedVersion reads the rows
	// again and refuses a present row that is neither in here at the same path
	// nor a landed file. nil (a Landing not built by organizeBookDirectory)
	// skips the check.
	planned map[string]string

	// CopyID, when set, is the id the organized copy's row is created under
	// (createOrganizedVersion). A caller that holds the book's lock also holds
	// this id from before the copy exists (organizeBooksHeld), so no other
	// run can list and lock the new row while this organize is still writing
	// it, and the ident: rows CreateBook stages with it are written under its
	// lock. Empty mints one, unheld (callers that hold no book lock).
	CopyID string

	// Path is the book's new path: the target directory for a multi-file book,
	// the organized file otherwise.
	Path string

	// Files maps each source path that LANDED to its organized path, for a
	// directory book. A landed file was either written by this organize or
	// adopted because the occupant was proven (by hash) to be this file. nil
	// for a single-file book; IsDir reports on that.
	Files map[string]string

	// Created lists the paths this organize WROTE — the subset of Files values
	// (or Path, for a single file) that did not exist before it ran. A rollback
	// may remove exactly these and nothing else: an adopted file was there
	// first and some other row may name it.
	Created []string

	// InPlace reports that the book was already under the library root and
	// was RENAMED there (ReOrganizeInPlace rewrote its existing rows) rather
	// than copied into a new organized version. Callers branch on this to
	// decide whether to stamp the existing book or create a version row for
	// it; they must never re-derive it from a RootDir prefix test of their
	// own. The HTTP handler did exactly that against a RootDir snapshot taken
	// at startup while OrganizeOneBook read the live value, and after a
	// runtime root_dir change the two disagreed: the file was moved in place
	// and then a second book row was created at the same path.
	InPlace bool

	// SourcePath is the book's path BEFORE this organize, set for an in-place
	// landing. reOrganizeInPlace rewrites book.FilePath to the new path as it
	// moves the file, so by the time CommitLanding runs the book no longer
	// says where it came from; the move record's old value comes from here.
	// Empty for a copy landing, whose book row is not touched.
	SourcePath string

	// SourceLibraryState is the book's library_state BEFORE this organize,
	// set alongside SourcePath for the same reason: reOrganizeInPlace sets the
	// in-memory book to "organized" as it moves it, so the state-change record
	// read from the book would say organized -> organized.
	SourceLibraryState string

	// Resolution is set when an in-place landing met an occupied destination
	// and resolved it: adopted as a version of the occupant's book (Path is
	// then the unchanged source) or moved to a _copyN name. nil when the
	// target was free.
	Resolution *InPlaceResolution

	// MultiFile reports an in-place landing that moved a multi-file book whose
	// path was one of its files (reOrganizeMultiFileInPlace): Path is the new
	// directory, SourcePath the old first file, and FileMoves each file that
	// moved. CommitLanding records those as per-file moves, never as one
	// organize_rename.
	MultiFile bool
	FileMoves []BookFileMove
}

// IsDir reports whether the landing describes a multi-file (directory) book.
func (l *Landing) IsDir() bool { return l != nil && l.Files != nil }
