// file: internal/scanner/known_copies.go
// guid: 2ebd964a-1f34-483e-a860-7659c2c752fb

package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// bookHold is why a scan did not import a new book: the library has its audio
// already, or seems to. The files stay where they are, the run's summary counts
// the book and the log names it.
type bookHold int

const (
	holdNone bookHold = iota
	// holdCopy: every file has the content of a file the library lists.
	holdCopy
	// holdHidden: only hidden versions have the content, and their group lists
	// no book either. Nobody can play it, so a person should look.
	holdHidden
	// holdTrashed: only trashed books have the content.
	holdTrashed
	// holdAlike: the title and length of a listed book, or most of its files.
	// It may be another recording.
	holdAlike
)

// knownCopy is judgeNewBook's answer for a book the scan should not import.
type knownCopy struct {
	hold   bookHold
	owners []string
	reason string
}

func (k *knownCopy) asSkip(path string, files []string) *ownershipSkip {
	return &ownershipSkip{Path: path, Owners: k.owners, Reason: k.reason, hold: k.hold, heldFiles: files}
}

// contentOwners are the books whose file on disk has one content hash, by what
// the library shows of them.
// any adds those whose own file is gone or retired: they say nothing about a
// copy, but the content is still shown to nobody they are hidden from.
type contentOwners struct{ listed, hidden, trashed, any []string }

// contentLookup answers contentOwners for a scanned file and its hash. A book
// whose own file is gone does not count: the scanned file may be that file
// after a move.
type contentLookup func(path, hash string) (contentOwners, error)

// judgeNewBook decides whether a book the scan found no row for is audio the
// library has already. It reads only. nil means it is new, or that only part of
// it is known and the rest may be a book of its own.
//
// hashes are the content hashes of files, in order ("" when one could not be
// read). alike is asked only when the content does not settle it.
//
// has is every book that has the content of any of the files, whatever the
// verdict rests on, and the one they look like. A new row is shown to nobody
// those are hidden from.
func judgeNewBook(files, hashes []string, owners contentLookup, alike func() (*titleMatch, error)) (k *knownCopy, has []string, err error) {
	k, has, err = judgeContent(files, hashes, owners, alike)
	if k != nil {
		has = append(has, k.owners...)
	}
	slices.Sort(has)
	return k, slices.Compact(has), err
}

func judgeContent(files, hashes []string, owners contentLookup, alike func() (*titleMatch, error)) (k *knownCopy, has []string, err error) {
	var listed, hidden, trashed []string
	nListed, nHidden, nTrashed := 0, 0, 0
	var unknown []string
	for i, h := range hashes {
		var o contentOwners
		if h != "" {
			if o, err = owners(files[i], h); err != nil {
				return nil, has, err
			}
			has = append(has, o.any...)
		}
		switch {
		case len(o.listed) > 0:
			nListed++
			listed = append(listed, o.listed...)
		case len(o.hidden) > 0:
			nHidden++
			hidden = append(hidden, o.hidden...)
		case len(o.trashed) > 0:
			nTrashed++
			trashed = append(trashed, o.trashed...)
		default:
			unknown = append(unknown, files[i])
		}
	}
	unique := func(ids []string) []string { slices.Sort(ids); return slices.Compact(ids) }
	n := len(files)
	if len(unknown) == 0 && n > 0 {
		switch {
		case nListed == n:
			return &knownCopy{hold: holdCopy, owners: unique(listed), reason: "a copy of a book the library has; its files are left alone"}, has, nil
		case nHidden > 0:
			return &knownCopy{hold: holdHidden, owners: unique(append(hidden, listed...)),
				reason: "only a hidden version has this audio, and no book of its version group is listed; show that one, or import the file by hand"}, has, nil
		default:
			return &knownCopy{hold: holdTrashed, owners: unique(append(trashed, listed...)),
				reason: "only a trashed book has this audio; restore that book, or import the file by hand"}, has, nil
		}
	}
	if n > 1 {
		// Four in five is the bar the segment vote uses for "the same book".
		if known := nListed; known > 0 && known*5 >= n*4 {
			return &knownCopy{hold: holdAlike, owners: unique(listed),
				reason: fmt.Sprintf("%d of %d files are copies of a listed book's; these are not: %s (import them by hand if they are new)", known, n, pathList(unknown))}, has, nil
		}
	}
	m, err := alike()
	if err != nil || m == nil {
		return nil, has, err
	}
	return &knownCopy{hold: holdAlike, owners: []string{m.id},
		reason: fmt.Sprintf("%s book %s, but other content; import it by hand if it is another recording", m.same, m.id)}, has, nil
}

// storeContentOwners is the contentLookup over the store. byHash is the book
// the book-level hash found, which may have no file row.
func storeContentOwners(store scannerStore, idx *listedTitles, byHash *database.Book) contentLookup {
	return func(path, hash string) (contentOwners, error) {
		var out contentOwners
		rows, err := store.BookFilesWithHash(hash)
		if errors.Is(err, database.ErrBookFilesWithHashUnavailable) {
			// memdb is still warming or is known to lack rows. The run's own
			// read of the rows and the single-owner index stand in for it.
			if rows, err = idx.rowsWithHash(store, hash); err != nil {
				return out, err
			}
			b, lerr := store.GetBookBySegmentFileHash(hash)
			if lerr != nil {
				return out, fmt.Errorf("owner of content %s: %w", hash, lerr)
			}
			if b != nil {
				own, ferr := store.GetBookFiles(b.ID)
				if ferr != nil {
					return out, fmt.Errorf("book_files of %s: %w", b.ID, ferr)
				}
				for _, r := range own {
					if r.FileHash == hash || r.OriginalFileHash == hash {
						rows = append(rows, r)
					}
				}
			}
		} else if err != nil {
			return out, fmt.Errorf("owners of content %s: %w", hash, err)
		}
		// More than half of the rows were stored without a hash, so the index
		// says nothing about them (2026-12-26). Those of the same size are read.
		same, err := idx.unhashedWithContent(store, path, hash)
		if err != nil {
			return out, err
		}
		rows = append(rows, same...)
		paths := map[string][]string{}
		for _, r := range rows {
			out.any = append(out.any, r.BookID)
			if !r.Retired && !r.Missing && r.FilePath != "" {
				paths[r.BookID] = append(paths[r.BookID], r.FilePath)
			}
		}
		if byHash != nil && len(paths[byHash.ID]) == 0 && byHash.FilePath != "" {
			paths[byHash.ID] = []string{byHash.FilePath}
		}
		for id, own := range paths {
			there := false
			for _, p := range own {
				gone, gerr := pathGone(p)
				if gerr != nil {
					return out, fmt.Errorf("file of book %s: %w", id, gerr)
				}
				there = there || !gone
			}
			if !there {
				continue
			}
			b, berr := store.GetBookByID(id)
			if berr != nil {
				return out, fmt.Errorf("book %s: %w", id, berr)
			}
			switch {
			case b == nil:
			case database.IsInTrash(b):
				out.trashed = append(out.trashed, id)
			default:
				shown, serr := listedOrInListedGroup(store, b)
				if serr != nil {
					return out, serr
				}
				if shown {
					out.listed = append(out.listed, id)
				} else {
					out.hidden = append(out.hidden, id)
				}
			}
		}
		return out, nil
	}
}

// listedOrInListedGroup reports that the library lists b, or another version of
// the same book in its place.
func listedOrInListedGroup(store scannerStore, b *database.Book) (bool, error) {
	if database.InLibraryDefaultView(b) && !database.IsInTrash(b) {
		return true, nil
	}
	if b.VersionGroupID == nil || *b.VersionGroupID == "" {
		return false, nil
	}
	group, err := store.GetBooksByVersionGroup(*b.VersionGroupID)
	if err != nil {
		return false, fmt.Errorf("version group %s: %w", *b.VersionGroupID, err)
	}
	return slices.ContainsFunc(group, func(o database.Book) bool {
		return database.InLibraryDefaultView(&o) && !database.IsInTrash(&o)
	}), nil
}

// titleMatch is a listed book with the title and length of a scanned file.
type titleMatch struct {
	id       string
	path     string
	seconds  int
	authorID *int
	narrator string
	same     string // what it has in common with the scanned files, for the log
}

// listedTitles finds listed books by title and by the lengths of their files,
// and stored files without a hash by size. One is built per scan run, from one
// read of the library, the first time a new book asks for it.
type listedTitles struct {
	once  sync.Once
	err   error
	mu    sync.Mutex
	books map[string][]titleMatch
	// cuts holds, by number of files, the listed books whose files all have a
	// length: the lengths in ascending order.
	cuts map[int][]bookCut
	// unhashed holds the live rows without a FileHash by size, hashes what was
	// read of them.
	unhashed map[int64][]storedFile
	hashes   map[string]string

	// byHash holds every live row by its hashes. It is built only when the
	// store's own index cannot answer.
	byHashOnce sync.Once
	byHashErr  error
	byHash     map[string][]database.BookFile
}

type bookCut struct {
	book    titleMatch
	lengths []int
}

type storedFile struct{ bookID, path string }

// minCutFiles is how many files a book needs before their lengths identify it.
const minCutFiles = 3

type listedTitlesKey struct{}

func withListedTitles(ctx context.Context) context.Context {
	if _, ok := ctx.Value(listedTitlesKey{}).(*listedTitles); ok {
		return ctx
	}
	return context.WithValue(ctx, listedTitlesKey{}, &listedTitles{})
}

func listedTitlesFrom(ctx context.Context) *listedTitles {
	if t, ok := ctx.Value(listedTitlesKey{}).(*listedTitles); ok {
		return t
	}
	return &listedTitles{}
}

// coreBookLister is the whole-library read listedTitles needs.
type coreBookLister interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
}

func (t *listedTitles) load(store any) error {
	t.once.Do(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.books = map[string][]titleMatch{}
		lister, ok := database.AsCapability[coreBookLister](store)
		if !ok {
			return // no title check; contents are still compared
		}
		all, err := lister.GetAllBooksCore(0, 0)
		if err != nil {
			t.err = fmt.Errorf("list books: %w", err)
			return
		}
		for i := range all {
			b := all[i].ToBook()
			t.addLocked(&b)
		}
		t.err = t.loadFilesLocked(store, all)
	})
	return t.err
}

// bookFileVisitor is the read of every live file row, without copying them.
type bookFileVisitor interface {
	VisitBookFiles(fn func(*database.BookFileCore)) error
}

func (t *listedTitles) loadFilesLocked(store any, all []database.BookCore) error {
	v, ok := database.AsCapability[bookFileVisitor](store)
	if !ok {
		return nil
	}
	listed := map[string]titleMatch{}
	for i := range all {
		if b := all[i].ToBook(); database.InLibraryDefaultView(&b) && !database.IsInTrash(&b) {
			listed[b.ID] = titleMatch{id: b.ID}
		}
	}
	t.unhashed, t.hashes, t.cuts = map[int64][]storedFile{}, map[string]string{}, map[int][]bookCut{}
	lengths := map[string][]int{}
	if err := v.VisitBookFiles(func(f *database.BookFileCore) {
		if f.Retired || f.Missing || f.FilePath == "" {
			return
		}
		if f.FileHash == "" && f.FileSize > 0 {
			t.unhashed[f.FileSize] = append(t.unhashed[f.FileSize], storedFile{f.BookID, f.FilePath})
		}
		if b, ok := listed[f.BookID]; ok {
			sec, _ := f.DurationSec()
			lengths[f.BookID] = append(lengths[f.BookID], sec)
			if b.path == "" {
				b.path = f.FilePath
				listed[f.BookID] = b
			}
		}
	}); err != nil {
		return fmt.Errorf("list files: %w", err)
	}
	for id, l := range lengths {
		if slices.Sort(l); tellingLengths(l) {
			t.cuts[len(l)] = append(t.cuts[len(l)], bookCut{listed[id], l})
		}
	}
	return nil
}

// rowsWithHash is BookFilesWithHash for a run whose memdb cannot answer it.
func (t *listedTitles) rowsWithHash(store any, hash string) ([]database.BookFile, error) {
	t.byHashOnce.Do(func() {
		t.byHash = map[string][]database.BookFile{}
		v, ok := database.AsCapability[completeBookFileLister](store)
		if !ok {
			t.byHashErr = database.ErrBookFilesWithHashUnavailable
			return
		}
		all, err := v.GetAllBookFilesCoreComplete()
		t.byHashErr = err
		for i := range all {
			f := &all[i]
			row := database.BookFile{BookID: f.BookID, FilePath: f.FilePath, Missing: f.Missing}
			for _, h := range []string{f.FileHash, f.OriginalFileHash} {
				if l := t.byHash[h]; h != "" && (len(l) == 0 || l[len(l)-1].FilePath != row.FilePath || l[len(l)-1].BookID != row.BookID) {
					t.byHash[h] = append(l, row)
				}
			}
		}
	})
	if t.byHashErr != nil {
		return nil, fmt.Errorf("list files by content: %w", t.byHashErr)
	}
	rows := slices.Clone(t.byHash[hash])
	retired, _, err := database.RetiredHoldersOfHash(store, hash)
	if err != nil {
		return nil, fmt.Errorf("retired owners of content %s: %w", hash, err)
	}
	for _, r := range retired {
		rows = append(rows, database.BookFile{BookID: r.BookID, Retired: true})
	}
	return rows, nil
}

// completeBookFileLister is the read of every live row that never answers from
// a memdb known to lack some.
type completeBookFileLister interface {
	GetAllBookFilesCoreComplete() ([]database.BookFileCore, error)
}

// tellingLengths reports that sorted lengths can identify a book: all are
// known, and they are not one length over and over, as in a rip cut by time.
func tellingLengths(sorted []int) bool {
	return len(sorted) >= minCutFiles && sorted[0] > 0 && len(slices.Compact(slices.Clone(sorted))) >= minCutFiles
}

// withLengths returns the listed book cut into files of the same lengths, each
// within a second, or nil.
func (t *listedTitles) withLengths(lengths []int) *titleMatch {
	l := slices.Sorted(slices.Values(lengths))
	if !tellingLengths(l) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.cuts[len(l)] {
		if slices.EqualFunc(l, c.lengths, func(a, b int) bool { return max(a-b, b-a) <= 1 }) {
			m := c.book
			m.same = fmt.Sprintf("%d files of the same lengths as", len(l))
			return &m
		}
	}
	return nil
}

// unhashedWithContent returns the rows without a hash whose file has the size
// and the content of path.
func (t *listedTitles) unhashedWithContent(store scannerStore, path, hash string) ([]database.BookFile, error) {
	if err := t.load(store); err != nil {
		return nil, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, nil // the save finds out for itself that the file is gone
	}
	t.mu.Lock()
	cands := slices.Clone(t.unhashed[fi.Size()])
	t.mu.Unlock()
	var out []database.BookFile
	for _, c := range cands {
		if c.path == path {
			continue
		}
		t.mu.Lock()
		h, read := t.hashes[c.path]
		t.mu.Unlock()
		if !read {
			if h, err = ComputeFileHash(c.path); err != nil {
				h = "" // gone or unreadable: no evidence of a copy
			}
			t.mu.Lock()
			t.hashes[c.path] = h
			t.mu.Unlock()
		}
		if h != "" && h == hash {
			out = append(out, database.BookFile{BookID: c.bookID, FilePath: c.path, FileHash: h})
		}
	}
	return out, nil
}

func (t *listedTitles) addLocked(b *database.Book) {
	key := titleKey(b.Title)
	if key == "" || b.Duration == nil || !database.InLibraryDefaultView(b) || database.IsInTrash(b) {
		return
	}
	m := titleMatch{id: b.ID, path: b.FilePath, seconds: *b.Duration, authorID: b.AuthorID}
	if b.Narrator != nil {
		m.narrator = *b.Narrator
	}
	t.books[key] = append(t.books[key], m)
}

// add makes a book this run created known to the files that follow.
func (t *listedTitles) add(b *database.Book) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.books != nil && b != nil && b.ID != "" {
		t.addLocked(b)
	}
}

func (t *listedTitles) withTitle(title string) []titleMatch {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.books[titleKey(title)])
}

var (
	bracketed  = regexp.MustCompile(`\([^()]*\)|\[[^\[\]]*\]`)
	titleBreak = regexp.MustCompile(`[^\p{L}\p{N}]+`)
)

// titleKey folds case, punctuation, a trailing _copyN and notes in brackets
// ("(Unabridged)"). A title that is nothing but a bracket keeps it.
func titleKey(title string) string {
	fold := func(s string) string {
		return strings.TrimSpace(titleBreak.ReplaceAllString(strings.ToLower(s), " "))
	}
	title = copySuffix.ReplaceAllString(strings.TrimSpace(title), "")
	if k := fold(bracketed.ReplaceAllString(title, " ")); k != "" {
		return k
	}
	return fold(title)
}

// alikeSlack is how far apart, in seconds, two whole books may be and still
// have "the same length": other formats pad the end.
func alikeSlack(seconds int) int { return max(5, seconds/1000) }

// findAlike returns the listed book with title and length of the scanned
// files, or nil. An author or narrator both sides name must share a name; one
// that is missing says nothing. A book in the file's own folder in another
// format is left to applySmartVersionLink, which links the two as versions.
func findAlike(books []titleMatch, path, author, narrator string, seconds, slack int, authorName func(id int) (string, error)) (*titleMatch, error) {
	if seconds < arrivalWholeFileSec {
		return nil, nil // a chapter's title and length say too little
	}
	for i := range books {
		m := &books[i]
		if d := max(m.seconds-seconds, seconds-m.seconds); d > slack {
			continue
		}
		if filepath.Dir(m.path) == filepath.Dir(path) && !strings.EqualFold(filepath.Ext(m.path), filepath.Ext(path)) {
			continue
		}
		if m.authorID != nil && author != "" {
			theirs, err := authorName(*m.authorID)
			if err != nil {
				return nil, err
			}
			if !namesMayAgree(author, theirs) {
				continue
			}
		}
		if !namesMayAgree(narrator, m.narrator) {
			continue
		}
		// The scanned file may be this book's own, moved and tagged anew.
		if gone, err := pathGone(m.path); err != nil {
			return nil, fmt.Errorf("file of book %s: %w", m.id, err)
		} else if gone {
			continue
		}
		m.same = "the title and length of"
		return m, nil
	}
	return nil, nil
}

// namesMayAgree is false only when both sides name someone and no word of
// three letters or more is in both.
func namesMayAgree(a, b string) bool {
	words := func(s string) []string {
		s = titleKey(s)
		if s == "" || strings.HasPrefix(s, "unknown") || s == "narrator" || s == "various" {
			return nil
		}
		return slices.DeleteFunc(strings.Fields(s), func(w string) bool { return len([]rune(w)) < 3 })
	}
	x, y := words(a), words(b)
	if len(x) == 0 || len(y) == 0 {
		return true
	}
	return slices.ContainsFunc(x, func(w string) bool { return slices.Contains(y, w) })
}

// holdKnownCopy is judgeNewBook for the save: nil when the book is imported.
func holdKnownCopy(ctx context.Context, store scannerStore, book *Book, found *scanExisting, fileHash *string) (*ownershipSkip, error) {
	files, err := scannedFilesOf(book)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	hashes := make([]string, len(files))
	for i, f := range files {
		switch {
		case f == book.FilePath && fileHash != nil:
			hashes[i] = *fileHash
		case book.SegmentHashes[f] != "":
			hashes[i] = book.SegmentHashes[f]
		default:
			if hashes[i], err = ComputeFileHash(f); err != nil {
				hashes[i] = "" // unknown, so never a reason to hold the book
				continue
			}
			if book.SegmentHashes == nil {
				book.SegmentHashes = map[string]string{}
			}
			book.SegmentHashes[f] = hashes[i] // the row writer uses it
		}
	}
	alike := func() (*titleMatch, error) {
		if len(book.copyPaths) > 0 {
			return nil, nil // split from its chapters on purpose, as a version
		}
		titles := listedTitlesFrom(ctx)
		if err := titles.load(store); err != nil {
			return nil, err
		}
		probe, books := diskArrivalProbe(nil), titles.withTitle(book.Title)
		seconds, slack := 0, 0
		if len(files) == 1 {
			if seconds = book.Duration; seconds <= 0 && book.fileMediaInfo != nil {
				seconds = book.fileMediaInfo.Duration
			}
			if len(books) > 0 && seconds <= 0 {
				seconds = probe.length(files[0])
			}
		} else {
			lengths := make([]int, len(files))
			for i, f := range files {
				if lengths[i] = probe.length(f); lengths[i] <= 0 {
					return nil, nil // the total is unknown
				}
				seconds += lengths[i]
			}
			if m := titles.withLengths(lengths); m != nil {
				if gone, err := pathGone(m.path); err != nil {
					return nil, fmt.Errorf("file of book %s: %w", m.id, err)
				} else if !gone {
					return m, nil
				}
			}
			slack = len(files) // each length is rounded
		}
		slack += alikeSlack(seconds)
		return findAlike(books, files[0], book.Author, book.Narrator, seconds, slack, func(id int) (string, error) {
			a, aerr := store.GetAuthorByID(id)
			if aerr != nil || a == nil {
				return "", aerr
			}
			return a.Name, nil
		})
	}
	k, has, err := judgeNewBook(files, hashes, storeContentOwners(store, listedTitlesFrom(ctx), found.byHash), alike)
	if err != nil {
		return nil, fmt.Errorf("skipping import of %s: whether the library has it is undeterminable: %w", book.FilePath, err)
	}
	if k == nil || personalImport(ctx) && k.hold != holdCopy {
		// Imported, but shown to nobody the owners of its content are hidden from.
		for _, id := range has {
			b, err := store.GetBookByID(id)
			if err != nil {
				return nil, fmt.Errorf("skipping import of %s: who may see book %s is undeterminable: %w", book.FilePath, id, err)
			}
			if b != nil {
				found.narrowFrom = append(found.narrowFrom, b)
			}
		}
		for _, b := range []*database.Book{found.byHash, found.bySegments} {
			if b != nil {
				found.narrowFrom = append(found.narrowFrom, b)
			}
		}
		if k != nil {
			// The person chose these files. They become a book of their own, not
			// a version of a hidden or trashed one.
			found.byHash, found.bySegments = nil, nil
		}
		return nil, nil
	}
	return k.asSkip(book.FilePath, files), nil
}

// copyOfOutsideBook reports that path is in the library folder and owner, a book
// with the same content, is stored outside it.
func copyOfOutsideBook(rootDir, path string, owner *database.Book) bool {
	return owner != nil && rootDir != "" && pathutil.IsWithin(path, rootDir) && !pathutil.IsWithin(owner.FilePath, rootDir)
}

// linkedElsewhere is the skip for content of a book that is in a version group
// and whose own files are gone. Until 2026-12-26 such a file was skipped without
// a word and counted as saved.
func linkedElsewhere(book *Book, owner *database.Book) *ownershipSkip {
	files, _ := scannedFilesOf(book)
	return &ownershipSkip{Path: book.FilePath, Owners: []string{owner.ID}, hold: holdAlike, heldFiles: files,
		Reason: fmt.Sprintf("the audio of book %s, whose own file %s is gone; that book has other versions, so the file was not taken over", owner.ID, owner.FilePath)}
}

// holdCopiesOfOtherBooks takes the arrivals out of add whose content another
// listed book has. A file with a part number stays: the book has no such part
// yet (sortArrivals), and a box set or a second edition holding the same
// recording does not make this book complete.
func holdCopiesOfOtherBooks(ctx context.Context, store scannerStore, ownerID string, add []string, held []heldArrival, known map[string]string) ([]string, []heldArrival, error) {
	owners, probe := storeContentOwners(store, listedTitlesFrom(ctx), nil), diskArrivalProbe(known)
	var keep []string
	for _, f := range add {
		if len(partNameOf(f).numbers) > 0 {
			keep = append(keep, f)
			continue
		}
		h, err := probe.hash(f)
		if err != nil {
			return nil, nil, fmt.Errorf("hash %s: %w", f, err)
		}
		o, err := owners(f, h)
		if err != nil {
			return nil, nil, err
		}
		others := slices.DeleteFunc(o.listed, func(id string) bool { return id == ownerID })
		if len(others) == 0 {
			keep = append(keep, f)
			continue
		}
		slices.Sort(others)
		held = append(held, heldArrival{path: f, why: "the same content as a file of book " + others[0], unsure: true})
	}
	return keep, held, nil
}
