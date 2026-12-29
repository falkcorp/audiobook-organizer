// file: internal/scanner/disc_folders.go
// guid: 1a8cdc83-eb9f-4af9-a442-31f0a484a3c6

package scanner

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptershape"
	"github.com/falkcorp/audiobook-organizer/internal/chaptershape/folderrule"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/titleutil"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// A book ripped from discs is usually laid out one folder per disc:
//
//	Dune/CD 1/01.mp3 ...   Dune/CD 2/01.mp3 ...
//
// The scan groups files folder by folder, so until 2026-12-24 every disc became
// a book: the same title listed once per disc, or books named "CD 1" and "CD 2"
// when the files carried tags. The files of sibling disc folders are now
// grouped together. Bare "Part 1" / "Part 2" folders are the same layout, and so
// is one chapter per folder ("Dune/Dune - 1/1.mp3"), which needs more proof
// because a series has the same shape (chapterFolderNumber, oneChapterEach).

// discFolderKey names the set of sibling folders dir is one disc of, and its
// number there. ok is false when dir is not a disc folder.
func discFolderKey(dir string) (key string, disc int, ok bool) {
	rest, disc, ok := chaptershape.PieceFolder(filepath.Base(dir))
	if !ok {
		if n, prefix, ok := chapterFolderNumber(dir); ok {
			return filepath.Dir(dir) + "\x00chapters\x00" + chaptershape.NormPrefix(prefix), n, true
		}
		return "", 0, false
	}
	name := chaptershape.NormPrefix(rest)
	if name == "" {
		name = strings.ToLower(rest) // a name of symbols alone is still a name
	}
	return filepath.Dir(dir) + "\x00" + name, disc, true
}

// chapterFolderNumber is the number of a "<Book>/<Book> - N" folder and the name
// before it.
func chapterFolderNumber(dir string) (n int, prefix string, ok bool) {
	if _, _, disc := chaptershape.PieceFolder(filepath.Base(dir)); disc || !groupingRuleOn(ruleChapterFolders) {
		return 0, "", false
	}
	parent, prefix, n, ok := chaptershape.Parts(filepath.Join(dir, "x"))
	return n, prefix, ok && chaptershape.PrefixInParent(parent, prefix)
}

// oneChapterEach reports whether "<Book> - N" folders are one book with a
// chapter in each: three or more of them, numbered from 0 or 1 without a gap,
// one file in each, and lengths that prove chapters (chapterEvidence). Anything
// less may be the volumes of a series.
func oneChapterEach(ctx context.Context, dirs []string, lists [][]string) bool {
	if len(dirs) < 3 {
		return false
	}
	nums := make([]int, len(dirs))
	files := make([]string, len(dirs))
	for i, dir := range dirs {
		n, _, ok := chapterFolderNumber(dir)
		if !ok || len(lists[i]) != 1 {
			return false
		}
		nums[i], files[i] = n, lists[i][0]
	}
	if !folderrule.ContiguousFromStart(nums) {
		return false
	}
	durations, err := readGroupDurations(ctx, files)
	return err == nil && chapterEvidence(durations, chapterThresholdMin()*60)
}

// inDiscOrder sorts the folders of one set by disc number, or returns nil when
// they are not two or more differently numbered discs ("CD1" beside "CD 1").
func inDiscOrder(dirs []string) []string {
	if len(dirs) < 2 {
		return nil
	}
	byDisc := make(map[int]string, len(dirs))
	for _, d := range dirs {
		_, n, ok := discFolderKey(d)
		if !ok || byDisc[n] != "" {
			return nil
		}
		byDisc[n] = d
	}
	out := make([]string, 0, len(dirs))
	for _, n := range slices.Sorted(maps.Keys(byDisc)) {
		out = append(out, byDisc[n])
	}
	return out
}

// discSiblings returns every folder of the set dir is one disc of, in disc
// order, read from disk; nil when dir has no siblings of that kind. A
// configured scan root is never a disc: its neighbors are not this app's.
func discSiblings(ctx context.Context, dir string) []string {
	key, _, ok := discFolderKey(dir)
	if !ok || isScanRoot(ctx, dir) {
		return nil
	}
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil // the walk of dir itself reports an unreadable disk
	}
	var set []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(parent, e.Name())
		if k, _, ok := discFolderKey(p); ok && k == key {
			set = append(set, p)
		}
	}
	return inDiscOrder(set)
}

// isScanRoot reports whether dir is the library root or an import folder. A
// lookup that fails counts as yes: the callers do less then.
func isScanRoot(ctx context.Context, dir string) bool {
	dir = filepath.Clean(dir)
	if root := libroot.Dir(); root != "" && filepath.Clean(root) == dir {
		return true
	}
	list, err := roots.Installed().List(ctx)
	return err != nil || slices.ContainsFunc(list, func(r roots.ImportRoot) bool { return filepath.Clean(r.Path) == dir })
}

// scanUnits groups the walked folders into what one worker reads together: the
// disc folders of one book, or a single folder. When the walk's root is itself
// a disc folder (a queued folder, or a scan of just that folder), its siblings
// join it, because one disc cannot say what the others hold. walkable filters
// those siblings by the walk's own rules.
func scanUnits(ctx context.Context, rootDir string, dirs []string, walkable func(dir string) bool) [][]string {
	units := make([][]string, 0, len(dirs))
	if !groupingRuleOn(ruleDiscFolders) {
		for _, d := range dirs {
			units = append(units, []string{d})
		}
		return units
	}
	sets := make(map[string][]string)
	for _, d := range dirs {
		if key, _, ok := discFolderKey(d); ok {
			sets[key] = append(sets[key], d)
		}
	}
	if key, _, ok := discFolderKey(rootDir); ok && len(sets[key]) == 1 {
		for _, d := range discSiblings(ctx, rootDir) {
			if filepath.Clean(d) != filepath.Clean(rootDir) && walkable(d) {
				sets[key] = append(sets[key], d)
			}
		}
	}
	done := make(map[string]bool)
	for _, d := range dirs {
		key, _, ok := discFolderKey(d)
		if !ok {
			units = append(units, []string{d})
			continue
		}
		set := inDiscOrder(sets[key])
		if set == nil {
			units = append(units, []string{d})
			continue
		}
		if !done[key] {
			done[key] = true
			units = append(units, set)
		}
	}
	return units
}

// joinDiscFolders puts the files of sibling disc folders (dirs, in disc order;
// lists holds each folder's files) together as one book. ok is false when they
// are not proven to be one, and each folder is then grouped on its own:
//
//   - fewer than two of the folders hold audio;
//   - the files' album tags, without disc and part markers, name different
//     works (an MP3 disc of several books);
//   - neither the folder names nor a shared album name a work ("Downloads/CD
//     1");
//   - one-chapter folders whose files are not proven chapters (oneChapterEach);
//   - the files are several whole books by length (wholeBookParts);
//   - the files already belong to books in a way the save would refuse. Discs
//     imported as separate books before this rule stay as they are: joining
//     existing books is a reviewed repair with an undo.
//
// A disc that arrives later joins the book of the others (checkFileOwnership's
// staged arrival).
func joinDiscFolders(ctx context.Context, dirs []string, lists [][]string, noteFile func()) (Book, bool) {
	if len(dirs) < 2 {
		return Book{}, false
	}
	var segs []string
	discs := 0
	for _, files := range lists {
		if len(files) == 0 {
			continue
		}
		if len(files) > maxDirectoryBookFiles {
			return Book{}, false
		}
		discs++
		disc := slices.Clone(files)
		slices.SortFunc(disc, util.CompareNatural)
		orderByChapterPosition(disc)
		segs = append(segs, disc...)
	}
	if discs < 2 {
		return Book{}, false
	}
	work, ok := chaptershape.PieceWorkFolder(dirs[0])
	if !ok {
		work = filepath.Dir(dirs[0])
	}
	b := Book{
		FilePath:     segs[0],
		Format:       strings.ToLower(filepath.Ext(segs[0])),
		SegmentFiles: segs,
		// Its path stays on its first file: a disc folder is not the book.
		sharesDirectory: true,
		// Each disc is under the per-folder ceiling; the book may hold more.
		chapterSequence: true,
		discWork:        work,
	}
	freshCutoff, _ := rescanGateNow(time.Now())
	if skip, _ := classifySkipBook(segs, scanCacheFor(ctx), freshCutoff, os.Stat); skip {
		return b, true // unchanged: the worker skips it unread
	}
	if v, err := checkFileOwnership(&b); err != nil || (v.skip && v.appendTo == "") {
		return Book{}, false
	}

	_, _, chapters := chapterFolderNumber(dirs[0])
	if chapters && !oneChapterEach(ctx, dirs, lists) {
		return Book{}, false
	}

	tagged, album := 0, ""
	for _, f := range segs {
		if ctx.Err() != nil {
			return Book{}, false
		}
		a := discAlbum(quickReadAlbum(f))
		noteFile()
		if key, kind := chapterGroupKey(a); chapters && kind != chapterKeyNone {
			a = key // "Dune - 3" is the third folder's name, not a third work
		}
		if a == "" {
			continue
		}
		tagged++
		switch n := util.NormalizeString(a); album {
		case "", n:
			album = n
		default:
			return Book{}, false
		}
	}
	if tagged*4 < len(segs)*3 && !namesWork(ctx, work) {
		return Book{}, false
	}
	if groupingRuleOn(ruleWholeBooksGuard) && wholeBookParts(ctx, &b) != nil {
		return Book{}, false
	}
	logger.InfoCtx(ctx, "scanner joined disc folders into one book", "work", filepath.Base(work), "discs", discs, "files", len(segs))
	return b, true
}

// namesWork reports whether folder's name can be a book's: not a scan root, a
// library or placeholder folder, or a bare number.
func namesWork(ctx context.Context, folder string) bool {
	name := filepath.Base(folder)
	return !metadata.IsGenericDirName(name) && !metadata.IsUnsearchableTitle(name) && !isScanRoot(ctx, folder)
}

// discAlbum is an album tag without its disc or part marker ("Dune (Disc 2)"
// is "Dune"), or "" when nothing but a marker is left ("CD 2").
func discAlbum(album string) string {
	if rest, _, ok := chaptershape.DiscFolder(album); ok {
		album = rest
	}
	album = titleutil.StripChapterSuffix(album)
	if metadata.IsUnsearchableTitle(album) {
		return ""
	}
	return album
}

// discFoldersMetadata is the metadata of a book joinDiscFolders built. The
// title is the one its files agree on across discs, else the work folder's,
// else the album's. A disc folder's name and one disc's title are neither.
func discFoldersMetadata(book *Book) (*metadata.AssembledMetadata, error) {
	files := book.SegmentFiles
	bm, err := metadata.AssembleBookMetadataWith(book.discWork, files[0], len(files), 0, FolderNameEvidence())
	if err != nil {
		return nil, err
	}
	ev := FolderNameEvidence()
	if bm.AuthorSource == metadata.AuthorSourceTag {
		ev = ev.WithTagAuthors(bm.Authors)
	}
	folder, err := metadata.ExtractMetadataFromFolderWith(book.discWork, ev)
	if err != nil {
		return nil, err
	}
	// Two files of the first disc and the last of each other one: every disc
	// opening with "Introduction" is not agreement on a title.
	sample := slices.Clone(files[:1])
	for i := 1; i < len(files); i++ {
		if i == 1 || i == len(files)-1 || filepath.Dir(files[i]) != filepath.Dir(files[i+1]) {
			sample = append(sample, files[i])
		}
	}
	_, title, _ := metadata.AgreedFileTags(sample)
	_, _, album := metadata.AgreedFileTags(files[:1])
	album = discAlbum(album)
	usable := func(t string) bool {
		return t != "" && !metadata.IsUnsearchableTitle(t) && !metadata.IsSectionHeadingTitle(t)
	}
	folderNames := namesWork(context.Background(), book.discWork) && usable(folder.Title) &&
		!strings.EqualFold(folder.Title, bm.PrimaryAuthor())
	switch {
	case usable(title):
		bm.Title, bm.TitleSource = title, metadata.TitleSourceTagAgreed
	case folderNames:
		bm.Title, bm.TitleSource = folder.Title, metadata.TitleSourceFolder
	case album != "":
		bm.Title, bm.TitleSource = album, metadata.TitleSourceTagAgreed
	default:
		bm.Title, bm.TitleSource = "", metadata.TitleSourceUnknown
	}
	return bm, nil
}

// placeOnDiscFolders numbers the files of a book laid out in disc folders by
// folder: the disc is the folder's number and the track the file's tag track
// when the disc's files all carry distinct ones, else its place in the disc.
// The folder decides over a disc tag, which rips leave out or repeat, and a
// disc that arrives later then sorts where it belongs. existing holds the rows
// the book already has; when one of them has no disc number the new files keep
// the numbers they were given, which is all that sorts beside it.
func placeOnDiscFolders(bfs []*database.BookFile, placements []metadata.TagPlacement, existing []database.BookFile) {
	if placeOnChapterFolders(bfs, existing) {
		return
	}
	dirs := make(map[string]bool)
	for _, bf := range bfs {
		dirs[filepath.Dir(bf.FilePath)] = true
	}
	for _, r := range existing {
		if r.DiscNumber == 0 {
			return
		}
		dirs[filepath.Dir(r.FilePath)] = true
	}
	key := ""
	for d := range dirs {
		k, _, ok := discFolderKey(d)
		if !ok || (key != "" && k != key) {
			return
		}
		key = k
	}
	if len(dirs) > 1 && inDiscOrder(slices.Collect(maps.Keys(dirs))) == nil {
		return
	}
	byDir := make(map[string][]int)
	for i, bf := range bfs {
		byDir[filepath.Dir(bf.FilePath)] = append(byDir[filepath.Dir(bf.FilePath)], i)
	}
	for dir, idx := range byDir {
		_, disc, _ := discFolderKey(dir)
		seen := make(map[int]bool, len(idx))
		trusted := true
		for _, i := range idx {
			t := placements[i].Track
			trusted = trusted && t > 0 && !seen[t]
			seen[t] = true
		}
		for n, i := range idx {
			bf := bfs[i]
			bf.DiscNumber, bf.DiscCount = disc, placements[i].DiscTotal
			if trusted {
				bf.TrackNumber, bf.TrackCount = placements[i].Track, placements[i].TrackTotal
			} else {
				bf.TrackNumber, bf.TrackCount = n+1, 0
			}
		}
	}
}

// placeOnChapterFolders numbers files that lie one per "<Book> - N" folder: the
// folder's number is the track. false when they do not, or when the rows the
// book already has are numbered some other way.
func placeOnChapterFolders(bfs []*database.BookFile, existing []database.BookFile) bool {
	if len(bfs)+len(existing) < 2 {
		return false
	}
	set := ""
	number := func(path string) (int, bool) {
		dir := filepath.Dir(path)
		n, _, ok := chapterFolderNumber(dir)
		if !ok {
			return 0, false
		}
		key, _, _ := discFolderKey(dir)
		if set == "" {
			set = key
		}
		return n, key == set
	}
	seen := make(map[int]bool)
	for _, r := range existing {
		n, ok := number(r.FilePath)
		if !ok || seen[n] || r.TrackNumber != n || r.DiscNumber != 0 {
			return false
		}
		seen[n] = true
	}
	nums := make([]int, len(bfs))
	for i, bf := range bfs {
		n, ok := number(bf.FilePath)
		if !ok || seen[n] {
			return false
		}
		seen[n], nums[i] = true, n
	}
	for i, bf := range bfs {
		bf.DiscNumber, bf.DiscCount, bf.TrackNumber, bf.TrackCount = 0, 0, nums[i], 0
	}
	return true
}
