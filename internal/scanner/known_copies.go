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
	"runtime"
	"slices"
	"strings"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"golang.org/x/sync/errgroup"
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
	// holdPieces: loose files that read as pieces of one book.
	holdPieces
	// holdStub: they would complete an entry that repeats a listed book.
	holdStub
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
			if !r.Retired && r.FilePath != "" && !flaggedGone(r.Missing, r.FilePath) {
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
	group    string // version group
	titled   bool   // it was found by its whole title
	work     workFacts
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
	// works holds the same books, and hidden versions of listed ones, by the
	// names of workNames. claims and claimedHash are the new books of this run.
	works       map[string][]titleMatch
	series      map[int]string // names by id
	claims      map[string][]*newClaim
	claimedHash map[string]*newClaim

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
		t.books, t.works = map[string][]titleMatch{}, map[string][]titleMatch{}
		lister, ok := database.AsCapability[coreBookLister](store)
		if !ok {
			return // no title check; contents are still compared
		}
		all, err := lister.GetAllBooksCore(0, 0)
		if err != nil {
			t.err = fmt.Errorf("list books: %w", err)
			return
		}
		names := map[int]string{}
		if as, ok := database.AsCapability[authorLister](store); ok {
			authors, err := as.GetAllAuthors()
			if err != nil {
				t.err = fmt.Errorf("list authors: %w", err)
				return
			}
			for _, a := range authors {
				names[a.ID] = a.Name
			}
		}
		t.series = map[int]string{}
		if sl, ok := database.AsCapability[seriesLister](store); ok {
			series, err := sl.GetAllSeries()
			if err != nil {
				t.err = fmt.Errorf("list series: %w", err)
				return
			}
			for _, s := range series {
				t.series[s.ID] = s.Name
			}
		}
		listedGroup := map[string]bool{}
		for i := range all {
			if b := all[i].ToBook(); b.VersionGroupID != nil && database.InLibraryDefaultView(&b) && !database.IsInTrash(&b) {
				listedGroup[*b.VersionGroupID] = true
			}
		}
		for i := range all {
			b := all[i].ToBook()
			t.addLocked(&b)
			listed := database.InLibraryDefaultView(&b) || b.VersionGroupID != nil && *b.VersionGroupID != "" && listedGroup[*b.VersionGroupID]
			if listed && !database.IsInTrash(&b) {
				author := ""
				if b.AuthorID != nil {
					author = names[*b.AuthorID]
				}
				t.addWorkLocked(&b, author)
			}
		}
		t.err = t.loadFilesLocked(store, all)
	})
	return t.err
}

type seriesLister interface {
	GetAllSeries() ([]database.Series, error)
}

type authorLister interface {
	GetAllAuthors() ([]database.Author, error)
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
			if b.VersionGroupID != nil {
				listed[b.ID] = titleMatch{id: b.ID, group: *b.VersionGroupID}
			}
		}
	}
	t.unhashed, t.hashes, t.cuts = map[int64][]storedFile{}, map[string]string{}, map[int][]bookCut{}
	lengths := map[string][]int{}
	add := func(f *database.BookFileCore) {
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
	}
	var flagged []database.BookFileCore
	if err := v.VisitBookFiles(func(f *database.BookFileCore) {
		switch {
		case f.Retired || f.FilePath == "":
		case f.Missing:
			flagged = append(flagged, *f)
		default:
			add(f)
		}
	}); err != nil {
		return fmt.Errorf("list files: %w", err)
	}
	// Tens of thousands of rows are flagged, so the disk is asked in parallel.
	gone := make([]bool, len(flagged))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i := range flagged {
		g.Go(func() error {
			gone[i] = flaggedGone(true, flagged[i].FilePath)
			return nil
		})
	}
	_ = g.Wait()
	for i := range flagged {
		if !gone[i] {
			add(&flagged[i])
		}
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
// Books skip reports are passed over.
func (t *listedTitles) withLengths(lengths []int, skip func(*titleMatch) bool) *titleMatch {
	l := slices.Sorted(slices.Values(lengths))
	if !tellingLengths(l) {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.cuts[len(l)] {
		if !skip(&c.book) && slices.EqualFunc(l, c.lengths, func(a, b int) bool { return max(a-b, b-a) <= 1 }) {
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
	if b.VersionGroupID != nil {
		m.group = *b.VersionGroupID
	}
	if b.Narrator != nil {
		m.narrator = *b.Narrator
	}
	t.books[key] = append(t.books[key], m)
}

// add makes a book this run created known to the files that follow.
func (t *listedTitles) add(b *database.Book, author, series string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.books != nil && b != nil && b.ID != "" {
		if b.SeriesID != nil && t.series != nil && t.series[*b.SeriesID] == "" {
			t.series[*b.SeriesID] = series
		}
		t.addLocked(b)
		if database.InLibraryDefaultView(b) && !database.IsInTrash(b) {
			t.addWorkLocked(b, author)
		}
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

// alikeQuery is what alikeBook compares: the files of one book and what the
// scan or its entry says of it. seconds is the length of a single file, 0 when
// it is still to be read. except is the entry the files are for, if any.
type alikeQuery struct {
	files                   []string
	title, author, narrator string
	series                  string
	position                int
	seconds                 int
	except                  *database.Book
}

func (q *alikeQuery) names() []string { return workNames(q.title, q.path(), q.author) }

func (q *alikeQuery) facts() workFacts {
	return factsOf(q.title, q.series, q.path(), float64(q.position))
}

// path is what names the work: the file, or the folder of several, since a
// part's own name names no work.
func (q *alikeQuery) path() string {
	if len(q.files) > 1 {
		return filepath.Dir(q.files[0])
	}
	return q.files[0]
}

// total is the length of all files, and of each; 0 when one cannot be read.
func (q *alikeQuery) total() (seconds int, lengths []int) {
	probe := diskArrivalProbe(nil)
	if len(q.files) == 1 {
		if q.seconds <= 0 {
			q.seconds = probe.length(q.files[0])
		}
		return q.seconds, []int{q.seconds}
	}
	for _, f := range q.files {
		l := probe.length(f)
		if l <= 0 {
			return 0, nil
		}
		seconds, lengths = seconds+l, append(lengths, l)
	}
	return seconds, lengths
}

// alikeBook returns the listed book q's files look like: by the lengths of its
// parts, by title and length, or by one of its names and about its length.
func alikeBook(ctx context.Context, store scannerStore, q alikeQuery) (*titleMatch, error) {
	titles := listedTitlesFrom(ctx)
	if err := titles.load(store); err != nil {
		return nil, err
	}
	skip := func(m *titleMatch) bool {
		return q.except != nil && (m.id == q.except.ID ||
			m.group != "" && q.except.VersionGroupID != nil && m.group == *q.except.VersionGroupID)
	}
	books, works := titles.withTitle(q.title), titles.withWorkName(longNames(q.names(), q.title, q.files[0]), q.facts())
	if len(q.files) == 1 && len(books)+len(works) == 0 {
		return nil, nil
	}
	drop := func(m titleMatch) bool { return skip(&m) }
	books, works = slices.DeleteFunc(books, drop), slices.DeleteFunc(works, drop)
	authorName := func(id int) (string, error) {
		a, err := store.GetAuthorByID(id)
		if err != nil || a == nil {
			return "", err
		}
		return a.Name, nil
	}
	if m, err := organizerCopy(q, books, authorName); m != nil || err != nil {
		return m, err
	}
	seconds, lengths := q.total()
	if seconds <= 0 {
		return nil, nil
	}
	slack := alikeSlack(seconds)
	if len(q.files) > 1 {
		if m := titles.withLengths(lengths, skip); m != nil {
			if gone, err := pathGone(m.path); err != nil {
				return nil, fmt.Errorf("file of book %s: %w", m.id, err)
			} else if !gone {
				return m, nil
			}
		}
		slack += len(q.files) // each length is rounded
	}
	m, err := findAlike(books, q.files[0], q.author, q.narrator, seconds, slack, authorName)
	if m != nil || err != nil {
		return m, err
	}
	m, err = findAlike(works, q.files[0], q.author, q.narrator, seconds, max(slack, workSlack(seconds)), authorName)
	if m == nil && err == nil && len(q.files) > 1 && slices.Max(lengths)-slices.Min(lengths) <= alikeSlack(slices.Min(lengths)) {
		// A folder with one book two times: each file is the whole of it.
		m, err = findAlike(works, q.files[0], q.author, q.narrator, lengths[0], workSlack(lengths[0]), authorName)
	}
	if m != nil {
		m.same = "a name and about the length of"
	}
	return m, err
}

// organizerCopy returns the listed book that q's files are a second copy of by
// the organizer's own mark: it adds _copyN only when the place for the same
// author and title is taken. The lengths say nothing then, since a copy can be
// a part of the book.
func organizerCopy(q alikeQuery, books []titleMatch, authorName func(id int) (string, error)) (*titleMatch, error) {
	name := filepath.Dir(q.files[0])
	if len(q.files) == 1 {
		name = strings.TrimSuffix(q.files[0], filepath.Ext(q.files[0]))
	}
	if !copySuffix.MatchString(name) || q.author == "" {
		return nil, nil
	}
	for i := range books {
		m := &books[i]
		if m.authorID == nil {
			continue
		}
		theirs, err := authorName(*m.authorID)
		if err != nil {
			return nil, err
		}
		if theirs == "" || !namesMayAgree(q.author, theirs) {
			continue
		}
		if gone, err := pathGone(m.path); err != nil {
			return nil, fmt.Errorf("file of book %s: %w", m.id, err)
		} else if !gone {
			m.same = "marked by the organizer as another copy of"
			return m, nil
		}
	}
	return nil, nil
}

// heldAsPieces is the answer for a file that reads as a piece of a book the
// grouping could not put together.
func heldAsPieces(book *Book) *knownCopy {
	g := book.looseIn
	if g == nil || !g.arePieces(pieceLength) {
		return nil
	}
	return &knownCopy{hold: holdPieces,
		reason: fmt.Sprintf("looks like one of %d pieces of one book in %s; import the folder by hand as one book", len(g.files), filepath.Dir(book.FilePath))}
}

// heldForClaim notes the new book for the rest of the run, or is the answer
// when the same book is already on its way in from another place.
func heldForClaim(ctx context.Context, q alikeQuery, hashes []string) *knownCopy {
	seconds, _ := q.total()
	first := listedTitlesFrom(ctx).claim(newClaim{path: q.files[0], author: q.author, narrator: q.narrator, seconds: seconds, hashes: hashes, work: q.facts()}, q.names())
	if first == nil {
		return nil
	}
	return &knownCopy{hold: holdAlike, reason: fmt.Sprintf("the same book as %s, which this scan imports; import it by hand if it is another recording", first.path)}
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
	q := alikeQuery{files: files, title: book.Title, author: book.Author, narrator: book.Narrator, series: book.Series, position: book.Position, seconds: book.Duration}
	if q.seconds <= 0 && book.fileMediaInfo != nil {
		q.seconds = book.fileMediaInfo.Duration
	}
	alike := func() (*titleMatch, error) {
		if joins, err := joinsItsOtherFiles(store, book); joins || err != nil {
			return nil, err
		}
		return alikeBook(ctx, store, q)
	}
	k, has, err := judgeNewBook(files, hashes, storeContentOwners(store, listedTitlesFrom(ctx), found.byHash), alike)
	if err != nil {
		return nil, fmt.Errorf("skipping import of %s: whether the library has it is undeterminable: %w", book.FilePath, err)
	}
	if k == nil && !personalImport(ctx) {
		if k = heldAsPieces(book); k == nil && len(book.copyPaths) == 0 {
			k = heldForClaim(ctx, q, hashes)
		}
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

// joinsItsOtherFiles reports that the save will link book as a version of the one
// that has the other files its folder was split into (splitWholeCopies). Without
// such a book, book would be listed on its own, so a copy elsewhere counts.
func joinsItsOtherFiles(store scannerStore, book *Book) (bool, error) {
	if len(book.copyPaths) == 0 {
		return false, nil
	}
	siblings, paths, err := sameTitleInFolder(store, book.Title, filepath.Dir(book.FilePath), book.copyPaths)
	if err != nil {
		return false, fmt.Errorf("versions of %s in its folder: %w", book.FilePath, err)
	}
	return slices.ContainsFunc(siblings, func(b database.Book) bool {
		return versionLinkLive(&b) && slices.Contains(paths, b.FilePath)
	}), nil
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
		held = append(held, heldArrival{path: f, why: "the same content as a file of book " + others[0], unsure: true, owner: others[0]})
	}
	return keep, held, nil
}
