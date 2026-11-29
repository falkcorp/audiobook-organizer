// file: internal/scanner/folder_book.go
// version: 1.0.0
// guid: db69758a-cdfe-41ca-9d2b-d8eb9895b392
// last-edited: 2026-11-29

package scanner

import (
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// MaxFolderBookFiles is the most audio files one folder may give a single book.
// It is the scan's own ceiling (maxDirectoryBookFiles), exported so a caller
// that imports a named folder as one book can refuse an oversized folder up
// front, with an answer, instead of handing it to CreateFolderBookFiles, which
// refuses by logging and creating nothing.
const MaxFolderBookFiles = maxDirectoryBookFiles

// CreateFolderBookFiles creates the book_file rows of ONE book whose row
// already exists with FilePath == folderPath, one row per entry of files, using
// the same creation path as a scanned multi-file book
// (createBookFilesForBookWithAudio): the file list is taken as given, each row
// reads its file's tags and content hash, and the track/disc numbers the tags
// state replace the list-order positions only when metadata.JudgeTagPositions
// trusts them for the book as a whole.
//
// files must be every audio file of the book, in the order a book falls back to
// when its tag numbers are refused (natural filename order). It is passed
// explicitly: with an empty list the scan path re-reads the folder, which would
// attach files the caller did not choose.
//
// hashes (filePath -> content hash, ComputeFileHash) is optional; a file with
// an entry is not hashed again. A caller with many files computes them
// concurrently and hands the map over, because the row loop here is sequential.
//
// It returns nothing, and that is not an oversight to paper over: the scan path
// reports a missing store, a failed lookup, the MaxFolderBookFiles ceiling, a
// retired claim and a failed batch write only in the log, and the rows it did
// write are not distinguishable from the result. A caller MUST read the book's
// rows back (GetBookFiles) and compare them with files before it reports
// success. It uses the store set by SetStore, not one the caller holds.
func CreateFolderBookFiles(folderPath string, files []string, hashes map[string]string, scanLog logger.Logger) {
	// keepFilePath: the book's FilePath is the folder already, so there is
	// nothing to normalize, and a refusal must never move the row.
	createBookFilesForBookWithAudio(folderPath, files, scanLog, keepFilePath, hashes, nil, MaxFolderBookFiles, nil)
}
