// file: internal/reconcile/kept_audio.go
// guid: cca6de02-4e06-4b80-a65f-a78521acb14c

package reconcile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// errAudioNotInKept: the duplicate's file is audio the kept copy does not have,
// so neither the file nor the book is removed.
var errAudioNotInKept = errors.New("the kept copy does not have the duplicate's audio")

// keptAudio is a duplicate's file as it was when it was found identical to the
// kept copy's. The zero value stands for a duplicate with no file to remove.
type keptAudio struct {
	dupPath, keepPath string
	dup, keep         os.FileInfo
}

// compareWithKept answers whether the version-group cleanup may delete the file
// at dupPath: only when the kept copy's file is a different file with the same
// bytes. Otherwise it returns an error wrapping errAudioNotInKept, or
// errPathUnverifiable when it could not tell. Two cases need no comparison and
// return the zero keptAudio: nothing at dupPath, and a file some book_file row
// names, which removeDuplicate never deletes.
func compareWithKept(store any, dupPath, keepPath string) (keptAudio, error) {
	if dupPath == "" {
		return keptAudio{}, nil
	}
	di, err := os.Stat(dupPath)
	if errors.Is(err, os.ErrNotExist) {
		return keptAudio{}, nil
	}
	if err != nil {
		return keptAudio{}, fmt.Errorf("%w: %w", errPathUnverifiable, err)
	}
	if di.IsDir() {
		// The duplicate owns no rows (the caller checked), so any audio in its
		// folder that no row names has only this book to lead to it.
		lost, err := audioguard.Unrecorded(store, &database.Book{FilePath: dupPath}, nil)
		if err != nil {
			return keptAudio{}, fmt.Errorf("%w: %w", errPathUnverifiable, err)
		}
		if lost != "" {
			return keptAudio{}, fmt.Errorf("%w: %s", errAudioNotInKept, lost)
		}
		return keptAudio{}, nil
	}
	named, err := bookFileNamingPath(store, dupPath)
	if err != nil {
		return keptAudio{}, err
	}
	if named != "" {
		return keptAudio{}, nil
	}
	ki, err := os.Stat(keepPath)
	if err != nil || !ki.Mode().IsRegular() || !di.Mode().IsRegular() {
		return keptAudio{}, fmt.Errorf("%w: %s has no file to compare it with", errAudioNotInKept, keepPath)
	}
	if os.SameFile(di, ki) {
		return keptAudio{}, fmt.Errorf("%w a second time: %s and %s are one file", errAudioNotInKept, dupPath, keepPath)
	}
	same, err := sameBytes(dupPath, keepPath, di.Size(), ki.Size())
	if err != nil {
		return keptAudio{}, fmt.Errorf("%w: %w", errPathUnverifiable, err)
	}
	if !same {
		return keptAudio{}, fmt.Errorf("%w: %s differs from %s", errAudioNotInKept, dupPath, keepPath)
	}
	return keptAudio{dupPath: dupPath, keepPath: keepPath, dup: di, keep: ki}, nil
}

// stillHeld refuses unless both files are the ones compared, unchanged.
func (a keptAudio) stillHeld() error {
	if a.dup == nil || a.keep == nil {
		return fmt.Errorf("%w: the file was never compared with it", errAudioNotInKept)
	}
	for path, was := range map[string]os.FileInfo{a.dupPath: a.dup, a.keepPath: a.keep} {
		now, err := os.Stat(path)
		if err != nil || !os.SameFile(now, was) || now.Size() != was.Size() || !now.ModTime().Equal(was.ModTime()) {
			return fmt.Errorf("%w: %s changed since the two were compared", errAudioNotInKept, path)
		}
	}
	return nil
}

func sameBytes(a, b string, sizeA, sizeB int64) (bool, error) {
	if sizeA != sizeB {
		return false, nil
	}
	fa, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer fb.Close()
	const chunk = 1 << 20
	ba, bb := make([]byte, chunk), make([]byte, chunk)
	for {
		na, errA := io.ReadFull(fa, ba)
		nb, errB := io.ReadFull(fb, bb)
		if !bytes.Equal(ba[:na], bb[:nb]) {
			return false, nil
		}
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		switch {
		case errA != nil && !endA:
			return false, errA
		case errB != nil && !endB:
			return false, errB
		case endA != endB:
			return false, nil
		case endA:
			return true, nil
		}
	}
}
