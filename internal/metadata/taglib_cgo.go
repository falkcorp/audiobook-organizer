// file: internal/metadata/taglib_cgo.go
// guid: 7a8b9c0d-1e2f-3a4b-5c6d-7e8f9a0b1c2d
//
// Native CGO bindings to TagLib C API for high-performance tag writing.
// Build with: -tags native_taglib
// Requires static libtag.a, libtag_c.a, libz.a in third_party/taglib/lib/

//go:build native_taglib

package metadata

/*
#cgo CXXFLAGS: -std=c++17 -I${SRCDIR}/../../third_party/taglib/include
void installTagDebugListener(void);
#cgo CFLAGS: -I${SRCDIR}/../../third_party/taglib/include
#cgo LDFLAGS: -L${SRCDIR}/../../third_party/taglib/lib -ltag_c -ltag -lz -lstdc++ -lm -lgcc -lgcc_eh
#include <stdlib.h>
#include "tag_c.h"
*/
import "C"

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"unsafe"

	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

var taglibAvailable = true

// tagTablesMu is held for every taglib_property_* call. TagLib is not safe for
// concurrent use even on separate files: its name tables are process-wide,
// filled on first use, and the ASF one grows while it is read. Two workers in
// such a call at once crashed the app (SIGSEGV in taglib_property_keys). These
// calls work in memory. Opening and saving, which read and write the file, stay
// outside the lock: fillTagTables has filled the only tables they use.
var tagTablesMu sync.Mutex

// writeMetadataWithTaglibInPlace writes tags straight to filePath, skipping the
// fileops.WriteTagsSafe wrapper.
//
// Contract: the caller MUST already be operating on a temp copy created by an
// outer fileops.WriteTagsSafe, and MUST have already resolved the protected-path
// question against the real path. See tagger.WriteTagsInPlace for the full
// rationale — in short, the wrapper was being applied twice, costing four
// full-file hashes and two full-file copies per tag write instead of two and one.
//
// Protected-path resolution is deliberately NOT repeated here: the path handed
// in is a temp file sitting next to the original, so resolving it would be
// meaningless, and the real path was already checked upstream.
func writeMetadataWithTaglibInPlace(filePath string, metadata map[string]interface{}, _ fileops.OperationConfig) error {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("taglib abs path: %w", err)
	}

	tags := buildWriteTagMap(metadata)
	if len(tags) == 0 {
		return fmt.Errorf("no writable metadata supplied")
	}

	if err := writeTagMapWithTaglib(abs, abs, tags); err != nil {
		return fmt.Errorf("taglib write in place: %w", err)
	}
	return nil
}

// writeSingleTagWithTaglibVia writes one tag property without touching others,
// recording the new hashes through rec (nil: no recording). Pass value="" to
// clear the property.
//
// If packageSafeWriteDeps is configured, a protected (Deluge-managed) path is
// refused with tagger.ErrProtectedPathWrite; it is never imported (see SetSafeWriteDeps).
func writeSingleTagWithTaglibVia(ctx context.Context, rec fileops.BookFileHashRecorder, filePath, tagName, value string) error {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("taglib abs: %w", err)
	}

	effectivePath, err := resolvePathForWrite(ctx, abs)
	if err != nil {
		return fmt.Errorf("taglib single-tag resolve: %w", err)
	}

	opts := writeOptionsVia(ctx, rec, effectivePath)
	_, postHash, err := fileops.WriteTagsSafe(effectivePath, func(tmpPath string) error {
		return writeSingleTagToPath(effectivePath, tmpPath, tagName, value)
	}, opts)
	if err != nil {
		return fmt.Errorf("taglib single-tag: %w", err)
	}
	if err := verifyNativeWriteVia(rec, effectivePath, map[string][]string{tagName: {value}}, opts.BookFileID, postHash); err != nil {
		return fmt.Errorf("taglib single-tag: %w", err)
	}
	return nil
}

// writePropertiesWithTaglib writes tags as given, property by property, through
// the safe copy-and-rename write, then reads the file back and fails unless
// every property holds what was asked for, whether or not verify_after_write
// is on: WriteTagProperties promises its caller (an operation revert) that a
// property this writer did not set or remove is an error.
func writePropertiesWithTaglib(ctx context.Context, abs string, tags map[string][]string) error {
	effectivePath, err := resolvePathForWrite(ctx, abs)
	if err != nil {
		return fmt.Errorf("taglib properties resolve: %w", err)
	}
	tags = tagger.FoldTagKeys(tags)
	// writeOptions, like the other native writers: the write records its
	// hashes on the file's book_file row (a revert rewrites the file's bytes,
	// so the row must learn them) and keeps the create_backups backup.
	opts := writeOptions(ctx, effectivePath)
	_, postHash, err := fileops.WriteTagsSafe(effectivePath, func(tmpPath string) error {
		return writeTagMapWithTaglib(effectivePath, tmpPath, tags)
	}, opts)
	if err != nil {
		return fmt.Errorf("taglib properties: %w", err)
	}
	// The installed hash store also gives the failure event its recorder.
	deps := WithBookFileHashes(packageSafeWriteDeps)
	deps.ForceVerify = true
	if err := deps.VerifyWritten(effectivePath, tags, opts.BookFileID, postHash); err != nil {
		return fmt.Errorf("taglib properties: %w", err)
	}
	return nil
}

// verifyNativeWriteVia reads path back and checks every key in want when
// verify_after_write is on, with rec (nil: none) as the hash store and
// provenance recorder and postHash as the event's digest.
func verifyNativeWriteVia(rec fileops.BookFileHashRecorder, path string, want map[string][]string, bookFileID, postHash string) error {
	deps := packageSafeWriteDeps
	if rec != nil {
		deps.HashStore = rec
	}
	return deps.VerifyWritten(path, want, bookFileID, postHash)
}

func writeTagMapWithTaglib(effectivePath, tmpPath string, tags map[string][]string) error {
	err := tagger.WriteKeepingTags(tmpPath, tags, func() error { return saveTagMap(effectivePath, tmpPath, tags) })
	if err != nil {
		return fmt.Errorf("taglib: %s: %w", effectivePath, err)
	}
	return nil
}

func saveTagMap(effectivePath, tmpPath string, tags map[string][]string) error {
	cPath := C.CString(tmpPath)
	defer C.free(unsafe.Pointer(cPath))

	file := C.taglib_file_new(cPath)
	if file == nil {
		return fmt.Errorf("taglib: failed to open %s", effectivePath)
	}
	defer C.taglib_file_free(file)

	if C.taglib_file_is_valid(file) == 0 {
		return fmt.Errorf("taglib: file not valid/supported: %s", effectivePath)
	}

	setTagProperties(file, tags)

	if C.taglib_file_save(file) == 0 {
		return fmt.Errorf("taglib: save failed for %s", effectivePath)
	}
	return nil
}

func setTagProperties(file *C.TagLib_File, tags map[string][]string) {
	tagTablesMu.Lock()
	defer tagTablesMu.Unlock()

	// In a fixed order: TagLib stores new tags in the order they are set, and two
	// identical files given the same tags must stay identical (copies are found by
	// checksum).
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		values := tags[key]
		cKey := C.CString(key)
		if len(values) == 0 || (len(values) == 1 && values[0] == "") {
			C.taglib_property_set(file, cKey, nil)
		} else {
			cVal := C.CString(values[0])
			C.taglib_property_set(file, cKey, cVal)
			C.free(unsafe.Pointer(cVal))
			for _, v := range values[1:] {
				cVal = C.CString(v)
				C.taglib_property_set_append(file, cKey, cVal)
				C.free(unsafe.Pointer(cVal))
			}
		}
		C.free(unsafe.Pointer(cKey))
	}
}

func writeSingleTagToPath(effectivePath, tmpPath, tagName, value string) error {
	return writeTagMapWithTaglib(effectivePath, tmpPath, map[string][]string{tagName: {value}})
}

// resolvePathForWrite runs the pre-flight protection check using the
// package-level safe-write deps. Returns the effective path to write to.
func resolvePathForWrite(ctx context.Context, abs string) (string, error) {
	return tagger.ResolvePathForWrite(ctx, abs, packageSafeWriteDeps)
}

// writeOptions is BookFileHashOptions plus the create_backups decision for
// ctx, the native writer's counterpart of tagger's own writeOptions.
func writeOptions(ctx context.Context, effectivePath string) fileops.WriteTagsSafeOptions {
	return writeOptionsVia(ctx, bookFileHashStore(), effectivePath)
}

// writeOptionsVia is writeOptions recording through rec (nil: no recording).
func writeOptionsVia(ctx context.Context, rec fileops.BookFileHashRecorder, effectivePath string) fileops.WriteTagsSafeOptions {
	var o fileops.WriteTagsSafeOptions
	if rec != nil {
		o = fileops.HashOptionsForPath(rec, effectivePath)
	}
	o.KeepBackup = tagger.BackupWanted(ctx)
	return o
}

// readTagsWithTaglib reads tags from a file via native TagLib (CGO).
// Returns a flat key → list-of-values map, matching the shape of the
// WASM fallback in taglib_support.go so callers can use one code path.
// Used by ExtractMetadata when dhowden/tag fails to parse a file.
func readTagsWithTaglib(filePath string) (map[string][]string, error) {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return nil, fmt.Errorf("taglib read abs: %w", err)
	}

	cPath := C.CString(abs)
	defer C.free(unsafe.Pointer(cPath))

	file := C.taglib_file_new(cPath)
	if file == nil {
		return nil, fmt.Errorf("taglib: failed to open %s", abs)
	}
	defer C.taglib_file_free(file)

	if C.taglib_file_is_valid(file) == 0 {
		return nil, fmt.Errorf("taglib: file not valid/supported: %s", abs)
	}

	tagTablesMu.Lock()
	defer tagTablesMu.Unlock()

	// taglib_property_keys returns a NULL-terminated array of C strings.
	// The array AND each string are owned by taglib and must be freed via
	// taglib_property_free.
	keys := C.taglib_property_keys(file)
	if keys == nil {
		// No properties — not an error, just an empty tag set.
		return map[string][]string{}, nil
	}
	defer C.taglib_property_free(keys)

	tags := map[string][]string{}
	// Walk the NULL-terminated key array.
	keyPtr := unsafe.Pointer(keys)
	for {
		cKey := *(**C.char)(keyPtr)
		if cKey == nil {
			break
		}
		key := C.GoString(cKey)

		// taglib_property_get returns a NULL-terminated value array, also
		// owned by taglib and freed via taglib_property_free.
		values := C.taglib_property_get(file, cKey)
		if values != nil {
			valPtr := unsafe.Pointer(values)
			for {
				cVal := *(**C.char)(valPtr)
				if cVal == nil {
					break
				}
				tags[key] = append(tags[key], C.GoString(cVal))
				valPtr = unsafe.Pointer(uintptr(valPtr) + unsafe.Sizeof(cVal))
			}
			C.taglib_property_free(values)
		}

		keyPtr = unsafe.Pointer(uintptr(keyPtr) + unsafe.Sizeof(cKey))
	}

	return tags, nil
}

func init() {
	C.installTagDebugListener()
	fillTagTables()
}

// fillTagTables makes TagLib fill its MP4 name tables, which it does without a
// lock on first use, by setting a title in a tiny M4A held in memory. It
// reports whether TagLib took the file.
func fillTagTables() bool {
	const m4a = "\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00" +
		"\x00\x00\x00\x3dmoov\x00\x00\x00\x35udta\x00\x00\x00\x2dmeta\x00\x00\x00\x00" +
		"\x00\x00\x00\x21ilst\x00\x00\x00\x19\xa9nam\x00\x00\x00\x11data\x00\x00\x00\x01\x00\x00\x00\x00x"
	// C.CString copies all the bytes, the zeros too.
	data := C.CString(m4a)
	defer C.free(unsafe.Pointer(data))
	stream := C.taglib_memory_iostream_new(data, C.uint(len(m4a)))
	defer C.taglib_iostream_free(stream)
	file := C.taglib_file_new_iostream(stream)
	if file == nil {
		return false
	}
	defer C.taglib_file_free(file)
	if C.taglib_file_is_valid(file) == 0 {
		return false
	}
	keys := C.taglib_property_keys(file)
	if keys == nil {
		return false
	}
	C.taglib_property_free(keys)
	setTagProperties(file, map[string][]string{"TITLE": {"x"}})
	return true
}

//export goTagDebug
func goTagDebug(message *C.char) {
	logger.New("metadata.taglib").Debug("%s", logger.SanitizeLogValue(C.GoString(message)))
}
