// file: internal/scanner/chapter_consolidation.go
// guid: f9a0b1c2-d3e4-5f60-a7b8-c9d0e1f2a3b4

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptershape/folderrule"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// chapterKeyKind and chapterGroupKey live in internal/metadata (moved
// 2026-09-28 so the fragment-consolidation repair shares the rule); these
// aliases keep the scanner's own names.
type chapterKeyKind = metadata.ChapterKeyKind

const (
	chapterKeyNone           = metadata.ChapterKeyNone
	chapterKeyLeading        = metadata.ChapterKeyLeading
	chapterKeyMarker         = metadata.ChapterKeyMarker
	chapterKeyOfTotal        = metadata.ChapterKeyOfTotal
	chapterKeyTrailingNumber = metadata.ChapterKeyTrailingNumber
)

// chapterGroupKey is the NESTED key (2026-12-02): "Title Part 1, Chapter 01"
// and "Title Part 2, Chapter 01" share one key. See
// metadata.ChapterGroupKeyNested for why the repair keeps the plain one.
func chapterGroupKey(stem string) (string, chapterKeyKind) {
	return metadata.ChapterGroupKeyNested(stem)
}

// chapterFileDurationSec reads one file's duration in seconds, 0 when it
// cannot be read or the read is more audio than the file can hold (see
// database.DurationTooLongForFile; the bitrate leg is not used here because
// mediainfo substitutes a default bitrate when it cannot read one). A package
// var so tests can supply durations without real audio; production never
// reassigns it.
var chapterFileDurationSec = func(path string) int {
	mi, err := mediainfo.Extract(path)
	if err != nil || mi == nil || mi.Duration <= 0 {
		return 0
	}
	if groupingRuleOn(ruleDurationPlausibility) {
		if fi, serr := os.Stat(path); serr == nil && database.DurationTooLongForFile(fi.Size(), mi.Duration, 0) {
			return 0
		}
	}
	return mi.Duration
}

// groupingRule names one of the chapter-grouping rules added on 2026-12-02,
// or one of the guards that bound them, so a test can switch exactly one off
// and prove which corpus rows depend on it (a mutant check). Production never
// disables any.
type groupingRule uint32

const (
	// ruleDurationPlausibility: a duration more than the file can hold is
	// unknown, not long.
	ruleDurationPlausibility groupingRule = 1 << iota
	// ruleMajorityShort: a same-key group whose files are MOSTLY short is a
	// chapter sequence; one long member no longer splits it.
	ruleMajorityShort
	// rulePartDiscSet: a same-key group numbered by part/disc markers with
	// contiguous numbers is one book whatever its length.
	rulePartDiscSet
	// ruleFoldUntagged: untagged files keyed like the folder's single album
	// group join it.
	ruleFoldUntagged
	// ruleFolderChapters: a folder of chapter-titled files with a contiguous
	// leading index or disc-track pair is one book.
	ruleFolderChapters
	// ruleChapterPositionOrder: a multi-file detector group is re-ordered by
	// nested chapter position.
	ruleChapterPositionOrder

	// Guards. Each one keeps a must-stay-separate shape apart.

	// ruleBookLengthGuard: no file over bookLengthSec rides along in a
	// duration-proven chapter group.
	ruleBookLengthGuard
	// ruleFoldEvidence: untagged files join the album group only when the
	// joined set is itself proven one book (chapterEvidence or partOrDiscSet).
	ruleFoldEvidence
	// ruleFoldNonEmptyKey: the empty key ("01", "Chapter 1") never folds.
	ruleFoldNonEmptyKey
	// ruleFolderMedianGuard: the folder rule refuses book-length medians.
	ruleFolderMedianGuard
	// ruleFolderContiguityGuard: the folder rule's numbering must run from 0
	// or 1 without a gap.
	ruleFolderContiguityGuard
	// ruleFolderAlbumCoverage: when the folder has an album tag, the folder
	// rule needs at least half its files to carry it.
	ruleFolderAlbumCoverage
	// ruleFoldSameFormat: an untagged file joins a tagged group only in the
	// tagged files' container format; another format is another copy.
	ruleFoldSameFormat
	// ruleFoldDistinctPositions: an untagged file joins a tagged group only at
	// a chapter position the group does not already hold.
	ruleFoldDistinctPositions
	// ruleWholeBooksGuard: a new group whose long files are several whole
	// books (internal/wholebooks) is split into one book per file
	// (splitWholeBookGroups).
	ruleWholeBooksGuard
	// ruleTimeRanges: a splitting tool's pieces whose names carry their place
	// in one recording are one book (timeRangeBooks).
	ruleTimeRanges
	// ruleDiscFolders: sibling disc folders ("CD 1", "CD 2") are one book
	// (joinDiscFolders).
	ruleDiscFolders
	// ruleNumberedAlbums: a folder whose album tags differ only in their
	// numbering is one book (numberedAlbumBook).
	ruleNumberedAlbums
	// rulePartPair: two files are enough for a part/disc set.
	rulePartPair
	// ruleWholeCopy: a whole-book file is not one more chapter of the same
	// book (splitWholeCopies).
	ruleWholeCopy
	// ruleChapterFolders: "<Book>/<Book> - 1", "<Book> - 2" ... with one
	// chapter in each are one book (joinDiscFolders).
	ruleChapterFolders
	// ruleLoosePieces: files that read as pieces of one book, and that no other
	// rule could put together, are not a book each (markLoosePieces).
	ruleLoosePieces
)

// bookLengthSec is how long a file may be and still be a chapter of a
// duration-proven group. A file this long is a book (or a book's disc), and
// its presence means the same-key group may be an author shelf: "Hush 1" at
// ten hours beside two eight-minute "Hush 2", "Hush 3" extras is three
// things, not one book. Part/disc sets are not duration-proven and are not
// bound by it.
const bookLengthSec = 2 * 3600

// chapterEvidence reports whether a same-key group's durations prove it one
// book's chapters: at least one readable duration, no readable file over
// bookLengthSec, and strictly more short (<= thresholdSec) readable files
// than long ones. An unreadable duration (0) does not vote.
func chapterEvidence(durations []int, thresholdSec int) bool {
	readable, long := 0, 0
	for _, d := range durations {
		if d <= 0 {
			continue
		}
		readable++
		if d > thresholdSec {
			long++
		}
		if d > bookLengthSec && groupingRuleOn(ruleBookLengthGuard) {
			return false
		}
	}
	return readable > 0 && long*2 < readable
}

var disabledGroupingRules atomic.Uint32

func groupingRuleOn(r groupingRule) bool {
	return disabledGroupingRules.Load()&uint32(r) == 0
}

// durationProbeSem bounds duration probes across the WHOLE scan. The
// consolidation pass runs inside each discovery worker, so a per-call pool
// sized to NumCPU multiplied by the discovery workers (workers x NumCPU
// concurrent ffprobes); one package-wide semaphore keeps the total at NumCPU
// however many directories are being grouped at once.
var durationProbeSem = make(chan struct{}, runtime.NumCPU())

// groupFileDurationSec is the duration consolidation uses for one file: the
// duration an existing present book_file row already holds for this exact file
// (same path, same size) when there is one, else a probe under the scan-wide
// semaphore. Without the cached read, trailing-number keys made every rescan of
// a "Series 01" … "Series 41" author shelf pay one ffprobe per file.
//
// A stored duration the file cannot hold is not reused, and a probe that
// reads one returns 0; neither verdict is remembered, so such a file is
// probed again on every scan that reaches it (only the duration-deciding
// rules read durations). A failure cache keyed by path, size and mtime would
// remove that cost; it is not here because a probe that cannot read a file
// has always been repeated the same way.
func groupFileDurationSec(path string) int {
	if d := storedBookFileDurationSec(path); d > 0 {
		return d
	}
	durationProbeSem <- struct{}{}
	defer func() { <-durationProbeSem }()
	return chapterFileDurationSec(path)
}

// storedBookFileDurationSec returns the duration a present book_file row at
// path records, when the row's size still matches the file on disk; 0 when
// there is no such row, the store is unavailable, or the file changed.
func storedBookFileDurationSec(path string) int {
	store := getStore()
	if store == nil {
		return 0
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	rows, err := database.BookFileRowsAtPath(store, path)
	if err != nil {
		return 0
	}
	for i := range rows {
		core := rows[i].Core()
		// The shared rule: a present row, same size, whose "seconds" are not
		// really milliseconds (that would read as a 1000x-long chapter and
		// push the group into the long/shelf branch).
		sec := database.KnownDurationAtPath([]database.BookFileCore{core}, fi.Size(), "")
		if sec <= 0 {
			continue
		}
		// And not more audio than the file can hold. A stored 11,435 s for
		// a 5.1 MB, 77 kbps file (really ~530 s) once made its whole group
		// "long" and split a book into one book per file. The row's own
		// bitrate is used here: a wrong verdict only costs one probe.
		if groupingRuleOn(ruleDurationPlausibility) && database.DurationTooLongForFile(fi.Size(), sec, core.BitrateKbps) {
			continue
		}
		return sec
	}
	return 0
}

// readGroupDurations reads every path's duration (groupFileDurationSec) with
// bounded concurrency: the goroutine count is capped here, the probe count
// scan-wide by durationProbeSem. A non-nil error means ctx was canceled.
func readGroupDurations(ctx context.Context, paths []string) ([]int, error) {
	durations := make([]int, len(paths))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i := range paths {
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			durations[i] = groupFileDurationSec(paths[i])
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return durations, nil
}

// partOrDiscSet reports whether every path in the group is numbered by a
// part or disc marker (metadata.ChapterPartOrDiscNumber) and the numbers run
// contiguously from 0 or 1. Such a group is the volumes of one book: "Title
// Part01" … "Title Part07" at an hour each is one book, and duration is no
// evidence against it.
func partOrDiscSet(paths []string) bool {
	nums := make([]int, 0, len(paths))
	for _, p := range paths {
		n, ok := metadata.ChapterPartOrDiscNumber(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)))
		if !ok {
			return false
		}
		nums = append(nums, n)
	}
	return folderrule.ContiguousFromStart(nums)
}

// consolidateMode selects how consolidateChapterGroups treats a same-key group
// it cannot prove to be one book.
type consolidateMode int

const (
	// consolidateUntagged: files with no album tag. An unproven group stands
	// as one book per file, exactly as before.
	consolidateUntagged consolidateMode = iota
	// consolidateOversized: an album group too large to be one book. An
	// unproven group is REFUSED and counted, never shattered into per-file
	// books -- shattering is the defect this path exists to stop.
	consolidateOversized
)

// consolidateChapterGroups inspects a list of audio files (files with no album
// tag and no playlist claim) and detects chapter-naming patterns. Files are
// grouped by chapterGroupKey -- leading numbers, trailing numbers, "Chapter N",
// "Part N", "Disc N", "N of M". A group of ≥ 3 files becomes a single
// multi-file Book when either
//
//   - every file is numbered by a part or disc marker and the numbers run
//     contiguously from 0 or 1 (the volumes of one book, whatever their
//     length; partOrDiscSet; two files are enough here), or
//   - its durations prove it chapters, measured against the
//     chapter_consolidation_threshold_min setting (default 10 min; 0 or less
//     means the default, never "off"). On the untagged path, up to the file
//     ceiling, that is chapterEvidence: strictly more short readable files
//     than long ones and none book-length. On the oversized path, and for an
//     untagged group above the ceiling, every file must be short, as before.
//     A duration more than the file can hold counts as unreadable
//     (database.DurationTooLongForFile).
//
// Otherwise each file becomes its own Book. Files with no chapter numbering
// are passed through unchanged. A group of long files is not consolidated: an
// author shelf of "Mistborn 1", "Mistborn 2" is whole books.
//
// A duration-proven group has NO file ceiling. One key, three or more files
// and every file short is the chapter-sequence evidence maxDirectoryBookFiles
// stands in for when there is none: an author shelf is whole books, and a
// shelf of whole books cannot pass "every file short". So a 1,200-chapter
// single title becomes one book (marked chapterSequence, which exempts it from
// createBookFilesForBookWithAudio's backstop too) instead of importing nothing.
func consolidateChapterGroups(ctx context.Context, files []string) []Book {
	return consolidateChapterGroupsMode(ctx, files, consolidateUntagged)
}

// chapterThresholdMin is the chapter-consolidation threshold in minutes: a
// file at or above it is book-length for the chapter vote. It is the
// scanner's one read of the setting; foldUntaggedIntoAlbum takes the value
// as a parameter rather than reading the config again.
//
// Until 2026-10-03 a threshold of 0 switched untagged consolidation off and
// returned one book per file. A stray 0 -- the zero value of any
// partially-populated Config -- did exactly that in production for eleven
// days with no log line, so 0 now resolves to the default like any other
// unusable value. See config.ResolveChapterConsolidationThresholdMin.
func chapterThresholdMin() int {
	return config.AppConfig.ResolveChapterConsolidationThresholdMin()
}

func consolidateChapterGroupsMode(ctx context.Context, files []string, mode consolidateMode) []Book {
	if len(files) == 0 {
		return nil
	}

	thresholdMin := chapterThresholdMin()
	thresholdSec := thresholdMin * 60

	type candidate struct {
		path     string
		duration int // seconds; 0 = unknown / unreadable
	}

	// Group by chapter key. A null-byte prefix makes a per-file unique key for
	// files with no chapter numbering (cannot be chapters).
	var groupOrder []string
	groups := make(map[string][]candidate)

	for _, f := range files {
		stem := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		key, kind := chapterGroupKey(stem)
		if kind == chapterKeyNone {
			key = "\x00" + f
		} else {
			key = "k:" + key
		}
		if _, seen := groups[key]; !seen {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], candidate{path: f})
	}

	perFile := func(books []Book, group []candidate) []Book {
		for _, c := range group {
			books = append(books, Book{
				FilePath: c.path,
				Format:   strings.ToLower(filepath.Ext(c.path)),
			})
		}
		return books
	}
	refuse := func(group []candidate, key, why string) {
		// Counted on the walk's own counters (scanRunCounters), reported once
		// per discovery pass by ScanDirectoryParallel.
		rc := scanRunCountersFrom(ctx)
		rc.oversizedGroups.Add(1)
		rc.oversizedFiles.Add(int64(len(group)))
		refused := make([]string, len(group))
		for i, c := range group {
			refused[i] = c.path
		}
		noteLeftAlone(ctx, refused, nil)
		logger.WarnCtx(ctx, "scanner oversized directory: same-title group refused; no book created for these files",
			"dir", filepath.Dir(group[0].path), "count", len(group), "key", key, "reason", why)
	}

	var books []Book
	unknownDurationGroups := 0
	for _, key := range groupOrder {
		group := groups[key]

		// Non-chapter files or groups too small to be a chapter sequence.
		// Two files are a book only as "Part 1" and "Part 2" (or discs), which
		// say so themselves; any other pair may be two short works.
		paths := make([]string, len(group))
		for i, c := range group {
			paths[i] = c.path
		}
		pair := len(group) == 2 && mode == consolidateUntagged && groupingRuleOn(rulePartPair) && partOrDiscSet(paths)
		if strings.HasPrefix(key, "\x00") || (len(group) < 3 && !pair) {
			books = perFile(books, group)
			continue
		}

		// Read duration for every file in the group (best-effort). readable
		// counts how many durations are KNOWN -- distinct from "short".
		durations, err := readGroupDurations(ctx, paths)
		if err != nil {
			return nil // canceled: the caller discards a partial result on ctx error
		}
		readable := 0
		totalSec := 0
		for i := range group {
			group[i].duration = durations[i]
			totalSec += durations[i]
			if durations[i] > 0 {
				readable++
			}
		}

		// Volumes of one book: "Title Part01" … "Title Part07", or "Disc 1"
		// … "Disc 9", numbered contiguously from 0 or 1. Until 2026-12-02
		// seven one-hour parts were "long" and stood as seven books. Length
		// is no evidence against volumes, so the durations are only summed.
		// It never sets chapterSequence (that flag means "short files" and
		// lifts the file ceiling), and a set above the ceiling is not claimed
		// here.
		if groupingRuleOn(rulePartDiscSet) && len(group) <= maxDirectoryBookFiles && partOrDiscSet(paths) {
			segs := slices.Clone(paths)
			slices.SortFunc(segs, util.CompareNatural)
			logger.InfoCtx(ctx, "scanner chapter consolidation merging part/disc set", "count", len(group), "key", key, "total_sec", totalSec)
			books = append(books, Book{
				FilePath:     group[0].path,
				Format:       strings.ToLower(filepath.Ext(group[0].path)),
				Duration:     totalSec,
				SegmentFiles: segs,
			})
			continue
		}

		// R-8: when mediainfo failed for every file in the group, duration
		// is UNKNOWN for the whole group, not "short". Without this guard,
		// totalSec/avgSec below are computed from all-zero durations, so
		// avgSec == 0 < thresholdSec always looks like "short" and the group
		// gets silently consolidated even though we have no idea how long
		// any of these files actually are.
		if readable == 0 {
			unknownDurationGroups++
			if mode == consolidateOversized {
				refuse(group, key, "no file's duration could be read")
				continue
			}
			logger.WarnCtx(ctx, "scanner chapter consolidation skipped: all files in group unreadable, duration unknown",
				"count", len(group), "key", key)
			books = perFile(books, group)
			continue
		}

		long := 0
		for _, c := range group {
			if c.duration > thresholdSec {
				long++
			}
		}
		avgSec := totalSec / len(group)

		// Chapters or whole books? Until 2026-12-02 ONE long file decided it
		// on the untagged path: any member over the threshold (or an average
		// over it) stood the whole group per file, so a single long chapter
		// split a book into one book per file. Now the readable files vote
		// (chapterEvidence): strictly more short than long, and no member
		// book-length, so a shelf -- even one whose whole books share a key
		// with a couple of short extras -- never merges.
		//
		// The oversized path keeps "every file short". A group it proves
		// becomes ONE book with no file ceiling (chapterSequence), so the
		// evidence there stays the strictest there is.
		var notChapters bool
		// An untagged group over the ceiling is held to the oversized
		// standard too: it would also become one ceiling-free book.
		if mode == consolidateUntagged && len(group) <= maxDirectoryBookFiles && groupingRuleOn(ruleMajorityShort) {
			notChapters = !chapterEvidence(durations, thresholdSec)
		} else {
			notChapters = long > 0 || avgSec >= thresholdSec
		}
		if notChapters {
			if mode == consolidateUntagged {
				// Files are individually long or mixed → don't consolidate.
				books = perFile(books, group)
				continue
			}
			// Oversized: only a group of whole books -- EVERY file readable
			// and long -- is a shelf, and a shelf is one book per file. A
			// mixed or partly unreadable group is neither a proven shelf nor
			// a proven book; shattering it is how a 1,188-chapter Bible became
			// 1,188 books, so it is refused and counted instead.
			if long == len(group) {
				books = perFile(books, group)
				continue
			}
			refuse(group, key, fmt.Sprintf("mixed durations: %d of %d files over %d min, %d unreadable",
				long, len(group), thresholdMin, len(group)-readable))
			continue
		}

		// Mostly-short files sharing a chapter key → consolidate. The segments
		// go in natural order ("Chapter 2" before "Chapter 10"): SegmentFiles
		// is the positional order the book falls back to when tag numbers are
		// refused. FilePath stays the first file in arrival order, as before,
		// because it is the book's lookup key on the next scan.
		slices.SortFunc(paths, util.CompareNatural)
		logger.InfoCtx(ctx, "scanner chapter consolidation merging files", "count", len(group), "key", key, "avg_sec_per_file", avgSec, "total_sec", totalSec)
		books = append(books, Book{
			FilePath:        group[0].path,
			Format:          strings.ToLower(filepath.Ext(group[0].path)),
			Duration:        totalSec,
			SegmentFiles:    paths,
			chapterSequence: true,
		})
	}

	if unknownDurationGroups > 0 {
		logger.WarnCtx(ctx, "scanner chapter consolidation: groups skipped due to unknown duration",
			"unknown_duration_groups", unknownDurationGroups)
	}

	return books
}
