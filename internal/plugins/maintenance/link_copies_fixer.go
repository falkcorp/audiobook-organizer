// file: internal/plugins/maintenance/link_copies_fixer.go
// guid: f1ac0e7a-a204-4157-aa16-12e9abac50f3

package maintenance

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	ulid "github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

const linkCopiesFixerID = "maintenance.link-copies"

// Classes of a link-copies row.
const (
	// lcClassIdentical: every file of the copies is the same file.
	lcClassIdentical = "identical_files"
	// lcClassSameLength: the same title and author, and the same length.
	lcClassSameLength = "same_title_and_length"
	// lcClassOtherTitle: the same author and length, and titles that differ
	// while something else says they name one book (lcRelated).
	lcClassOtherTitle = "same_author_and_length"
	lcClassError      = "error"
)

// Hold kinds.
const (
	lcSkipASIN       = "different_asins"
	lcSkipNumber     = "different_numbers"
	lcSkipNotDup     = "marked_not_duplicates"
	lcSkipNotAll     = "not_all_one_recording"
	lcSkipShared     = "shared_files"
	lcSkipMarked     = "merge_marked"
	lcSkipOtherBook  = "group_holds_another_book"
	lcSkipProgress   = "listened_to_on_both"
	lcSkipTooMany    = "too_many_linked_books"
	lcSkipNoBest     = "no_copy_to_keep_listed"
	lcSkipLength     = "length_mismatch"
	lcSkipNotOnDisk  = "files_not_as_recorded"
	lcSkipOneListed  = "one_copy_listed"
	lcSkipIncomplete = "kept_copy_lacks_files"
	lcSkipLonger     = "hidden_version_is_longer"
	lcSkipNearLength = "length_not_close_enough"
	lcSkipOtherPart  = "different_parts"
	lcSkipTitle      = "no_title_confirmed"
	lcSkipUnreadable = "error"
)

// Flags.
const (
	lcFlagOtherTitle = "different_titles"
	lcFlagOtherASIN  = "different_asins"
	lcFlagListened   = "keeps_the_listened_copy"
	lcFlagMatched    = "one_copy_is_matched"
	lcFlagMissing    = "files_marked_missing"
	lcFlagShorter    = "keeps_the_shorter_copy"
)

const (
	// lcMaxCopies is the most listed copies one row joins. More than that is a
	// generic title or a file many books hold.
	lcMaxCopies = 10
	// lcLengthPermille is how far two copies of one recording may differ in
	// length when only the title and the author say they are one book.
	lcLengthPermille = 10
	// lcSameSecs is how far two lengths of one recording differ by rounding.
	lcSameSecs = 2
	// lcShorterSecs is how much shorter the kept copy may be without a flag: a
	// short chapter of a long book is within lcLengthPermille.
	lcShorterSecs = 60
)

// linkCopiesFixer puts copies of one recording that Audiobookshelf lists as
// separate books into one version group, with the best copy as its main version.
//
// WHY THEY EXIST. The same book imported twice, or organized from two sources,
// gets a version group per import. Each copy is then the main version of its
// own group and is listed by itself. It also blocks metadata: an apply merges
// books that end up with the same record, so the near-miss rule is not used for
// a book while another group holds that record (batch apply's couldMerge), and
// "Copy metadata from another version" only looks inside one group.
//
// WHY NOT duplicate-copies. That fixer retires the extra copies. This one keeps
// them all: nothing is merged, trashed or moved, and unlinking is an undo.
//
// WHAT MAKES TWO COPIES ONE RECORDING (lcCompare):
//   - identical: the same files, by checksum and size. Whatever the titles say.
//   - same length: an equal title and author, both book length, narrators that
//     do not disagree, and lengths that agree to within two seconds in total or
//     file by file (lcLengthsAgree). Within 1% is listed held: two volumes or
//     two halves of one title come that close. For review.
//   - another title: the same author and length, and an ASIN, a series number,
//     the spoken intro or the words of the titles that name one book. For
//     review.
//
// WHICH COPY STAYS. Of copies with different titles, one with applied metadata,
// then one whose title the spoken intro names, then one that is not titled by a
// track or the author. Identical files whose titles nothing tells apart are
// held. Otherwise versionprimary's election.
//
// A recorded checksum can be wrong, and for a large file it covers only both
// ends, so a copy with a damaged middle has it too. Apply reads identical files
// in full and compares them before it writes.
//
// WHAT IT WRITES. The winner's group is kept. Every live book of the other
// groups gets that group id and stops being a main version, and so does any
// other main version of the kept group. Trashed books stay where they are, so
// one that is restored is listed again rather than hidden. Undo is per book,
// from its change history.
//
// WHAT IT HOLDS. Anything that says the copies are two books (ASIN, volume
// number, a not_dup verdict, another book in one of the groups), anything
// another repair settles first (shared file records, a merged mark), and
// listening progress on more than one copy, which is a person's choice. Also a
// kept copy that is shorter than another and has files marked missing, and an
// unlisted version that is longer than the kept copy: either may be the only
// whole one. A listed copy under books/itunes/** holds the set; an unlisted
// version there moves with its group, in the database only. When one copy was
// listened to, that copy stays listed, so nobody loses a place.
//
// CONCURRENCY. The plan is a bounded pool over disjoint sets of books; a worker
// writes only its own row slot and nothing is written to a book.
type linkCopiesFixer struct {
	p *Plugin
	// root and probe replace the library root and ffprobe when set (tests).
	root  string
	probe versionprimary.ChapterProber
}

func newLinkCopiesFixer(p *Plugin) *linkCopiesFixer { return &linkCopiesFixer{p: p} }

var _ repairs.Fixer = (*linkCopiesFixer)(nil)

// ITunesDatabaseOnly: the apply writes a book's version group and main-version
// flag, never a file. The framework would refuse every set with an unlisted
// version under books/itunes/** in a group that moves; decide, which runs at
// plan and again at apply, holds the sets where a listed copy is there.
func (f *linkCopiesFixer) ITunesDatabaseOnly() bool { return true }

func (f *linkCopiesFixer) ID() string    { return linkCopiesFixerID }
func (f *linkCopiesFixer) Title() string { return "Link copies of the same book" }
func (f *linkCopiesFixer) Description() string {
	return "Books Audiobookshelf lists more than once because each copy is in a version group of its own. Apply puts the " +
		"copies into one group and keeps the best one listed; the others stay in the library as its versions. Nothing is " +
		"merged, trashed or moved. Copies with identical files are low risk. Copies with the same author and length, and the same " +
		"title or another sign that they are one book, are for review. Copies that carry different ASINs or volume numbers, that were marked as not duplicates, that share " +
		"file records, or that were listened to on more than one copy are listed held and are not written."
}

// Meta implements repairs.Fixer.
func (f *linkCopiesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupVersions,
		Rank:    7,
		Summary: "Lists a book once when several copies of the same recording are listed.",
	}
}

// Writes implements repairs.Fixer: Modify only: nothing beyond its books.
func (f *linkCopiesFixer) Writes() []bookres.Resource { return nil }

// lcCopy is one book as the fixer compares it.
type lcCopy struct {
	core database.BookCore
	// title is dcTitleKey; author dcAuthorKey ("" none).
	title, author string
	// files are the rows not marked missing; missing counts the others.
	files   []database.BookFileCore
	missing int
	// secs is how long the files play the recording once (lcPlayLength), 0
	// when a length is unknown. lens is their lengths, sorted.
	secs int
	lens []int
	// audio is the set of files by checksum and size, nil when one of them has
	// no checksum or size. repeats: the recording is in files more than once.
	audio   map[string]bool
	repeats bool
}

func newLCCopy(core database.BookCore, rows []database.BookFileCore, authors map[int]string) *lcCopy {
	c := &lcCopy{core: core, title: dcTitleKey(lcTitle(core.Title)), author: dcAuthorKey(authors, core.AuthorID), audio: map[string]bool{}}
	if core.AuthorID != nil && authorname.IsPlaceholderAuthor(authors[*core.AuthorID]) && !dcDanglingAuthor(c.author) {
		c.author = ""
	}
	known, hashed := true, true
	for _, r := range rows {
		if r.Missing {
			c.missing++
			continue
		}
		c.files = append(c.files, r)
		sec, ok := r.DurationSec()
		known = known && ok
		if r.FileHash == "" || r.FileSize <= 0 {
			hashed = false
		} else {
			k := r.FileHash + "|" + strconv.FormatInt(r.FileSize, 10)
			if c.audio[k] {
				c.repeats = true
				continue
			}
			c.audio[k] = true
		}
		c.lens = append(c.lens, sec)
	}
	slices.Sort(c.lens)
	if known {
		secs, repeats := lcPlayLength(c.lens, mcInt(core.AudibleRuntimeMin)*60)
		c.secs, c.repeats = secs, c.repeats || repeats
	}
	if !hashed || len(c.files) == 0 {
		c.audio = nil
	}
	return c
}

func (c *lcCopy) group() string { return mcDeref(c.core.VersionGroupID) }

func (c *lcCopy) matched() bool { return database.MetadataApplied(c.core.MetadataReviewStatus) }

// seeds are the keys under which c meets the books it could be a copy of.
func (c *lcCopy) seeds() []string {
	var out []string
	if c.audio != nil {
		out = append(out, "a|"+strings.Join(slices.Sorted(maps.Keys(c.audio)), ","))
	}
	if c.author == "" || dcDanglingAuthor(c.author) {
		return out
	}
	if c.title != "" {
		out = append(out, "t|"+c.author+"|"+c.title)
	}
	// Two lengths within lcSameSecs share a slot or its neighbor.
	if regroup.IsBookLength(c.secs) {
		slot := c.secs / (lcSameSecs + 1)
		out = append(out, fmt.Sprintf("l|%s|%d", c.author, slot), fmt.Sprintf("l|%s|%d", c.author, slot+1))
	}
	return out
}

// lcMatch is how two copies compare. class "" is two books, or nothing that
// says they are one; held names what contradicts a match.
type lcMatch struct{ class, held, why string }

// lcCompare applies every identity rule to one pair.
func lcCompare(a, b *lcCopy) lcMatch {
	var m lcMatch
	switch {
	case a.audio != nil && maps.Equal(a.audio, b.audio):
		m.class = lcClassIdentical
	case a.author == "" || a.author != b.author || dcDanglingAuthor(a.author):
		return m
	case !lcSameLength(a.secs, b.secs) || !regroup.IsBookLength(min(a.secs, b.secs)):
		return m
	case lcNarratorsDisagree(a.core.Narrator, b.core.Narrator):
		return m
	case a.title != "" && a.title == b.title:
		m.class = lcClassSameLength
	case max(a.secs, b.secs)-min(a.secs, b.secs) <= lcSameSecs && lcRelated(a, b) != "":
		m.class = lcClassOtherTitle
	default:
		return m
	}
	pair := a.core.ID + " and " + b.core.ID
	hold := func(kind, why string) lcMatch {
		m.held, m.why = kind, pair+" "+why
		return m
	}
	x, y := lcNumbers(a.core.Title), lcNumbers(b.core.Title)
	differ := lcNumbersDiffer(x, y)
	if m.class == lcClassOtherTitle {
		// One of these titles often carries a track range or a series number
		// the other lacks.
		differ = len(x) > 0 && len(y) > 0 && !lcShareNumber(x, y)
	}
	if differ {
		return hold(lcSkipNumber, fmt.Sprintf("have different numbers in their titles (%q, %q)", a.core.Title, b.core.Title))
	}
	// A book filed under two series has a number in each.
	if x, y := a.core.SeriesSequence, b.core.SeriesSequence; x != nil && y != nil && *x != *y && (m.class != lcClassOtherTitle || lcSameSeries(a, b)) {
		return hold(lcSkipNumber, fmt.Sprintf("are numbers %d and %d of a series", *x, *y))
	}
	if m.class != lcClassIdentical {
		if why := lcOtherPart(a, b); why != "" {
			return hold(lcSkipOtherPart, why)
		}
		if !lcLengthsAgree(a, b) {
			return hold(lcSkipNearLength, fmt.Sprintf("have one title, but their lengths differ by %d seconds (%d and %d)", max(a.secs, b.secs)-min(a.secs, b.secs), a.secs, b.secs))
		}
	}
	if m.class == lcClassSameLength && len(a.files) == 1 && len(b.files) == 1 {
		x, y := lcStem(a.files[0].FilePath), lcStem(b.files[0].FilePath)
		if lcNumbersDiffer(lcNumbers(x), lcNumbers(y)) {
			return hold(lcSkipNumber, fmt.Sprintf("have different numbers in their file names (%q, %q)", x, y))
		}
	}
	if x, y := dcStr(a.core.ASIN), dcStr(b.core.ASIN); m.class != lcClassIdentical && x != "" && y != "" && !strings.EqualFold(x, y) {
		return hold(lcSkipASIN, fmt.Sprintf("carry different ASINs (%s, %s)", x, y))
	}
	for _, r := range a.files {
		if slices.ContainsFunc(b.files, func(o database.BookFileCore) bool { return o.FilePath == r.FilePath }) {
			return hold(lcSkipShared, "have a record of the same file: "+r.FilePath)
		}
	}
	return m
}

func lcShareNumber(a, b map[int]bool) bool {
	for n := range a {
		if b[n] {
			return true
		}
	}
	return false
}

func lcSameLength(a, b int) bool {
	return a > 0 && b > 0 && (max(a, b)-min(a, b))*1000 <= max(a, b)*lcLengthPermille
}

var (
	lcNumberRe   = regexp.MustCompile(`\d+`)
	lcNarratorRe = regexp.MustCompile(`(?i)\s*(?:[,;&/]|\band\b)\s*`)
)

// lcMaxVolume is the largest number read as a volume or a part. Larger ones in
// a name are years and bit rates.
const lcMaxVolume = 60

func lcStem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// lcNumbers is the set of numbers in a name that could be a volume.
func lcNumbers(name string) map[int]bool {
	out := map[int]bool{}
	for _, d := range lcNumberRe.FindAllString(name, -1) {
		if n, err := strconv.Atoi(d); err == nil && n > 0 && n <= lcMaxVolume {
			out[n] = true
		}
	}
	return out
}

func lcNumbersDiffer(a, b map[int]bool) bool { return len(a) > 0 && len(b) > 0 && !maps.Equal(a, b) }

// lcNarratorsDisagree reports whether both copies name narrators and no name is
// on both. A credit that names nobody ("Full Cast") says nothing.
func lcNarratorsDisagree(a, b *string) bool {
	x, y := lcNarrators(a), lcNarrators(b)
	if len(x) == 0 || len(y) == 0 {
		return false
	}
	for n := range x {
		if y[n] {
			return false
		}
	}
	return true
}

func lcNarrators(s *string) map[string]bool {
	out := map[string]bool{}
	for _, n := range lcNarratorRe.Split(dcStr(s), -1) {
		switch k := fbNorm(n); k {
		case "", "fullcast", "various", "variousnarrators", "unknown", "unknownnarrator", "narrator":
		default:
			out[k] = true
		}
	}
	return out
}

// lcState is stored with the plan: the listed copies of the row.
type lcState struct {
	Copies []string `json:"copies"`
}

// lcReads is what one plan or re-plan decides rows from.
type lcReads struct {
	stores  FixerStores
	store   OpsStore
	loader  versionprimary.Loader
	authors map[int]string
	notDup  dcRejections
}

// reads opens the stores. ids nil reads the verdicts of the whole library.
func (f *linkCopiesFixer) reads(ctx context.Context, rep repairs.Reporter, ids []string) (*lcReads, error) {
	st := f.p.fixerStores(ctx)
	store, loader, err := copyLoader(st, linkCopiesFixerID, f.root, rep)
	if err != nil {
		return nil, err
	}
	if f.probe != nil {
		loader.Probe = f.probe
	}
	if st.MergeUserStateStore() == nil {
		return nil, fmt.Errorf("%s: the listening progress cannot be read", linkCopiesFixerID)
	}
	r := &lcReads{stores: st, store: store, loader: loader, authors: map[int]string{}}
	if r.notDup, err = dcOwnerVerdicts(st.DedupVerdictReader(), store, ids); err != nil {
		return nil, err
	}
	all, err := store.GetAllAuthors()
	if err != nil {
		return nil, fmt.Errorf("list authors: %w", err)
	}
	for _, a := range all {
		r.authors[a.ID] = a.Name
	}
	return r, nil
}

// Plan lists every set of listed books that are copies of one recording in
// different version groups. It is the dry run.
func (f *linkCopiesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	r, err := f.reads(ctx, rep, nil)
	if err != nil {
		return nil, err
	}
	cores, err := r.store.GetAllBooksCoreComplete(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	sets, generic, err := r.sets(ctx, cores)
	if err != nil {
		return nil, err
	}
	rows := make([]repairs.Row, len(sets))
	var done atomic.Int64
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(sets)), func(ictx context.Context, i int) error {
		defer done.Add(1)
		row, err := r.decide(ictx, sets[i], "")
		if err != nil {
			row = smHeld(repairs.Row{RowID: sets[i][0], BookIDs: sets[i], Class: lcClassError}, lcSkipUnreadable, err.Error())
		}
		rows[i] = row
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: min(runtime.NumCPU(), 8),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Copies listed twice %d/%d", done.Load(), total) },
	})
	if runErr != nil {
		return nil, runErr
	}
	holds := map[string]int{}
	for i := range rows {
		if rows[i].Skipped != "" {
			holds[rows[i].Skipped]++
		}
	}
	_ = rep.Log(slog.LevelInfo, fmt.Sprintf("%s: %d recording(s) listed more than once; held %s; %d title(s) or file(s) shared by too many books to compare",
		linkCopiesFixerID, len(rows), mcCounts(holds), generic))
	return rows, nil
}

// sets compares the listed books that share a seed and returns the connected
// sets, each sorted. generic counts the seeds more than dcMaxBucket books share.
func (r *lcReads) sets(ctx context.Context, cores []database.BookCore) (sets [][]string, generic int, err error) {
	filter := database.ABSLibraryFilter()
	byID := map[string]*database.BookCore{}
	var ids []string
	for i := range cores {
		if filter.MatchesCore(&cores[i]) {
			ids = append(ids, cores[i].ID)
			byID[cores[i].ID] = &cores[i]
		}
	}
	buckets := map[string][]*lcCopy{}
	for batch := range slices.Chunk(ids, hcListedBatch) {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		files, err := r.store.GetBookFilesForIDsCore(batch)
		if err != nil {
			return nil, 0, fmt.Errorf("read the files of the listed books: %w", err)
		}
		for _, id := range batch {
			c := newLCCopy(*byID[id], files[id], r.authors)
			if len(c.files) == 0 {
				continue
			}
			for _, k := range c.seeds() {
				buckets[k] = append(buckets[k], c)
			}
		}
	}
	linked := map[string][]string{}
	link := func(a, b string) {
		linked[a], linked[b] = append(linked[a], b), append(linked[b], a)
	}
	var near [][2]string
	for _, b := range buckets {
		if len(b) > dcMaxBucket {
			generic++
			continue
		}
		for i, x := range b {
			for _, y := range b[i+1:] {
				if x.group() != "" && x.group() == y.group() {
					continue
				}
				switch m := lcCompare(x, y); {
				case m.class == "":
				case m.held == lcSkipNearLength:
					near = append(near, [2]string{x.core.ID, y.core.ID})
				default:
					link(x.core.ID, y.core.ID)
				}
			}
		}
	}
	// A pair that only comes close is a row of its own, never a reason to hold
	// copies that do match.
	slices.SortFunc(near, func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	for _, p := range near {
		if len(linked[p[0]]) == 0 && len(linked[p[1]]) == 0 {
			link(p[0], p[1])
		}
	}
	seen := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(linked)) {
		if seen[id] {
			continue
		}
		seen[id] = true
		set := []string{id}
		for i := 0; i < len(set); i++ {
			for _, n := range linked[set[i]] {
				if !seen[n] {
					seen[n] = true
					set = append(set, n)
				}
			}
		}
		slices.Sort(set)
		sets = append(sets, set)
	}
	return sets, generic, nil
}

// Replan decides the row's copies again, by the code Plan runs. Everything is
// read now; a copy listed since the plan waits for the next one.
func (f *linkCopiesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, rep repairs.Reporter) (repairs.Row, error) {
	var st lcState
	if err := json.Unmarshal(planned.State, &st); err != nil || len(st.Copies) == 0 {
		return repairs.Row{}, fmt.Errorf("%s: row %s has no stored copies", linkCopiesFixerID, planned.RowID)
	}
	r, err := f.reads(ctx, rep, st.Copies)
	if err != nil {
		return repairs.Row{}, err
	}
	return r.decide(ctx, st.Copies, planned.RowID)
}

// lcWrite is one book Apply writes: key and from are what it must still be.
type lcWrite struct {
	id, from string
	key      vgMemberKey
	primary  bool
}

// lcDecision is a row's decision (Row.Detail).
type lcDecision struct {
	// target is the group kept, "" when no copy has one yet.
	target string
	// audio is the files of each copy of an identical row, by book.
	audio map[string][]string
	// writes is in order, the winner first: a run cut short leaves a book
	// listed twice, never one listed nowhere.
	writes []lcWrite
	// members is every live book of the joined groups and its group.
	members map[string]string
}

// load reads one listed copy, nil when Audiobookshelf no longer lists it.
func (r *lcReads) load(id string) (*database.Book, *lcCopy, []database.BookFile, error) {
	b, err := r.store.GetBookByID(id)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read book %s: %w", id, err)
	}
	if b == nil || !database.ABSLibraryFilter().Matches(b) {
		return nil, nil, nil, nil
	}
	files, err := r.store.GetBookFiles(id)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read files of %s: %w", id, err)
	}
	return b, newLCCopy(b.Core(), lcCores(files), r.authors), smPresent(files), nil
}

func lcCores(files []database.BookFile) []database.BookFileCore {
	out := make([]database.BookFileCore, len(files))
	for i := range files {
		out[i] = files[i].Core()
	}
	return out
}

// listedITunes says which listed copy has a file under books/itunes/**, missing
// ones included, "" when none has. An unlisted version there may move with its
// group: it is never the copy kept.
func (r *lcReads) listedITunes(copies []*lcCopy, books map[string]*database.Book) (string, error) {
	for _, c := range copies {
		id := c.core.ID
		files, err := r.store.GetBookFiles(id)
		if err != nil {
			return "", fmt.Errorf("read files of %s: %w", id, err)
		}
		paths := []string{books[id].FilePath}
		for _, f := range files {
			paths = append(paths, f.FilePath)
		}
		if kind, why := repairs.GuardBookPathsWith(nil, id, paths, ""); kind == repairs.SkipITunes {
			return why, nil
		}
	}
	return "", nil
}

// decide reads the copies in ids and decides their row. rowID keeps the planned
// row's id on a re-plan, so a different winner shows as a change.
func (r *lcReads) decide(ctx context.Context, ids []string, rowID string) (repairs.Row, error) {
	row := repairs.Row{RowID: cmp.Or(rowID, ids[0]), Risk: repairs.RiskLow, Class: lcClassIdentical, Current: map[string]string{}}
	state, err := json.Marshal(lcState{Copies: ids})
	if err != nil {
		return row, err
	}
	row.State = state
	books := map[string]*database.Book{}
	present := map[string][]database.BookFile{}
	var copies []*lcCopy
	groups := map[string]bool{}
	for _, id := range ids {
		b, c, files, err := r.load(id)
		if err != nil {
			return row, err
		}
		if b == nil {
			continue
		}
		books[id], present[id], copies = b, files, append(copies, c)
		groups[cmp.Or(c.group(), "book|"+id)] = true
		row.BookIDs = append(row.BookIDs, id)
		row.Members = append(row.Members, repairs.RowMember{BookID: id, Title: b.Title, Role: "copy", Files: len(c.files), MissingFiles: c.missing})
		row.Title = cmp.Or(row.Title, b.Title)
		// What the decision was made from, for the fingerprint.
		row.Current["copy_"+id] = fmt.Sprintf("group %s, %d file(s), %d missing, %d seconds", cmp.Or(c.group(), "none"), len(c.files), c.missing, c.secs)
	}
	if len(copies) > 0 {
		row.Author = r.authors[mcInt(copies[0].core.AuthorID)]
	}
	row.BookIDs = mcUnique(append([]string{row.RowID}, row.BookIDs...))
	if len(groups) < 2 {
		return smHeld(row, lcSkipOneListed, "Audiobookshelf no longer lists these copies as separate books"), nil
	}
	if len(copies) > lcMaxCopies {
		return smHeld(row, lcSkipTooMany, fmt.Sprintf("%d listed books look like one recording, too many to join at once", len(copies))), nil
	}
	if why, err := r.listedITunes(copies, books); err != nil || why != "" {
		return smHeld(row, repairs.SkipITunes, why), err
	}
	if kind, why := r.contradiction(&row, copies); kind != "" {
		return smHeld(row, kind, why), nil
	}

	win, kind, why, err := r.winner(ctx, &row, copies, books)
	if err != nil {
		return row, err
	}
	if kind != "" {
		return smHeld(row, kind, why), nil
	}
	if rowID == "" {
		row.RowID = win.core.ID
	}
	row.Title = win.core.Title
	for _, c := range copies {
		if c != win && row.Class != lcClassIdentical {
			continue
		}
		// A tag edit changes a file's size a little without its record. Only
		// identical files are claimed to be what the record says.
		slack := int64(smSizeSlack)
		if row.Class == lcClassIdentical {
			slack = 0
		}
		if why := audioguard.NotOnDiskWithin(books[c.core.ID], present[c.core.ID], slack); why != "" {
			return smHeld(row, lcSkipNotOnDisk, why), nil
		}
	}
	if kind, why := lcKeptIsWhole(&row, win, copies); kind != "" {
		return smHeld(row, kind, why), nil
	}
	d, kind, why, err := r.join(win, copies)
	if err != nil {
		return row, err
	}
	if kind != "" {
		return smHeld(row, kind, why), nil
	}
	if row.Class == lcClassIdentical {
		d.audio = map[string][]string{}
		for _, c := range copies {
			for _, f := range c.files {
				d.audio[c.core.ID] = append(d.audio[c.core.ID], f.FilePath)
			}
		}
	}
	for _, w := range d.writes {
		row.BookIDs = append(row.BookIDs, w.id)
		row.Current["write_"+w.id] = fmt.Sprintf("group %s, main version %s", cmp.Or(w.from, "none"), w.key.primary)
	}
	row.BookIDs = mcUnique(row.BookIDs)
	for i := range row.Members {
		if row.Members[i].BookID == win.core.ID {
			row.Members[i].Role = "kept listed"
		}
	}
	matched := 0
	for _, c := range copies {
		if c.matched() {
			matched++
		}
	}
	if matched > 0 && matched < len(copies) {
		row.Flags = append(row.Flags, lcFlagMatched)
	}
	row.Reason = fmt.Sprintf("Audiobookshelf lists this recording %d times, in separate version groups", len(copies))
	row.Current["listed_copies"] = strconv.Itoa(len(copies))
	row.Current["keep_listed"] = win.core.ID
	row.Proposed = map[string]string{"listed_copies": "1", "keep_listed": win.core.ID, "version_group": cmp.Or(d.target, "a new group")}
	row.Fingerprint = smFingerprint(&row)
	row.Detail = d
	return row, nil
}

func mcInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// contradiction compares every pair of copies and says what keeps them from
// being joined, "" when nothing does. It sets the row's class, risk and flags.
func (r *lcReads) contradiction(row *repairs.Row, copies []*lcCopy) (kind, why string) {
	for i, a := range copies {
		if mark := mcDeref(a.core.MergedIntoBookID); mark != "" {
			return lcSkipMarked, fmt.Sprintf("%s is marked as merged into %s; clear the mark first", a.core.ID, mark)
		}
		for _, b := range copies[i+1:] {
			if v := r.notDup[dcPairKey(a.core.ID, b.core.ID)]; v.Kind == dcEdgeNotDup {
				return lcSkipNotDup, v.Why
			}
			m := lcCompare(a, b)
			if m.class == "" {
				return lcSkipNotAll, fmt.Sprintf("%s and %s each match another copy but not each other", a.core.ID, b.core.ID)
			}
			if m.held != "" {
				row.Class = m.class
				return m.held, m.why
			}
			if m.class == lcClassOtherTitle {
				row.Class, row.Risk, row.Flags = lcClassOtherTitle, repairs.RiskReview, append(row.Flags, lcFlagOtherTitle)
				row.Evidence = append(row.Evidence, fmt.Sprintf("%s and %s: the same author, %d and %d seconds, and %s", a.core.ID, b.core.ID, a.secs, b.secs, lcRelated(a, b)))
				continue
			}
			if m.class == lcClassSameLength {
				if row.Class == lcClassIdentical {
					row.Class = lcClassSameLength
				}
				row.Risk = repairs.RiskReview
				row.Evidence = append(row.Evidence, fmt.Sprintf("%s and %s: same title and author, %d and %d seconds", a.core.ID, b.core.ID, a.secs, b.secs))
				continue
			}
			row.Evidence = append(row.Evidence, fmt.Sprintf("%s and %s: the same %d file(s) by checksum and size", a.core.ID, b.core.ID, len(a.audio)))
			if a.title != b.title {
				row.Risk, row.Flags = repairs.RiskReview, append(row.Flags, lcFlagOtherTitle)
			}
			if x, y := dcStr(a.core.ASIN), dcStr(b.core.ASIN); x != "" && y != "" && !strings.EqualFold(x, y) {
				row.Risk, row.Flags = repairs.RiskReview, append(row.Flags, lcFlagOtherASIN)
			}
		}
	}
	row.Flags = mcUnique(row.Flags)
	return "", ""
}

// winner picks the copy that stays listed: versionprimary's election over the
// copies that hold their audio once, or over the one copy somebody listened to.
func (r *lcReads) winner(ctx context.Context, row *repairs.Row, copies []*lcCopy, books map[string]*database.Book) (win *lcCopy, kind, why string, err error) {
	byID := map[string]*lcCopy{}
	var listened, once []string
	for _, c := range copies {
		id := c.core.ID
		byID[id] = c
		has, err := merge.BookHasUserProgress(r.stores.MergeUserStateStore(), id)
		if err != nil {
			return nil, "", "", fmt.Errorf("read the listening progress of %s: %w", id, err)
		}
		if has {
			listened = append(listened, id)
		}
		if !c.repeats {
			once = append(once, id)
		}
	}
	if len(listened) > 1 {
		return nil, lcSkipProgress, "somebody listened to more than one copy (" + strings.Join(listened, ", ") + "); choose the copy to keep by hand", nil
	}
	electorate := once
	if len(listened) == 1 {
		electorate = listened
		row.Flags = append(row.Flags, lcFlagListened)
		row.Current["listened_to"] = listened[0]
		if byID[listened[0]].repeats {
			return nil, lcSkipNoBest, "the copy somebody listened to, " + listened[0] + ", holds a file twice", nil
		}
	}
	if len(electorate) == 0 {
		return nil, lcSkipNoBest, "every copy holds the recording more than once", nil
	}
	// Copies with one title go by the election alone: "Copy metadata from
	// another version" then fills the kept one, which it refuses to do for a
	// book whose title is not the record's.
	if len(listened) == 0 && row.Class != lcClassSameLength {
		var tied []*lcCopy
		for _, id := range electorate {
			tied = append(tied, byID[id])
		}
		best, sure := lcBestTitled(tied)
		if row.Class == lcClassIdentical && !sure && !lcOneTitle(copies) {
			return nil, lcSkipTitle, "the copies hold the same files under different titles, and neither applied metadata nor the spoken intro says which is right", nil
		}
		electorate = electorate[:0:0]
		for _, c := range best {
			electorate = append(electorate, c.core.ID)
		}
	}
	members := make([]versionprimary.Member, 0, len(electorate))
	for _, id := range electorate {
		sig, err := r.loader.Load(ctx, books[id], true)
		if err != nil {
			return nil, "", "", err
		}
		members = append(members, versionprimary.Member{Book: books[id], Signals: sig})
	}
	d := versionprimary.Elect(members)
	if d.WinnerID == "" || d.Kind == versionprimary.DecisionHeld {
		return nil, lcSkipNoBest, "no copy can stay listed: " + d.Reason, nil
	}
	win = byID[d.WinnerID]
	if want := mcInt(win.core.AudibleRuntimeMin) * 60; want > 0 && win.secs > 0 &&
		(win.secs*1000 < want*hcMinPermille || win.secs*1000 > want*hcMaxPermille) {
		return nil, lcSkipLength, fmt.Sprintf("%s has %d seconds of audio and Audible lists %d", d.WinnerID, win.secs, want), nil
	}
	return win, "", "", nil
}

// lcKeptIsWhole says why another copy may be more complete than win, "" when
// none is. Missing files and a shorter kept copy send the row to review.
func lcKeptIsWhole(row *repairs.Row, win *lcCopy, copies []*lcCopy) (kind, why string) {
	for _, c := range copies {
		if c.missing > 0 {
			row.Risk, row.Flags = repairs.RiskReview, append(row.Flags, lcFlagMissing)
		}
		short := c.secs - win.secs
		if win.missing > 0 && (win.secs == 0 || short > lcSameSecs) && c != win {
			return lcSkipIncomplete, fmt.Sprintf("%s would stay listed, but %d of its files are marked missing and %s is longer (%d and %d seconds)", win.core.ID, win.missing, c.core.ID, win.secs, c.secs)
		}
		if short > lcShorterSecs {
			row.Flags = append(row.Flags, lcFlagShorter)
		}
	}
	row.Flags = mcUnique(row.Flags)
	return "", ""
}

// join reads the groups of the copies and plans the writes that make them one.
func (r *lcReads) join(win *lcCopy, copies []*lcCopy) (d *lcDecision, kind, why string, err error) {
	d = &lcDecision{target: win.group(), members: map[string]string{}}
	filter := database.ABSLibraryFilter()
	listed := map[string]*lcCopy{}
	members := map[string]*database.Book{}
	for _, c := range copies {
		listed[c.core.ID] = c
		if d.target == "" {
			d.target = c.group()
		}
		if c.group() == "" {
			b, err := r.store.GetBookByID(c.core.ID)
			if err != nil || b == nil {
				return nil, "", "", fmt.Errorf("read book %s: %w", c.core.ID, err)
			}
			members[b.ID] = b
			continue
		}
		ms, err := r.store.GetBooksByVersionGroup(c.group())
		if err != nil {
			return nil, "", "", fmt.Errorf("read version group %s: %w", c.group(), err)
		}
		for i := range ms {
			if !ms[i].IsSoftDeleted() {
				members[ms[i].ID] = &ms[i]
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(members)) {
		b := members[id]
		from := mcDeref(b.VersionGroupID)
		d.members[id] = from
		if listed[id] == nil {
			if filter.Matches(b) {
				return nil, lcSkipOtherBook, fmt.Sprintf("version group %s also lists %s %q, which was not compared with these copies", from, id, b.Title), nil
			}
			files, err := r.store.GetBookFiles(id)
			if err != nil {
				return nil, "", "", fmt.Errorf("read files of %s: %w", id, err)
			}
			v := newLCCopy(b.Core(), lcCores(files), r.authors)
			if !v.repeats && win.secs > 0 && v.secs > win.secs && !lcSameLength(v.secs, win.secs) {
				return nil, lcSkipLonger, fmt.Sprintf("version group %s also holds %s %q, which is not listed and is longer than the copy to keep (%d and %d seconds)", from, id, b.Title, v.secs, win.secs), nil
			}
			if !lcSameBook(v, copies) {
				return nil, lcSkipOtherBook, fmt.Sprintf("version group %s also holds %s %q, which is not known to be this book", from, id, b.Title), nil
			}
		}
		w := lcWrite{id: id, from: from, key: vgKeyOf(b), primary: id == win.core.ID}
		if from == d.target && d.target != "" && w.key.primary == strconv.FormatBool(w.primary) {
			continue
		}
		d.writes = append(d.writes, w)
	}
	slices.SortStableFunc(d.writes, func(a, b lcWrite) int {
		switch {
		case a.primary == b.primary:
			return 0
		case a.primary:
			return -1
		}
		return 1
	})
	return d, "", "", nil
}

// lcSameBook reports whether an unlisted version is the book the copies are: an
// equal title, the same files, or the same book length with no other number in
// its title. Its length is not compared otherwise, since a shorter edition is a
// version too.
func lcSameBook(v *lcCopy, copies []*lcCopy) bool {
	return slices.ContainsFunc(copies, func(c *lcCopy) bool {
		return (v.title != "" && v.title == c.title) ||
			(v.audio != nil && maps.Equal(v.audio, c.audio)) ||
			(regroup.IsBookLength(min(v.secs, c.secs)) && max(v.secs, c.secs)-min(v.secs, c.secs) <= lcSameSecs &&
				!lcNumbersDiffer(lcNumbers(v.core.Title), lcNumbers(c.core.Title)))
	})
}

// lcSameBytes reads the files of an identical row in full and returns an error
// unless every copy holds the same ones.
func lcSameBytes(ctx context.Context, audio map[string][]string) error {
	var first string
	var want map[string]bool
	for _, id := range slices.Sorted(maps.Keys(audio)) {
		got := map[string]bool{}
		for _, path := range audio[id] {
			_, sum, err := fragWholeHashFile(ctx, path)
			if err != nil {
				return fmt.Errorf("read a file of %s: %w", id, err)
			}
			got[sum] = true
		}
		if want == nil {
			first, want = id, got
			continue
		}
		if !maps.Equal(want, got) {
			return fmt.Errorf("the files of %s and %s have equal checksums on record but not the same content", first, id)
		}
	}
	return nil
}

// Apply joins the groups. The framework holds every member's book lock; the
// group locks keep a membership write of another path out until the last flag
// is written, and each write checks its row against the plan.
func (f *linkCopiesFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*lcDecision)
	if fresh.Skipped != "" || !ok || d == nil {
		return fmt.Errorf("%s: row %s is held and is never written", linkCopiesFixerID, fresh.RowID)
	}
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return fmt.Errorf("%s: database not initialized", linkCopiesFixerID)
	}
	if err := lcSameBytes(ctx, d.audio); err != nil {
		return fmt.Errorf("%s: %w", linkCopiesFixerID, err)
	}
	store := st.OpsStore()
	target := cmp.Or(d.target, ulid.Make().String())
	unlock, _, err := versionprimary.LockPlannedGroups(store, nil, d.members, target)
	if errors.Is(err, versionprimary.ErrMembershipChanged) {
		return repairs.ErrChangedSincePlan
	}
	if err != nil {
		return fmt.Errorf("%s: lock version groups: %w", linkCopiesFixerID, err)
	}
	defer unlock()
	for _, gid := range slices.Compact(slices.Sorted(maps.Values(d.members))) {
		if gid == "" {
			continue
		}
		ms, err := store.GetBooksByVersionGroup(gid)
		if err != nil {
			return fmt.Errorf("re-read version group %s: %w", gid, err)
		}
		for i := range ms {
			if _, planned := d.members[ms[i].ID]; !planned && !ms[i].IsSoftDeleted() {
				return repairs.ErrChangedSincePlan
			}
		}
	}
	out := &vgRepairGroupReport{GroupID: target, Outcome: vgOutcomeApplied}
	for _, wr := range d.writes {
		_, err := w.Modify(wr.id, func(b *database.Book) error {
			// A version merged away moves with its group, or the group would be
			// left with two main versions; one trashed since stays behind.
			if b.IsSoftDeleted() || vgKeyOf(b) != wr.key || mcDeref(b.VersionGroupID) != wr.from {
				return errVGChangedSincePlan
			}
			gid, primary := target, wr.primary
			b.VersionGroupID, b.IsPrimaryVersion = &gid, &primary
			return nil
		})
		switch {
		case err == nil:
			out.wrote++
			continue
		case errors.Is(err, errVGChangedSincePlan) && out.wrote == 0:
			out.Outcome = vgOutcomeChangedSincePlan
		case errors.Is(err, errVGChangedSincePlan):
			out.Outcome = vgOutcomePartial
		default:
			out.Outcome, out.err = vgOutcomeFailed, fmt.Errorf("write %s: %w", wr.id, err)
		}
		break
	}
	return vgWriteErr(out)
}
