// file: internal/plugins/maintenance/folder_books_fixer.go
// guid: 3b8e5d17-9c2a-4f60-8e41-6a7d2c9f0b35

// Repairs-lane fixer "folder-books": retire book rows that are really whole
// author, series or library folders, and give each file only such a row held a
// proper book of its own.
//
// HOW THEY CAME TO BE (census 2026-09-30, 511 rows). The scanner's 3-file
// album sample (fixed in d1431f5b8) and the 2026-08-26 backfill-book-files job
// (non-recursive ReadDir) attached a whole folder's files to one book: "Gene
// Wolfe" with 1,494 files, "iTunes Media", "Prologue", a series folder.
//
// DETECTION (ported from the census's fold_final.py, tightened after the
// 2026-10-01 adversarial review). A candidate is a live book with at least
// fbMinFiles book_file rows under ONE shelf (config RootDir, an import path,
// or an iTunes Media/Audiobooks folder). Rows on several shelves are judged on
// the largest shelf's rows; that verdict is applicable only when those are 80%
// of the rows and every other file has a proper book, else the row is listed
// as mixed-shelf (skipped_mixed_shelf). From its rows:
//
//   - D: the rows' durations sum to at least 80h.
//   - P: other live books holding a strict subset of its paths, each with two
//     or more files or at least three hours, under a different title.
//   - multi-work: the files are two or more works. Evidence is folders, not
//     filenames: two or more sub-folders of the common root (a disc folder --
//     "CD1", "Disc 1 of 3", "Dune CD2", a bare number -- counts as its
//     parent), or flat files whose filename stems repeat (two stems with two
//     or more files each). Distinct stems alone are NOT evidence: a book's
//     chapter files are commonly named after their chapters ("01 - An
//     Unexpected Party.mp3"). Duration is: three or more flat files of 3h+
//     under distinct stems, at least half the rows, are whole books stored
//     flat (2026-11-02: an author folder of 34 one-file books, ~485h).
//   - an author folder: the common root sits directly under the shelf AND its
//     name is an author's (the book's own author or any author row). A book
//     folder directly under an import path ("Dune/", "The Hobbit/") is not.
//   - scattered: the title is neither the author folder nor the root folder,
//     and at least half of the groups are named after it: ONE real book whose
//     files organize scattered (the fragment fixer's ground). Never flagged.
//
// Tiers, first match wins:
//
//   - shelf: the common root is at or above its shelf, or is an author
//     folder, and a generic title ("Prologue", "iTunes Media"), P>=2, D and
//     multi-work, or titled with its folder's name and multi-work. Neither
//     duration nor multi-work alone is enough: one long work stored flat is
//     one book, and a book's files named by point-of-view chapter ("Holden",
//     "Naomi", "Holden") repeat stems.
//   - author-copy: below an author folder, titled with the author folder's
//     name, multi-work, and D, P>=2 or 100+ files.
//   - deep: P>=3, or D and multi-work, anywhere else. Listed, never applied.
//
// A purchased box set ("The Expanse Box Set/<book>/") sits directly under an
// import path with a non-author name, so it is never a shelf; at most deep.
//
// Folder-books with the same file set are one row and retire together.
//
// APPLY (database only: nothing on disk moves, no book_file row and no book
// row is deleted). Each path a row's folder-books hold is:
//
//   - held: a live book outside the applicable folder-book set holds it with
//     a book_file row (a book's file_path counts only for a book with no rows:
//     the scanner's ownership check reads rows, scanner/file_ownership.go). A
//     deep-tier book counts. Nothing to do.
//   - held by another folder-book row: an applicable folder-book with a
//     smaller file set (ties: the lower row id) holds it too; that row owns it.
//   - missing orphan: no outside live book holds it and the file is gone from
//     disk (os.Stat says it does not exist; the DB's Missing flag is NOT
//     consulted, it goes stale both ways). No book is built from a missing
//     path; the retired folder-book keeps it. A file that IS on disk is an
//     orphan whatever its row's flag says, and its new row is written present.
//     A path is judged missing only when its shelf root still stats as a
//     non-empty directory (an unmounted volume must not read as every file
//     gone), and any stat error other than "does not exist" skips the row as
//     unreadable.
//   - orphan: grouped by work (fbGroupKey). Each group becomes ONE new book:
//     title from its folder or stem, author the folder-book's when the folder
//     is an author shelf, library_state the folder-book's, file_path the
//     group's folder (a dir group, so a rescan of that folder finds this book
//     at its path) or first file, and new book_file rows at the same paths
//     copying track, size, hash and duration but never an iTunes persistent
//     id. A plain apply creates books ONLY when every file of the group is
//     under books/itunes/**, where organize never moves a file
//     (organizer/inplace_ownership.go OutcomeFrozenITunes): a created book
//     must never be moved. Elsewhere the row is skipped (needs a new book);
//     see OWNER APPLY for the one exception.
//     A work on a shelf other than the folder-book's majority shelf is grouped
//     under its own author folder on that shelf (lib.groupRoot), never under
//     the majority shelf's root.
//
// Then every folder-book of the row is retired. When one is primary in a
// version group, the group's heir is elected FIRST among the other members
// (versionprimary.Elect, the group never headless): the folder-book's demote
// is journaled, versionprimary.Crown makes the heir primary (and demotes the rest of the group), and
// only then is the folder-book soft-deleted (its file_path cleared). Its rows
// stay on it: the purge refuses a book that owns rows, so it is hidden (ABS,
// library, dedup, search, the fragment fixer's parent index) and never purged.
//
// SKIPPED rows (listed, never applied by a plain apply): deep; a work split
// between a proper book and orphans (never a second partial book); an orphan
// group whose title and author already name a live book (review it, never
// duplicate); a fragmentary group shorter than the chapter-consolidation
// threshold (judged only on groups whose every file has a known duration, after
// the sibling borrow; a group's unmeasured files are held skipped_unprobed
// instead, those whose probe failed skipped_unreadable_audio (per member, so one
// group can be named under both), each with the book_file ids and a follow-up
// that starts the duration backfill on the files it will act on
// (unknownRowActionable; the others stay named, with what settles them): unknown
// is never short, and Plan never probes); a new book needed outside books/itunes/**; a primary folder-book
// with no heir in its version group; an iTunes persistent id on the
// folder-book itself or among its external ids; listening progress; Doctor Who
// / Big Finish / Torchwood (framework guard).
//
// OWNER APPLY (owner decisions 2026-11-03 and 2026-11-04). A row is checked
// against EVERY reason it is held back (buildRow's fbBlock list; row.Skipped
// stays the first, so a plain apply reports what it always did). The row is
// owner-applicable when it has at least one hold and EVERY hold is one the
// owner may resolve, whether it sits on one shelf or two (owner decision
// 2026-11-04; the 2026-11-03 rule offered mixed-shelf rows only). A hold is
// owner-resolvable when it is: the second shelf itself (only when the base
// verdict is applicable, fbEval.BaseTier, kept when Tier is overwritten with
// mixed-shelf, and the majority shelf holds at least fbMajorityShelf of the
// files), a new book for files in the library folder (never
// an import path; created library_state organized), and a duplicate title that
// resolves to exactly one live book (a version link, below). Every other hold
// (deep, root folder, too large, resolved, unclear, split, fragmentary,
// unprobed, unreadable audio, an iTunes id, progress, no heir, a duplicate no link can resolve) stays hard.
// The apply is the ordinary Apply, run only for the owner's own click on the
// row (repairs.OwnerApplyFor on ctx, plus the plan under the lock still marking
// it).
//
// VERSION LINK (owner decision 2026-11-03, owner rows only). An orphan group
// whose core title and author (the same author id; an authorless group or
// book never links) name exactly one live book, or exactly one version group,
// is created as a NON-PRIMARY member of that book's group instead of a
// duplicate book. A target with no group gets a group minted first (an id
// derived from the row, fbLink.Mint) and becomes its explicit primary
// (repair_version_group_join, journaled on the target before it writes); the
// new book is born hidden in the group as an explicit non-primary member and
// un-hidden last. The target's own group, its other members and its primary
// are never written. A plain apply never links: its row keeps
// skipped_duplicate_title, and its evidence names the would-be target.
// Plan and Replan both render the link's fingerprint from the target as THEY
// read it (live, core title, author, current group), so a target retitled,
// moved to another group or deleted since the plan changes the row; apply
// re-checks all of it again under the merge lock (linkNow) and the group lock.
//
// ADOPTION. An owner row never resumes (a cut-off apply cannot be continued
// in the same operation), and the books a cut-off apply created are hidden
// ones that a fresh plan would read as "previously resolved" for good. A
// hidden book with this row's own created id is therefore ADOPTED by the next
// apply when this fixer's journal shows an un-reverted repair_book_create row
// for exactly that book (id, title, author, file_path and version group): the
// new operation journals the create again with AdoptedFrom, supersedes the
// old row (so reverting the old operation cannot hide the book twice), and
// finishes the rows and the un-hide. A book whose create was reverted stays
// resolved.
//
// iTunes. The owner allowed this fixer, DATABASE ONLY, on books under
// books/itunes/** (2026-10-01; ITunesDatabaseOnly opts it out of the
// framework's iTunes path guard). Row-level PIDs stay on the retired
// folder-book's rows; the created rows carry none. The iTunes writeback was
// read for what that does: the ITL rebuild keys on book-level PIDs of live
// primary books (a folder-book carrying one is refused here), the track
// provisioner runs only at import, and the merged-track cleanup -- which
// removes non-primary PIDs -- now keeps a PID that is the only track of a file
// a live primary book holds (itunes/cleanup_merged.go PathHeldSkipped).
//
// UNDO. Every write is journaled first: repair_book_create (revert
// soft-deletes the created book, refused when its rows moved, it joined a
// version group other than the one it was created in, or it was crowned),
// repair_version_group_join (a mint; revert puts the target's group and
// primary flag back exactly, refused when the target changed or another live
// book joined the group), book_file_create (record-only), book_primary_demote,
// book_primary_handoff, book_path_update, book_soft_delete.
//
// CONCURRENCY. Plan evaluates candidates and builds rows on bounded RunItems
// pools over one library read. Replan (run twice per applied row, once under
// merge.LockMergeRMW) reads only the row's books, the books holding their
// paths, those books' rows and the version groups involved.
package maintenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/falkcorp/mediacore/library"
	"github.com/oklog/ulid/v2"
	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

const fbFixerID = "folder-books"

// Tiers (Row.Class).
const (
	fbTierShelf      = "shelf"
	fbTierAuthorCopy = "author-copy"
	fbTierDeep       = "deep"
	// fbTierMixedShelf: a folder-book on its largest shelf whose other files
	// are too many, or not all held by proper books (evaluate). Listed only.
	fbTierMixedShelf = "mixed-shelf"
)

// Skip kinds this fixer sets itself (the framework adds the guard kinds).
const (
	fbSkipDeep        = "skipped_deep"
	fbSkipFragmentary = "skipped_fragmentary"
	// fbSkipUnprobed: an orphan group has a file with no measured duration
	// that no sibling row at its path could lend. Held INSTEAD of
	// fbSkipFragmentary for that group: a group's length cannot be judged
	// short while a member of it is unmeasured. The hold's action starts the
	// Backfill book durations op (mode unknownRows) on the files that op acts
	// on; a file it declines stays named, with what settles it.
	fbSkipUnprobed = "skipped_unprobed"
	// fbSkipUnreadableAudio: an orphan group has a file whose duration probe
	// ran and failed (not a timeout: a slow mount is not a bad file), so the
	// file may be corrupt. Held instead of fbSkipFragmentary. Members are split
	// by their own state, so a group with a failed file and a never-probed one
	// carries BOTH holds (each over its own files).
	fbSkipUnreadableAudio = "skipped_unreadable_audio"
	fbSkipITunesID        = "skipped_itunes_id"
	fbSkipProgress        = "skipped_listening_progress"
	fbSkipUnreadable      = "skipped_unreadable"
	// fbSkipNoHeir: a primary folder-book whose version group has no other
	// member versionprimary could crown.
	fbSkipNoHeir = "skipped_no_primary_heir"
	// fbSkipSplitWork: a work whose files are partly held by a proper book and
	// partly orphaned. A new book would be a second, partial copy of it.
	fbSkipSplitWork = "skipped_split_work"
	// fbSkipDupTitle: a new book's title and author already name a live book.
	fbSkipDupTitle = "skipped_duplicate_title"
	// fbSkipNeedsNewBook: a new book is needed for files outside
	// books/itunes/**, where organize could later move it.
	fbSkipNeedsNewBook = "skipped_needs_new_book"
	// fbSkipUnclearWork: an orphan group's title names no work (a bare
	// number, a disc marker, a generic title) or two groups share a title:
	// the grouping cannot tell where one work ends.
	fbSkipUnclearWork = "skipped_unclear_work"
	// fbSkipRootFolder: the folder-book's folder is a library root, an import
	// root or the iTunes media root, and its orphans would become new books:
	// one row would create a book per orphan album of the whole library.
	// Such a row only applies when it creates nothing (it only retires).
	fbSkipRootFolder = "skipped_root_folder"
	// fbSkipMixedShelf: the folder-book's files sit on two shelves and the
	// verdict on its largest shelf cannot stand for the rest (fbTierMixedShelf).
	fbSkipMixedShelf = "skipped_mixed_shelf"
	// fbSkipTooLarge: the row would create more than fbMaxNewBooks books or
	// spans more than fbMaxRowFiles files, too much for one row under one
	// merge-lock hold; review it by hand.
	fbSkipTooLarge = "skipped_too_large"
	// fbSkipResolved: a soft-deleted book (a merge loser, a book a user
	// deleted, a book an earlier apply created and a revert hid) holds one
	// of the orphans: that file was resolved once, and the scanner and the
	// iTunes importer both refuse to bring it back. Never re-created here.
	fbSkipResolved = "skipped_previously_resolved"
	// fbSkipCutOffLive: buildRow's marker that a live book this row's own
	// cut-off apply created (the path-key stage, after the un-hide and before
	// the retire) holds the files. The shared library the plan evaluated counts
	// it as a proper holder, which the row's own re-plan (Replan drops it) does
	// not, so Plan re-plans such a row the way Apply will see it
	// (planWithoutOwn) and the next apply adopts the book. The marker is
	// reported only when that re-plan cannot offer the row (the live book was
	// changed since the cut, or the re-plan failed).
	fbSkipCutOffLive = "skipped_cut_off_apply"
	// fbSkipOnlyPresentCopy: a file the row would leave to another holder
	// (a proper book, or a smaller folder-book's row) has a present copy only
	// on the row's own folder-books: every other live row at the path says
	// Missing. Retiring would leave the file on disk with no live book that
	// knows it is there, and the scanner ignores a path soft-deleted books
	// hold. The row waits until a live holder's row is present (the smaller
	// folder-book's apply creates one).
	fbSkipOnlyPresentCopy = "skipped_only_present_copy"
)

// Per-row caps (fbSkipTooLarge).
const (
	fbMaxNewBooks = 25
	fbMaxRowFiles = 2000
	// fbErrClip caps a probe error shown in a hold's Why.
	fbErrClip = 120
)

const (
	// fbLibraryState is the library_state of a book created from files in the
	// library folder (owner decision 2026-11-03): Audiobookshelf serves it at
	// once. iTunes-shelf books keep the folder-book's state.
	fbLibraryState = "organized"
	// fbReasonBooks caps the new books fbOwnerReason lists.
	fbReasonBooks = 20
)

// Detection thresholds (the census's).
const (
	fbMinFiles       = 5
	fbDeepHours      = 80
	fbAuthorCopyMinN = 100
	// fbProperMinSec: a single-file book counts as a proper book holding part
	// of the folder only from three hours up. At one hour (the census's
	// figure) a real book whose chapters an old scan imported one book each
	// ("Metro 2033": eleven one-hour chapter books) read as a shelf of works.
	fbProperMinSec = 3 * 3600
	// fbFlatWorksMin: flat files of fbProperMinSec or more under this many
	// distinct stems are separate works (classify).
	fbFlatWorksMin = 3
	// fbMajorityShelf: the share of a mixed-shelf book's rows its largest
	// shelf must hold for the verdict on them to be applicable (evaluate).
	fbMajorityShelf = 0.8
)

// fbGeneric are titles that name no work (normalized by fbNorm).
var fbGeneric = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range []string{"iTunes Media", "Audiobooks", "Audiobook", "Books", "Prologue", "Audible Opening Message",
		"read by narrator", "GraphicAudio", "Introduction", "Intro", "Unknown Author", "Star Trek", "Epilogue",
		"Opening Credits", "Credits", "Music", "Unknown", "Unknown Album", "Various", "Podcasts", "newbooks", "abooks",
		"audiobook-organizer", "itunes", "Audible"} {
		m[fbNorm(t)] = true
	}
	return m
}()

// fbNorm lower-cases s and keeps only letters and digits (any script, so a
// Cyrillic title does not normalize to "" and match every other one).
func fbNorm(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var (
	// fbSeriesPrefixRe is a leading "<Series> - N - " prefix.
	fbSeriesPrefixRe = regexp.MustCompile(`^.+?\s+-\s+\d+(?:\.\d+)?\s+-\s+(\S.*)$`)
	// fbSubtitleRe splits "Title: Rest" ('_' being a filename-sanitised ':').
	fbSubtitleRe = regexp.MustCompile(`^(.+?)(?:_|:)\s+(.+)$`)
	// fbSeriesMarkerRe is a subtitle that only names a series position:
	// "<Series>, Book", "<Series>, Book N", "<Series> Book N". It needs a
	// series name before "Book", so a bare "Book One" subtitle is not one.
	fbSeriesMarkerRe = regexp.MustCompile(`(?i)^\S.*?(?:,\s*book(?:\s+\d+)?|\s+book\s+\d+)$`)
)

// fbCoreTitle is the work's own title with series furniture removed: a
// leading "<Series> - N - " prefix, and a ": <Series>, Book N" subtitle
// (spelled with '_' in a filename). A title with neither is returned
// unchanged, so a real subtitle ("Dune: Messiah") is kept.
func fbCoreTitle(title string) string {
	t := strings.TrimSpace(title)
	if m := fbSeriesPrefixRe.FindStringSubmatch(t); m != nil {
		t = m[1]
	}
	if m := fbSubtitleRe.FindStringSubmatch(t); m != nil && fbSeriesMarkerRe.MatchString(strings.TrimSpace(m[2])) {
		t = strings.TrimSpace(m[1])
	}
	if fbNorm(t) == "" {
		return title
	}
	return t
}

// fbCoreKey is fbNorm of the core title: what the duplicate check compares,
// on both the proposed and the live side.
func fbCoreKey(title string) string { return fbNorm(fbCoreTitle(title)) }

var (
	fbLeadNumRe = regexp.MustCompile(`^[\d\s\-_.]+`)
	fbTailNumRe = regexp.MustCompile(`[\s\-_]*\(?\d+\s*(?:of\s*\d+)?\)?\s*$`)
	// fbWordPartRe is a trailing part marker spelled in words or roman
	// numerals ("Part II", "Volume Three", a bare " IV"). Evidence only
	// (classify's flat works), never a group key.
	fbWordPartRe = regexp.MustCompile(`(?i)(?:[\s\-_,:]*(?:part|pt|volume|vol|book|disc|cd)\.?\s+(?:[ivxlc]+|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|first|second|third|fourth|fifth)|\s+[ivx]{1,4})\s*$`)
	fbPartTailRe = regexp.MustCompile(`(?i)\s*[-_]?\s*(?:part|pt|track|chapter|disc|cd)\s*\d+.*$`)
	fbDigitsRe   = regexp.MustCompile(`^\d*$`)
	fbOfNRe      = regexp.MustCompile(`(?i)\s*of\s*\d+\s*$`)
	fbBareDiscRe = regexp.MustCompile(`^\d{1,2}$`)
)

// fbIsDisc reports whether a folder name is a disc folder of a multi-disc
// work, and the name without the marker. It is metadata.DiscFolder (cd,
// disc, disk; "Dune CD1", "Dune (Disc 1)", "Dune [CD 2]", "Dune, Disc 1")
// plus a trailing "of M" ("Disc 1 of 3") and a bare one- or two-digit name
// ("1"; "1984" is a title). "Vol N" and "Part N" are never discs, at any
// depth: they are works.
func fbIsDisc(name string) (rest string, ok bool) {
	name = strings.TrimSpace(name)
	if fbBareDiscRe.MatchString(name) {
		return "", true
	}
	rest, _, ok = metadata.DiscFolder(fbOfNRe.ReplaceAllString(name, ""))
	return strings.Trim(rest, " ,-_.([)]"), ok
}

// fbUnclearTitle reports whether a group title names no work: empty, a bare
// number, a generic title, or only a disc marker.
func fbUnclearTitle(title string) bool {
	n := fbNorm(title)
	if fbDigitsRe.MatchString(n) || fbGeneric[n] {
		return true
	}
	rest, ok := fbIsDisc(title)
	return ok && fbNorm(rest) == ""
}

// fbStem is the census's per-work filename stem (fold_ex.py): leading track
// numbers, a trailing part/track/chapter/disc marker and a trailing "(N of
// M)" are stripped.
func fbStem(p string) string {
	s := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	s = fbLeadNumRe.ReplaceAllString(s, "")
	// The part marker goes first, so "Title - Part 2" loses "- Part 2"
	// whole (the census stripped the number first and kept "Title - Part").
	s = fbPartTailRe.ReplaceAllString(s, "")
	s = fbTailNumRe.ReplaceAllString(s, "")
	return strings.Trim(s, " -_.")
}

// fbGroupKey is the work a file belongs to inside a folder rooted at root:
// its folder when that is a sub-folder of root (a disc folder counts as its
// parent), else its filename stem. dir is the group's folder for a folder
// group ("" for a stem group); label its display title.
func fbGroupKey(p, root string) (key, label, dir string) {
	d := filepath.Dir(p)
	for d != root && pathutil.IsWithin(d, root) {
		rest, ok := fbIsDisc(filepath.Base(d))
		if !ok {
			break
		}
		if filepath.Dir(d) == root {
			// A disc folder directly under root ("Frank Herbert/Dune CD1"):
			// its work is the folder's name without the marker, shared by
			// its sibling discs. No single folder holds it (dir "").
			return "disc:" + root + "|" + fbNorm(rest), rest, ""
		}
		d = filepath.Dir(d)
	}
	if d != root && pathutil.IsWithin(d, root) {
		return "dir:" + d, filepath.Base(d), d
	}
	st := fbStem(p)
	if fbNorm(st) == "" {
		st = strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	}
	return "stem:" + d + "|" + fbNorm(st), st, ""
}

// fbCreatedPath is the file_path of the book a group becomes: the work's own
// folder (Dir) for a folder group; for a stem group or a disc group directly
// under root, the files' common folder when that is below root (one disc
// folder), else the first file's path, as a single-file book's. Never root:
// every stem and disc group of a row shares root, so several created books
// would share one file_path, and the single-owner book:path key
// (GetBookByFilePath) names only the last one written.
//
// The iTunes importer (internal/itunes/service/importer.go, the album
// group's bookFilePath) uses commonParentDir for a multi-track album, which
// for these groups is root. It does not re-find a created book by path: it
// matches by path (LiveBookIDsAtPath, GetBookByFilePath) and by track PID
// (bookIDsByTrackPIDs), and the PIDs stay on the retired folder-book's rows,
// so a re-import names the soft-deleted folder-book and skips with "restore
// or purge" rather than making a second book.
func fbCreatedPath(g fbGroup, root string) string {
	if g.Dir != "" {
		return g.Dir
	}
	if len(g.Files) == 0 {
		return ""
	}
	if len(g.Files) > 1 {
		paths := make([]string, len(g.Files))
		for i, nf := range g.Files {
			paths[i] = nf.Path
		}
		if d := commonDir(paths); d != root && pathutil.IsWithin(d, root) {
			return d
		}
	}
	return g.Files[0].Path
}

// commonDir is the deepest folder containing every path.
func commonDir(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	root := filepath.Dir(paths[0])
	for _, p := range paths[1:] {
		for root != "/" && root != "." && !pathutil.IsWithin(p, root) {
			root = filepath.Dir(root)
		}
	}
	return root
}

// ---- library snapshot -------------------------------------------------------

// fbLib is one read of (part of) the library: every live book it loaded, its
// rows, and who holds each path among them.
type fbLib struct {
	books      map[string]database.BookCore // live books only
	files      map[string][]database.BookFileCore
	holders    map[string][]string // path -> live books holding it
	sets       map[string]map[string]bool
	byVG       map[string][]string // version group -> live member ids
	authors    map[int]string
	authorNorm map[string]bool
	shelves    []string
	// titles maps fbNorm(title)+"|"+author id to live book ids, titlesAny
	// fbNorm(title) alone. Built only by a full read (Plan); a Replan carries
	// the plan's verdict in fbState and Apply re-checks under the lock.
	titles    map[string][]string
	titlesAny map[string][]string
	// dead maps a path to the soft-deleted books holding it.
	dead map[string][]string
	// deadRows maps a path to the rows the soft-deleted books hold there: a
	// trashed book's row at the same path and size is the same file, so its
	// measured duration is as good as a live book's (rowDuration).
	deadRows map[string][]database.BookFileCore
	// byPath maps a live book's file_path to the book, rows or none: a book
	// at a group's folder is that work's book even when it holds no row
	// there (the book_file-gap shape).
	byPath map[string][]string
}

func newFBLib() *fbLib {
	return &fbLib{books: map[string]database.BookCore{}, files: map[string][]database.BookFileCore{},
		holders: map[string][]string{}, sets: map[string]map[string]bool{}, byVG: map[string][]string{},
		authors: map[int]string{}, authorNorm: map[string]bool{}, dead: map[string][]string{}, deadRows: map[string][]database.BookFileCore{},
		byPath: map[string][]string{}}
}

// add registers one live book and its rows. A book's file_path makes it a
// holder only when it has no rows (a single-file book): a stale file_path on a
// book with rows owns nothing, the scanner's ownership check reads rows.
func (lib *fbLib) add(b database.BookCore, rows []database.BookFileCore) {
	if b.IsSoftDeleted() {
		seen := map[string]bool{}
		for _, r := range rows {
			if r.FilePath != "" && !seen[r.FilePath] {
				seen[r.FilePath] = true
				lib.dead[r.FilePath] = append(lib.dead[r.FilePath], b.ID)
			}
			if r.FilePath != "" {
				lib.deadRows[r.FilePath] = append(lib.deadRows[r.FilePath], r)
			}
		}
		if len(seen) == 0 && b.FilePath != "" {
			lib.dead[b.FilePath] = append(lib.dead[b.FilePath], b.ID)
		}
		return
	}
	if _, done := lib.books[b.ID]; done {
		return
	}
	lib.books[b.ID] = b
	if b.FilePath != "" {
		lib.byPath[b.FilePath] = append(lib.byPath[b.FilePath], b.ID)
	}
	set := map[string]bool{}
	for _, r := range rows {
		if r.FilePath == "" {
			continue
		}
		lib.files[b.ID] = append(lib.files[b.ID], r)
		set[r.FilePath] = true
	}
	if len(set) == 0 && b.FilePath != "" {
		set[b.FilePath] = true
	}
	lib.sets[b.ID] = set
	for p := range set {
		lib.holders[p] = append(lib.holders[p], b.ID)
	}
	if b.VersionGroupID != nil && *b.VersionGroupID != "" {
		lib.byVG[*b.VersionGroupID] = append(lib.byVG[*b.VersionGroupID], b.ID)
	}
}

// drop forgets the books ids, live or soft-deleted: the books this row's own
// cut-off apply created (fbCreatedID), which a resumed Replan must not read as
// holders.
func (lib *fbLib) drop(ids map[string]bool) {
	if len(ids) == 0 {
		return
	}
	strip := func(m map[string][]string) {
		for p, hs := range m {
			kept := hs[:0]
			for _, h := range hs {
				if !ids[h] {
					kept = append(kept, h)
				}
			}
			if len(kept) == 0 {
				delete(m, p)
			} else {
				m[p] = kept
			}
		}
	}
	strip(lib.holders)
	strip(lib.dead)
	for p, rs := range lib.deadRows {
		kept := rs[:0]
		for _, r := range rs {
			if !ids[r.BookID] {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(lib.deadRows, p)
		} else {
			lib.deadRows[p] = kept
		}
	}
	strip(lib.byVG)
	strip(lib.byPath)
	strip(lib.titles) // nil on a partial read: ranging a nil map is a no-op
	strip(lib.titlesAny)
	for id := range ids {
		delete(lib.books, id)
		delete(lib.files, id)
		delete(lib.sets, id)
	}
}

// rowDuration is r's duration in seconds and whether it is known. A row with no
// measured duration borrows the known duration of another row at the SAME path
// with the same size (and the same hash when both have one): a live holder's
// present row or a soft-deleted book's, since the same file is the same file
// whatever state its book is in. A row of a different size, or one marked
// Missing, never lends. Read-only: it changes the seconds the fixer computes,
// never the stored row.
//
// known == false means nothing measured the file and no sibling could lend:
// the seconds are UNKNOWN, not 0. A caller must decide what unknown means
// where it reads them (classify counts it as no evidence, buildRow holds the
// group); none may add it as 0 or compare it as short.
func (lib *fbLib) rowDuration(r database.BookFileCore) (sec int, known bool) {
	if sec, ok := r.DurationSec(); ok {
		return sec, true
	}
	var cands []database.BookFileCore
	for _, h := range lib.holders[r.FilePath] {
		for _, o := range lib.files[h] {
			if o.FilePath == r.FilePath && o.ID != r.ID {
				cands = append(cands, o)
			}
		}
	}
	for _, o := range lib.deadRows[r.FilePath] {
		if o.ID != r.ID {
			cands = append(cands, o)
		}
	}
	if sec := database.KnownDurationAtPath(cands, r.FileSize, r.FileHash); sec > 0 {
		return sec, true
	}
	return 0, false
}

// fbUnknownFile is one orphan row whose duration is still unknown after the
// sibling borrow, with what the probe recorded about it.
type fbUnknownFile struct {
	rowID, bookID, path string
	state               database.BookFileDurationState
	lastErr             string
	// acts: the Backfill book durations op (mode unknownRows) acts on the row.
	// When it does not, why says what settles it instead. The row- and
	// file-shaped reasons come from unknownRowActionable, the rule the backfill
	// itself runs; the rest are the fixer failing closed on a file it could not
	// look at (fbUnknownFileOf). An action built from the rows with acts set
	// names nothing the run declines for a reason either can see.
	acts bool
	why  string
}

// fbFileLook is what buildRow saw of an orphan's file: its stat (disk, nil when
// the stat failed or the row was not statted) and the stat's error.
type fbFileLook struct {
	disk    *unknownRowDisk
	statErr error
}

// fbUnknownFileOf describes the unknown row r. look is what the stat of its file
// showed; open is called, and only when everything else says the backfill would
// act, to learn that the process can open the file: the backfill's probe skips
// an unopenable file as an environment problem and records nothing, so a row it
// cannot open would be offered forever. Open only, no read: nothing is decoded.
// A row the backfill promotes from its fingerprint duration is exempt from the
// stat and open checks: that pass never opens the file.
func fbUnknownFileOf(r database.BookFileCore, look fbFileLook, open func(path string) error) fbUnknownFile {
	acts, why := unknownRowActionable(r, look.disk)
	switch {
	case acts && unknownRowPromotable(r):
		// Pass 1 promotes the fingerprint duration without touching the file, so
		// neither the stat nor the open decides this row.
	case acts && look.statErr != nil:
		// Fail closed: with no stat the size and the file type are unknown too.
		acts, why = false, fmt.Sprintf("the file could not be checked on disk (%v): the backfill is not offered it", look.statErr)
	case acts:
		if err := open(r.FilePath); err != nil {
			acts, why = false, fmt.Sprintf("the file cannot be opened (%v): fix its permissions, then re-plan", err)
		}
	}
	return fbUnknownFile{rowID: r.ID, bookID: r.BookID, path: r.FilePath,
		state: r.DurationState(), lastErr: r.Scan.DurationOK.LastError, acts: acts, why: why}
}

// openable is fbUnknownFileOf's open check: the file at p opens for reading and
// closes. The path goes through the same absolute-and-clean check the backfill
// applies before it opens anything.
func (f *folderBooksFixer) openable(p string) error {
	clean, err := library.CleanAbsolutePath(p)
	if err != nil {
		return err
	}
	fh, err := os.Open(clean)
	if err != nil {
		return err
	}
	return fh.Close()
}

// unreadable: a probe ran on the present file and failed, for a reason other
// than a timeout. A timeout never flags a file (a stalled mount must not make
// a good file look bad), at any attempt count, so a timeout-only row is
// unprobed here: the backfill probes it again.
func (u fbUnknownFile) unreadable() bool {
	return (u.state == database.DurationProbeFailed || u.state == database.DurationUnreadable) &&
		!database.IsDurationTimeoutError(u.lastErr)
}

// fbClip cuts s to at most n runes, for a probe error shown in a hold's Why.
func fbClip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// fbNotActedOn is the sentence a hold adds for the files in idle ("path (why)")
// that the backfill will not act on, so the owner is told the real remedy
// instead of being offered an action that does nothing for them. "" when none.
func fbNotActedOn(idle []string) string {
	if len(idle) == 0 {
		return ""
	}
	return fmt.Sprintf("; the backfill leaves %d of them alone: %s", len(idle), strings.Join(fbFirst(idle, 5), "; "))
}

// fbSortedIDs is ids sorted and de-duplicated; nil when none.
func fbSortedIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return slices.Compact(out)
}

// fbProbeAction is the "Probe these files" follow-up of a hold: it starts the
// Backfill book durations op in its unknownRows mode (not a dry run) on exactly
// these book_file rows. Nil when there are none.
func fbProbeAction(label string, fileIDs []string) *repairs.RowHoldAction {
	if len(fileIDs) == 0 {
		return nil
	}
	// A fixed shape of strings, a bool and string slices: it cannot fail to
	// encode, so a failure is a programming error and says so loudly.
	params, err := json.Marshal(map[string]any{"mode": durationModeUnknownRows, "fileIds": fileIDs, "dryRun": false})
	if err != nil {
		panic(fmt.Sprintf("folder-books: encode the probe action's params: %v", err))
	}
	return &repairs.RowHoldAction{OpID: durationBackfillOpID, Params: params, Label: label}
}

func (lib *fbLib) finish() {
	for p := range lib.holders {
		sort.Strings(lib.holders[p])
	}
}

// fbCommon is the authors and shelves, read once per plan and reused by the
// Replans of the apply that follows (fbCommonTTL).
type fbCommon struct {
	at         time.Time
	authors    map[int]string
	authorNorm map[string]bool
	shelves    []string
}

const fbCommonTTL = 15 * time.Minute

// common returns the authors and shelves, reading them when force is set or
// the cached copy is older than fbCommonTTL. The maps are never written after
// the read, so every lib shares them.
func (f *folderBooksFixer) common(store OpsStore, force bool) (*fbCommon, error) {
	f.commonMu.Lock()
	defer f.commonMu.Unlock()
	if !force && f.commonCache != nil && f.now().Sub(f.commonCache.at) < fbCommonTTL {
		return f.commonCache, nil
	}
	c := &fbCommon{at: f.now(), authors: map[int]string{}, authorNorm: map[string]bool{}}
	authors, err := store.GetAllAuthors()
	if err != nil {
		return nil, fmt.Errorf("list authors: %w", err)
	}
	for _, a := range authors {
		c.authors[a.ID] = a.Name
		if n := fbNorm(a.Name); n != "" {
			c.authorNorm[n] = true
		}
	}
	if root := libroot.Dir(); root != "" {
		c.shelves = append(c.shelves, filepath.Clean(root))
	}
	ips, err := roots.Installed().List(context.Background())
	if err != nil {
		return nil, fmt.Errorf("list import paths: %w", err)
	}
	for _, ip := range ips {
		if ip.Path != "" {
			c.shelves = append(c.shelves, filepath.Clean(ip.Path))
		}
	}
	f.commonCache = c
	return c, nil
}

func (lib *fbLib) use(c *fbCommon) {
	lib.authors, lib.authorNorm, lib.shelves = c.authors, c.authorNorm, c.shelves
}

// loadFull reads the whole library (Plan).
func (f *folderBooksFixer) loadFull(store OpsStore) (*fbLib, error) {
	lib := newFBLib()
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("list books: %w", err)
	}
	cores, err := store.GetAllBookFilesCore()
	if err != nil {
		return nil, fmt.Errorf("list book files: %w", err)
	}
	rows := map[string][]database.BookFileCore{}
	for i := range cores {
		rows[cores[i].BookID] = append(rows[cores[i].BookID], cores[i])
	}
	lib.titles, lib.titlesAny = map[string][]string{}, map[string][]string{}
	listed := make(map[string]bool, len(books))
	for i := range books {
		b := books[i]
		listed[b.ID] = true
		lib.add(b, rows[b.ID])
		if !b.IsSoftDeleted() {
			k := fbTitleKey(b.Title, b.AuthorID)
			lib.titles[k] = append(lib.titles[k], b.ID)
			lib.titlesAny[fbCoreKey(b.Title)] = append(lib.titlesAny[fbCoreKey(b.Title)], b.ID)
		}
	}
	// Rows whose book the listing left out (soft-deleted, or gone): their
	// paths were resolved once (fbSkipResolved).
	for id, rs := range rows {
		if !listed[id] {
			lib.add(database.BookCore{ID: id, MarkedForDeletion: &fbTrue}, rs)
		}
	}
	lib.finish()
	c, err := f.common(store, true)
	if err != nil {
		return nil, err
	}
	lib.use(c)
	return lib, nil
}

func fbTitleKey(title string, author *int) string {
	a := 0
	if author != nil {
		a = *author
	}
	return fbCoreKey(title) + "|" + strconv.Itoa(a)
}

// loadPartial reads only what one row needs (Replan): its folder-books, every
// live book holding one of their paths, for each such book that is itself a
// candidate the holders of ITS paths (its P count), and the version groups of
// the folder-books. Point reads only.
func (f *folderBooksFixer) loadPartial(store OpsStore, hist FragmentRepairReader, members []string, extra ...string) (*fbLib, error) {
	lib := newFBLib()
	seen := map[string]bool{}
	load := func(id string) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		b, err := store.GetBookByID(id)
		if err != nil {
			return fmt.Errorf("read book %s: %w", id, err)
		}
		if b == nil {
			return nil
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return fmt.Errorf("files of %s: %w", id, err)
		}
		rows := make([]database.BookFileCore, len(files))
		for i := range files {
			rows[i] = files[i].Core()
		}
		lib.add(b.Core(), rows)
		return nil
	}
	pathsDone := map[string]bool{}
	holdersOf := func(p string) error {
		if pathsDone[p] {
			return nil
		}
		pathsDone[p] = true
		owners, err := database.BookFileRowsAtPathStrict(hist, p)
		if err != nil {
			return fmt.Errorf("who owns %s: %w", p, err)
		}
		for i := range owners {
			if err := load(owners[i].BookID); err != nil {
				return err
			}
		}
		ids, err := store.LiveBookIDsAtPath(p)
		if err != nil {
			return fmt.Errorf("live books at %s: %w", p, err)
		}
		for _, id := range ids {
			if err := load(id); err != nil {
				return err
			}
		}
		return nil
	}
	for _, m := range members {
		if err := load(m); err != nil {
			return nil, err
		}
	}
	for _, m := range members {
		for p := range lib.sets[m] {
			if err := holdersOf(p); err != nil {
				return nil, err
			}
		}
	}
	// Second hop: a holder that is itself a candidate needs its own holders.
	hop := make([]string, 0, len(lib.books))
	for id := range lib.books {
		if !contains(members, id) && len(lib.files[id]) >= fbMinFiles {
			hop = append(hop, id)
		}
	}
	sort.Strings(hop)
	for _, id := range hop {
		for p := range lib.sets[id] {
			if err := holdersOf(p); err != nil {
				return nil, err
			}
		}
	}
	for _, m := range members {
		b, ok := lib.books[m]
		if !ok || b.VersionGroupID == nil || *b.VersionGroupID == "" {
			continue
		}
		group, err := store.GetBooksByVersionGroup(*b.VersionGroupID)
		if err != nil {
			return nil, fmt.Errorf("version group %s: %w", *b.VersionGroupID, err)
		}
		for i := range group {
			if err := load(group[i].ID); err != nil {
				return nil, err
			}
		}
	}
	// The books a plan links its new books to (fbLink.Target): read for the
	// fingerprint and the guards, never holders of the row's paths.
	for _, id := range extra {
		if err := load(id); err != nil {
			return nil, err
		}
	}
	lib.finish()
	c, err := f.common(store, false)
	if err != nil {
		return nil, err
	}
	lib.use(c)
	return lib, nil
}

// shelfOf is the shelf a file sits under: the deepest configured shelf
// containing it, or the iTunes Media/Audiobooks folder above it. "" for none.
func (lib *fbLib) shelfOf(p string) string {
	best := ""
	for _, s := range lib.shelves {
		if (p == s || pathutil.IsWithin(p, s)) && len(s) > len(best) {
			best = s
		}
	}
	if i := strings.Index(p, "/iTunes Media/Audiobooks/"); i >= 0 {
		if s := p[:i+len("/iTunes Media/Audiobooks")]; len(s) > len(best) {
			best = s
		}
	}
	return best
}

// ---- detection ----------------------------------------------------------------

// fbEval is one candidate's detection result.
type fbEval struct {
	ID    string
	Tier  string // "" when not a folder-book
	Root  string
	Shelf string // the shelf the files sit under
	// AtOrAbove: Root is the shelf itself or above it (a library, import or
	// iTunes media root).
	AtOrAbove bool
	Author    string // the folder directly under the shelf ("" none)
	N         int
	Hours     float64
	// Unmeasured counts the rows whose duration is unknown even after the
	// sibling borrow. Hours leaves them out (a lower bound, not a total), and
	// classify counts them as no evidence for a long file, never as a short one.
	Unmeasured int
	Proper     int
	Works      int
	Evidence   []string
	// BaseTier is classify's verdict on the majority shelf's files, kept when
	// evaluate then overwrites Tier with fbTierMixedShelf, so a deep-tier row
	// that is also mixed-shelf is never taken for an applicable one. Equal to
	// Tier for every other row.
	BaseTier string
	// MajorShare is the share of the book's rows the majority shelf holds
	// (1 when every file is on one shelf), MinorUnheld the files off that
	// shelf that no other live book holds.
	MajorShare  float64
	MinorUnheld int
}

// evaluate classifies one live book.
func (lib *fbLib) evaluate(id string) fbEval {
	ev := fbEval{ID: id}
	b, ok := lib.books[id]
	rows := lib.files[id]
	if !ok || len(rows) < fbMinFiles {
		return ev
	}
	// Files on two shelves (2026-11-02: an author folder-book with 32 iTunes files and 2
	// in the library folder) are judged on the largest shelf's files. That
	// verdict stands only when those are at least fbMajorityShelf of the rows
	// and every other file has a live proper book of its own, so the apply
	// finds each one held and strands nothing. Otherwise a folder-book verdict
	// is listed as mixed-shelf and never applied. A book that is no
	// folder-book on its majority stays unflagged, so a real book with a
	// copy on each shelf is not listed.
	shelf, major, byShelf := lib.majorityShelf(rows)
	if len(major) < fbMinFiles {
		return ev
	}
	ev = lib.classify(id, b, major, shelf)
	ev.N = len(rows)
	ev.BaseTier = ev.Tier
	ev.MajorShare = float64(len(major)) / float64(len(rows))
	if len(byShelf) == 1 || ev.Tier == "" {
		return ev
	}
	minorHeld := 0
	for s, rs := range byShelf {
		if s == shelf {
			continue
		}
		for _, r := range rs {
			for _, h := range lib.holders[r.FilePath] {
				if h != id {
					minorHeld++
					break
				}
			}
		}
	}
	minor := len(rows) - len(major)
	ev.MinorUnheld = minor - minorHeld
	ev.Evidence = append(ev.Evidence, fmt.Sprintf("%d of %d files on a second shelf, %d of them held by proper books",
		minor, len(rows), minorHeld))
	if float64(len(major)) < fbMajorityShelf*float64(len(rows)) || minorHeld < minor {
		ev.Tier = fbTierMixedShelf
	}
	return ev
}

// majorityShelf splits rows by shelf (shelfOf) and names the largest shelf
// (ties: the lexically smaller) and its rows. Plan (evaluate, whose Root is
// commonDir of these rows) and Replan (fbMajority) must agree on it:
// group keys, and so the ids of the books a cut-off apply created, derive
// from that root.
func (lib *fbLib) majorityShelf(rows []database.BookFileCore) (string, []database.BookFileCore, map[string][]database.BookFileCore) {
	byShelf := map[string][]database.BookFileCore{}
	for _, r := range rows {
		s := lib.shelfOf(r.FilePath)
		byShelf[s] = append(byShelf[s], r)
	}
	shelf, first := "", true
	for s, rs := range byShelf {
		if first || len(rs) > len(byShelf[shelf]) || (len(rs) == len(byShelf[shelf]) && s < shelf) {
			shelf, first = s, false
		}
	}
	return shelf, byShelf[shelf], byShelf
}

// fbMajority is the shelf and the Root evaluate gives book id: its largest
// shelf and the common folder of that shelf's rows.
func (lib *fbLib) fbMajority(id string) (shelf, root string) {
	shelf, major, _ := lib.majorityShelf(lib.files[id])
	paths := make([]string, 0, len(major))
	for _, r := range major {
		paths = append(paths, r.FilePath)
	}
	return shelf, commonDir(paths)
}

// groupRoot is the folder p's work group is keyed under (fbGroupKey) for a
// row whose majority shelf is shelf and whose Root is root. Majority paths
// keep root, so their keys, and the ids fbCreatedID derives from them, are
// the ones every earlier plan used. A path on another shelf is keyed under its
// own author folder there (the shelf's first path component), never under root
// (a folder of the wrong shelf, which would turn every stem there into a
// file-name group and fbCreatedPath into the first file). A file directly in
// its shelf has no author folder: its group root is the shelf itself, and
// buildRow refuses to create a book there. Plan (buildRow) and Replan (the
// created-id drop) must both call this, the same invariant as fbMajority.
func (lib *fbLib) groupRoot(p, shelf, root string) string {
	ps := lib.shelfOf(p)
	if ps == shelf || ps == "" {
		return root
	}
	rel, err := filepath.Rel(ps, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return root
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) <= 1 {
		return ps
	}
	return filepath.Join(ps, parts[0])
}

// classify is evaluate's verdict on rows, all under shelf.
func (lib *fbLib) classify(id string, b database.BookCore, rows []database.BookFileCore, shelf string) fbEval {
	ev := fbEval{ID: id, N: len(rows)}
	paths := make([]string, 0, len(rows))
	var secs int64
	for _, r := range rows {
		paths = append(paths, r.FilePath)
		if sec, ok := lib.rowDuration(r); ok {
			secs += int64(sec)
		} else {
			ev.Unmeasured++
		}
	}
	// Hours is the measured length: a lower bound while Unmeasured > 0.
	ev.Hours = float64(secs) / 3600
	ev.Root = commonDir(paths)
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	t := fbNorm(b.Title)

	// P: other books holding a strict subset under a different title.
	seen := map[string]bool{id: true}
	for _, p := range paths {
		for _, h := range lib.holders[p] {
			if seen[h] {
				continue
			}
			seen[h] = true
			hs := lib.sets[h]
			if len(hs) == 0 || len(hs) >= len(set) || fbNorm(lib.books[h].Title) == t {
				continue
			}
			sub := true
			for q := range hs {
				if !set[q] {
					sub = false
					break
				}
			}
			if !sub {
				continue
			}
			// The book's own aggregate, not a row sum: nil is unknown, and an
			// unknown single-file book is not evidence of a proper book (it
			// fails closed: fewer folder-books detected, none invented).
			if len(hs) >= 2 || (lib.books[h].Duration != nil && *lib.books[h].Duration >= fbProperMinSec) {
				ev.Proper++
			}
		}
	}
	groups := map[string]string{}
	dirs := 0
	stemFiles := map[string]int{}
	for _, p := range paths {
		k, label, dir := fbGroupKey(p, ev.Root)
		if _, ok := groups[k]; !ok && dir != "" {
			dirs++
		}
		groups[k] = label
		if dir == "" && !fbDigitsRe.MatchString(fbNorm(label)) {
			stemFiles[k]++
		}
	}
	ev.Works = len(groups)
	repeated := 0
	for _, n := range stemFiles {
		if n >= 2 {
			repeated++
		}
	}
	// Flat whole books: fbFlatWorksMin or more flat files under distinct
	// stems each run at least fbProperMinSec, and such files are at least
	// half the rows. Distinct names alone stay chapters ("01 - An Unexpected
	// Party"); a chapter file does not run three hours, and a few long files
	// among many short ones are not evidence either.
	longStems := map[string]bool{}
	longFiles := 0
	for _, r := range rows {
		// A file with no known duration is no evidence of a long one: it is
		// not counted as long, and it is not "short" either (the half-of-rows
		// test below still counts it among the rows, so unknown can only
		// withhold the flat-works verdict, never grant it).
		if sec, ok := lib.rowDuration(r); !ok || sec < fbProperMinSec {
			continue
		}
		_, label, dir := fbGroupKey(r.FilePath, ev.Root)
		if dir != "" {
			continue
		}
		longFiles++
		// Word-numbered parts ("Part II", "Volume Three") are one work here;
		// fbStem strips only digits.
		if w := fbNorm(fbWordPartRe.ReplaceAllString(label, "")); w != "" && !fbDigitsRe.MatchString(w) {
			longStems[w] = true
		}
	}
	flatWorks := len(longStems) >= fbFlatWorksMin && longFiles*2 >= len(rows)
	multi := dirs >= 2 || repeated >= 2 || (dirs >= 1 && repeated >= 1) || flatWorks

	atOrAbove := shelf != "" && (ev.Root == shelf || pathutil.IsWithin(shelf, ev.Root))
	ev.Shelf, ev.AtOrAbove = shelf, atOrAbove
	if shelf != "" && !atOrAbove && pathutil.IsWithin(ev.Root, shelf) {
		if rel, err := filepath.Rel(shelf, ev.Root); err == nil {
			ev.Author = strings.Split(rel, string(filepath.Separator))[0]
		}
	}
	a := fbNorm(ev.Author)
	bookAuthor := ""
	if b.AuthorID != nil {
		bookAuthor = fbNorm(lib.authors[*b.AuthorID])
	}
	authorFolder := ev.Author != "" && filepath.Dir(ev.Root) == shelf && a != "" &&
		(a == bookAuthor || lib.authorNorm[a])
	base := fbNorm(filepath.Base(ev.Root))
	authorNamed := ev.Author != "" && t == a
	deep := ev.Hours >= fbDeepHours
	generic := fbGeneric[t]

	// One real book scattered by organize: most groups carry its title.
	tn := fbNorm(fbLeadNumRe.ReplaceAllString(b.Title, ""))
	if !authorNamed && t != base && len([]rune(tn)) >= 4 && !generic {
		self := 0
		for _, label := range groups {
			if strings.Contains(fbNorm(label), tn) {
				self++
			}
		}
		if self*2 >= len(groups) {
			return ev
		}
	}
	addEv := func(s string, on bool) {
		if on {
			ev.Evidence = append(ev.Evidence, s)
		}
	}
	addEv(fmt.Sprintf("%.0fh of audio (>= %dh)", ev.Hours, fbDeepHours), deep)
	addEv(fmt.Sprintf("%d of %d file(s) have no measured duration: the hours and the long-file count cover only the rest",
		ev.Unmeasured, ev.N), ev.Unmeasured > 0)
	addEv(fmt.Sprintf("%d other books hold strict subsets of its files", ev.Proper), ev.Proper >= 2)
	addEv("generic title", generic)
	addEv(fmt.Sprintf("files are %d works (%d folders)", ev.Works, dirs), multi)
	addEv(fmt.Sprintf("%d flat files of %dh or more under distinct names", len(longStems), fbProperMinSec/3600), flatWorks)
	addEv(fmt.Sprintf("its folder %q is an author's", ev.Author), authorFolder)
	addEv("the folder is a library root or above one", atOrAbove)
	switch {
	case (atOrAbove || authorFolder) && (generic || ev.Proper >= 2 || (deep && multi) || (t == base && multi)):
		ev.Tier = fbTierShelf
	case !atOrAbove && !authorFolder && authorNamed && multi && (deep || ev.Proper >= 2 || ev.N >= fbAuthorCopyMinN):
		ev.Tier = fbTierAuthorCopy
		addEv(fmt.Sprintf("titled with its author folder %q, %d files", ev.Author, ev.N), true)
	case ev.Proper >= 3 || (deep && multi):
		ev.Tier = fbTierDeep
	}
	return ev
}

func fbApplicableTier(t string) bool { return t == fbTierShelf || t == fbTierAuthorCopy }

// ---- fixer --------------------------------------------------------------------

var fbTrue = true

// fbCrashHook, when set (tests only), is called at fixed points of
// applyGroup: stage "book" after CreateBook (n 0); "row" after the n-th
// CreateBookFile; "reindex" after the n-th CreateBookFile, before that new
// row's source row takes the path key back (n counts the group's files, as
// for "row"); "claim" before the n-th created row's re-index after the
// un-hide (n counts the created book's rows);
// an error it returns stops the apply there, as a server stop would.
var fbCrashHook func(stage string, n int) error

type folderBooksFixer struct {
	p *Plugin
	// now and newID replace time.Now and the ULID mint in tests.
	now   func() time.Time
	newID func() string
	// stat and shelfPopulated replace os.Stat and fbShelfPopulated in tests
	// (nil means the real ones). They decide which orphan paths are on disk.
	stat           func(string) (os.FileInfo, error)
	shelfPopulated func(dir string) error

	commonMu    sync.Mutex
	commonCache *fbCommon

	// titleMu guards the title indexes (titleIDs). It never contends in
	// practice: every apply that reads them holds the merge lock, which
	// serializes them; the mutex only makes the cache safe on its own terms.
	titleMu  sync.Mutex
	titleIdx map[string]*fbTitleCache // by key name (titleIDs)
}

// fbTitleCache is one title index, the library generation it is current at,
// and each indexed book's key (to move a book whose title changed).
type fbTitleCache struct {
	gen   uint64
	idx   fbTitleIndex
	keyOf map[string]string
}

// fbTitleIndex maps a title key (fbNorm(title) for folder-books) to every
// live book with that key.
type fbTitleIndex map[string][]string

// titleIndex is titleIDs keyed by fbCoreKey, for folder-books' duplicate check.
func (f *folderBooksFixer) titleIndex(store OpsStore, k string) ([]string, error) {
	return f.titleIDs(store, "fbCoreKey", fbCoreKey, k)
}

// titleIDs returns the live books whose key(title) is k, from an index of the
// whole live library cached under name and kept current with the library
// generation (database.LibraryGenerationOf: bumped by every book create,
// update and delete). It returns a copy; the index itself never leaves the
// lock.
//
// COST. The index is built once from every book (GetAllBooksCoreComplete:
// it authorizes an irreversible create, so a memdb known to be missing rows
// must not answer it and the store falls through to the authoritative Pebble
// scan). After that it is caught up, not rebuilt: the store logs which book
// each generation bump was for (database.BooksChangedSinceOf), and only those
// books are re-read (GetBookByID) and moved to their current key. In a bulk
// apply every applied row bumps the generation, and the old design rebuilt
// from every book on each following row, under the global merge lock; now a
// row pays for the books written since the previous one. A full rebuild
// happens only when the store cannot list the changes completely (no change
// log, a generation bumped without a record, or more writes than the log
// holds) — the same answer, by the slow road.
//
// FRESHNESS. The store bumps the generation only AFTER the memdb
// write-through (pebble_store.go writeThroughThenBump), and the bump and its
// log record are one step, so a book written before the generation a caller
// catches up to is re-read in its written state. A write landing during the
// catch-up is logged past the recorded generation and re-read next time. Under
// the merge lock every merge-lock holder (fragment consolidation, split-book
// merge, fs-regroup retitles) has finished; a writer that does not take the
// merge lock (scanner, importer) can still race the check itself, as it could
// race any check, since the lock never excluded it. Callers re-check each id
// against the book as it is now.
func (f *folderBooksFixer) titleIDs(store OpsStore, name string, key func(string) string, k string) ([]string, error) {
	gen, tracked := database.LibraryGenerationOf(store)
	f.titleMu.Lock()
	defer f.titleMu.Unlock()
	c := f.titleIdx[name]
	if c != nil && tracked && c.gen != gen.Value() {
		if ids, upTo, ok := database.BooksChangedSinceOf(store, c.gen); ok {
			for _, id := range ids {
				b, err := store.GetBookByID(id)
				if err != nil {
					// One unreadable book (a corrupt sidecar, say) must not
					// wedge the cache: returning here would leave c.gen
					// behind, so every later call would re-read the same
					// book and fail the same way. Drop the half-caught-up
					// cache and take the full rebuild, which lists books
					// without that per-book read.
					dcLog.Warn("folder-books: re-read of book %s for the %s title index failed, rebuilding it: %s",
						logger.SanitizeLogValue(id), name, logger.SanitizeLogValue(err.Error()))
					delete(f.titleIdx, name)
					c = nil
					break
				}
				c.move(id, b, key)
			}
			if c != nil {
				c.gen = upTo
			}
		} else {
			c = nil
		}
	}
	if c == nil || !tracked {
		cur := gen.Value() // read BEFORE the build: a write during it moves past cur
		books, err := store.GetAllBooksCoreComplete(0, 0)
		if err != nil {
			return nil, fmt.Errorf("list books for the duplicate check: %w", err)
		}
		c = &fbTitleCache{gen: cur, idx: make(fbTitleIndex, len(books)), keyOf: make(map[string]string, len(books))}
		for i := range books {
			if books[i].IsSoftDeleted() {
				continue
			}
			kk := key(books[i].Title)
			c.idx[kk] = append(c.idx[kk], books[i].ID)
			c.keyOf[books[i].ID] = kk
		}
		if tracked {
			if f.titleIdx == nil {
				f.titleIdx = map[string]*fbTitleCache{}
			}
			f.titleIdx[name] = c
		}
	}
	return append([]string(nil), c.idx[k]...), nil
}

// move re-files book id under its current key: out of its old key, and back
// in unless it is gone (b nil) or hidden.
func (c *fbTitleCache) move(id string, b *database.Book, key func(string) string) {
	if old, ok := c.keyOf[id]; ok {
		ids := c.idx[old]
		for i, x := range ids {
			if x == id {
				ids = append(ids[:i:i], ids[i+1:]...)
				break
			}
		}
		if len(ids) == 0 {
			delete(c.idx, old)
		} else {
			c.idx[old] = ids
		}
		delete(c.keyOf, id)
	}
	if b == nil || b.IsSoftDeleted() {
		return
	}
	kk := key(b.Title)
	c.idx[kk] = append(c.idx[kk], id)
	c.keyOf[id] = kk
}

func newFolderBooksFixer(p *Plugin) *folderBooksFixer {
	return &folderBooksFixer{p: p, now: time.Now, newID: func() string { return ulid.Make().String() }}
}

// fbShelfPopulated is nil when dir is a directory with at least one entry.
// An ENOENT on a file is trusted as "the file is gone" only under a shelf
// root that passes this: an unmounted volume or an emptied mount point makes
// every file under it vanish at once, and must not read as a library of
// missing files.
func fbShelfPopulated(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if _, err := d.Readdirnames(1); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s is empty", dir)
		}
		return err
	}
	return nil
}

// onDisk reports whether p exists, judged from the filesystem (never from a
// book_file row's Missing flag), with the file's FileInfo when it does. Only a clean "does not exist" under a
// populated shelf root counts as gone; every other stat error, and an ENOENT
// under a shelf that cannot be shown to be mounted, comes back as an error so
// the row is skipped as unreadable instead of guessed at. shelves caches the
// per-shelf verdict for one row build (one goroutine, so no lock).
func (f *folderBooksFixer) onDisk(lib *fbLib, p string, shelves map[string]error) (fi os.FileInfo, present bool, err error) {
	stat := f.stat
	if stat == nil {
		stat = os.Stat
	}
	fi, err = stat(p)
	if err == nil {
		return fi, true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	shelf := lib.shelfOf(p)
	if shelf == "" {
		return nil, false, fmt.Errorf("%w (and %s is under no configured shelf, so an unmounted volume cannot be ruled out)", err, p)
	}
	verdict, seen := shelves[shelf]
	if !seen {
		check := f.shelfPopulated
		if check == nil {
			check = fbShelfPopulated
		}
		verdict = check(shelf)
		shelves[shelf] = verdict
	}
	if verdict != nil {
		return nil, false, fmt.Errorf("%w (shelf root unusable: %v)", err, verdict)
	}
	return nil, false, nil
}

var (
	_ repairs.Fixer              = (*folderBooksFixer)(nil)
	_ repairs.ITunesDatabaseOnly = (*folderBooksFixer)(nil)
)

func (f *folderBooksFixer) ID() string    { return fbFixerID }
func (f *folderBooksFixer) Title() string { return "Break up folder-sized books" }
func (f *folderBooksFixer) Description() string {
	return "Books that are really a whole author, series or library folder (an old scan and the 2026-08-26 " +
		"book-file backfill attached every file in the folder). Apply gives each file no proper book holds a new " +
		"book of its own (iTunes files only, grouped by folder or filename stem, same paths, nothing moved), then " +
		"hides the folder-book (soft-deleted with its file rows kept; primacy handed to the real book first). " +
		"Database only, including for iTunes books. A row whose files also sit on a second shelf (mixed-shelf) " +
		"and whose only holds are ones the owner may resolve (a library-folder file needing a new book, created " +
		"organized; or a title and author that already name ONE live book or version group, the new book " +
		"then joining that group as a non-primary version) is applied only by the owner's own click on that row. " +
		"Deep-tier, split, fragmentary, unprobed, unreadable-audio and " +
		"Doctor Who / Big Finish / Torchwood rows are listed only. Every step is undoable from the apply operation."
}

// Meta implements repairs.Fixer.
func (f *folderBooksFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupDuplicates,
		Rank:    2,
		Summary: "Turns a \"book\" that is really a whole author or series folder into one book per real title.",
	}
}

// ITunesDatabaseOnly: the owner cleared this fixer (2026-10-01) to write the
// database rows of books under books/itunes/**. It never moves, renames or
// deletes a file and never changes an iTunes persistent id.
func (f *folderBooksFixer) ITunesDatabaseOnly() bool { return true }

type fbParams struct {
	BookIDs []string `json:"book_ids,omitempty"`
}

func decodeFBParams(raw json.RawMessage) (fbParams, error) {
	var p fbParams
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &p); err != nil {
			return p, fmt.Errorf("%s: invalid params: %w", fbFixerID, err)
		}
	}
	return p, nil
}

func (f *folderBooksFixer) storeVia(st FixerStores) (OpsStore, FragmentRepairReader, error) {
	store := st.OpsStore()
	hist := st.FragmentRepairReader()
	if store == nil || hist == nil {
		return nil, nil, fmt.Errorf("database not initialized")
	}
	return store, hist, nil
}

// fbState is stored with the plan: the row's folder-books, and the plan-time
// duplicate-title verdict (only a full read can make it).
type fbState struct {
	Members   []string `json:"members"`
	DupTitles []string `json:"dup_titles,omitempty"`
	// DupSingle: every duplicate in DupTitles is a title match that resolves
	// to ONE live book (or one version group), the case an owner apply can
	// resolve by linking the new book in (fbLink). False when any
	// duplicate is a book at the group's path or names several books.
	DupSingle bool `json:"dup_single,omitempty"`
	// Links is each orphan group's version-link target (fbLink), the verdict
	// only a full read can make; present exactly when DupSingle is.
	Links []fbLink `json:"links,omitempty"`
}

// fbLink says an orphan group becomes a non-primary version of a live book
// that already is the work: owner rows only (Q2). Target is a live book in
// the group (the smallest id of the matching members); Group is the version
// group it is in at plan time, or "" when it is in none, in which case Mint is
// the id of the group the apply puts it in as the primary (deterministic from
// the row and the target, so a re-plan and an adopting apply agree).
type fbLink struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Target string `json:"target"`
	Group  string `json:"group,omitempty"`
	Mint   string `json:"mint,omitempty"`
}

// GroupID is the group the new book joins.
func (l fbLink) GroupID() string {
	if l.Group != "" {
		return l.Group
	}
	return l.Mint
}

// fbNewFile is one book_file row a group copies.
type fbNewFile struct {
	SrcBook, SrcRow, Path string
	Track                 int
}

// fbGroup is one orphan work. Path is the created book's file_path
// (fbCreatedPath).
type fbGroup struct {
	Key, Title, Dir, Path string
	// Root is the folder the group was keyed under (lib.groupRoot) and State
	// the library_state of the book it becomes: "organized" for a work in the
	// library folder (owner decision 2026-11-03), the folder-book's own for
	// iTunes files.
	Root, State string
	AuthorID    *int
	Files       []fbNewFile
	Secs        int
}

// fbPlan is Row.Detail.
type fbPlan struct {
	Members []string // the row's folder-books
	State   string   // library_state for created books
	Groups  []fbGroup
	// Links holds the version links (owner rows only), at most one per group.
	Links []fbLink
}

// link is the version link of the group with key, nil for a new book.
func (p *fbPlan) link(key string) *fbLink {
	for i := range p.Links {
		if p.Links[i].Key == key {
			return &p.Links[i]
		}
	}
	return nil
}

// Plan evaluates every candidate on a bounded pool and builds one row per
// set of folder-books sharing a file set, also on a bounded pool.
func (f *folderBooksFixer) Plan(ctx context.Context, raw json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	params, err := decodeFBParams(raw)
	if err != nil {
		return nil, err
	}
	store, _, err := f.storeVia(st)
	if err != nil {
		return nil, err
	}
	lib, err := f.loadFull(store)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id, rows := range lib.files {
		if len(rows) >= fbMinFiles {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	evals := make([]fbEval, len(ids))
	var done atomic.Int64
	// Each worker writes only evals[i]; lib is read-only here.
	if err := taskkit.RunItems(ctx, rep, fbIndexes(len(ids)), func(_ context.Context, i int) error {
		defer done.Add(1)
		evals[i] = lib.evaluate(ids[i])
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: runtime.NumCPU(),
		ErrMode:     taskkit.ErrModeCollect,
		Label:       func(_, total int) string { return fmt.Sprintf("Folder-book candidates %d/%d", done.Load(), total) },
	}); err != nil {
		return nil, fmt.Errorf("%s: candidates: %w", fbFixerID, err)
	}
	ev := map[string]fbEval{}
	for _, e := range evals {
		if e.Tier != "" {
			ev[e.ID] = e
		}
	}
	var only map[string]bool
	if len(params.BookIDs) > 0 {
		only = map[string]bool{}
		for _, id := range params.BookIDs {
			only[id] = true
		}
	}
	var groups [][]string
	for _, members := range fbDupGroups(lib, ev) {
		if only == nil || anyIn(members, only) {
			groups = append(groups, members)
		}
	}
	rows := make([]repairs.Row, len(groups))
	var built atomic.Int64
	// Each worker writes only rows[i]; lib and ev are read-only, and
	// buildRow's own reads (external ids, listening progress) are point reads.
	if err := taskkit.RunItems(ctx, rep, fbIndexes(len(groups)), func(_ context.Context, i int) error {
		defer built.Add(1)
		rows[i] = f.buildRowVia(st, lib, store, ev, groups[i], nil)
		if rows[i].Skipped == fbSkipCutOffLive {
			// A live book of this row's own cut-off apply holds files the
			// shared library counts as proper: plan the row as Apply will see
			// it (planWithoutOwn drops those books), so the next apply adopts
			// them.
			re, rerr := f.planWithoutOwn(ctx, store, rows[i].RowID, groups[i])
			if rerr != nil {
				rows[i].SkipReason += fmt.Sprintf(" (and its re-plan failed: %v)", rerr)
			} else {
				rows[i] = re
			}
		}
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: runtime.NumCPU(),
		ErrMode:     taskkit.ErrModeCollect,
		Label:       func(_, total int) string { return fmt.Sprintf("Folder-book rows %d/%d", built.Load(), total) },
	}); err != nil {
		return nil, fmt.Errorf("%s: rows: %w", fbFixerID, err)
	}
	// After the pool, in one sequential pass: the count the log reports.
	owner, applicable := 0, 0
	for i := range rows {
		switch {
		case rows[i].Applicable():
			applicable++
		case rows[i].OwnerApplicable:
			owner++
		}
	}
	if rep != nil {
		_ = rep.Log(slog.LevelInfo, fmt.Sprintf("%s: %d row(s): %d applicable, %d owner-applicable (every hold one the "+
			"owner may resolve, before the framework guards)", fbFixerID, len(rows), applicable, owner))
	}
	return rows, nil
}

func fbIndexes(n int) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	return idx
}

func anyIn(ids []string, set map[string]bool) bool {
	for _, id := range ids {
		if set[id] {
			return true
		}
	}
	return false
}

func fbSetKey(set map[string]bool) string {
	ps := make([]string, 0, len(set))
	for p := range set {
		ps = append(ps, p)
	}
	sort.Strings(ps)
	h := sha256.Sum256([]byte(strings.Join(ps, "\x00")))
	return hex.EncodeToString(h[:])
}

// fbDupGroups groups the flagged books by identical file set, each group
// sorted by id, the groups by their first id.
func fbDupGroups(lib *fbLib, ev map[string]fbEval) [][]string {
	by := map[string][]string{}
	for id := range ev {
		k := fbSetKey(lib.sets[id])
		by[k] = append(by[k], id)
	}
	out := make([][]string, 0, len(by))
	for _, g := range by {
		sort.Strings(g)
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

func fbRowID(members []string) string { return "folder:" + members[0] }

// fbCreatedID is the id of the book row rowID creates for group key: a ULID
// with the lead folder-book's timestamp and entropy from the row and key, so
// a resumed apply finds the book its cut-off run created (and a Replan can
// leave it out) instead of minting a second one.
func fbCreatedID(rowID, leadID, key string) string {
	var ms uint64
	if u, err := ulid.Parse(leadID); err == nil {
		ms = u.Time()
	}
	h := sha256.Sum256([]byte(rowID + "\x00" + key))
	id, err := ulid.New(ms, bytes.NewReader(h[:]))
	if err != nil {
		return "fb" + hex.EncodeToString(h[:12]) // unreachable: 32 bytes of entropy
	}
	return id.String()
}

// ownsBefore reports whether folder-book row a (file count na, first id ida)
// owns a shared orphan before row b.
func ownsBefore(na int, ida string, nb int, idb string) bool {
	if na != nb {
		return na < nb
	}
	return ida < idb
}

func fbPrimary(b database.BookCore) bool { return b.IsPrimaryVersion == nil || *b.IsPrimaryVersion }

// buildRow classifies every path of the row and decides what apply writes.
// carried is the plan's state on a Replan (nil on Plan, which decides the
// duplicate-title verdict from lib.titles).
func (f *folderBooksFixer) buildRowVia(st FixerStores, lib *fbLib, store OpsStore, ev map[string]fbEval, members []string, carried *fbState) repairs.Row {
	lead := ev[members[0]]
	head := lib.books[members[0]]
	set := lib.sets[members[0]]
	row := repairs.Row{RowID: fbRowID(members), BookIDs: append([]string(nil), members...), Title: head.Title,
		Class: lead.Tier, Risk: repairs.RiskReview}
	if head.AuthorID != nil {
		row.Author = lib.authors[*head.AuthorID]
	}
	isMember := map[string]bool{}
	for _, m := range members {
		isMember[m] = true
		mb := lib.books[m]
		missing := 0
		for _, r := range lib.files[m] {
			if r.Missing {
				missing++
			}
		}
		row.Members = append(row.Members, repairs.RowMember{BookID: m, Title: mb.Title, Role: "folder-book",
			Files: len(lib.files[m]), MissingFiles: missing})
	}
	row.Evidence = append(row.Evidence, lead.Evidence...)
	if len(members) > 1 {
		row.Evidence = append(row.Evidence, fmt.Sprintf("%d folder-books hold this exact file set", len(members)))
	}
	row.Current = map[string]string{"tier": lead.Tier, "root": lead.Root, "files": strconv.Itoa(len(set)),
		"works": strconv.Itoa(lead.Works), "hours": fmt.Sprintf("%.1f", lead.Hours)}
	if lead.Unmeasured > 0 {
		// "hours" is then a lower bound over the majority shelf's rows (classify
		// reads only those); say how many of THOSE rows it leaves out. Display
		// only: no verdict, hold or fingerprint reads it, and it is not a count
		// of "files" above, which spans every shelf.
		row.Current["unmeasured_majority_shelf_files"] = strconv.Itoa(lead.Unmeasured)
	}

	// The row's copy of each path: a member's row, a present one first.
	src := map[string]database.BookFileCore{}
	for _, m := range members {
		for _, r := range lib.files[m] {
			if cur, ok := src[r.FilePath]; !ok || (cur.Missing && !r.Missing) {
				src[r.FilePath] = r
			}
		}
	}
	// presentAt is a non-member live holder's present row at p: a row there
	// not marked Missing, or a book with no rows holding p by file_path
	// (zero-row single-file book, whose presence no row records).
	presentAt := func(h, p string) (database.BookFileCore, bool) {
		if len(lib.files[h]) == 0 {
			return database.BookFileCore{BookID: h, FilePath: p}, lib.sets[h][p]
		}
		for _, r := range lib.files[h] {
			if r.FilePath == p && !r.Missing {
				return r, true
			}
		}
		return database.BookFileCore{}, false
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var held, byFolder, missingOrphans int
	var resolved, onlyOurs, unreadable, missingPaths []string
	shelfVerdict := map[string]error{} // onDisk's per-shelf cache for this row
	type orphan struct {
		row                 database.BookFileCore
		key, lbl, dir, root string
		// look is what the stat of the orphan's file showed (onDisk).
		look fbFileLook
	}
	var orphans []orphan
	var adoptCands []fbAdoptCand
	var cutOff []string          // paths a live book of this row's own cut-off apply holds
	keyHeld := map[string]bool{} // a group key with a path a proper book holds
	// strayMinor: files off the lead's shelf that no proper book or smaller
	// folder-book holds (evaluate's gate counts any other holder, so it can
	// pass a file this row would treat as an orphan of a root it is not under).
	var strayMinor []string
	fp := []string{"tier=" + lead.Tier, "members=" + strings.Join(members, ",")}
	for _, p := range paths {
		// A path on the lead's shelf is keyed under the lead's Root; one on
		// another shelf under its own author folder there (groupRoot).
		groupRoot := lib.groupRoot(p, lead.Shelf, lead.Root)
		k, lbl, dir := fbGroupKey(p, groupRoot)
		cls := "orphan"
		var look fbFileLook
		ownID := fbCreatedID(row.RowID, members[0], k)
		for _, h := range lib.holders[p] {
			if isMember[h] {
				continue
			}
			if h == ownID {
				// The live book of this row's own cut-off apply.
				op, live, err := f.openLiveCreate(store, h)
				switch {
				case err != nil:
					unreadable = append(unreadable, fmt.Sprintf("%s (journal of book %s: %v)", p, h, err))
				case live:
					cutOff = append(cutOff, fmt.Sprintf("%s (book %s, operation %s)", p, h, op))
				}
			}
			he, flagged := ev[h]
			if !flagged || !fbApplicableTier(he.Tier) {
				cls = "held"
				keyHeld[k] = true
				break
			}
			if ownsBefore(len(lib.sets[h]), h, len(set), members[0]) {
				cls = "folder"
			}
		}
		// A path left to another holder (held, folder) needs a present copy
		// on a holder that outlives this row: a proper book, a deep-tier
		// one, or the smaller folder-book that owns the path (it keeps it,
		// or builds the new book from a present row). Otherwise retiring
		// this row strands the file (fbSkipOnlyPresentCopy): the scanner
		// ignores a path only soft-deleted books hold. That judgement reads
		// the holders' rows; whether an ORPHAN path is missing is read from
		// the disk below.
		var other database.BookFileCore
		keeperPresent := false
		for _, h := range lib.holders[p] {
			if isMember[h] {
				continue
			}
			r, ok := presentAt(h, p)
			if !ok {
				continue
			}
			if other.ID == "" && r.ID != "" {
				other = r
			}
			// The keeper restriction (a present copy on a LARGER folder-book
			// does not count) is conservative, not load-bearing: that larger
			// row runs this same check on its own copy. It keeps this row's
			// verdict from leaning on a holder that will retire too.
			he, flagged := ev[h]
			if !flagged || !fbApplicableTier(he.Tier) || ownsBefore(len(lib.sets[h]), h, len(set), members[0]) {
				keeperPresent = true
			}
		}
		// Whether a path no outside book holds still exists is a question for
		// the disk: the Missing flag is stale in both directions (a deleted
		// file keeps a present row, a restored one keeps the flag). Only
		// these paths are statted, inside this row's own build (Plan's
		// RunItems pool, or Replan's single row).
		if cls == "orphan" {
			fi, present, err := f.onDisk(lib, p, shelfVerdict)
			switch {
			case err != nil:
				unreadable = append(unreadable, fmt.Sprintf("%s (%v)", p, err))
			case !present:
				cls = "missing"
			case src[p].Missing && other.ID != "":
				// Present on disk but this row's copy is flagged: take a
				// holder's row for it (applyGroup writes the new row present
				// either way).
				src[p] = other
			}
			switch {
			case err != nil:
				look.statErr = err
			case present && fi != nil:
				look.disk = &unknownRowDisk{Size: fi.Size(), Regular: fi.Mode().IsRegular()}
			}
		}
		// Only a present copy on the row's own folder-books can be stranded:
		// when theirs is Missing too, retiring them loses nothing (a larger
		// folder-book's present copy is its own row's concern).
		if (cls == "held" || cls == "folder") && !keeperPresent && !src[p].Missing {
			var waiting []string
			for _, h := range lib.holders[p] {
				if !isMember[h] {
					waiting = append(waiting, h)
				}
			}
			onlyOurs = append(onlyOurs, fmt.Sprintf("%s (held by book %s, with no present copy on a holder that outlives this row)", p,
				strings.Join(fbFirst(waiting, 3), ", ")))
			fp = append(fp, "p:"+p)
		}
		if cls == "orphan" {
			for _, h := range lib.dead[p] {
				if isMember[h] {
					continue
				}
				if h == fbCreatedID(row.RowID, members[0], k) {
					// The hidden book of a cut-off apply of THIS row: resolved
					// only if it cannot be adopted (decided once the groups
					// are built, f.adoptable).
					adoptCands = append(adoptCands, fbAdoptCand{id: h, key: k, path: p})
					continue
				}
				resolved = append(resolved, fmt.Sprintf("%s (book %s)", p, h))
				fp = append(fp, "r:"+p+"|"+h)
				break
			}
		}
		if cls != "held" && cls != "folder" && lib.shelfOf(p) != lead.Shelf {
			strayMinor = append(strayMinor, p)
			fp = append(fp, "m:"+p)
		}
		switch cls {
		case "held":
			held++
		case "folder":
			byFolder++
		case "missing":
			missingOrphans++
			missingPaths = append(missingPaths, p)
		default:
			orphans = append(orphans, orphan{row: src[p], key: k, lbl: lbl, dir: dir, root: groupRoot, look: look})
		}
		// held and held-by-folder fingerprint alike: a sibling row applying
		// moves a path from one to the other without changing this row.
		switch cls {
		case "orphan":
			fp = append(fp, "o:"+p+"|"+k)
		case "missing":
			fp = append(fp, "x:"+p)
		default:
			fp = append(fp, "h:"+p)
		}
	}

	plan := &fbPlan{State: "imported", Members: append([]string(nil), members...)}
	if head.LibraryState != nil && *head.LibraryState != "" {
		plan.State = *head.LibraryState
	}
	for _, m := range members {
		mb := lib.books[m]
		vg := ""
		if mb.VersionGroupID != nil {
			vg = *mb.VersionGroupID
		}
		fp = append(fp, fmt.Sprintf("m:%s|%t|%s|%s|%s", m, fbPrimary(mb), vg, plan.State, mb.FilePath))
	}

	// Author for created books: the folder-book's, when the folder is an
	// author shelf (its title or its author names the author folder).
	var authorID *int
	if lead.Author != "" && head.AuthorID != nil &&
		(fbNorm(head.Title) == fbNorm(lead.Author) || fbNorm(lib.authors[*head.AuthorID]) == fbNorm(lead.Author)) {
		authorID = head.AuthorID
	}
	gi := map[string]int{}
	// unknownIn: per group key, the members whose duration is still unknown
	// after the sibling borrow. A group with any is held (fbSkipUnprobed or
	// fbSkipUnreadableAudio) and never judged fragmentary: its seconds are a
	// partial sum, and a partial sum is not a length.
	unknownIn := map[string][]fbUnknownFile{}
	for _, o := range orphans {
		i, ok := gi[o.key]
		if !ok {
			i = len(plan.Groups)
			gi[o.key] = i
			plan.Groups = append(plan.Groups, fbGroup{Key: o.key, Title: fbCoreTitle(o.lbl), Dir: o.dir, Root: o.root,
				AuthorID: authorID})
		}
		g := &plan.Groups[i]
		g.Files = append(g.Files, fbNewFile{SrcBook: o.row.BookID, SrcRow: o.row.ID, Path: o.row.FilePath, Track: o.row.TrackNumber})
		if sec, ok := lib.rowDuration(o.row); ok {
			g.Secs += sec
		} else {
			unknownIn[o.key] = append(unknownIn[o.key], fbUnknownFileOf(o.row, o.look, f.openable))
		}
	}
	var fragmentary, split, outside, unclear []string
	// unreadableGroups / unprobedGroups name the held groups; badFiles are the
	// members behind fbSkipUnreadableAudio, unprobedFiles those behind
	// fbSkipUnprobed.
	var unreadableGroups, unprobedGroups []string
	var badFiles, unprobedFiles []fbUnknownFile
	// outsideHard counts the outside groups no owner click may create: any
	// that is not wholly in the library folder (fbInLibrary).
	outsideHard := 0
	seenTitle := map[string]bool{}
	dup := []string{}
	var links []fbLink
	if carried != nil {
		dup, links = append(dup, carried.DupTitles...), carried.Links
	}
	dupHard := false // a duplicate no single link target can resolve
	for i := range plan.Groups {
		g := &plan.Groups[i]
		sort.SliceStable(g.Files, func(a, b int) bool {
			if g.Files[a].Track != g.Files[b].Track {
				return g.Files[a].Track < g.Files[b].Track
			}
			return g.Files[a].Path < g.Files[b].Path
		})
		g.Path = fbCreatedPath(*g, g.Root)
		g.State = plan.State
		inLib := lib.inLibrary(g)
		if inLib {
			g.State = fbLibraryState
		}
		name := fmt.Sprintf("%q (%d file(s))", g.Title, len(g.Files))
		if keyHeld[g.Key] {
			split = append(split, name)
		}
		gShelf := lib.shelfOf(g.Files[0].Path)
		underShelf := g.Dir != "" && filepath.Dir(g.Dir) == gShelf
		// A work whose files sit directly in a shelf other than the lead's has
		// no author folder to key under (groupRoot): the grouping cannot tell
		// where one work ends, and no book is made from it.
		if g.Root != lead.Root && g.Root == gShelf {
			underShelf = true
		}
		if t := fbNorm(g.Title); fbUnclearTitle(g.Title) || seenTitle[t] || underShelf || lib.authorNorm[t] {
			unclear = append(unclear, name)
		} else {
			seenTitle[t] = true
		}
		if unk := unknownIn[g.Key]; len(unk) > 0 {
			// Held instead of judged: unknown is never short. Each member goes
			// to the hold its OWN state names, so a group with a failed file and
			// a never-probed one is named under both kinds and the probe action
			// reaches the unprobed file too (a group-wide verdict would leave it
			// out of every action).
			var bad, unprobed []fbUnknownFile
			for _, u := range unk {
				if u.unreadable() {
					bad = append(bad, u)
				} else {
					unprobed = append(unprobed, u)
				}
			}
			if len(bad) > 0 {
				unreadableGroups = append(unreadableGroups, name)
				badFiles = append(badFiles, bad...)
			}
			if len(unprobed) > 0 {
				unprobedGroups = append(unprobedGroups, name)
				unprobedFiles = append(unprobedFiles, unprobed...)
			}
		} else if g.Secs < importChapterSec() {
			fragmentary = append(fragmentary, fmt.Sprintf("%q (%d file(s), %ds)", g.Title, len(g.Files), g.Secs))
		}
		for _, nf := range g.Files {
			if !pathutil.UnderFrozenITunesTree(nf.Path) {
				outside = append(outside, name)
				if !inLib {
					outsideHard++
				}
				break
			}
		}
		if carried == nil && lib.titles != nil {
			// An authorless group matches its title under any author; an
			// authored one its own author's and an authorless book's (the
			// match is symmetric). A live book at the group's folder or at
			// the created file_path is the work's book whatever its title.
			var same []string
			if g.AuthorID == nil {
				same = lib.titlesAny[fbCoreKey(g.Title)]
			} else {
				same = append(append(same, lib.titles[fbTitleKey(g.Title, g.AuthorID)]...),
					lib.titles[fbTitleKey(g.Title, nil)]...)
			}
			// The link targets the title matches collapse to: a version
			// group is one target however many members match, an ungrouped
			// book is its own. A flagged folder-book is never a target.
			targets := map[string]bool{}
			flagged := false
			named := ""
			var matches []string
			for _, id := range same {
				if isMember[id] {
					continue
				}
				matches = append(matches, id)
				if named == "" {
					named = id
				}
				if _, ok := ev[id]; ok {
					flagged = true
				}
				key := id
				if vg := lib.books[id].VersionGroupID; vg != nil && *vg != "" {
					key = "vg:" + *vg
				}
				targets[key] = true
			}
			if named != "" {
				dup = append(dup, fmt.Sprintf("%q is already book %s", g.Title, named))
				if l, ok := fbPlanLink(lib, row.RowID, members[0], g, matches); !ok || flagged || len(targets) != 1 {
					dupHard = true
				} else {
					links = append(links, l)
				}
			}
			for _, at := range []string{g.Dir, g.Path} {
				if at == "" {
					continue
				}
				for _, id := range lib.byPath[at] {
					if !isMember[id] {
						dup = append(dup, fmt.Sprintf("%q: book %s already sits at %s", g.Title, id, at))
						dupHard = true
						break
					}
				}
			}
		}
		fp = append(fp, fmt.Sprintf("g:%s|%s|%s|%s|%d|%s", g.Key, g.Title, g.Dir, g.Path, len(g.Files), g.State))
		if a := g.AuthorID; a != nil {
			fp = append(fp, "a:"+strconv.Itoa(*a))
		}
	}
	groupIdx := map[string]int{}
	for i := range plan.Groups {
		groupIdx[plan.Groups[i].Key] = i
	}
	// Each link, as this read sees its target. Plan and Replan render the
	// entry from lib alike, so a target changed since the plan changes the
	// fingerprint (the carried verdict alone could never show it).
	var linkFP []string
	var kept []fbLink
	for _, l := range links {
		gi, ok := groupIdx[l.Key]
		if !ok {
			continue // its group is gone: the groups' fingerprint has changed
		}
		entry, why := fbLinkState(lib, plan.Groups[gi], l)
		linkFP = append(linkFP, entry)
		if why != "" {
			dup = append(dup, why)
			dupHard = true
			continue
		}
		kept = append(kept, l)
	}
	var dupSingle bool
	if carried == nil {
		dupSingle = len(dup) > 0 && !dupHard
	} else {
		// A carried verdict stands only while every link it named still holds
		// (a state from before links existed names none: refused).
		dupSingle = carried.DupSingle && !dupHard && len(kept) > 0 && len(kept) == len(carried.Links)
	}
	if dupSingle {
		plan.Links = kept
		fp = append(fp, linkFP...)
	}
	// A hidden book of this row's cut-off apply is adopted by the next apply
	// when this fixer's journal says it created exactly that book; else its
	// files were resolved once (a reverted apply stays skipped_previously_resolved).
	adoptSeen := map[string]bool{}
	for _, c := range adoptCands {
		if adoptSeen[c.id] {
			continue
		}
		adoptSeen[c.id] = true
		var prev *database.OperationChange
		var aerr error
		if gi, ok := groupIdx[c.key]; ok {
			var lk *fbLink
			if dupSingle {
				lk = plan.link(c.key)
			}
			prev, aerr = f.adoptable(store, fbCreateValue(c.id, plan.Groups[gi], lk))
		}
		switch {
		case aerr != nil:
			unreadable = append(unreadable, fmt.Sprintf("%s (adoption of book %s: %v)", c.path, c.id, aerr))
			fp = append(fp, "r:"+c.path+"|"+c.id)
		case prev == nil:
			resolved = append(resolved, fmt.Sprintf("%s (book %s)", c.path, c.id))
			fp = append(fp, "r:"+c.path+"|"+c.id)
		}
	}
	if lead.BaseTier != lead.Tier {
		fp = append(fp, "base="+lead.BaseTier)
	}
	stateJSON, err := json.Marshal(fbState{Members: members, DupTitles: dup, DupSingle: dupSingle, Links: plan.Links})
	if err != nil {
		row.Skipped, row.SkipReason = fbSkipUnreadable, fmt.Sprintf("encode the row's state: %v", err)
		// Unique per row like every other fingerprint, never a shared constant.
		row.Fingerprint = "unencodable:" + fbRowID(members)
		return row
	}
	row.State = stateJSON
	row.Proposed = map[string]string{"held": strconv.Itoa(held), "held_by_folder_row": strconv.Itoa(byFolder),
		"missing_orphans": strconv.Itoa(missingOrphans), "new_books": strconv.Itoa(len(plan.Groups)),
		"retire": strings.Join(members, ",")}
	if len(plan.Links) > 0 {
		minted := map[string]bool{}
		for _, l := range plan.Links {
			if l.Group == "" {
				minted[l.Mint] = true
			}
		}
		row.Proposed["linked_versions"] = strconv.Itoa(len(plan.Links))
		row.Proposed["minted_groups"] = strconv.Itoa(len(minted))
		for _, l := range plan.Links {
			row.Evidence = append(row.Evidence, fmt.Sprintf("%q names live book %s (%s): an owner apply adds the new book "+
				"there as a non-primary version; a plain apply skips it", l.Title, l.Target, fbLinkGroupText(l)))
		}
	}
	for i, g := range plan.Groups {
		if i == 20 {
			row.Evidence = append(row.Evidence, fmt.Sprintf("... and %d more new books", len(plan.Groups)-20))
			break
		}
		row.Evidence = append(row.Evidence, fmt.Sprintf("new book %q: %d file(s)", g.Title, len(g.Files)))
	}
	row.Reason = fmt.Sprintf("%s folder-book over %s: %d files, %d already held by proper books, %d held by a "+
		"smaller folder-book, %d gone from disk with no other holder (kept on the retired book), %d orphan file(s) into %d "+
		"new book(s)", lead.Tier, lead.Root, len(set), held, byFolder, missingOrphans, len(orphans), len(plan.Groups))
	row.Detail = plan
	row.Fingerprint = fragFingerprint(fp...)
	// Every live member of each version group a folder-book of the row is in:
	// Crown writes them, so the guards and the apply partitioning see them.
	inRow := map[string]bool{}
	for _, id := range row.BookIDs {
		inRow[id] = true
	}
	for _, m := range members {
		if vg := lib.books[m].VersionGroupID; vg != nil && *vg != "" {
			for _, id := range lib.byVG[*vg] {
				if !inRow[id] {
					inRow[id] = true
					row.BookIDs = append(row.BookIDs, id)
				}
			}
		}
	}
	// A link's target is written too when it has no group yet (the mint), and
	// the guards read it.
	for _, l := range plan.Links {
		if !inRow[l.Target] {
			inRow[l.Target] = true
			row.BookIDs = append(row.BookIDs, l.Target)
		}
	}
	// A resumed split may already have created these deterministic targets.
	for _, g := range plan.Groups {
		id := fbCreatedID(row.RowID, members[0], g.Key)
		if !inRow[id] {
			row.BookIDs = append(row.BookIDs, id)
			inRow[id] = true
		}
	}
	sort.Strings(row.BookIDs)

	// Every reason the row is held back, in the order the first one wins
	// (row.Skipped stays what a plain apply has always reported). Each says
	// whether the owner's own click may resolve it (fbBlock).
	var blocks []fbBlock
	block := func(kind, why string, ownerOK bool) {
		blocks = append(blocks, fbBlock{kind: kind, why: why, ownerOK: ownerOK})
	}
	// blockFiles is block for a hold about particular files, with the follow-up
	// that can clear it (nil when none can).
	blockFiles := func(kind, why string, fileIDs []string, action *repairs.RowHoldAction) {
		blocks = append(blocks, fbBlock{kind: kind, why: why, files: fileIDs, action: action})
	}
	// The second shelf is the owner's to resolve only on an applicable base
	// verdict that the majority shelf carries (D2): a deep row, or one with
	// no 80% majority, stays listed.
	mixedOK := fbApplicableTier(lead.BaseTier) && lead.MajorShare >= fbMajorityShelf
	// First, so it is the row's Skipped whatever else blocks it: Plan re-plans
	// a row marked this way (it is never a verdict).
	if len(cutOff) > 0 {
		block(fbSkipCutOffLive, fmt.Sprintf("an earlier apply of this row was cut off after it un-hid the book that holds: %s",
			strings.Join(fbFirst(cutOff, 5), "; ")), false)
	}
	if len(unreadable) > 0 {
		block(fbSkipUnreadable, fmt.Sprintf("%d file(s) could not be checked on disk, so the row cannot tell missing from "+
			"present: %s", len(unreadable), strings.Join(fbFirst(unreadable, 5), "; ")), false)
	}
	if lead.Tier == fbTierMixedShelf {
		block(fbSkipMixedShelf, "files on two shelves: the second shelf holds over "+
			"a fifth of them, or some of them have no proper book; listed for review only", mixedOK)
	}
	if len(strayMinor) > 0 {
		block(fbSkipMixedShelf, fmt.Sprintf("%d file(s) off the folder-book's shelf %s have no proper book or smaller "+
			"folder-book holding them: %s", len(strayMinor), lead.Shelf, strings.Join(fbFirst(strayMinor, 5), "; ")), mixedOK)
	}
	if !fbApplicableTier(lead.BaseTier) {
		block(fbSkipDeep, "deep tier: listed for review only", false)
	}
	if lead.AtOrAbove && len(plan.Groups) > 0 {
		block(fbSkipRootFolder, fmt.Sprintf("the folder-book's folder %s is a library, import or iTunes media root; its %d "+
			"orphan group(s) would become books from across the whole root", lead.Root, len(plan.Groups)), false)
	}
	if len(plan.Groups) > fbMaxNewBooks || len(set) > fbMaxRowFiles {
		block(fbSkipTooLarge, fmt.Sprintf("%d new book(s) over %d files exceeds the per-row cap (%d books, %d files)",
			len(plan.Groups), len(set), fbMaxNewBooks, fbMaxRowFiles), false)
	}
	if len(onlyOurs) > 0 {
		block(fbSkipOnlyPresentCopy, fmt.Sprintf("%d file(s) another live book holds have a present copy only on this row's "+
			"folder-books (every other live row there says Missing); retiring would strand them: %s",
			len(onlyOurs), strings.Join(fbFirst(onlyOurs, 5), "; ")), false)
	}
	if len(resolved) > 0 {
		block(fbSkipResolved, fmt.Sprintf("%d orphan file(s) are held by a soft-deleted book (merged away, deleted, or "+
			"created and reverted): %s", len(resolved), strings.Join(fbFirst(resolved, 5), "; ")), false)
	}
	if len(unclear) > 0 {
		block(fbSkipUnclearWork, fmt.Sprintf("%d orphan group(s) are titled with no work's name (a number, a disc marker, a "+
			"generic title) or repeat another group's title: %s", len(unclear), strings.Join(fbFirst(unclear, 5), "; ")), false)
	}
	if len(split) > 0 {
		block(fbSkipSplitWork, fmt.Sprintf("%d work(s) are partly held by a proper book and partly orphaned; a new book "+
			"would be a second, partial copy: %s", len(split), strings.Join(fbFirst(split, 5), "; ")), false)
	}
	if len(dup) > 0 {
		block(fbSkipDupTitle, fmt.Sprintf("a new book's title and author already name a live book: %s",
			strings.Join(fbFirst(dup, 5), "; ")), dupSingle)
	}
	if len(badFiles) > 0 {
		var named, retry, ids, idle []string
		for _, u := range badFiles {
			named = append(named, fmt.Sprintf("%s (%s)", u.path, fbClip(u.lastErr, fbErrClip)))
			ids = append(ids, u.rowID)
			if u.acts {
				retry = append(retry, u.rowID)
			} else {
				idle = append(idle, fmt.Sprintf("%s (%s)", u.path, u.why))
			}
		}
		// Only the rows the backfill will act on go in the action (the same rule
		// the run applies: unknownRowActionable). The others stay in file_ids and
		// the Why names what settles each: a row at the attempt ceiling needs an
		// explicit reset, a stale or excluded row a scan or an owner's decision.
		blockFiles(fbSkipUnreadableAudio, fmt.Sprintf("%d file(s) in %d orphan group(s) failed their duration probe and may be "+
			"bad audio, so the groups cannot be judged: %s%s", len(badFiles), len(unreadableGroups),
			strings.Join(fbFirst(named, 5), "; "), fbNotActedOn(idle)), fbSortedIDs(ids),
			fbProbeAction("Re-probe these files", fbSortedIDs(retry)))
	}
	if len(unprobedFiles) > 0 {
		var ids, probe, books, idle []string
		for _, u := range unprobedFiles {
			ids = append(ids, u.rowID)
			if u.acts {
				probe = append(probe, u.rowID)
				books = append(books, u.bookID)
			} else {
				idle = append(idle, fmt.Sprintf("%s (%s)", u.path, u.why))
			}
		}
		why := fmt.Sprintf("%d file(s) have no measured duration", len(unprobedFiles))
		if len(probe) > 0 {
			why += fmt.Sprintf("; run Backfill book durations (unknown rows) for book(s) %s",
				strings.Join(fbFirst(fbSortedIDs(books), 5), ", "))
		}
		why += fmt.Sprintf(" (orphan group(s) held: %s)", strings.Join(fbFirst(unprobedGroups, 5), "; ")) + fbNotActedOn(idle)
		blockFiles(fbSkipUnprobed, why, fbSortedIDs(ids), fbProbeAction("Probe these files", fbSortedIDs(probe)))
	}
	if len(fragmentary) > 0 {
		block(fbSkipFragmentary, fmt.Sprintf("%d orphan group(s) shorter than the chapter-consolidation threshold would become "+
			"chapter-sized books: %s", len(fragmentary), strings.Join(fbFirst(fragmentary, 5), "; ")), false)
	}
	if len(outside) > 0 {
		block(fbSkipNeedsNewBook, fmt.Sprintf("%d new book(s) needed for files outside books/itunes/**, where organize could "+
			"later move a created book: %s", len(outside), strings.Join(fbFirst(outside, 5), "; ")), outsideHard == 0)
	}
	// The framework-independent refusals (an iTunes id, no heir) always hold;
	// listening progress holds a plain apply but the owner may resolve it. They are read only while no hard block is there
	// already: their store reads cannot change a row's skip kind (the first
	// block wins), only whether an owner click may resolve what is left.
	if fbAllOwnerOK(blocks) {
		kind, why, ownerOK := f.refusalVia(st, lib, store, members)
		if kind != "" {
			block(kind, why, ownerOK)
		}
		if kind == "" || ownerOK {
			if why := lib.noHeir(members); why != "" {
				block(fbSkipNoHeir, why, false)
			}
		}
	}
	if len(blocks) > 0 {
		row.Skipped, row.SkipReason = blocks[0].kind, blocks[0].why
	}
	for _, b := range blocks {
		row.Holds = append(row.Holds, repairs.RowHold{Kind: b.kind, Why: b.why, OwnerOK: b.ownerOK, FileIDs: b.files, Action: b.action})
	}
	resolvable := len(blocks) > 0 && fbAllOwnerOK(blocks)
	if resolvable {
		// Owner decision 2026-11-04 (supersedes 2026-11-03, mixed-shelf rows
		// only): a row whose every hold the owner may resolve is his, on one
		// shelf or two. The mixed-shelf hold itself is ownerOK only on an
		// applicable base verdict with a majority shelf (mixedOK), so a deep
		// or majority-less two-shelf row stays hard.
		row.OwnerApplicable = true
		row.OwnerApplyReason = fbOwnerReason(lead, len(set), held, byFolder, missingPaths, plan, blocks, members)
		row.OwnerWrites = append([]string(nil), row.BookIDs...)
	}
	return row
}

// fbBlock is one reason a row is held back from a plain apply.
type fbBlock struct {
	kind, why string
	// ownerOK: the owner's own click may resolve it, after reading the row's
	// preview. Every block not marked so is a hard one that stops the row.
	ownerOK bool
	// files and action are set on a hold about particular files (RowHold.FileIDs,
	// RowHold.Action).
	files  []string
	action *repairs.RowHoldAction
}

func fbAllOwnerOK(blocks []fbBlock) bool {
	for _, b := range blocks {
		if !b.ownerOK {
			return false
		}
	}
	return true
}

// inLibrary: every file of g sits directly on the library folder shelf (the
// configured RootDir), the one place organize may later move a created book
// and Audiobookshelf serves it. Not "under RootDir": an iTunes folder or an
// import path nested below it is its own shelf (shelfOf is the deepest).
func (lib *fbLib) inLibrary(g *fbGroup) bool {
	root := libroot.Dir()
	if root == "" || len(g.Files) == 0 {
		return false
	}
	root = filepath.Clean(root)
	for _, nf := range g.Files {
		if lib.shelfOf(nf.Path) != root {
			return false
		}
	}
	return g.Path != "" && pathutil.IsWithin(g.Path, root)
}

// fbOwnerReason is the preview the owner reads before clicking Apply (owner):
// what the row is, what each kind of file becomes, and which holds the click
// resolves. Missing files and new books are listed (capped), held files
// counted.
func fbOwnerReason(lead fbEval, files, held, byFolder int, missing []string, plan *fbPlan, blocks []fbBlock, members []string) string {
	var b strings.Builder
	// The row's own class (Row.Class = lead.Tier): mixed-shelf, shelf or author-copy.
	fmt.Fprintf(&b, "Owner apply of a %s folder-book row over %s (%d file(s)): database only, no file moves "+
		"and no iTunes id changes. %d file(s) already held by proper books stay with them", lead.Tier, lead.Root, files, held)
	if byFolder > 0 {
		fmt.Fprintf(&b, "; %d held by a smaller folder-book row stay with it", byFolder)
	}
	if len(missing) > 0 {
		fmt.Fprintf(&b, "; %d gone from disk stay on the retired book and build nothing (%s)", len(missing),
			strings.Join(fbFirst(missing, 5), ", "))
	}
	b.WriteString(". ")
	if len(plan.Groups) == 0 {
		b.WriteString("No new book is created. ")
	} else {
		fmt.Fprintf(&b, "%d new book(s) are created from the files nothing holds: ", len(plan.Groups))
		var parts []string
		for i, g := range plan.Groups {
			if i == fbReasonBooks {
				parts = append(parts, fmt.Sprintf("and %d more", len(plan.Groups)-i))
				break
			}
			paths := make([]string, len(g.Files))
			for j, nf := range g.Files {
				paths[j] = nf.Path
			}
			parts = append(parts, fmt.Sprintf("%q, library_state %s, %d file(s) (%s)", g.Title, g.State, len(g.Files),
				strings.Join(fbFirst(paths, 3), ", ")))
		}
		b.WriteString(strings.Join(parts, "; "))
		b.WriteString(". ")
	}
	if len(plan.Links) > 0 {
		minted := map[string]bool{}
		var parts []string
		for _, l := range plan.Links {
			if l.Mint != "" {
				minted[l.Mint] = true
			}
			parts = append(parts, fmt.Sprintf("%q joins live book %s %s", l.Title, l.Target, fbLinkGroupText(l)))
		}
		fmt.Fprintf(&b, "%d new book(s) are linked as non-primary versions of a live book that already is the work "+
			"(%d new version group(s) made, the live book their primary; a plain apply skips these): %s. ",
			len(plan.Links), len(minted), strings.Join(fbFirst(parts, fbReasonBooks), "; "))
	}
	fmt.Fprintf(&b, "Then folder-book(s) %s are retired (hidden, file rows kept). Held back from a plain apply by: ",
		strings.Join(members, ", "))
	var why []string
	for _, bl := range blocks {
		why = append(why, bl.kind)
	}
	b.WriteString(strings.Join(why, ", "))
	b.WriteString(". Every write is journaled and reverts from the operation.")
	return b.String()
}

// noHeir names a primary member whose version group has other live members
// but none versionprimary could crown (its rule, rank.go ineligibleReason:
// organized, at least one active row, every active row under the library
// root; apply re-checks with the full rule, on-disk checks included, before
// writing anything). "" when every primary member has an heir.
func (lib *fbLib) noHeir(members []string) string {
	isMember := map[string]bool{}
	for _, m := range members {
		isMember[m] = true
	}
	rootDir := libroot.Dir()
	root := filepath.Clean(rootDir)
	for _, m := range members {
		b := lib.books[m]
		if !fbPrimary(b) || b.VersionGroupID == nil || *b.VersionGroupID == "" {
			continue
		}
		others, heir := 0, false
		for _, id := range lib.byVG[*b.VersionGroupID] {
			if isMember[id] {
				continue
			}
			others++
			o := lib.books[id]
			if o.LibraryState == nil || *o.LibraryState != "organized" {
				continue
			}
			active, under := 0, true
			for _, r := range lib.files[id] {
				if r.Missing {
					continue
				}
				active++
				if rootDir == "" || !pathutil.IsWithin(r.FilePath, root) {
					under = false
				}
			}
			if active > 0 && under {
				heir = true
				break
			}
		}
		if others > 0 && !heir {
			return fmt.Sprintf("folder-book %s is primary in version group %s and none of its %d other member(s) "+
				"can be crowned (organized, every file under the library root); retiring it would leave the real "+
				"book without a primary", m, *b.VersionGroupID, others)
		}
	}
	return ""
}

func fbFirst(s []string, n int) []string {
	if len(s) > n {
		return append(s[:n:n], fmt.Sprintf("and %d more", len(s)-n))
	}
	return s
}

// refusal checks what holds a row back: an iTunes persistent id on a
// folder-book itself or among its external ids (the ITL rebuild keys on
// book-level ids: retiring such a book would drop its track), or anyone's
// listening progress on it. Row-level ids are allowed: they stay on the
// retired book's rows and the merged-track cleanup keeps a file's only track.
//
// Listening progress is owner-resolvable (ownerOK true; owner decision
// 2026-11-05: "ignore the progress, reset them all to 0"): the owner's apply
// retires the folder-book with its progress left on it, untouched and
// recoverable, and the new books start at 0. It never blocks a plain apply.
// An iTunes id is a hard refusal and wins over progress on any member, so
// every member is checked before progress is reported.
func (f *folderBooksFixer) refusalVia(st FixerStores, lib *fbLib, store OpsStore, members []string) (kind, why string, ownerOK bool) {
	um := st.MergeUserStateStore()
	var withProgress []string
	for _, m := range members {
		b := lib.books[m]
		if b.ITunesPersistentID != nil && *b.ITunesPersistentID != "" {
			return fbSkipITunesID, fmt.Sprintf("folder-book %s carries iTunes id %s", m, *b.ITunesPersistentID), false
		}
		exts, err := store.GetExternalIDsForBook(m)
		if err != nil {
			return fbSkipUnreadable, fmt.Sprintf("external ids of %s unreadable: %v", m, err), false
		}
		for _, e := range exts {
			if e.Source == "itunes" && !e.Tombstoned {
				return fbSkipITunesID, fmt.Sprintf("folder-book %s carries iTunes external id %s", m, e.ExternalID), false
			}
		}
		if um == nil {
			return fbSkipUnreadable, "user-state store unavailable: cannot tell whether anyone listened to it", false
		}
		has, err := merge.BookHasUserProgress(um, m)
		if err != nil {
			return fbSkipUnreadable, fmt.Sprintf("listening progress of %s unreadable: %v", m, err), false
		}
		if has {
			withProgress = append(withProgress, m)
		}
	}
	if len(withProgress) > 0 {
		return fbSkipProgress, fmt.Sprintf("folder-book(s) %s have listening progress; the owner's apply leaves it on the retired "+
			"folder-book (kept, not carried) and the new books start at 0", strings.Join(withProgress, ", ")), true
	}
	return "", "", false
}

// fbDropOwn removes from lib the books rowID's own cut-off apply created
// (fbCreatedID of each group key), so the row plans as the resumed apply sees
// it. The same roots Plan grouped with (evaluate's Root, and groupRoot for a
// path on another shelf): for a mixed-shelf row commonDir of the whole set is
// a different folder, whose keys would name none of the created books.
func fbDropOwn(lib *fbLib, rowID, leadID string) map[string]bool {
	set := lib.sets[leadID]
	if set == nil {
		return nil
	}
	shelf, root := lib.fbMajority(leadID)
	ours := map[string]bool{}
	for p := range set {
		k, _, _ := fbGroupKey(p, lib.groupRoot(p, shelf, root))
		ours[fbCreatedID(rowID, leadID, k)] = true
	}
	lib.drop(ours)
	return ours
}

// planWithoutOwn plans the row (members, rowID) over a library freshly loaded
// in full and cleared of the row's own created books (fbDropOwn): what Replan
// sees under the apply's lock, and what the shared Plan library cannot show
// when a cut-off apply's book is already live and counted as a proper holder.
// The row's links are found the way a first plan finds them (no carried state).
//
// It costs a second full read and a second evaluation pass of the library for
// each such row; the pass runs on every core, and the case is a row cut off
// in the one step between the un-hide and the retire.
//
// An error means the row cannot be offered: a live book of the cut-off apply
// that the next apply would not adopt (the hidden-book check, adoptable, for
// a book already live) would make the apply refuse the row after earlier
// groups were written.
func (f *folderBooksFixer) planWithoutOwn(ctx context.Context, store OpsStore, rowID string, members []string) (repairs.Row, error) {
	lib, err := f.loadFull(store)
	if err != nil {
		return repairs.Row{}, err
	}
	ours := fbDropOwn(lib, rowID, members[0])
	ev, err := fbEvaluateAll(ctx, lib)
	if err != nil {
		return repairs.Row{}, err
	}
	for _, m := range members {
		if _, ok := ev[m]; !ok {
			return repairs.Row{}, fmt.Errorf("book %s is no longer a folder-book once its own books are set aside", m)
		}
	}
	if got := fbRowID(members); got != rowID {
		return repairs.Row{}, fmt.Errorf("row id %s is not the members' %s", rowID, got)
	}
	row := f.buildRowVia(f.p.fixerStores(ctx), lib, store, ev, members, nil)
	if !row.Applicable() && !row.OwnerApplicable {
		return row, nil
	}
	plan, ok := row.Detail.(*fbPlan)
	if !ok {
		return repairs.Row{}, fmt.Errorf("row %s carries no plan", rowID)
	}
	byID := map[string]fbGroup{}
	for _, g := range plan.Groups {
		byID[fbCreatedID(rowID, members[0], g.Key)] = g
	}
	for id := range ours {
		b, err := store.GetBookByID(id)
		if err != nil {
			return repairs.Row{}, fmt.Errorf("read %s: %w", id, err)
		}
		if b == nil || b.IsSoftDeleted() {
			continue // hidden: adoptCands decided it while the row was built
		}
		g, ok := byID[id]
		if !ok {
			return repairs.Row{}, fmt.Errorf("live book %s of the cut-off apply names no group of the re-plan", id)
		}
		prev, err := f.adoptable(store, fbCreateValue(id, g, plan.link(g.Key)))
		if err != nil {
			return repairs.Row{}, err
		}
		if prev == nil {
			return repairs.Row{}, fmt.Errorf("live book %s is not what the re-plan would create, or no un-reverted operation of this fixer created it", id)
		}
	}
	return row, nil
}

// fbEvaluateAll evaluates every book of lib that can hold a folder-book's
// files, on every core (each worker writes only its own slot; lib is read-only).
func fbEvaluateAll(ctx context.Context, lib *fbLib) (map[string]fbEval, error) {
	var ids []string
	for id, rows := range lib.files {
		if len(rows) >= fbMinFiles {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	evals := make([]fbEval, len(ids))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i := range ids {
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			evals[i] = lib.evaluate(ids[i])
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	ev := map[string]fbEval{}
	for _, e := range evals {
		if e.Tier != "" {
			ev[e.ID] = e
		}
	}
	return ev, nil
}

// Replan re-reads only the row's neighbourhood (loadPartial) and rebuilds it.
func (f *folderBooksFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	var st fbState
	if err := json.Unmarshal(planned.State, &st); err != nil || len(st.Members) == 0 {
		return repairs.Row{}, fmt.Errorf("%s: row %s carries no members", fbFixerID, planned.RowID)
	}
	store, hist, err := f.storeVia(f.p.fixerStores(ctx))
	if err != nil {
		return repairs.Row{}, err
	}
	var targets []string
	for _, l := range st.Links {
		targets = append(targets, l.Target)
	}
	lib, err := f.loadPartial(store, hist, st.Members, targets...)
	if err != nil {
		return repairs.Row{}, err
	}
	// The books this row's own cut-off apply created are not holders: the
	// resumed apply extends them (applyGroup), so the row must re-plan as it
	// was planned.
	fbDropOwn(lib, planned.RowID, st.Members[0])
	gone := func(why string) repairs.Row {
		r := planned
		r.Fingerprint, r.Detail = "changed:"+why, nil
		r.Skipped, r.SkipReason = fbSkipUnreadable, why
		return r
	}
	ev := map[string]fbEval{}
	for id := range lib.books {
		if e := lib.evaluate(id); e.Tier != "" {
			ev[id] = e
		}
	}
	key := ""
	for _, m := range st.Members {
		if _, live := lib.books[m]; !live {
			return gone(fmt.Sprintf("folder-book %s is no longer live", m)), nil
		}
		if _, ok := ev[m]; !ok {
			return gone(fmt.Sprintf("book %s is no longer a folder-book", m)), nil
		}
		k := fbSetKey(lib.sets[m])
		if key == "" {
			key = k
		} else if k != key {
			return gone("the folder-books no longer share one file set"), nil
		}
	}
	members := append([]string(nil), st.Members...)
	for id := range ev {
		if !contains(members, id) && fbSetKey(lib.sets[id]) == key {
			members = append(members, id)
		}
	}
	sort.Strings(members)
	if fbRowID(members) != planned.RowID {
		return gone("another folder-book with this file set now sorts first"), nil
	}
	return f.buildRowVia(f.p.fixerStores(ctx), lib, store, ev, members, &st), nil
}

// Writes implements repairs.Fixer: the journal steps and SupersedeChanges (operations), and through its
// store the book it creates with its credits (CreateBook, SetBookAuthors:
// authors) and the book_file rows it creates and moves (CreateBookFile,
// ModifyBookFile: book_files).
func (f *folderBooksFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.BookFiles, bookres.Authors, bookres.Operations}
}

// Apply writes one row under the merge lock: elect each version group's heir
// (refusing the row before any write when one cannot be elected), create each
// orphan group's book, hand primacy to the heir, then retire every
// folder-book.
func (f *folderBooksFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	st := f.p.fixerStores(ctx)
	store, _, err := f.storeVia(st)
	if err != nil {
		return err
	}
	// The lock is process-wide: an outside holder (a dedup merge) may keep
	// it past the scan stand-down lease, so the wait renews the lease and
	// refuses the row (ErrStandDownLost, nothing written) if it lapses.
	if err := w.LockWaiting(ctx, "the merge lock", merge.LockMergeRMW, merge.UnlockMergeRMW); err != nil {
		return err
	}
	defer merge.UnlockMergeRMW()
	locked, err := f.Replan(ctx, nil, fresh, nil)
	if err != nil {
		return err
	}
	// A row held back from a plain apply is written only for the owner's own
	// click: the engine put the marker on ctx for exactly this row, and the
	// plan under the lock still offers it to the owner. Fails closed: a plain
	// apply carries no marker.
	ownerRow := repairs.OwnerApplyFor(ctx, locked.RowID) && locked.OwnerApplicable
	if locked.Fingerprint != fresh.Fingerprint || (!locked.Applicable() && !ownerRow) {
		why := locked.Reason
		if !locked.Applicable() {
			why = locked.SkipReason
		}
		return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrChangedSincePlan, why)
	}
	plan, ok := locked.Detail.(*fbPlan)
	if !ok {
		return fmt.Errorf("%s: row %s carries no plan", fbFixerID, locked.RowID)
	}
	if len(plan.Links) > 0 && !ownerRow {
		// A version link is the owner's alone (Q2): a plain apply never joins a group.
		return fmt.Errorf("%w: under the merge lock: the row links new books into version groups and needs the owner's apply",
			repairs.ErrChangedSincePlan)
	}
	for _, g := range plan.Groups {
		if why, err := f.dupNow(store, plan.Members, fbCreatedID(locked.RowID, plan.Members[0], g.Key), g, plan.link(g.Key)); err != nil {
			return err
		} else if why != "" {
			return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrChangedSincePlan, why)
		}
	}
	heirs, err := f.electHeirs(ctx, store, plan.Members, nil)
	if err != nil {
		return err // nothing written yet
	}
	var steps int
	partial := func(err error) error {
		if steps == 0 {
			return err
		}
		return fmt.Errorf("%w: after %d step(s): %w", repairs.ErrPartiallyApplied, steps, err)
	}
	for _, g := range plan.Groups {
		if err := ctx.Err(); err != nil {
			return partial(err)
		}
		if lk := plan.link(g.Key); lk != nil {
			did, err := f.joinTarget(store, w, g, *lk)
			steps += did
			if err != nil {
				return partial(err)
			}
		}
		did, err := f.applyGroup(store, w, plan, locked.RowID, g)
		steps += did
		if err != nil {
			return partial(err)
		}
	}
	gids := make([]string, 0, len(heirs))
	for gid := range heirs {
		gids = append(gids, gid)
	}
	sort.Strings(gids)
	for _, gid := range gids {
		// No iTunes guard: the owner cleared this fixer for the rows of
		// books under books/itunes/** (2026-10-01; see handOff).
		did, err := f.handOffVia(st, store, w, plan.Members, gid, heirs[gid], nil)
		steps += did
		if err != nil {
			return partial(err)
		}
	}
	for _, m := range plan.Members {
		if err := ctx.Err(); err != nil {
			return partial(err)
		}
		did, err := f.retire(store, w, m)
		steps += did
		if err != nil {
			return partial(err)
		}
	}
	return nil
}

// electHeirs elects, for every version group in which a folder-book of the
// row is primary, the member that takes over: versionprimary's own election
// (Elect) over the group's OTHER members, with their on-disk signals. A group
// with no other live member needs no heir. A held election refuses the row.
// notHeir, when set, keeps a member out of the election (the duplicate-copies
// fixer never crowns an iTunes copy); nil lets every other member stand.
func (f *folderBooksFixer) electHeirs(ctx context.Context, store OpsStore, members []string, notHeir func(id string) bool) (map[string]string, error) {
	vps := f.p.fixerStores(ctx).VersionPrimaryStore()
	heirs := map[string]string{}
	for _, m := range members {
		b, err := store.GetBookByID(m)
		if err != nil || b == nil {
			return nil, fmt.Errorf("%w: read folder-book %s: %v", repairs.ErrChangedSincePlan, m, err)
		}
		primary := b.IsPrimaryVersion == nil || *b.IsPrimaryVersion
		if !primary || b.VersionGroupID == nil || *b.VersionGroupID == "" {
			continue
		}
		gid := *b.VersionGroupID
		if _, done := heirs[gid]; done {
			continue
		}
		group, err := store.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, fmt.Errorf("read version group %s: %w", gid, err)
		}
		var others []database.Book
		for i := range group {
			if !contains(members, group[i].ID) && !group[i].IsSoftDeleted() && (notHeir == nil || !notHeir(group[i].ID)) {
				others = append(others, group[i])
			}
		}
		if len(others) == 0 {
			continue
		}
		if vps == nil {
			return nil, errors.New("version-primary store unavailable: cannot elect the group's heir")
		}
		loader := versionprimary.Loader{Files: store, Chapters: vps, RootDir: libroot.Dir()}
		alive := func(id string) bool { return !contains(members, id) }
		ms, err := loader.LoadMembers(ctx, others, alive)
		if err != nil {
			return nil, fmt.Errorf("signals of version group %s: %w", gid, err)
		}
		d := versionprimary.Elect(ms)
		if d.Kind == versionprimary.DecisionHeld || d.WinnerID == "" {
			return nil, fmt.Errorf("%w: version group %s has no member to crown in place of folder-book %s (%s)",
				repairs.ErrChangedSincePlan, gid, m, d.Reason)
		}
		heirs[gid] = d.WinnerID
	}
	return heirs, nil
}

// handOff demotes every primary folder-book of the row in group gid and
// crowns heir, BEFORE any of them is soft-deleted, so the group is never
// without a primary. The demotes are journaled (OldValue "true") before Crown
// writes and the hand-off notes after: the revert of a demote re-crowns the
// folder-book (versionprimary.Crown), which also demotes the heir.
//
// mayWrite, when set, is the crown's versionprimary.Env.MayWrite: asked under
// the group lock about every member the crown would write, before any write
// (versionprimary.CrownEnv). The duplicate-copies fixer passes
// itunesguard.MayWrite. The folder-books fixer passes nil: the owner cleared
// it (2026-10-01, repairs.ITunesDatabaseOnly) to write the database rows of
// books under books/itunes/**, primary flags included.
func (f *folderBooksFixer) handOffVia(st FixerStores, store OpsStore, w *repairs.Writer, members []string, gid, heir string, mayWrite func(*database.Book) error) (int, error) {
	vps := st.VersionPrimaryStore()
	if vps == nil {
		return 0, errors.New("version-primary store unavailable")
	}
	var demoted []string
	var steps []repairs.BookStep
	for _, m := range members {
		b, err := store.GetBookByID(m)
		if err != nil || b == nil {
			return 0, fmt.Errorf("read folder-book %s: %v", m, err)
		}
		if b.VersionGroupID == nil || *b.VersionGroupID != gid || (b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion) {
			continue
		}
		demoted = append(demoted, m)
		steps = append(steps, repairs.BookStep{BookID: m, Entry: repairs.UndoEntry{
			ChangeType: undo.ChangeTypeBookPrimaryDemote, Field: "is_primary_version", Old: "true", New: "false"}})
	}
	if len(demoted) == 0 {
		return 0, nil
	}
	// The demote rows are journaled before the crown writes (a crash after
	// the write must still leave them), and every row whose demote the crown
	// did not make is voided after it (repairs.Writer.JournalSteps): a crown
	// the iTunes guard refused, or one that found the heir changed, writes
	// nothing, and a member it skipped keeps its flag. Crash window: a crash
	// between the rows and the crown leaves them live with nothing written;
	// their revert re-crowns a folder-book that is still primary, a no-op
	// for its flag.
	var res versionprimary.HandoffResult
	err := w.JournalSteps(steps, func() ([]bool, error) {
		var cerr error
		res, cerr = versionprimary.CrownEnv(fragEnsureStore{OpsStore: store, chapters: vps}, gid, heir, versionprimary.Env{MayWrite: mayWrite})
		done := make([]bool, len(demoted))
		for i, m := range demoted {
			done[i] = wroteFalseOf(res, m)
		}
		return done, cerr
	})
	wrote := 0
	if len(res.Writes) > 0 {
		wrote = 1
	}
	if err != nil {
		return wrote, fmt.Errorf("crown %s in group %s: %w", heir, gid, err)
	}
	if res.PrimaryID != heir {
		return wrote, fmt.Errorf("crown in group %s left %q primary, not %s", gid, res.PrimaryID, heir)
	}
	// The hand-off note is evidence the group's flags changed, so it is
	// written only once Crown has (undo.ChangeTypeBookPrimaryHandoff). It
	// says whether Crown wrote the heir's true or found it already there
	// (undo.HandOffNoteValue): the revert never demotes a heir whose true
	// predates the operation.
	note := undo.HandOffNoteValue(heir, res.WrotePrimary())
	for _, m := range demoted {
		if !wroteFalseOf(res, m) {
			continue // its demote row was voided: the crown never wrote it
		}
		if err := w.Journal(m, undo.ChangeTypeBookPrimaryHandoff, "version_group_id", note, gid); err != nil {
			return 1, err
		}
	}
	return 1, nil
}

// kept for the fixer's tests, which call it with no shell
func (f *folderBooksFixer) handOff(store OpsStore, w *repairs.Writer, members []string, gid, heir string, mayWrite func(*database.Book) error) (int, error) {
	return f.handOffVia(f.p.fixerStores(context.Background()), store, w, members, gid, heir, mayWrite)
}

// wroteFalseOf reports whether the hand-off res demoted id (wrote its
// explicit false).
func wroteFalseOf(res versionprimary.HandoffResult, id string) bool {
	for _, fw := range res.Writes {
		if fw.BookID == id && !fw.Primary {
			return true
		}
	}
	return false
}

// dupNow re-checks, under the merge lock, that no live book other than the
// row's own (members, ours) already is group g's work: a live book at the
// group's folder or at the created file_path (LiveBookIDsAtPath), or one with
// its title (fbNorm equality) whose author is the group's or none, or any
// author when the group has none, matched symmetrically with the plan's
// lib.titles check. Two rows of one apply creating "Dune" meet here, and so
// does a book created after the plan.
//
// Candidates come from titles (titleIndex, current for the library
// generation under the lock; an earlier row's created book is in it, its
// un-hide having moved the generation) and, for an authored group, the
// author's books; each is re-read by id.
// It does not page a substring search: SearchBooksFiltered ranks the whole
// library per page and matches authors and narrators too, so a short title
// ("It") meant hundreds of full scans under the lock, and its raw-substring
// candidates missed fbNorm-equal titles spelled with other punctuation.
func (f *folderBooksFixer) dupNow(store OpsStore, members []string, ours string, g fbGroup, lk *fbLink) (string, error) {
	skip := func(id string) bool { return id == ours || contains(members, id) }
	// The book a link names, or any member of the group it joins (the target
	// once minted, or a sibling version), is the work the new book is a
	// version of: the match the link resolves, not a duplicate.
	linked := func(id string, vg *string) bool {
		if lk == nil {
			return false
		}
		if id == lk.Target {
			return true
		}
		return vg != nil && strings.TrimSpace(*vg) != "" && strings.TrimSpace(*vg) == lk.GroupID()
	}
	for _, at := range []string{g.Dir, g.Path} {
		if at == "" {
			continue
		}
		ids, err := store.LiveBookIDsAtPath(at)
		if err != nil {
			return "", fmt.Errorf("live books at %s: %w", at, err)
		}
		for _, id := range ids {
			if !skip(id) {
				return fmt.Sprintf("%q: book %s already sits at %s", g.Title, id, at), nil
			}
		}
	}
	want := fbCoreKey(g.Title)
	if g.AuthorID != nil {
		books, err := store.GetBooksByAuthorIDWithRoleCore(*g.AuthorID)
		if err != nil {
			return "", fmt.Errorf("books of author %d: %w", *g.AuthorID, err)
		}
		for i := range books {
			b := books[i]
			if b.IsSoftDeleted() || skip(b.ID) || fbCoreKey(b.Title) != want || linked(b.ID, b.VersionGroupID) {
				continue
			}
			return fmt.Sprintf("%q is already book %s", g.Title, b.ID), nil
		}
	}
	seen := map[string]bool{}
	titles, err := f.titleIndex(store, want) // lazily: the checks above refuse without it
	if err != nil {
		return "", err
	}
	for _, id := range titles {
		if seen[id] || skip(id) {
			continue
		}
		seen[id] = true
		b, err := store.GetBookByID(id)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", id, err)
		}
		// Re-checked: the index is a snapshot, and the row may have been
		// hidden or retitled by a writer the merge lock does not exclude.
		if b == nil || b.IsSoftDeleted() || fbCoreKey(b.Title) != want {
			continue
		}
		if g.AuthorID != nil && b.AuthorID != nil && *b.AuthorID != *g.AuthorID {
			continue
		}
		if linked(b.ID, b.VersionGroupID) {
			continue
		}
		return fmt.Sprintf("%q is already book %s", g.Title, b.ID), nil
	}
	return "", nil
}

// fbAdoptCand is a path whose only other holder is the hidden book this row's
// own earlier apply created (fbCreatedID): adoptable when that apply's journal
// says it created exactly the book this plan would.
type fbAdoptCand struct{ id, key, path string }

// fbJoinField is the field name of a repair_version_group_join row.
const fbJoinField = "version_group_id"

// fbGroupOf is b's version group, trimmed; "" for none.
func fbGroupOf(vg *string) string {
	if vg == nil {
		return ""
	}
	return strings.TrimSpace(*vg)
}

// fbMintID is the id of the version group an owner apply of row rowID makes
// for the ungrouped link target: a ULID carrying the target's timestamp, its
// entropy taken from the row and the target, so a resumed apply, a re-plan and
// an adopting operation all name the same group.
func fbMintID(rowID, target string) string {
	var ms uint64
	if u, err := ulid.Parse(target); err == nil {
		ms = u.Time()
	}
	h := sha256.Sum256([]byte(rowID + "\x00mint\x00" + target))
	id, err := ulid.New(ms, bytes.NewReader(h[:]))
	if err != nil {
		return "fbg" + hex.EncodeToString(h[:12]) // unreachable: 32 bytes of entropy
	}
	return id.String()
}

// fbPlanLink decides whether orphan group g, whose core title matches the live
// books matches, is a version of them. Strictly: the group and EVERY match
// carry the same author (an authorless group or match stays a hard duplicate,
// because the title alone does not say it is the same work). The caller has
// already required the matches to collapse to one version group or one
// ungrouped book and none of them to be a flagged folder-book.
func fbPlanLink(lib *fbLib, rowID, leadID string, g *fbGroup, matches []string) (fbLink, bool) {
	if g.AuthorID == nil || len(matches) == 0 {
		return fbLink{}, false
	}
	target := ""
	for _, id := range matches {
		b, ok := lib.books[id]
		if !ok || b.AuthorID == nil || *b.AuthorID != *g.AuthorID {
			return fbLink{}, false
		}
		if target == "" || id < target {
			target = id
		}
	}
	l := fbLink{Key: g.Key, Title: g.Title, Target: target}
	mint := fbMintID(rowID, target)
	switch vg := fbGroupOf(lib.books[target].VersionGroupID); vg {
	case "", mint:
		// No group yet, or the one an earlier cut-off apply of this row
		// minted for it: either way this apply owns the mint.
		l.Mint = mint
	default:
		l.Group = vg
	}
	return l, true
}

// fbLinkState renders link l as lib sees its target, for the fingerprint, and
// says why the link no longer holds ("" while it does): the target must still
// be a live book of the group's work, in the group the plan saw. A target in
// the group this row minted for it counts as ungrouped (a resumed apply).
func fbLinkState(lib *fbLib, g fbGroup, l fbLink) (entry, why string) {
	b, ok := lib.books[l.Target]
	if !ok {
		return fmt.Sprintf("l:%s|%s|gone", l.Key, l.Target),
			fmt.Sprintf("%q: link target %s is no longer a live book", g.Title, l.Target)
	}
	grp := fbGroupOf(b.VersionGroupID)
	if l.Mint != "" && grp == l.Mint {
		grp = ""
	}
	author := -1
	if b.AuthorID != nil {
		author = *b.AuthorID
	}
	entry = fmt.Sprintf("l:%s|%s|%s|%s|%d", l.Key, l.Target, grp, fbCoreKey(b.Title), author)
	switch {
	case fbCoreKey(b.Title) != fbCoreKey(g.Title):
		why = fmt.Sprintf("%q: link target %s is now titled %q", g.Title, l.Target, b.Title)
	case g.AuthorID == nil || b.AuthorID == nil || *b.AuthorID != *g.AuthorID:
		why = fmt.Sprintf("%q: link target %s now has another author", g.Title, l.Target)
	case grp != l.Group:
		why = fmt.Sprintf("%q: link target %s is now in version group %q, not %q", g.Title, l.Target, grp, l.Group)
	}
	return entry, why
}

// fbLinkGroupText says where link l puts the new book, for the preview.
func fbLinkGroupText(l fbLink) string {
	if l.Group != "" {
		return "in version group " + l.Group
	}
	return "in no version group: it becomes the primary of a new one"
}

// fbCreateValue is the repair_book_create value of the book created for group
// g under id (lk is its version link, nil for a plain new book).
func fbCreateValue(id string, g fbGroup, lk *fbLink) undo.RepairBookCreateValue {
	v := undo.RepairBookCreateValue{ID: id, Title: g.Title, AuthorID: g.AuthorID, FilePath: g.Path}
	if lk != nil {
		v.VersionGroupID = lk.GroupID()
	}
	return v
}

// openChanges are the rows of book id's journal that are this fixer's, of the
// given type, not reverted and not voided, newest first.
func (f *folderBooksFixer) openChanges(store OpsStore, id, changeType string) ([]*database.OperationChange, error) {
	all, err := store.GetBookChanges(id)
	if err != nil {
		return nil, fmt.Errorf("journal of book %s: %w", id, err)
	}
	var out []*database.OperationChange
	for _, c := range all {
		if c != nil && c.ChangeType == changeType && c.Source == fbFixerID && c.RevertedAt == nil && !c.Voided {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedSeq != out[j].CreatedSeq {
			return out[i].CreatedSeq > out[j].CreatedSeq
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// adoptable is the journal row of an earlier operation of THIS fixer that
// created exactly the book want (same id, title, author, file_path and
// version group) and has not been reverted: a hidden book a cut-off apply
// left is finished by the next operation only on that evidence. nil when
// nothing says so (a reverted apply, another fixer's book, a different plan).
func (f *folderBooksFixer) adoptable(store OpsStore, want undo.RepairBookCreateValue) (*database.OperationChange, error) {
	rows, err := f.openChanges(store, want.ID, undo.ChangeTypeRepairBookCreate)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	// Only the newest open row speaks for the book.
	if v, _, ok := undo.ParseRepairBookCreateValue(want.ID, rows[0].NewValue); ok && v.SameBook(want) {
		return rows[0], nil
	}
	return nil, nil
}

// openLiveCreate: book id is live and has an open repair_book_create row of
// this fixer, and the operation that journaled it: the end state of an apply
// cut off between the un-hide and the retire. A hidden one is adopted (or
// resolved) once the groups are built; a reverted create is not open.
func (f *folderBooksFixer) openLiveCreate(store OpsStore, id string) (op string, live bool, err error) {
	rows, err := f.openChanges(store, id, undo.ChangeTypeRepairBookCreate)
	if err != nil || len(rows) == 0 {
		return "", false, err
	}
	b, err := store.GetBookByID(id)
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", id, err)
	}
	if b == nil || b.IsSoftDeleted() {
		return "", false, nil
	}
	return rows[0].OperationID, true, nil
}

// supersedeOpen hands the open rows of type changeType that operation fromOp
// journaled on book id to the writer's operation (SupersedeChanges): this
// operation has journaled the same changes and owns them now. Idempotent.
func (f *folderBooksFixer) supersedeOpen(store OpsStore, w *repairs.Writer, id, changeType, fromOp string) error {
	rows, err := f.openChanges(store, id, changeType)
	if err != nil {
		return err
	}
	var ids []string
	for _, c := range rows {
		if c.OperationID == fromOp {
			ids = append(ids, c.ID)
		}
	}
	if err := w.SupersedeChanges(fromOp, ids); err != nil {
		return fmt.Errorf("hand over operation %s's %s rows on %s: %w", fromOp, changeType, id, err)
	}
	return nil
}

// joinTarget makes the link target ready for the new book to join its group:
// a target in a group needs nothing (the group is verified); an ungrouped one
// is put into the minted group as that group's explicit primary, journaled
// first (repair_version_group_join) so the revert, which hides the created
// book before it un-mints, restores the old group state exactly. A target an
// earlier cut-off operation of this fixer already minted is adopted: this
// operation journals the same join and takes over the old row.
func (f *folderBooksFixer) joinTarget(store OpsStore, w *repairs.Writer, g fbGroup, lk fbLink) (int, error) {
	stale := func(format string, a ...any) error {
		return fmt.Errorf("%w: under the merge lock: %s", repairs.ErrChangedSincePlan, fmt.Sprintf(format, a...))
	}
	if lk.Mint != "" {
		// The no-group stripe and the new group's: a book moves from none into one.
		defer versionprimary.LockGroups("", lk.Mint)()
	}
	b, err := store.GetBookByID(lk.Target)
	if err != nil {
		return 0, fmt.Errorf("read link target %s: %w", lk.Target, err)
	}
	switch {
	case b == nil || b.IsSoftDeleted():
		return 0, stale("link target %s of %q is gone", lk.Target, g.Title)
	case fbCoreKey(b.Title) != fbCoreKey(g.Title) || g.AuthorID == nil || b.AuthorID == nil || *b.AuthorID != *g.AuthorID:
		return 0, stale("link target %s is no longer the work %q", lk.Target, g.Title)
	}
	cur := fbGroupOf(b.VersionGroupID)
	if lk.Mint == "" {
		if cur != lk.Group {
			return 0, stale("link target %s is now in version group %q, not %q", lk.Target, cur, lk.Group)
		}
		return 0, nil
	}
	switch cur {
	case "":
		old := undo.StateOfBook(b)
		yes := true
		now := undo.VersionGroupState{Group: &lk.Mint, Primary: &yes}
		oldV, err := old.Encode()
		if err != nil {
			return 0, err
		}
		newV, err := now.Encode()
		if err != nil {
			return 0, err
		}
		err = w.JournalStep(lk.Target, repairs.UndoEntry{ChangeType: undo.ChangeTypeRepairVersionGroupJoin,
			Field: fbJoinField, Old: oldV, New: newV}, func() error {
			_, err := w.Modify(lk.Target, func(cb *database.Book) error {
				if err := versionprimary.CheckMembership(cb, ""); err != nil {
					return fmt.Errorf("%w: %v", repairs.ErrChangedSincePlan, err)
				}
				if !undo.StateOfBook(cb).Same(old) {
					return fmt.Errorf("%w: link target %s changed its primary flag since it was read", repairs.ErrChangedSincePlan, lk.Target)
				}
				now.Apply(cb)
				return nil
			})
			return err
		})
		if err != nil {
			return 0, fmt.Errorf("put %s into version group %s: %w", lk.Target, lk.Mint, err)
		}
		if fbCrashHook != nil {
			if err := fbCrashHook("mint", 0); err != nil {
				return 1, err
			}
		}
		return 1, nil
	case lk.Mint:
		if _, ours, err := w.JournaledValue(lk.Target, undo.ChangeTypeRepairVersionGroupJoin, fbJoinField); err != nil {
			return 0, err
		} else if ours {
			return 0, nil // this operation minted it before it was cut off
		}
		prior, err := f.openChanges(store, lk.Target, undo.ChangeTypeRepairVersionGroupJoin)
		if err != nil {
			return 0, err
		}
		for _, c := range prior {
			if _, now, derr := undo.DecodeVersionGroupJoin(c); derr == nil && now.GroupID() == lk.Mint && c.OperationID != w.OpID() {
				if err := w.Journal(lk.Target, undo.ChangeTypeRepairVersionGroupJoin, c.FieldName, c.OldValue, c.NewValue); err != nil {
					return 0, err
				}
				if err := f.supersedeOpen(store, w, lk.Target, undo.ChangeTypeRepairVersionGroupJoin, c.OperationID); err != nil {
					return 0, err
				}
				return 0, nil
			}
		}
		return 0, stale("link target %s is in version group %s, which no open operation of this fixer made", lk.Target, lk.Mint)
	default:
		return 0, stale("link target %s is now in version group %q, not none", lk.Target, cur)
	}
}

// fbMemberBooks reads the folder-books whose files a created book is built
// from; it inherits their earliest date added and their narrowest visibility.
// A member that no longer exists is nil, which both skip.
func fbMemberBooks(store OpsStore, members []string) ([]*database.Book, error) {
	books := make([]*database.Book, 0, len(members))
	for _, id := range members {
		b, err := store.GetBookByID(id)
		if err != nil {
			return nil, fmt.Errorf("read folder-book %s: %w", id, err)
		}
		books = append(books, b)
	}
	return books, nil
}

// applyGroup creates (or, on a resumed apply, finishes) one orphan group's
// book. The id is fbCreatedID's, so a cut-off run's book is found again: it
// is extended only when THIS operation journaled creating it; a book with
// that id from another operation refuses the row. Journal first: the create
// row (its NewValue the created title, author and file_path) is written
// before CreateBook, and each new book_file row (record-only) before
// CreateBookFile. The book is created soft-deleted and un-hidden as the last
// write, so a cut-off run never leaves a half-built live book.
func (f *folderBooksFixer) applyGroup(store OpsStore, w *repairs.Writer, plan *fbPlan, rowID string, g fbGroup) (int, error) {
	steps := 0
	target := fbCreatedID(rowID, plan.Members[0], g.Key)
	path := g.Path // fbCreatedPath
	if path == "" {
		return steps, fmt.Errorf("%s: group %q carries no file_path", fbFixerID, g.Title)
	}
	lk := plan.link(g.Key)
	want := fbCreateValue(target, g, lk)
	val, err := want.Encode()
	if err != nil {
		return steps, err
	}
	gid := ""
	if lk != nil {
		gid = lk.GroupID()
		// The group's stripe is held from the create to the un-hide, so no
		// reader of the group sees the new member half-made. Merge lock
		// first (Apply holds it), then this, then each book write lock; it is
		// released before the hand-off (Crown takes the stripe itself).
		defer versionprimary.LockGroups(gid)()
	}
	cur, err := store.GetBookByID(target)
	if err != nil {
		return steps, fmt.Errorf("read %s: %w", target, err)
	}
	if cur != nil {
		if lk != nil {
			if err := fbCheckJoined(cur, gid); err != nil {
				return steps, fmt.Errorf("%w: created book %s: %v", repairs.ErrChangedSincePlan, target, err)
			}
		}
		prior, ours, err := w.JournaledValue(target, undo.ChangeTypeRepairBookCreate, "book")
		if err != nil {
			return steps, err
		}
		if ours {
			// Resumed. An operation that adopted the book may have been cut
			// off before it handed over the earlier operation's row: finish it.
			if v, _, ok := undo.ParseRepairBookCreateValue(target, prior); ok && v.AdoptedFrom != "" {
				if err := f.supersedeOpen(store, w, target, undo.ChangeTypeRepairBookCreate, v.AdoptedFrom); err != nil {
					return steps, err
				}
			}
		} else {
			// A hidden book from an earlier operation: finished only when
			// that operation's un-reverted journal says it created exactly
			// this book (adoptable). Journal first, then take over its row.
			old, err := f.adoptable(store, want)
			if err != nil {
				return steps, err
			}
			if old == nil {
				return steps, fmt.Errorf("%w: book %s for %q exists and no un-reverted operation of this fixer created it",
					repairs.ErrChangedSincePlan, target, g.Title)
			}
			adopted := want
			adopted.AdoptedFrom = old.OperationID
			av, err := adopted.Encode()
			if err != nil {
				return steps, err
			}
			if err := w.Journal(target, undo.ChangeTypeRepairBookCreate, "book", "", av); err != nil {
				return steps, err
			}
			if err := f.supersedeOpen(store, w, target, undo.ChangeTypeRepairBookCreate, old.OperationID); err != nil {
				return steps, err
			}
		}
	} else {
		// The work's files came in with the row's folder-books: the new book
		// lists as added when the first of them was, not as new on
		// AudioBooth's Recently Added. Read before the journal row, so a
		// failed read leaves nothing half-written.
		members, err := fbMemberBooks(store, plan.Members)
		if err != nil {
			return steps, err
		}
		if err := w.Journal(target, undo.ChangeTypeRepairBookCreate, "book", "", val); err != nil {
			return steps, err
		}
		w.Touch()
		state := g.State
		if state == "" {
			state = plan.State
		}
		hidden := true
		at := f.now().UTC()
		nb := &database.Book{ID: target, Title: g.Title, AuthorID: g.AuthorID, FilePath: path, LibraryState: &state,
			MarkedForDeletion: &hidden, MarkedForDeletionAt: &at,
			AddedAt: database.EarliestInheritedAddedAt(members...)}
		// Hidden or explicit if any of them is: its files are theirs.
		merge.NarrowVisibility(nb, members...)
		if lk != nil {
			// A non-primary version of the link target's group, explicit.
			vg, notPrimary := gid, false
			nb.VersionGroupID, nb.IsPrimaryVersion = &vg, &notPrimary
		}
		if _, err := store.CreateBook(nb); err != nil {
			return steps, fmt.Errorf("create book %q: %w", g.Title, err)
		}
		steps++
		if fbCrashHook != nil {
			if err := fbCrashHook("book", 0); err != nil {
				return steps, err
			}
		}
	}
	if g.AuthorID != nil {
		// A direct store write the Writer cannot route, reached with no
		// journal row in front of it on a resumed apply (the book already
		// exists): renew the scan stand-down lease first.
		if err := repairs.BeatBooks(w, "author credit of "+target, target); err != nil {
			return steps, err
		}
		if err := store.SetBookAuthors(target, []database.BookAuthor{{BookID: target, AuthorID: *g.AuthorID,
			Role: "author", Position: 0}}); err != nil {
			return steps, fmt.Errorf("credit author of %s: %w", target, err)
		}
	}
	have, err := store.GetBookFiles(target)
	if err != nil {
		return steps, fmt.Errorf("rows of %s: %w", target, err)
	}
	done := map[string]bool{}
	for _, r := range have {
		done[r.FilePath] = true
	}
	for n, nf := range g.Files {
		if done[nf.Path] {
			continue
		}
		src, err := store.GetBookFileByID(nf.SrcBook, nf.SrcRow)
		if err != nil {
			return steps, fmt.Errorf("read row %s: %w", nf.SrcRow, err)
		}
		if src == nil || src.FilePath != nf.Path {
			return steps, fmt.Errorf("%w: row %s of %s no longer names %s", repairs.ErrChangedSincePlan, nf.SrcRow, nf.SrcBook, nf.Path)
		}
		row := *src
		row.ID = f.newID()
		row.BookID = target
		row.ITunesPersistentID = "" // never moved: CreateBookFile would take the id off the source row
		// The plan statted this path and found the file, whatever the source
		// row's flag said: the new row is written present.
		row.Missing = false
		row.CreatedAt, row.UpdatedAt = time.Time{}, time.Time{}
		if err := w.Journal(target, undo.ChangeTypeBookFileCreate, "book_file:"+row.ID, "", row.FilePath); err != nil {
			return steps, err
		}
		w.Touch()
		if err := store.CreateBookFile(&row); err != nil {
			return steps, fmt.Errorf("create row for %s on %s: %w", nf.Path, target, err)
		}
		steps++
		// The single-owner book_file_path key now names the hidden book's
		// row (last writer wins), and GetBookFileByPath readers do not skip
		// soft-deleted books. Hand it back to the live source row until the
		// un-hide below claims it, so it never names a hidden row while a
		// live one exists. (Teaching readers to skip hidden rows instead
		// would make the single-owner read answer "no row" for a path a live
		// book holds, the false-free answer the multi-valued reads exist to
		// prevent.)
		// ModifyBookFile with a no-op re-reads the row under its stripe and
		// re-writes it as stored (indexes included), so a concurrent writer's
		// update of the source row is never overwritten by this snapshot.
		if fbCrashHook != nil {
			if err := fbCrashHook("reindex", n+1); err != nil {
				return steps, err
			}
		}
		if again, err := store.ModifyBookFile(src.BookID, src.ID, fbKeepAt(nf.Path)); err != nil {
			if errors.Is(err, errFBRowMoved) {
				return steps, fmt.Errorf("%w: source row %s of %s %v", repairs.ErrChangedSincePlan, src.ID, src.BookID, err)
			}
			return steps, fmt.Errorf("re-index %s on its source row %s: %w", nf.Path, src.ID, err)
		} else if again == nil {
			return steps, fmt.Errorf("%w: source row %s of %s vanished", repairs.ErrChangedSincePlan, src.ID, src.BookID)
		}
		if fbCrashHook != nil {
			if err := fbCrashHook("row", n+1); err != nil {
				return steps, err
			}
		}
	}
	if err := w.Recompute(target); err != nil {
		return steps, fmt.Errorf("recompute %s: %w", target, err)
	}
	// Last: un-hide. The create row's revert hides it again.
	if _, err := w.Modify(target, func(b *database.Book) error {
		if lk != nil {
			if err := fbCheckJoined(b, gid); err != nil {
				return fmt.Errorf("%w: created book %s: %v", repairs.ErrChangedSincePlan, target, err)
			}
		}
		if !b.IsSoftDeleted() {
			return database.ErrSkipBookWrite
		}
		no := false
		b.MarkedForDeletion, b.MarkedForDeletionAt = &no, nil
		return nil
	}); err != nil && !errors.Is(err, database.ErrSkipBookWrite) {
		return steps, fmt.Errorf("un-hide %s: %w", target, err)
	}
	steps++
	// Now live, the created book's rows take the path keys (idempotent on a
	// resumed apply). The folder-books that held them retire next.
	rows, err := store.GetBookFiles(target)
	if err != nil {
		return steps, fmt.Errorf("rows of %s: %w", target, err)
	}
	for i := range rows {
		if fbCrashHook != nil {
			if err := fbCrashHook("claim", i+1); err != nil {
				return steps, err
			}
		}
		// A direct store write the Writer cannot route: renew the scan
		// stand-down lease before each, as every Writer write does.
		if err := repairs.BeatBooks(w, "path key of row "+rows[i].ID, target); err != nil {
			return steps, err
		}
		got, err := store.ModifyBookFile(target, rows[i].ID, fbKeepAt(rows[i].FilePath))
		if err != nil {
			if errors.Is(err, errFBRowMoved) {
				return steps, fmt.Errorf("%w: created row %s of %s %v", repairs.ErrChangedSincePlan, rows[i].ID, target, err)
			}
			return steps, fmt.Errorf("index %s on %s: %w", rows[i].FilePath, target, err)
		}
		if got == nil {
			return steps, fmt.Errorf("%w: created row %s of %s vanished", repairs.ErrChangedSincePlan, rows[i].ID, target)
		}
	}
	return steps, nil
}

// fbCheckJoined: b is in version group gid as an explicit non-primary member,
// what a linked book is created as and must still be when it is un-hidden.
func fbCheckJoined(b *database.Book, gid string) error {
	if err := versionprimary.CheckMembership(b, gid); err != nil {
		return err
	}
	if b.IsPrimaryVersion == nil || *b.IsPrimaryVersion {
		return fmt.Errorf("book %s is no longer a non-primary member of version group %s", b.ID, gid)
	}
	return nil
}

// errFBRowMoved: a row re-indexed by fbKeepAt no longer names its path.
var errFBRowMoved = errors.New("no longer names the expected path")

// fbKeepAt changes nothing when the row still names path: ModifyBookFile then
// re-writes the stored row and its secondary indexes, which hands the
// single-owner book_file_path key to that row. A row a writer outside the
// merge lock moved meanwhile is refused (errFBRowMoved), never re-indexed.
func fbKeepAt(path string) func(*database.BookFile) error {
	return func(bf *database.BookFile) error {
		if bf.FilePath != path {
			return fmt.Errorf("%w: names %s, not %s", errFBRowMoved, bf.FilePath, path)
		}
		return nil
	}
}

// retire hides one folder-book: a primary one not already handed off is
// demoted (a group of its own), then file_path is cleared and it is
// soft-deleted in one journaled write. Its book_file rows stay. A book already
// soft-deleted counts none.
func (f *folderBooksFixer) retire(store OpsStore, w *repairs.Writer, id string) (int, error) {
	b, err := store.GetBookByID(id)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", id, err)
	}
	if b == nil {
		return 0, fmt.Errorf("%w: folder-book %s vanished", repairs.ErrChangedSincePlan, id)
	}
	if b.IsSoftDeleted() {
		return 0, nil
	}
	if b.ITunesPersistentID != nil && *b.ITunesPersistentID != "" {
		return 0, fmt.Errorf("%w: folder-book %s now carries an iTunes id", repairs.ErrChangedSincePlan, id)
	}
	steps := 0
	if b.IsPrimaryVersion == nil || *b.IsPrimaryVersion {
		notPrimary := false
		if err := w.Step(id, undo.ChangeTypeBookPrimaryDemote, "is_primary_version", "true", "false", func() error {
			_, err := w.Modify(id, func(cur *database.Book) error {
				if cur.IsPrimaryVersion != nil && !*cur.IsPrimaryVersion {
					return database.ErrSkipBookWrite
				}
				cur.IsPrimaryVersion = &notPrimary
				return nil
			})
			return err
		}); err != nil {
			return steps, fmt.Errorf("demote %s: %w", id, err)
		}
		steps++
	}
	if b.FilePath != "" {
		if err := w.Journal(id, undo.ChangeTypeBookPathUpdate, "file_path", b.FilePath, ""); err != nil {
			return steps, err
		}
	}
	now := f.now().UTC().Truncate(time.Microsecond)
	if prev, ok, err := w.JournaledValue(id, undo.ChangeTypeBookSoftDelete, "marked_for_deletion"); err != nil {
		return steps, fmt.Errorf("read the journaled soft-delete of %s: %w", id, err)
	} else if ok {
		if t, ok := undo.ParseSoftDeleteStamp(prev); ok {
			now = t
		}
	}
	if err := w.Step(id, undo.ChangeTypeBookSoftDelete, "marked_for_deletion", "", undo.SoftDeleteStamp(now), func() error {
		_, err := w.Modify(id, func(cur *database.Book) error {
			if cur.FilePath != b.FilePath {
				return fmt.Errorf("%w: folder-book %s path changed during the retire", repairs.ErrChangedSincePlan, id)
			}
			t := true
			cur.MarkedForDeletion = &t
			cur.MarkedForDeletionAt = &now
			cur.FilePath = ""
			return nil
		})
		return err
	}); err != nil {
		return steps, fmt.Errorf("soft-delete %s: %w", id, err)
	}
	steps++
	return steps, nil
}
