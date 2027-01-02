// file: internal/metadata/verify_write.go
// guid: 9d2f6c80-1b7e-4e53-a4c9-3f8b5a0d7e61
//
// verify_after_write for the metafetch write-back, whose tag write runs inside
// its own fileops.WriteTagsSafe rather than through tagger.WriteTagsSafe. It
// verifies through tagger's SafeWriteDeps.VerifyWritten, the code
// tagger.WriteTagsSafe and the native (cgo) writers in taglib_cgo.go use, so
// the setting behaves the same in every build variant.

package metadata

import (
	"fmt"
	"path/filepath"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// WriteMetadataToFileAtomic writes metadata to filePath through
// fileops.WriteTagsSafe (temp copy, tag write, atomic rename; opts decides the
// hash recording and backup). When verify_after_write is on, the written copy is
// read before the rename, and the write fails with tagger.ErrVerifyAfterWrite
// unless the tags landed. The file is as it was on any error.
//
// It is writeMetadataToFileInPlace inside the safe wrapper, for the callers
// that already resolved the protected-path question on filePath (the metafetch
// write-back). deps carries the book_file store the verification event is
// recorded through, and bookFileID (opts.BookFileID) the row it names.
//
// What is verified depends on which writer made the write. A write the native
// taglib writer made is checked against everything it was asked to write
// (buildWriteTagMap). If native TagLib failed and a CLI writer (AtomicParsley,
// eyeD3 or metaflac) wrote the file, it is checked against the tags that
// writer sets and TagLib reads back under a stable name (cliWriterTags): those
// tools write a different tag set (no AUDIOBOOK_ORGANIZER_* freeform tags from
// AtomicParsley, no LABEL or DESCRIPTION), so the native map is not what they
// were asked for. A CLI write that left such a tag missing fails verification
// like a native one.
func WriteMetadataToFileAtomic(filePath string, metadata map[string]any, config fileops.OperationConfig,
	opts fileops.WriteTagsSafeOptions, deps tagger.SafeWriteDeps) error {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		abs = filePath
	}
	if _, _, err := fileops.WriteTagsSafe(filePath, func(tmpPath string) error {
		nativeWrote, err := writeMetadataToFileInPlace(tmpPath, metadata, config)
		if err != nil {
			return err
		}
		want := cliWriterTags(filePath, metadata)
		if nativeWrote {
			want = tagger.FoldTagKeys(buildWriteTagMap(metadata))
		}
		return deps.VerifyWritten(tmpPath, abs, want, opts.BookFileID)
	}, opts); err != nil {
		return fmt.Errorf("write metadata to %s: %w", filePath, err)
	}
	return nil
}
