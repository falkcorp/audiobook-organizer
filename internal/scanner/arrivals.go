// file: internal/scanner/arrivals.go
// guid: ba2e7034-8efb-4cb5-a924-6749d16a5903

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

const (
	// arrivalLengthSlack is how far two lengths may be apart, in seconds, and
	// still be "the same": rows store whole seconds, rounded or cut.
	arrivalLengthSlack = 1
	// arrivalWholeFileSec is the length from which one file can be a whole book
	// on its own, so that an equal length says something without a like name.
	// Shorter files are often cut to one fixed length by the ripper.
	arrivalWholeFileSec = 20 * 60
)

// heldArrival is a file that arrived beside a book's files and was not added
// to the book.
type heldArrival struct {
	path string
	// like is the book's file it repeats, or seems to; "" when it is the book
	// as a whole.
	like string
	why  string
	// unsure is set when the two only look alike. It may be new audio, so it is
	// reported apart, and an import a person started adds it.
	unsure bool
	// owner is the other book that has the content, "" when it is the book the
	// file arrived for.
	owner string
}

// arrivalProbe is what sortArrivals reads from files. The replay of a scan over
// saved records brings its own.
type arrivalProbe struct {
	hash   func(path string) (string, error)
	length func(path string) int // seconds, 0 when unknown
}

func diskArrivalProbe(known map[string]string) arrivalProbe {
	return arrivalProbe{
		hash: func(path string) (string, error) {
			if h := known[path]; h != "" {
				return h, nil
			}
			return ComputeFileHash(path)
		},
		length: func(path string) int {
			bf := &database.BookFile{FilePath: path}
			bookfileaudio.EnsureDuration(bf, bookfileaudio.Known{}, nil)
			sec, _ := bf.DurationSec()
			return sec
		},
	}
}

// bookPart is one file of the book the arrivals are held against: a file it
// has a row for, or an arrival already found to be new.
type bookPart struct {
	path   string
	size   int64
	hashes []string
	length int
	name   partName
}

// sortArrivals decides which of files are new audio for the book whose rows are
// rows, and which repeat a file it already has. It reads only.
//
// Until 2026-12-25 every file without a row that turned up beside a book's own
// files was appended to it, a second copy ("Dune_copy1.m4b") included, and the
// book then played that part twice.
//
// A file is a repeat when it has the same content hash as a file of the book,
// or the same name, number, disc and length. The hash is read only when the
// sizes are equal. When a file only looks like one of the book's, it is held
// back too, but as unsure. Everything else is new: equal lengths alone never
// hold a part back, since rips are often cut into parts of one length, and
// "Track 01" of another disc is another track.
//
// A row whose file is gone holds nothing back: the arrival may be that very
// file under its new name.
func sortArrivals(rows []database.BookFile, files []string, probe arrivalProbe) (add []string, held []heldArrival, err error) {
	var parts []bookPart
	for _, r := range rows {
		if r.Retired || r.FilePath == "" || flaggedGone(r.Missing, r.FilePath) || slices.Contains(files, r.FilePath) {
			continue
		}
		p := bookPart{path: r.FilePath, size: r.FileSize, name: partNameOf(r.FilePath)}
		info, statErr := os.Stat(r.FilePath)
		if statErr == nil {
			p.size = info.Size()
		} else if gone, _ := pathGone(r.FilePath); gone {
			continue
		}
		p.length, _ = r.DurationSec()
		for _, h := range []string{r.FileHash, r.OriginalFileHash} {
			if h != "" {
				p.hashes = append(p.hashes, h)
			}
		}
		parts = append(parts, p)
	}
	ownParts := len(parts)
	files = slices.Clone(files)
	slices.SortFunc(files, util.CompareNatural)
	for _, f := range files {
		info, statErr := os.Stat(f)
		if statErr != nil {
			return nil, nil, fmt.Errorf("stat %s: %w", f, statErr)
		}
		a := arrival{bookPart: bookPart{path: f, size: info.Size(), name: partNameOf(f)}, probe: probe}
		h, herr := a.repeats(parts, ownParts)
		if herr != nil {
			return nil, nil, herr
		}
		if h != nil {
			held = append(held, *h)
			continue
		}
		add = append(add, f)
		parts = append(parts, a.bookPart)
	}
	return add, held, nil
}

// arrival is one file under judgement, with what was read from it so far.
type arrival struct {
	bookPart
	probe    arrivalProbe
	measured bool
}

func (a *arrival) seconds() int {
	if !a.measured {
		a.length, a.measured = a.probe.length(a.path), true
	}
	return a.length
}

// repeats returns how a repeats one of parts, or nil when it is new.
func (a *arrival) repeats(parts []bookPart, ownParts int) (*heldArrival, error) {
	var unsure *heldArrival
	doubt := func(like, why string) {
		if unsure == nil {
			unsure = &heldArrival{path: a.path, like: like, why: why, unsure: true}
		}
	}
	for i := range parts {
		p := &parts[i]
		if p.size > 0 && p.size == a.size {
			same, err := a.sameContent(p)
			if err != nil {
				return nil, err
			}
			if same {
				return &heldArrival{path: a.path, like: p.path, why: "the same content"}, nil
			}
		}
		if !a.name.samePlace(p.name) || !slices.Equal(a.name.numbers, p.name.numbers) {
			continue
		}
		likeName := a.name.text == p.name.text
		if !likeName && len(a.name.numbers) == 0 {
			continue
		}
		if p.length <= 0 {
			p.length = a.probe.length(p.path)
		}
		sameLength := a.seconds() > 0 && p.length > 0 && max(a.length-p.length, p.length-a.length) <= arrivalLengthSlack
		sameFolder := filepath.Dir(a.path) == filepath.Dir(p.path)
		switch {
		case likeName && sameLength && sameFolder:
			return &heldArrival{path: a.path, like: p.path, why: "the same name and length"}, nil
		case sameLength:
			doubt(p.path, "the same number and length")
		case likeName && sameFolder:
			doubt(p.path, "the same name, but another length")
		}
	}
	if unsure == nil && ownParts > 0 && a.seconds() >= arrivalWholeFileSec {
		if like, why := a.namedLikeOne(parts[:ownParts]); why != "" {
			doubt(like, why)
			return unsure, nil
		}
		if why := a.wholeBook(parts[:ownParts]); why != "" {
			like := ""
			if ownParts == 1 {
				like = parts[0].path
			}
			doubt(like, why)
		}
	}
	return unsure, nil
}

func (a *arrival) sameContent(p *bookPart) (bool, error) {
	if len(a.hashes) == 0 {
		h, err := a.probe.hash(a.path)
		if err != nil {
			return false, fmt.Errorf("hash %s: %w", a.path, err)
		}
		a.hashes = []string{h}
	}
	if len(p.hashes) == 0 {
		h, err := a.probe.hash(p.path)
		if err != nil {
			return false, fmt.Errorf("hash %s: %w", p.path, err)
		}
		p.hashes = []string{h}
	}
	return a.hashes[0] != "" && slices.Contains(p.hashes, a.hashes[0]), nil
}

// wholeBook says how a is as long as the whole book: its only file to the
// second, or its three or more parts together. A name that gives a another
// number than the only file makes it another part.
func (a *arrival) wholeBook(own []bookPart) string {
	total := 0
	for i := range own {
		if own[i].length <= 0 {
			return ""
		}
		total += own[i].length
	}
	diff := max(a.length-total, total-a.length)
	switch {
	case len(own) == 1 && diff <= arrivalLengthSlack && a.name.mayBeSameNumber(own[0].name):
		return "as long as the book's only file"
	case len(own) >= 3 && len(a.name.numbers) <= len(own[0].name.numbers) && float64(diff) <= wholeCopySlack*float64(total):
		return "as long as all files of the book together"
	}
	return ""
}

// namedLikeOne says how a repeats one of the book's files by name and about the
// length, or, beside two or more numbered parts, has no number of its own and so
// is no further part: the whole book again, or one part under another name. Both
// take the name, never the length alone. A first pass allowed one second, and
// copies encoded anew are up to 0.7% off (2026-12-26).
func (a *arrival) namedLikeOne(own []bookPart) (like, why string) {
	stem := func(p string) string { return strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)) }
	names := workNames(stem(a.path), "", "") // not the folder, which all parts share
	numbered := len(own) >= 2
	for i := range own {
		p := &own[i]
		numbered = numbered && a.name.samePlace(p.name) && len(p.name.numbers) > len(a.name.numbers)
		if !a.name.mayBeSameNumber(p.name) || p.length <= 0 || max(a.length-p.length, p.length-a.length) > workSlack(p.length) {
			continue
		}
		if slices.ContainsFunc(workNames(stem(p.path), "", ""), func(n string) bool { return slices.Contains(names, n) }) {
			return p.path, "a name and about the length of"
		}
	}
	if numbered {
		return "", "no part number, beside numbered parts"
	}
	return "", ""
}

// partName is what a file's name and folder say about which part it is.
type partName struct {
	text    string // the name without numbers and the organizer's _copyN
	numbers []int
	dir     string
	// disc is the folder's disc or part number; hasDisc is false when the
	// folder names none.
	disc    int
	hasDisc bool
}

var (
	copySuffix = regexp.MustCompile(`(?i)(_copy\d+)+$`)
	digitRun   = regexp.MustCompile(`\d+`)
	nonWord    = regexp.MustCompile(`[^\p{L}#]+`)
)

func partNameOf(path string) partName {
	stem := copySuffix.ReplaceAllString(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), "")
	n := partName{dir: filepath.Dir(path)}
	for _, d := range digitRun.FindAllString(stem, -1) {
		v, err := strconv.Atoi(d)
		if err != nil {
			v = -1 // longer than an int: an id, not a part number
		}
		n.numbers = append(n.numbers, v)
	}
	n.text = strings.TrimSpace(nonWord.ReplaceAllString(strings.ToLower(digitRun.ReplaceAllString(stem, "#")), " "))
	if _, disc, ok := discFolderKey(n.dir); ok {
		n.disc, n.hasDisc = disc, true
	} else if num, _, ok := chapterFolderNumber(n.dir); ok {
		n.disc, n.hasDisc = num, true
	}
	return n
}

// samePlace reports that the two folders do not make them different parts: the
// same folder, or two that name the same disc or none.
func (n partName) samePlace(o partName) bool {
	return n.dir == o.dir || n.hasDisc == o.hasDisc && n.disc == o.disc
}

// mayBeSameNumber reports that the numbers in the two names do not contradict
// each other: "Book 1" and "Book 1 - 01" may be one file, "Part 1" and "Part 2"
// are not.
func (n partName) mayBeSameNumber(o partName) bool {
	short := min(len(n.numbers), len(o.numbers))
	return n.samePlace(o) && slices.Equal(n.numbers[:short], o.numbers[:short])
}

type personalImportKey struct{}

// WithPersonalImport marks a run a person started for exactly these files: a
// file that only looks like one of the book's is then added, since the person
// chose it. Exact repeats are still held back.
func WithPersonalImport(ctx context.Context) context.Context {
	return context.WithValue(ctx, personalImportKey{}, true)
}

func personalImport(ctx context.Context) bool {
	yes, _ := ctx.Value(personalImportKey{}).(bool)
	return yes
}

// holdRepeats takes the files the owner already has out of se.Unowned and
// records them on se. It must run before appendScannedFilesToOwner.
func holdRepeats(ctx context.Context, se *ownershipSkip, knownHashes map[string]string) error {
	store := getStore()
	if store == nil {
		return nil
	}
	rows, err := store.GetBookFiles(se.AppendTo)
	if err != nil {
		return fmt.Errorf("book_files of %s: %w", se.AppendTo, err)
	}
	if inFrozenITunes(rows, se.Unowned) {
		return errAppendFrozenITunes
	}
	if stub, err := stubGrowing(ctx, store, se.AppendTo, rows, se.Unowned, knownHashes); err != nil {
		return err
	} else if stub != nil {
		stub.Path = se.Path
		*se = *stub
		return nil
	}
	add, held, err := sortArrivals(rows, se.Unowned, diskArrivalProbe(knownHashes))
	if err != nil {
		return err
	}
	if add, held, err = holdCopiesOfOtherBooks(ctx, store, se.AppendTo, add, held, knownHashes); err != nil {
		return err
	}
	if personalImport(ctx) {
		held = slices.DeleteFunc(held, func(h heldArrival) bool {
			if h.unsure {
				add = append(add, h.path)
			}
			return h.unsure
		})
		slices.SortFunc(add, util.CompareNatural)
	}
	se.Unowned, se.held = add, held
	return nil
}

func (h heldArrival) String() string {
	like := "the whole book"
	if h.like != "" {
		like = logger.SanitizeLogValue(h.like)
	}
	verdict := "repeats"
	if h.unsure {
		verdict = "looks like"
	}
	return fmt.Sprintf("%s %s %s (%s)", logger.SanitizeLogValue(h.path), verdict, like, h.why)
}
