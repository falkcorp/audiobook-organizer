// file: internal/metafetch/write_hold.go
// guid: d670aa89-e630-49f2-a2c9-fd1bb97f10ad

package metafetch

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/linkintegrity"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
)

// ErrWriteBackHeld is returned by an Unattended write to the files of a book
// tagged policy.TagNoWriteback. A caller reports it as skipped, not failed. An
// Interactive write goes ahead: a person asked for that one book.
var ErrWriteBackHeld = errors.New("metadata: book is tagged " + policy.TagNoWriteback)

// writeHoldPathsFor is how long the held books' file paths are reused. Their
// ids are read again for every book.
const writeHoldPathsFor = time.Minute

// writeHolds is the books whose files no unattended job writes, and those files.
type writeHolds struct {
	ids   map[string]bool
	paths map[string]bool
}

type writeHoldCache struct {
	mu    sync.Mutex
	ids   []string
	at    time.Time
	holds writeHolds
}

func (mfs *Service) writeHolds() (writeHolds, error) {
	ids, err := mfs.db.GetBooksByTag(policy.TagNoWriteback)
	if err != nil {
		return writeHolds{}, fmt.Errorf("list books tagged %s: %w", policy.TagNoWriteback, err)
	}
	if len(ids) == 0 {
		return writeHolds{}, nil
	}
	slices.Sort(ids)
	c := &mfs.writeHoldCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Equal(ids, c.ids) && time.Since(c.at) < writeHoldPathsFor {
		return c.holds, nil
	}
	h := writeHolds{ids: make(map[string]bool, len(ids)), paths: map[string]bool{}}
	for _, id := range ids {
		h.ids[id] = true
		b, err := mfs.db.GetBookByID(id)
		if err != nil {
			return writeHolds{}, fmt.Errorf("read held book %s: %w", id, err)
		}
		if b == nil {
			continue
		}
		paths, err := mfs.presentPaths(b)
		if err != nil {
			return writeHolds{}, err
		}
		for _, p := range paths {
			h.paths[p] = true
		}
	}
	c.ids, c.at, c.holds = ids, time.Now(), h
	return h, nil
}

// presentPaths is the audio files a write to b can reach: those its rows name,
// and its own path when it has no rows or the path is an audio file of its own.
// A folder path next to rows is left out: other books' files can be in it.
func (mfs *Service) presentPaths(b *database.Book) ([]string, error) {
	files, err := mfs.db.GetBookFiles(b.ID)
	if err != nil {
		return nil, fmt.Errorf("read the files of book %s: %w", b.ID, err)
	}
	var out []string
	for _, f := range presentRows(files) {
		out = append(out, f.FilePath)
	}
	if b.FilePath != "" && !slices.Contains(out, b.FilePath) && (len(out) == 0 || linkintegrity.IsAudioFile(b.FilePath)) {
		out = append(out, b.FilePath)
	}
	return out, nil
}

// WriteBackHeld reports whether an unattended job must leave book id's files
// alone: the book is tagged policy.TagNoWriteback, or the files it would write
// belong to a tagged book too (its library copy's, or a file both list). A
// tagged version copy with files of its own does not hold the book.
func (mfs *Service) WriteBackHeld(id string) (bool, error) {
	h, err := mfs.writeHolds()
	if err != nil || len(h.ids) == 0 {
		return false, err
	}
	if h.ids[id] {
		return true, nil
	}
	book, err := mfs.db.GetBookByID(id)
	if err != nil {
		return false, fmt.Errorf("read book %s: %w", id, err)
	}
	if book == nil {
		return false, nil
	}
	target, _ := mfs.existingLibraryCopy(book)
	if target == nil {
		return false, nil
	}
	if h.ids[target.ID] {
		return true, nil
	}
	paths, err := mfs.presentPaths(target)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(paths, func(p string) bool { return h.paths[p] }), nil
}

// refuseHeld is ErrWriteBackHeld for an Unattended write to a held book.
func (mfs *Service) refuseHeld(id string, intent FetchIntent) error {
	if intent != Unattended {
		return nil
	}
	held, err := mfs.WriteBackHeld(id)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("book %s: %w", id, ErrWriteBackHeld)
	}
	return nil
}

// heldCopyIn reports whether book or another copy in its version group is held.
// A write to one of them then stays in that book's own files: the copies of
// such a group may be different recordings.
func (mfs *Service) heldCopyIn(book *database.Book) (bool, error) {
	if book.VersionGroupID == nil || *book.VersionGroupID == "" {
		return false, nil
	}
	h, err := mfs.writeHolds()
	if err != nil || len(h.ids) == 0 {
		return false, err
	}
	members, err := mfs.db.GetBooksByVersionGroup(*book.VersionGroupID)
	if err != nil {
		return false, fmt.Errorf("read version group %s: %w", *book.VersionGroupID, err)
	}
	return h.ids[book.ID] || slices.ContainsFunc(members, func(m database.Book) bool { return h.ids[m.ID] || h.paths[m.FilePath] }), nil
}
