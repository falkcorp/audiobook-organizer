// file: internal/plugins/maintenance/partial_copies_fixer.go
// guid: 4e7a2c93-1b58-4d06-a3f1-8c5d90e2b647

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// partialCopiesFixerID is the Repairs-lane id of the partial-download-copies
// preview.
const partialCopiesFixerID = "maintenance.partial-download-copies"

// partialCopiesWorkers is the RunItems pool of the plan. The per-copy work is
// stat, a bounded read and a head-and-tail hash on a download volume, so more
// workers only thrash the disk; every worker takes a disjoint copy and writes
// only its own rows[i].
const partialCopiesWorkers = 4

// partialCopiesDelugeTimeout is the default bound of EACH Deluge read of a plan
// or re-plan (the torrent listing, the settings read and every chunk of detail
// reads), far below the client's own 5-minute transport timeout: a Deluge that
// hangs must end as "unreachable" rows, not as a plan that never finishes. The
// bound is per read, so one stuck chunk costs only its own torrents.
const partialCopiesDelugeTimeout = 2 * time.Minute

// pcDetailChunk is how many torrents one detail read asks for. It matches the
// client's own chunk size, so a chunk here is one request there and a failure
// is attributed to exactly the torrents that were in it.
const pcDetailChunk = 50

// pcMinDurationGapSec is the least gap, in seconds, between a source file's
// measured length and its copy's that counts as the copy being short.
const pcMinDurationGapSec = 5

// pcZeroRunMin is the longest run of 0x00 bytes that audio is never taken to
// contain: the hole threshold, lowered to one torrent piece when the piece is
// shorter (see pcMinRun). A preallocated, unfinished download file has holes;
// audio does not.
const pcZeroRunMin = 1 << 20

// Classes of a row. The first two are the ones a later apply would act on
// (Skipped is empty on them unless another file of the row holds it); every
// other class is held, and is its own skip kind.
const (
	// pcClassRecopy: proven partial; the torrent has finished, the source file
	// is complete and checked on disk. The fix is a re-copy of the complete
	// file (a later PR, behind the owner's sign-off on the disk step).
	pcClassRecopy = "recopy"
	// pcClassHold: proven partial, and the source file is still incomplete. The
	// fix is database only: hand the version group's primary back to the source
	// until the torrent finishes (a later PR). Never suspected-only: a copy that
	// merely came from an unfinished file, with no byte evidence, is
	// partial_unproven.
	pcClassHold = "hold_incomplete"
	// pcClassGone: Deluge no longer knows the torrent, so nothing says whether
	// the file the copy was made from was complete.
	pcClassGone = "torrent_gone"
	// pcClassUnproven: evidence for one leg of the proof only.
	pcClassUnproven = "partial_unproven"
	// pcClassUnreachable: Deluge could not be read (not configured, refused,
	// timed out), or the chunk that held this torrent could not, so it is not
	// judged.
	pcClassUnreachable = "deluge_unreachable"
	// pcClassSourceUnverified: the copy is proven partial and the torrent is
	// finished (or the file will never be downloaded), but the complete file
	// cannot be confirmed on disk, so a re-copy would not be safe.
	pcClassSourceUnverified = "source_unverified"
	// pcClassBadHash: a book file carries a torrent hash that is not a hash.
	pcClassBadHash = "bad_torrent_hash"
	// pcClassUnverifiable: something the verdict needs is not known, so the copy
	// is neither partial nor clean: the copy file cannot be read, a scan or hash
	// of it failed, Deluge has no completion time or its state cannot be
	// trusted (Error, Checking, Moving, Allocating), the copy has no recorded
	// time, or its file record is marked missing. Unknown is never clean.
	pcClassUnverifiable = "unverifiable"
	// pcClassUnlinked: the copy (or its source) lies under the download folder
	// but no torrent in Deluge claims it and no file record names one, so there
	// is nothing to judge it against. The folder is where unfinished torrents are
	// written, so the copy may well be partial; it is listed, held.
	pcClassUnlinked = "torrent_unlinked"
	// pcClassSuperseded: the book holds file records of two downloads for one
	// track, or a missing record with a live twin: a fold-in of one download into
	// another's book. A re-copy over such a book would put a file over a row that
	// another download's file already replaced, so it is never offered; the fix
	// is to detach the superseded rows (a later PR).
	pcClassSuperseded = "superseded_detach"
)

// Skip kinds that are not classes.
const (
	pcSkipGone       = "gone"
	pcSkipRetired    = "retired"
	pcSkipNotPartial = "not_partial"
	// pcSkipSourceLink holds a row that would otherwise be applicable: its
	// source row is not known by a strong link (the organize record or the
	// organize path), so a later apply could not hand anything back to it.
	pcSkipSourceLink = "source_link_weak"
	pcSkipError      = "error"
)

// pcFlagGroupFallback flags a row whose source was found only by the version
// group (the weakest link of the added-at backfill's three).
const pcFlagGroupFallback = "group_fallback"

// pcTorrentReader is what the fixer reads from Deluge. *deluge.Client satisfies
// it. It is a field of the fixer, not a FixerStores accessor: the plan reads
// Deluge on its own and does not need the stores' width pins to move.
type pcTorrentReader interface {
	// ListTorrentsContext is the light listing of every torrent: where each one
	// lives, for discovery by path.
	ListTorrentsContext(ctx context.Context) (map[string]deluge.TorrentStatus, error)
	// DownloadLocationsContext is Deluge's own download folder setting.
	DownloadLocationsContext(ctx context.Context) (deluge.DownloadLocations, error)
	// ListTorrentDetailsContext is the per-file detail of the given torrents.
	ListTorrentDetailsContext(ctx context.Context, hashes []string) ([]deluge.TorrentDetail, error)
}

// pcDefaultTorrents is the server's own Deluge client (the one the scanner's
// unfinished-download check uses). GetClient returns a nil *Client when Deluge
// is not configured; converting that straight to the interface would make a
// non-nil interface around a nil pointer, so the nil is turned into a nil
// interface here and the caller fails closed.
func pcDefaultTorrents() pcTorrentReader {
	c := deluge.GetClient()
	if c == nil {
		return nil
	}
	return c
}

// partialCopiesFixer lists the organized copies that were made from a file of
// a torrent that had not finished downloading, and says for each whether the
// copy is partial and what would repair it. PREVIEW ONLY: it has no Apply, and
// the apply routes refuse it.
//
// WHY. Organizing copies a book's files into the library. A torrent that was
// still downloading had files on disk that were short or preallocated with
// zero bytes, and a copy of such a file is a partial book that plays as one
// (about 226 library copies, 2026-12-02; a further ~420 sit in the download
// folder with no torrent hash on any row). The scanner now skips the content
// of unfinished torrents (internal/deluge UnfinishedContentPaths); this finds
// the copies made before.
//
// WHICH COPIES. A live organized book in a version group, found through ANY of
// three legs, taken over the book and the organized_source members of its group:
//   - a live book_file row that names a torrent (DelugeHash), the copy's own or a
//     source's (an organize copies the source's rows, so the copy normally names
//     the torrent itself);
//   - a file path (or recorded Deluge original path) that lies under a torrent's
//     content path in Deluge's own listing: the hash is learned from the path;
//   - a SourceImportPath or file path under the download area: Deluge's
//     download_location and the save path of every unfinished torrent. The
//     torrent that was there has usually finished and moved, and the deluge
//     link backfill never links a copy hashed while partial, so no torrent is
//     found; such a copy is torrent_unlinked, listed and held.
//
// The source row is found as the added-at backfill finds it (its organize
// record, then its organize path; the version group alone is flagged and held).
//
// THE PROOF, per file, fail closed. A copy file is proven partial when BOTH
// hold:
//   - the time leg: the copy was made before Deluge finished the torrent, or
//     the file the copy was made from is still incomplete; and
//   - a byte leg: the copy is smaller than the size Deluge expects, or holds a
//     run of zero bytes as long as min(1 MiB, the torrent's piece length) (read
//     whenever the time leg holds, whatever the size), or its recorded original
//     hash equals its source's and the source's file hashes differently now (the
//     source changed after the copy), or the copy's recorded length is shorter
//     than its source's by more than max(5 s, 2%) (both measured: the store
//     holds a duration only when a probe measured one, so a missing duration is
//     "not measured" and proves nothing).
//
// One leg alone is partial_unproven and held. In particular a copy that is
// merely short, of a torrent Deluge says is complete and which was made after
// that completion, is never called partial on its size: tag writes change a
// file's size. A copy made from an unfinished file, with nothing in its bytes
// to show it short, is the time leg alone: partial_unproven, held, never offered
// to an apply.
//
// UNKNOWN IS NEVER CLEAN. A file whose verdict needs something that is not known
// is unverifiable (held), not clean: the copy file cannot be stat'ed, or a scan
// or hash of it failed; Deluge has no completion time (so the copy cannot be
// dated against it); the copy has no recorded time; Deluge's state for the
// torrent is Error, Checking, Moving or Allocating (its progress is not
// meaningful then); or the file record is marked missing. Any held file keeps
// the whole row from being applicable.
//
// THE COPY'S TIME. An organize copies the source's book_file row, so a copy
// file's created_at normally EQUALS its source file's: it is the time the source
// row was made, not the copy. A file time that equals the source's is therefore
// not used; the earlier of the remaining file time and the book's created_at is,
// and the evidence says which.
//
// COVERAGE IS NOT A LEG. Which of a torrent's files belong to ONE book cannot
// be told from the torrent: a population-A book is one chapter file of a folder
// that holds one book per chapter, and a flat pack holds several books at its
// top level, so "every audio file in the folder" would make each of those
// copies look short. A re-copy cannot add files either. The book's files in a
// torrent are therefore the copy's own and the source's that match it, nothing
// wider. A copy holding fewer of the source's matched files is reported in the
// evidence, and so are the further audio files the torrent lists in the same
// folder (not counted); neither is a byte leg, and neither moves the wait.
//
// WHICH FILES THE REPAIR WAITS FOR. Whether a source file is still incomplete is
// judged for the files of THIS book, not the whole torrent: a pack of several
// books in which the owner deselected the others (priority 0) does not hold this
// book's re-copy back. A file of the book that is deselected and incomplete will
// never finish, so it is source_unverified, not a wait.
//
// FOLD-INS. A book that holds file records of two different downloads for one
// track, or a missing record with a live twin, is superseded_detach: held,
// before any other class, never offered a re-copy.
//
// Whether a file is complete comes from Deluge's per-file progress when it has
// it (file_progress, a 0 to 1 fraction, one entry per file, indexed by the
// file's index), else from the torrent's own state (progress is a percentage,
// 0 to 100, with is_finished).
//
// FAILS CLOSED on Deluge. The plan reads Deluge with bounded reads: the torrent
// listing and the download-folder setting (a failure of either fails the plan,
// because two of the three discovery legs would find nothing and the copies they
// find would vanish unremarked), then the detail of the torrents found, in chunks
// of 50 each under its own deadline (a failed chunk holds only the copies of its
// torrents as deluge_unreachable). A torrent Deluge does not return from a chunk
// that answered is torrent_gone, never assumed complete; a malformed torrent hash
// holds only its own copy.
//
// NO DELUGE CONFIGURED is not a failure: there is nothing to ask and nothing to
// rerun, so a trial of the preview on a host without one must not fail. With no
// file record naming a torrent the plan is empty (and says why in its log); with
// some, those copies are held as deluge_unreachable and the log warns that the
// copies tied to a torrent only by a path or the download folder cannot be found.
// A Deluge that is configured but cannot be read does fail the plan.
//
// PATHS. Deluge may spell its paths as its own container does. Every Deluge
// path read here (each torrent's save path, which dates the content-path index
// and every file's AbsPath, download_location, and the save paths of unfinished
// torrents) is mapped to this host through the deluge_path_mappings setting
// (deluge.LocalPath / TorrentDetail.AbsPath), as the scanner's unfinished-
// download check does. With no mapping configured the paths are used as given.
// The mapper is built once per plan (with the torrent listing) and every torrent
// file's path is mapped and guarded once when its detail is read: a file path that
// is empty, absolute, holds a NUL or a ".." segment, or does not lie strictly
// below the torrent's save path is refused, counted in the plan's log and never
// stat'ed or read (TorrentDetail.AbsPath, which other callers use, has no such
// guard).
//
// Nothing is written: no row, no file, no journal. Rows read the framework's
// guards over the copy and its source (iTunes, Doctor Who, Big Finish,
// Torchwood); Battlestar Galactica is held here, as the added-at backfill does.
//
// CONCURRENCY. The per-copy evidence (stat, a zero-run scan of the copy and of
// the finished source, a head-and-tail hash) runs on a registry.RunItems pool
// of partialCopiesWorkers; each worker reads shared maps that nothing writes
// during the run and writes only its own slot. A re-plan does not repeat a scan
// or hash whose file's size and modification time are what the plan saw (the
// plan's Row.State carries them).
type partialCopiesFixer struct {
	p *Plugin
	// torrents is the Deluge reader; nil result means Deluge is not configured.
	torrents func() pcTorrentReader
	// delugeTimeout bounds each Deluge read; zero means partialCopiesDelugeTimeout.
	delugeTimeout time.Duration
	// stat answers a file's size and modification time; tests count and gate
	// its callers.
	stat func(path string) (pcStatInfo, error)
	// zeroRun scans a file for a run of zero bytes; replaceable by tests.
	zeroRun func(ctx context.Context, path string, minRun int64) (bool, error)
	// hash is filehash.BookFileHash; replaceable by tests.
	hash func(path string) (string, error)
	// pathMapper builds the Deluge-to-host path mapper from the live settings. A
	// plan or re-plan asks for it once, when it reads the torrent listing, and
	// keeps the answer for every path it maps; tests count the calls.
	pathMapper func() deluge.PathMapper
}

func newPartialCopiesFixer(p *Plugin) *partialCopiesFixer {
	return &partialCopiesFixer{p: p, torrents: pcDefaultTorrents, stat: pcStat, zeroRun: pcHasZeroRun, hash: filehash.BookFileHash,
		pathMapper: deluge.ConfiguredPathMapper}
}

var (
	_ repairs.Fixer           = (*partialCopiesFixer)(nil)
	_ repairs.NoScanStandDown = (*partialCopiesFixer)(nil)
	_ repairs.PlanOnly        = (*partialCopiesFixer)(nil)
)

func (f *partialCopiesFixer) ID() string    { return partialCopiesFixerID }
func (f *partialCopiesFixer) Title() string { return "Fix copies made from unfinished downloads" }
func (f *partialCopiesFixer) Description() string {
	return "Preview only. Organizing a book copies its files into the library. When the files belonged to a torrent " +
		"that was still downloading, the copy can be cut short or hold stretches of empty bytes, and it plays as a " +
		"broken book. This lists those copies. A copy is called partial only when two things agree: it was made " +
		"before the torrent finished (or the file it came from is still unfinished), and its bytes show it " +
		"(smaller than the size the torrent expects, a stretch of empty bytes, a source file that has changed " +
		"since, or files of the book missing from the copy). One of the two alone is listed as not proven, and held. " +
		"A proven partial copy of a still-unfinished file is listed as waiting: the fix will hand the book back to its " +
		"source until the torrent finishes. A proven partial copy of a finished torrent whose complete file checks " +
		"out on disk is listed as re-copyable: the fix will re-copy the complete file and keep the broken one aside. " +
		"Copies are found through their file records' torrent, through a path inside a torrent's folder, and through " +
		"the download folder itself; one the download folder holds that no torrent claims is listed as unlinked. " +
		"Anything that cannot be checked (a file that cannot be read, a torrent with no completion time or in an " +
		"unreliable state, a record marked missing) is listed as unverifiable, never as fine. A book holding the files " +
		"of two downloads for one track is listed as a fold-in to detach, and never offered a re-copy. Torrents Deluge " +
		"no longer knows are listed, never assumed complete. If Deluge cannot be reached every linked copy is listed as " +
		"not judged, and nothing is guessed. Nothing is written; this fixer has no Apply control yet. Doctor Who, Big " +
		"Finish, Torchwood and Battlestar Galactica books are left for the owner."
}

// Meta implements repairs.Fixer.
func (f *partialCopiesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupDuplicates,
		Rank:    7,
		Summary: "Lists organized copies made from torrents that were still downloading, and whether each can be re-copied or must wait.",
	}
}

// NoScanStandDown: the plan reads only, so a run of it never parks a library scan.
func (f *partialCopiesFixer) NoScanStandDown() bool { return true }

// PlanOnly: there is no apply path yet; the routes and the lane refuse an
// apply, and Apply refuses again itself.
func (f *partialCopiesFixer) PlanOnly() bool { return true }

// Writes implements repairs.Fixer: nothing: it is plan-only and its Apply refuses.
func (f *partialCopiesFixer) Writes() []bookres.Resource { return nil }

// Apply refuses: this release is the preview.
func (f *partialCopiesFixer) Apply(_ context.Context, _ *repairs.Writer, fresh repairs.Row) error {
	return fmt.Errorf("%s: plan-only; row %s was not applied", partialCopiesFixerID, fresh.RowID)
}

// pcStatInfo is what one stat of a file answers: its size, and its modification
// time (a re-plan skips a scan of a file whose pair is unchanged).
type pcStatInfo struct {
	Size    int64
	ModTime time.Time
}

func pcStat(path string) (pcStatInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return pcStatInfo{}, err
	}
	return pcStatInfo{Size: info.Size(), ModTime: info.ModTime()}, nil
}

// pcMinRun is the shortest run of zero bytes that counts as a hole in a file of
// this torrent: 1 MiB, or one piece when pieces are shorter (Deluge verifies by
// piece, so a span shorter than a piece cannot be unwritten data of its own).
func pcMinRun(d *deluge.TorrentDetail) int64 {
	if d != nil && d.PieceLength > 0 && d.PieceLength < pcZeroRunMin {
		return d.PieceLength
	}
	return pcZeroRunMin
}

// pcAmbiguous marks a content path that two torrents claim.
const pcAmbiguous = "!"

// pcIndex is what the torrent listing and Deluge's settings say about where
// data lives: the content path of every placeable torrent, and the download
// area. It is read once per plan and shared, read only, by every worker. A nil
// index finds nothing.
type pcIndex struct {
	// content maps a torrent's cleaned content path to its lower-case hash
	// (pcAmbiguous when two torrents claim the same path).
	content map[string]string
	// roots are the cleaned folders of the download area.
	roots map[string]bool
	// refused are the download folders that were left out of roots because they
	// hold the library root: every copy would lie "in the download folder".
	refused []string
	// unplaced counts the distinct Deluge save paths (and the download folder
	// setting) that name no place on this host once mapped: not absolute, or
	// spelled the way another operating system spells paths. A torrent saved
	// there cannot be found by its content path and its folder is not part of the
	// download area, so copies found only through them are not found.
	unplaced int
}

// pcWalk calls fn on p and then each parent of p, stopping when fn answers true.
// A relative path is never matched: it names nothing certain.
func pcWalk(p string, fn func(string) bool) {
	p = filepath.Clean(p)
	if p == "" || !filepath.IsAbs(p) {
		return
	}
	for {
		if fn(p) {
			return
		}
		parent := filepath.Dir(p)
		if parent == p {
			return
		}
		p = parent
	}
}

// hashUnder returns the hash of the torrent whose content path is p or holds p
// (the deepest one), or "".
func (ix *pcIndex) hashUnder(p string) string {
	if ix == nil || p == "" {
		return ""
	}
	out := ""
	pcWalk(p, func(q string) bool {
		if h, ok := ix.content[q]; ok {
			if h != pcAmbiguous {
				out = h
			}
			return true
		}
		return false
	})
	return out
}

// inArea reports whether p is a download folder or lies under one. A path equal
// to a root counts: a SourceImportPath is the import folder itself.
func (ix *pcIndex) inArea(p string) bool {
	if ix == nil || p == "" {
		return false
	}
	found := false
	pcWalk(p, func(q string) bool {
		if ix.roots[q] {
			found = true
		}
		return found
	})
	return found
}

// pcDeluge is what one plan (or re-plan) learned from Deluge.
type pcDeluge struct {
	ix *pcIndex
	// mapper is the path mapper of this plan, built once with the listing and
	// used for every file path of the details read after it.
	mapper deluge.PathMapper
	// byHash holds the torrents Deluge returned, by lower-case hash.
	byHash map[string]*pcTorrent
	// refusedFiles counts the torrent files whose path was refused when the
	// details were read (see pcSafeJoin).
	refusedFiles int
	// down says why Deluge could not be read at all (listing or settings);
	// "" means it answered.
	down string
	// notConfigured: down because there is no Deluge to ask. It is the one down
	// answer that does not fail a plan (see Plan).
	notConfigured bool
	// chunkDown says, per lower-case hash, why the chunk that held it could not
	// be read; only that chunk's torrents are here.
	chunkDown map[string]string
}

// pcTorrent is one torrent's detail with the path of each of its files on THIS
// host, worked out once when the detail was read. The rows read it from many
// workers and never write it.
type pcTorrent struct {
	*deluge.TorrentDetail
	// local maps a file's index to its path on this host. A file whose path was
	// refused (see pcSafeJoin) is absent: it is never stat'ed or opened.
	local map[int]string
}

// abs is the path of one of the torrent's files on this host, or false when the
// path the torrent lists for it was refused.
func (t *pcTorrent) abs(tf deluge.TorrentFile) (string, bool) {
	p, ok := t.local[tf.Index]
	return p, ok
}

// pcDotDot reports a ".." segment, split on both separators: a torrent client
// on another operating system may spell either.
func pcDotDot(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..")
}

// pcSafeJoin is the path of a torrent file on this host: the torrent's save path
// (already mapped) joined with the path the torrent lists for the file. It is the
// content-path rule of deluge.TorrentContentPath applied to a file path: the save
// path must be absolute and free of "..", the file path must be a non-empty
// relative one with no "..", no NUL and no volume or root, and the result must
// lie strictly below the save path. A torrent file list is data from a remote
// service, and the answer is stat'ed and read; one entry must not name a file
// outside its torrent's folder.
func pcSafeJoin(save, rel string) (string, bool) {
	switch {
	case save == "" || !filepath.IsAbs(save) || pcDotDot(save) || strings.ContainsRune(save, 0):
		return "", false
	case rel == "" || strings.ContainsRune(rel, 0) || pcDotDot(rel):
		return "", false
	case filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`):
		return "", false
	}
	joined := filepath.Join(save, rel)
	if !pathutil.IsUnderRoot(save, joined) {
		return "", false
	}
	return joined, true
}

// pcMapTorrent builds a torrent whose file paths are mapped to this host and
// guarded, once. The mapper is the plan's, not a fresh one per file.
func pcMapTorrent(d deluge.TorrentDetail, mapper deluge.PathMapper) (t *pcTorrent, refused int) {
	t = &pcTorrent{TorrentDetail: &d, local: make(map[int]string, len(d.Files))}
	save, _ := mapper.ToLocal(d.SavePath)
	for _, f := range d.Files {
		if p, ok := pcSafeJoin(save, f.Path); ok {
			t.local[f.Index] = p
		} else {
			refused++
		}
	}
	return t, refused
}

// pcEnv is everything one row's decision reads. Plan and Replan build it over
// the same shape: the reads differ (whole-library maps, point reads), the
// decision does not.
type pcEnv struct {
	f      *partialCopiesFixer
	reader aaReader
	// files returns a book's book_file rows, retired ones included.
	files func(bookID string) ([]database.BookFileCore, error)
	dl    pcDeluge
	// memo is the planned row's scan results (read only), reused by a re-plan
	// for a file whose size and modification time are unchanged.
	memo map[string]pcMemo
}

// pcMemo is one remembered scan or hash of one file, valid while the file's
// size and modification time are what they were.
type pcMemo struct {
	Size   int64  `json:"size"`
	Mtime  int64  `json:"mtime"`
	MinRun int64  `json:"min_run,omitempty"`
	Zero   bool   `json:"zero,omitempty"`
	Hash   string `json:"hash,omitempty"`
}

// pcRowState is a row's fixer-private State: the scans it made, keyed by a hash
// of the kind and path (no path is stored).
type pcRowState struct {
	Scans map[string]pcMemo `json:"scans,omitempty"`
}

func pcMemoKey(kind, p string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + p))
	return kind + ":" + hex.EncodeToString(sum[:8])
}

// pcRowCtx collects what one decide call scanned, for its row's State. It is
// used by one goroutine.
type pcRowCtx struct {
	fresh map[string]pcMemo
}

// pcCandidate reports whether a book is a possible partial copy: a live
// organized row in a version group.
func pcCandidate(b *database.BookCore) bool {
	return b != nil && !b.IsRetired() && b.LibraryState != nil && *b.LibraryState == "organized" &&
		b.VersionGroupID != nil && *b.VersionGroupID != ""
}

// pcLive keeps a book's live (not retired) file rows, in path order so a row
// reads the same on every run. A row marked missing is KEPT: it is a fact about
// the book that the decision has to see (a missing record is unknown, never
// clean, and a missing record beside a live twin is a fold-in).
func pcLive(rows []database.BookFileCore) []database.BookFileCore {
	out := make([]database.BookFileCore, 0, len(rows))
	for i := range rows {
		if !rows[i].Retired {
			out = append(out, rows[i])
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FilePath != out[j].FilePath {
			return out[i].FilePath < out[j].FilePath
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// pcSourceOf finds the row the copy was organized from: the added-at
// backfill's strong links (the organize record, then the organize path) and,
// failing both, the one older organized_source member of the group, reported
// as aaBasisGroup so the caller flags and holds it. The group rule is the
// added-at row's own; that function cannot be called for it without taking
// its added-date decision with it.
func pcSourceOf(r aaReader, c *database.BookCore) (string, string, error) {
	src, basis, err := aaSourceOf(r, c)
	if err != nil || src != "" {
		return src, basis, err
	}
	members, err := r.members(*c.VersionGroupID)
	if err != nil {
		return "", "", fmt.Errorf("read version group %s: %w", *c.VersionGroupID, err)
	}
	var cands []string
	for i := range members {
		m := &members[i]
		if m.ID == c.ID || m.IsRetired() || m.LibraryState == nil || *m.LibraryState != "organized_source" {
			continue
		}
		if mt, ct := m.CreatedAt, c.CreatedAt; mt == nil || ct == nil || !mt.Before(*ct) {
			continue
		}
		cands = append(cands, m.ID)
	}
	if len(cands) == 1 {
		return cands[0], aaBasisGroup, nil
	}
	return "", "", nil
}

// pcPairSource pairs each live copy file with its source file: by equal,
// non-empty original file name when both sides are unique, and by being the
// only file of each. A file with no certain partner has none.
func pcPairSource(copyFiles, srcFiles []database.BookFileCore) map[string]*database.BookFileCore {
	out := make(map[string]*database.BookFileCore, len(copyFiles))
	if len(srcFiles) == 0 {
		return out
	}
	if len(copyFiles) == 1 && len(srcFiles) == 1 {
		out[copyFiles[0].ID] = &srcFiles[0]
		return out
	}
	byName := map[string][]*database.BookFileCore{}
	for i := range srcFiles {
		if n := srcFiles[i].OriginalFilename; n != "" {
			byName[n] = append(byName[n], &srcFiles[i])
		}
	}
	copyCount := map[string]int{}
	for i := range copyFiles {
		copyCount[copyFiles[i].OriginalFilename]++
	}
	for i := range copyFiles {
		n := copyFiles[i].OriginalFilename
		if n == "" || copyCount[n] != 1 || len(byName[n]) != 1 {
			continue
		}
		out[copyFiles[i].ID] = byName[n][0]
	}
	return out
}

// pcFileVerdict is the decision about one copy file.
type pcFileVerdict int

const (
	pcFileClean pcFileVerdict = iota
	pcFileProven
	pcFileUnproven
	pcFileGone
	pcFileBadHash
	pcFileUnverifiable
	pcFileUnlinked
	pcFileDown
)

// pcFileResult is one copy file's evidence and verdict.
type pcFileResult struct {
	verdict pcFileVerdict
	// final: the verdict was reached without the legs (no torrent, a bad hash, a
	// missing record, ...), so settle leaves it alone.
	final bool
	// torrent is the (lower-case) hash, "" when the file names none.
	torrent string
	d       *pcTorrent
	// tf is the torrent file the copy file is; nil when none could be told.
	tf *deluge.TorrentFile
	// timeLeg: the copy was made before the torrent completed, or the file it
	// came from is not complete. byteLeg: the copy's own bytes are wrong.
	timeLeg, byteLeg bool
	// unverifiable lists what could not be known (in words); non-empty means the
	// file cannot be called clean.
	unverifiable []string
	// neverFinishes: the file the copy came from is incomplete and Deluge is not
	// downloading it (priority 0).
	neverFinishes bool
	// sourceIncomplete: a wanted file of the copy's book is not complete, so the
	// repair has to wait. sourceUnverified: proven partial, but the complete file
	// could not be confirmed on disk (or never arrives).
	sourceIncomplete bool
	sourceUnverified bool
	evidence         []string
	fp               []string
	name             string
}

func (r *pcFileResult) add(format string, args ...any) {
	r.evidence = append(r.evidence, r.name+": "+fmt.Sprintf(format, args...))
}

// pcUnixTime turns Deluge's Unix-seconds float (0 = unknown) into a time.
func pcUnixTime(secs float64) time.Time {
	whole := int64(secs)
	return time.Unix(whole, int64((secs-float64(whole))*1e9))
}

// pcFileProgress is Deluge's progress of one torrent file, as a 0 to 1
// fraction, and whether it can be trusted: file_progress must have one entry
// per file, the file's index must be inside it, and the value must be a
// fraction. Anything else is unknown, never a guess.
func pcFileProgress(d *deluge.TorrentDetail, tf deluge.TorrentFile) (float64, bool) {
	if len(d.FileProgress) != len(d.Files) || tf.Index < 0 || tf.Index >= len(d.FileProgress) {
		return 0, false
	}
	p := d.FileProgress[tf.Index]
	if p < 0 || p > 1 {
		return 0, false
	}
	return p, true
}

// pcFilePriority is Deluge's priority of one torrent file (0 = do not
// download), indexed by the file's own index exactly as pcFileProgress is, and
// whether it can be trusted: one entry per file, the index inside it.
func pcFilePriority(d *deluge.TorrentDetail, tf deluge.TorrentFile) (int, bool) {
	if len(d.FilePriorities) != len(d.Files) || tf.Index < 0 || tf.Index >= len(d.FilePriorities) {
		return 0, false
	}
	return d.FilePriorities[tf.Index], true
}

// pcTorrentDone is the torrent-level answer to "is every file complete".
func pcTorrentDone(d *deluge.TorrentDetail) bool { return d.IsFinished && d.Progress >= 100 }

// pcFileComplete says whether a torrent file is complete: its own progress when
// Deluge has it, else the torrent's.
func pcFileComplete(d *deluge.TorrentDetail, tf deluge.TorrentFile) bool {
	if p, ok := pcFileProgress(d, tf); ok {
		return p >= 1
	}
	return pcTorrentDone(d)
}

// pcStateCannotJudge reports a Deluge torrent state in which the progress
// figures are not meaningful: a recheck in progress, a move, an allocation, an
// error.
func pcStateCannotJudge(state string) bool {
	for _, s := range []string{"Error", "Checking", "Moving", "Allocating"} {
		if strings.EqualFold(state, s) {
			return true
		}
	}
	return false
}

// pcMatchTorrentFile finds which file of the torrent a book file is: by the
// recorded original path, else the source file's path, else a file name that
// exactly one torrent file has. The recorded original path goes stale when
// Deluge's storage is moved after an organize, which is why it is not the
// only rule. A file whose listed path was refused (pcSafeJoin) is never matched
// by a path. Nil when no rule gives one certain file.
func pcMatchTorrentFile(d *pcTorrent, origPath, srcPath, name string) (*deluge.TorrentFile, string) {
	for _, rule := range []struct{ path, why string }{{origPath, "the recorded torrent path"}, {srcPath, "the source file's path"}} {
		if rule.path == "" {
			continue
		}
		want := filepath.Clean(rule.path)
		for i := range d.Files {
			if p, ok := d.abs(d.Files[i]); ok && p == want {
				return &d.Files[i], rule.why
			}
		}
	}
	if name != "" {
		var hit *deluge.TorrentFile
		n := 0
		for i := range d.Files {
			if filepath.Base(d.Files[i].Path) == name {
				hit = &d.Files[i]
				n++
			}
		}
		if n == 1 {
			return hit, "the file name"
		}
	}
	return nil, ""
}

// pcHasZeroRun reports whether the file holds a run of at least minRun zero
// bytes. It reads the file once, in 1 MiB chunks, and stops at the first run.
func pcHasZeroRun(ctx context.Context, path string, minRun int64) (bool, error) {
	fh, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer fh.Close()
	buf := make([]byte, 1<<20)
	var run int64
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, rerr := fh.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				run = 0
				continue
			}
			if run++; run >= minRun {
				return true, nil
			}
		}
		if errors.Is(rerr, io.EOF) {
			return false, nil
		}
		if rerr != nil {
			return false, rerr
		}
	}
}

// pcCopyTime says when a copy file was made, as far as the records tell. An
// organize copies the source's row, so a file record whose created_at equals
// its source's carries the SOURCE's time and is not used; the earliest of what
// is left (the file's own, the book's) is the answer, because an earlier time
// can only make the time leg hold, never hide it. basis says which was used.
func pcCopyTime(cf database.BookFileCore, sf *database.BookFileCore, book *time.Time) (t time.Time, basis string, ok bool) {
	var fileT *time.Time
	carried := false
	if !cf.CreatedAt.IsZero() {
		if sf != nil && cf.CreatedAt.Equal(sf.CreatedAt) {
			carried = true
		} else {
			v := cf.CreatedAt
			fileT = &v
		}
	}
	switch {
	case fileT != nil && book != nil:
		if fileT.Before(*book) {
			return *fileT, "the file record", true
		}
		return *book, "the book record", true
	case fileT != nil:
		return *fileT, "the file record", true
	case book != nil && carried:
		return *book, "the book record (the file record's time is its source's)", true
	case book != nil:
		return *book, "the book record", true
	}
	return time.Time{}, "", false
}

// pcRef is how one copy file names its torrent.
type pcRef struct {
	hash     string // as stored, or the lower-case hash of the torrent whose content path holds the file
	origPath string // DelugeOriginalPath
	via      string // in words
	// area: the file is in the download area and no torrent claims it (hash is "").
	area bool
}

func (r pcRef) none() bool { return r.hash == "" && !r.area }

// refOf says how a copy file names its torrent: its own row, the source's row,
// a torrent content path that holds one of its paths, or (with no torrent) the
// download area. bookArea is true when the copy's or its source's
// SourceImportPath is in the area.
func (e *pcEnv) refOf(cf database.BookFileCore, sf *database.BookFileCore, bookArea bool) pcRef {
	if cf.DelugeHash != "" {
		return pcRef{hash: cf.DelugeHash, origPath: cf.DelugeOriginalPath, via: "its own file record"}
	}
	if sf != nil && sf.DelugeHash != "" {
		return pcRef{hash: sf.DelugeHash, origPath: sf.DelugeOriginalPath, via: "the source's file record"}
	}
	paths := []string{cf.FilePath, cf.DelugeOriginalPath}
	if sf != nil {
		paths = append(paths, sf.FilePath, sf.DelugeOriginalPath)
	}
	for _, p := range paths {
		if h := e.dl.ix.hashUnder(p); h != "" {
			return pcRef{hash: h, origPath: cf.DelugeOriginalPath, via: "a torrent's content path"}
		}
	}
	area := bookArea
	for _, p := range paths {
		area = area || e.dl.ix.inArea(p)
	}
	return pcRef{area: area}
}

// bookInArea reports whether the book's recorded import folder is in the
// download area.
func (e *pcEnv) bookInArea(b *database.BookCore) bool {
	return b != nil && b.SourceImportPath != nil && e.dl.ix.inArea(*b.SourceImportPath)
}

// pcLinks is what ties a book to Deluge, read from rows and paths alone.
type pcLinks struct {
	hashes []string
	// rowHash, pathHash and area say which legs found it.
	rowHash, pathHash, area bool
}

func (l pcLinks) found() bool { return len(l.hashes) > 0 || l.area }

// linksOf reads what ties a candidate to Deluge, over the book and every live
// organized_source member of its version group: the hashes on live rows, the
// hashes of the torrents whose content path holds one of their files, and
// whether any of their import folders or files is in the download area. It is
// the discovery leg; decide re-reads the same facts per file.
func (e *pcEnv) linksOf(c *database.BookCore) (pcLinks, error) {
	var out pcLinks
	books := []*database.BookCore{c}
	members, err := e.reader.members(*c.VersionGroupID)
	if err != nil {
		return out, fmt.Errorf("read version group %s: %w", *c.VersionGroupID, err)
	}
	for i := range members {
		m := &members[i]
		if m.ID != c.ID && !m.IsRetired() && m.LibraryState != nil && *m.LibraryState == "organized_source" {
			books = append(books, m)
		}
	}
	// The source an organize recorded (the journal's version_of) may lie outside
	// the version group. decide reads its rows, so discovery and the detail read
	// must too: a torrent named only by that source would otherwise never be
	// asked for and its copy would read as torrent_gone.
	srcID, _, serr := pcSourceOf(e.reader, c)
	if serr != nil {
		return out, serr
	}
	if srcID != "" && !slices.ContainsFunc(books, func(b *database.BookCore) bool { return b.ID == srcID }) {
		sb, berr := e.reader.book(srcID)
		if berr != nil {
			return out, fmt.Errorf("read source %s: %w", srcID, berr)
		}
		if sb != nil && !sb.IsRetired() {
			books = append(books, sb)
		}
	}
	for _, b := range books {
		if e.bookInArea(b) {
			out.area = true
		}
		rows, ferr := e.files(b.ID)
		if ferr != nil {
			return out, fmt.Errorf("read the files of %s: %w", b.ID, ferr)
		}
		for i := range rows {
			r := &rows[i]
			if r.Retired {
				continue
			}
			if r.DelugeHash != "" {
				out.hashes = append(out.hashes, r.DelugeHash)
				out.rowHash = true
			}
			for _, p := range []string{r.FilePath, r.DelugeOriginalPath} {
				if h := e.dl.ix.hashUnder(p); h != "" {
					out.hashes = append(out.hashes, h)
					out.pathHash = true
				}
				if e.dl.ix.inArea(p) {
					out.area = true
				}
			}
		}
	}
	return out, nil
}

// pcFile gathers the evidence for one copy file and decides every verdict that
// does not need the whole row; the rest is settle's, once the row's coverage and
// the wait are known. cf is the copy's row, sf its paired source row (nil when
// none), ref how it names its torrent, book the copy book's created_at.
func (e *pcEnv) pcFile(ctx context.Context, rc *pcRowCtx, cf database.BookFileCore, sf *database.BookFileCore, ref pcRef, book *time.Time) pcFileResult {
	res := pcFileResult{fp: []string{cf.ID, cf.FilePath}, name: filepath.Base(cf.FilePath)}
	finish := func(v pcFileVerdict) pcFileResult {
		res.verdict, res.final = v, true
		return res
	}

	if cf.Missing {
		res.add("the file record is marked missing, so the copy cannot be checked")
		res.fp = append(res.fp, "missing")
		return finish(pcFileUnverifiable)
	}
	if ref.hash == "" {
		res.add("this file lies under the download folder, but no torrent in Deluge claims it and no file record names one")
		res.fp = append(res.fp, "unlinked")
		return finish(pcFileUnlinked)
	}
	id, err := deluge.NormalizeTorrentID(ref.hash)
	if err != nil {
		res.add("the torrent hash %q is not a hash", logger.SanitizeLogValue(ref.hash))
		res.fp = append(res.fp, "badhash:"+ref.hash)
		return finish(pcFileBadHash)
	}
	res.torrent = id
	short := id[:8]
	if why := e.dl.chunkDown[id]; why != "" {
		res.add("Deluge could not be read for torrent %s (%s)", short, why)
		res.fp = append(res.fp, "down:"+id)
		return finish(pcFileDown)
	}
	pt := e.dl.byHash[id]
	if pt == nil {
		res.add("Deluge does not know torrent %s, so nothing says whether the file it was copied from was complete", short)
		res.fp = append(res.fp, "gone:"+id)
		return finish(pcFileGone)
	}
	d := pt.TorrentDetail
	res.d = pt
	if pcStateCannotJudge(d.State) {
		res.add("Deluge reports torrent %s in state %s, so its progress cannot be trusted", short, logger.SanitizeLogValue(d.State))
		res.fp = append(res.fp, "state:"+id+":"+strings.ToLower(d.State))
		return finish(pcFileUnverifiable)
	}
	srcPath := ""
	if sf != nil {
		srcPath = sf.FilePath
	}
	tf, via := pcMatchTorrentFile(pt, ref.origPath, srcPath, cf.OriginalFilename)
	if tf == nil {
		res.add("no file of torrent %s can be told to be this one", short)
		res.fp = append(res.fp, "nomatch:"+id)
		return finish(pcFileUnproven)
	}
	res.tf = tf

	prog, haveProg := pcFileProgress(d, *tf)
	srcIncomplete := !pcFileComplete(d, *tf)
	pri, havePri := pcFilePriority(d, *tf)
	res.neverFinishes = srcIncomplete && havePri && pri == 0

	// The time leg. The copy's own time is needed to date it against the
	// torrent's completion; without either the leg cannot be judged on a date,
	// and a file that is not itself incomplete is then unknown, not clean.
	//
	// A WANTED file that is incomplete NOW, of a torrent Deluge has a completion
	// time for, does not date the copy by itself, and neither does the copy
	// predating that time. The torrent finished once and the file has regressed
	// (rechecked, moved, re-queued, partly deleted), so whether the copy was made
	// from a whole file is unknown, and so is whether the file on disk is still the
	// one the copy came from: unverifiable, never the time leg, whatever the copy's
	// date. (A torrent that never finished has no completion time; its incomplete
	// file is the unfinished download the leg is about. A file Deluge is not
	// downloading, priority 0, is not wanted: it never finishes, and the date
	// decides as it always did.)
	timeLeg := false
	regressed := false
	copyAt, basis, haveCopyAt := pcCopyTime(cf, sf, book)
	var completed time.Time
	switch {
	case d.CompletedTime > 0 && srcIncomplete && !res.neverFinishes:
		regressed = true
		completed = pcUnixTime(d.CompletedTime)
		res.unverifiable = append(res.unverifiable, "the torrent finished once but the file is incomplete now, so what the copy was made from is unknown")
	case d.CompletedTime <= 0:
		res.unverifiable = append(res.unverifiable, "Deluge has no completion time for the torrent")
	case !haveCopyAt:
		res.unverifiable = append(res.unverifiable, "no creation time is recorded for the copy")
	default:
		completed = pcUnixTime(d.CompletedTime)
		switch {
		case copyAt.Before(completed):
			timeLeg = true
		case srcIncomplete:
			regressed = true
			res.unverifiable = append(res.unverifiable, "the torrent finished before the copy was made but the file is incomplete now, so what the copy was made from is unknown")
		}
	}
	if srcIncomplete && !regressed {
		timeLeg = true
	}
	if timeLeg {
		// A leg that holds needs no date: the unknown above no longer matters.
		res.unverifiable = nil
	}
	res.timeLeg = timeLeg

	// The byte legs. The size is one stat; the reads (zero-run, hash) are made
	// whenever the time leg holds, which is when their answer can decide, and
	// whatever the size (a file longer than expected, or of an unknown expected
	// size, can still hold a hole).
	st, serr := e.f.stat(cf.FilePath)
	sizeKnown := serr == nil
	sizeLeg := sizeKnown && tf.Size > 0 && st.Size < tf.Size
	var zeroLeg, lineageLeg bool
	var scanFail []string
	if !sizeKnown {
		scanFail = append(scanFail, "the copy cannot be read ("+pcErrKind(serr)+")")
	}
	minRun := pcMinRun(d)
	if timeLeg && sizeKnown && !sizeLeg {
		z, zerr := e.zeroScan(ctx, rc, cf.FilePath, st, minRun)
		if zerr != nil {
			scanFail = append(scanFail, "the copy could not be scanned for empty stretches ("+pcErrKind(zerr)+")")
		} else {
			zeroLeg = z
		}
	}
	// The lineage leg compares the source file as it is now with the hash the
	// organize recorded, so it needs the source file whole now: complete by
	// Deluge's account and the size Deluge expects. A file that is still being
	// written hashes differently from the one the copy came from, whatever
	// happened to the copy.
	if timeLeg && sizeKnown && !sizeLeg && !zeroLeg && sf != nil && cf.OriginalFileHash != "" &&
		cf.OriginalFileHash == sf.OriginalFileHash &&
		cf.OriginalFileHashKind == database.FileHashKindSampled && sf.OriginalFileHashKind == database.FileHashKindSampled &&
		!srcIncomplete {
		sst, sserr := e.f.stat(sf.FilePath)
		switch {
		case sserr != nil:
			scanFail = append(scanFail, "the source file cannot be read ("+pcErrKind(sserr)+")")
		case tf.Size > 0 && sst.Size != tf.Size:
			// Not whole on disk: its hash says nothing about the copy.
		default:
			now, herr := e.hashNow(rc, sf.FilePath)
			if herr != nil {
				scanFail = append(scanFail, "the source file could not be hashed ("+pcErrKind(herr)+")")
			} else {
				lineageLeg = now != cf.OriginalFileHash
			}
		}
	}
	// The recorded-duration leg. The store keeps a duration only when a probe
	// measured one (always > 0; nil is "not measured"), so "stored duration <= 0"
	// cannot be told from a copy nobody probed and is not a leg. What can be
	// told is a copy whose measured length is clearly SHORTER than its
	// source's measured length: two database reads, no file I/O. Both must be
	// measured, and the gap must exceed max(minDurationGapSec, 2% of the source).
	durationLeg := false
	var copySec, srcSec int
	if timeLeg && sf != nil {
		c, cok := cf.DurationSec()
		s, sok := sf.DurationSec()
		// A duration the store could not tell from milliseconds is not
		// comparable with one in seconds: skip the leg when either side looks
		// like one (the store repairs such a value on write; an old row may not
		// have been), rather than compare a repaired value with a raw one. That
		// test needs the file's size (DurationLooksLikeMillis answers "no" when it
		// is unknown, which is "cannot judge", not "seconds"), so a side with no
		// recorded size cannot be told from milliseconds and the leg is skipped.
		if cok && sok && cf.FileSize > 0 && sf.FileSize > 0 &&
			!database.DurationLooksLikeMillis(cf.FileSize, c) && !database.DurationLooksLikeMillis(sf.FileSize, s) &&
			s-c > max(pcMinDurationGapSec, s/50) {
			durationLeg, copySec, srcSec = true, c, s
		}
	}
	res.byteLeg = sizeLeg || zeroLeg || lineageLeg || durationLeg
	res.unverifiable = append(res.unverifiable, scanFail...)

	// Evidence, in words.
	progText := fmt.Sprintf("torrent %.0f%%", d.Progress)
	if haveProg {
		progText += fmt.Sprintf(", this file %.0f%%", prog*100)
	} else {
		progText += ", no per-file progress"
	}
	res.add("matched to a file of torrent %s by %s (found through %s); expected %d bytes; %s", short, via, ref.via, tf.Size, progText)
	if sizeKnown {
		res.add("the copy is %d bytes", st.Size)
	} else {
		res.add("the copy cannot be read (%s)", pcErrKind(serr))
	}
	switch {
	case d.CompletedTime <= 0:
		res.add("Deluge has no completion time for the torrent")
	case !haveCopyAt:
		res.add("the copy has no recorded creation time")
	default:
		res.add("the copy was made %s (from %s); the torrent finished %s",
			copyAt.UTC().Format(time.RFC3339), basis, completed.UTC().Format(time.RFC3339))
	}
	if sizeLeg {
		res.add("the copy is smaller than the torrent's file")
	}
	if zeroLeg {
		res.add("the copy holds a run of at least %d zero bytes", minRun)
	}
	if lineageLeg {
		res.add("the source file has changed since the copy was made (its hash differs from the recorded original)")
	}
	if durationLeg {
		res.add("the copy's recorded length is %d s, the source's is %d s", copySec, srcSec)
	}
	if regressed {
		res.add("the torrent has a completion time, but this file is incomplete now")
	}
	if res.neverFinishes {
		res.add("Deluge is not downloading this file (priority 0), so it will not finish")
	}
	res.fp = append(res.fp, id, fmt.Sprint(tf.Index), fmt.Sprint(tf.Size), fmt.Sprint(prog), fmt.Sprint(haveProg),
		fmt.Sprint(st.Size), fmt.Sprint(sizeKnown), fmt.Sprint(d.Progress), fmt.Sprint(d.IsFinished), fmt.Sprint(d.CompletedTime),
		fmt.Sprint(timeLeg), fmt.Sprint(regressed), fmt.Sprint(sizeLeg), fmt.Sprint(zeroLeg), fmt.Sprint(lineageLeg), fmt.Sprint(durationLeg), strings.Join(res.unverifiable, ";"),
		fmt.Sprint(pri), fmt.Sprint(havePri), basis, strings.ToLower(d.State), fmt.Sprint(minRun))
	return res
}

// zeroScan is the zero-run scan of one file, reusing the plan's answer when the
// file's size, modification time and threshold are what it saw.
func (e *pcEnv) zeroScan(ctx context.Context, rc *pcRowCtx, p string, st pcStatInfo, minRun int64) (bool, error) {
	key := pcMemoKey("zero", p)
	if m, ok := e.memo[key]; ok && m.Size == st.Size && m.Mtime == st.ModTime.UnixNano() && m.MinRun == minRun {
		rc.fresh[key] = m
		return m.Zero, nil
	}
	z, err := e.f.zeroRun(ctx, p, minRun)
	if err != nil {
		return false, err
	}
	rc.fresh[key] = pcMemo{Size: st.Size, Mtime: st.ModTime.UnixNano(), MinRun: minRun, Zero: z}
	return z, nil
}

// hashNow is the hash of one file now, reusing the plan's answer when the file's
// size and modification time are what it saw.
func (e *pcEnv) hashNow(rc *pcRowCtx, p string) (string, error) {
	st, err := e.f.stat(p)
	if err != nil {
		return "", err
	}
	key := pcMemoKey("hash", p)
	if m, ok := e.memo[key]; ok && m.Hash != "" && m.Size == st.Size && m.Mtime == st.ModTime.UnixNano() {
		rc.fresh[key] = m
		return m.Hash, nil
	}
	h, err := e.f.hash(p)
	if err != nil {
		return "", err
	}
	rc.fresh[key] = pcMemo{Size: st.Size, Mtime: st.ModTime.UnixNano(), Hash: h}
	return h, nil
}

// pcScope is what one torrent says about the files of ONE book.
type pcScope struct {
	d *pcTorrent
	// covered are the torrent file indexes the copy's live files are; want are
	// the indexes the book has: the copy's and the source's matched ones.
	covered, want map[int]bool
	// sourceFilesMissing: the source has a matched file the copy does not hold.
	// Evidence only, never a byte leg.
	sourceFilesMissing bool
	// siblings is how many more wanted audio files the torrent lists in the
	// folder the book's files share. Evidence only: a chapter-per-book folder or
	// a pack holds other books' files there.
	siblings int
	// wantedIncomplete: a file of the book is not complete and the torrent has
	// never finished (Deluge has no completion time): the copy has to wait.
	wantedIncomplete bool
	// wantedRegressed: a file of the book is not complete although Deluge has a
	// completion time for the torrent. The torrent finished once and a file has
	// regressed, so waiting for it is not the answer and the finished file cannot
	// be relied on: the row is source_unverified, never hold_incomplete.
	wantedRegressed bool
}

// pcCommonDir is the deepest folder that holds every given torrent-relative
// path ("." when they share none).
func pcCommonDir(paths []string) string {
	var common []string
	for i, p := range paths {
		parts := strings.Split(path.Dir(p), "/")
		if path.Dir(p) == "." {
			parts = nil
		}
		if i == 0 {
			common = parts
			continue
		}
		n := 0
		for n < len(common) && n < len(parts) && common[n] == parts[n] {
			n++
		}
		common = common[:n]
	}
	if len(common) == 0 {
		return "."
	}
	return strings.Join(common, "/")
}

// scopes works out, per torrent the copy's files name, which files the book
// should have and whether the copy has them all, and whether any wanted file is
// still incomplete.
func (e *pcEnv) scopes(rs []pcFileResult, srcFiles []database.BookFileCore) map[string]*pcScope {
	out := map[string]*pcScope{}
	for i := range rs {
		r := &rs[i]
		if r.d == nil || r.tf == nil {
			continue
		}
		s := out[r.torrent]
		if s == nil {
			s = &pcScope{d: r.d, covered: map[int]bool{}, want: map[int]bool{}}
			out[r.torrent] = s
		}
		s.covered[r.tf.Index] = true
		s.want[r.tf.Index] = true
	}
	audio := deluge.AudioExtensions()
	for id, s := range out {
		for j := range srcFiles {
			sf := &srcFiles[j]
			if sf.Retired || sf.Missing {
				continue
			}
			if sf.DelugeHash != "" && strings.ToLower(sf.DelugeHash) != id {
				continue
			}
			if tf, _ := pcMatchTorrentFile(s.d, sf.DelugeOriginalPath, sf.FilePath, sf.OriginalFilename); tf != nil {
				s.want[tf.Index] = true
			}
		}
		var anchors []string
		for i := range s.d.Files {
			if s.want[s.d.Files[i].Index] {
				anchors = append(anchors, s.d.Files[i].Path)
			}
		}
		// The folder the book's files share names the torrent's other audio
		// files. They are counted for the evidence only.
		if scope := pcCommonDir(anchors); scope != "." {
			for i := range s.d.Files {
				f := s.d.Files[i]
				if s.want[f.Index] || !strings.HasPrefix(f.Path, scope+"/") || !audio.MatchPath(f.Path) {
					continue
				}
				if pri, ok := pcFilePriority(s.d.TorrentDetail, f); ok && pri == 0 {
					continue
				}
				s.siblings++
			}
		}
		for idx := range s.want {
			if !s.covered[idx] {
				s.sourceFilesMissing = true
			}
		}
		for i := range s.d.Files {
			f := s.d.Files[i]
			if !s.want[f.Index] {
				continue
			}
			if pri, ok := pcFilePriority(s.d.TorrentDetail, f); ok && pri == 0 {
				continue
			}
			if !pcFileComplete(s.d.TorrentDetail, f) {
				if s.d.CompletedTime > 0 {
					s.wantedRegressed = true
				} else {
					s.wantedIncomplete = true
				}
			}
		}
	}
	return out
}

// settle turns a file's evidence into its verdict, once the row's wait is
// known.
func (e *pcEnv) settle(ctx context.Context, rc *pcRowCtx, r *pcFileResult, s *pcScope) {
	if r.final {
		return
	}
	regressed := false
	if s != nil {
		r.sourceIncomplete = s.wantedIncomplete
		regressed = s.wantedRegressed
	}
	byteLeg := r.byteLeg
	switch {
	case len(r.unverifiable) > 0:
		// Something about this file could not be read or dated. That outranks a
		// leg found from the other evidence: a file that could not be fully
		// checked is held, never offered a re-copy on part of its evidence.
		r.verdict = pcFileUnverifiable
	case r.timeLeg && byteLeg:
		r.verdict = pcFileProven
		switch {
		case r.neverFinishes:
			r.sourceUnverified = true
		case regressed:
			// The torrent finished once and a file of this book is incomplete now:
			// not a wait (the torrent is not unfinished) and not a file to re-copy
			// from (it is not the one the copy came from).
			r.sourceUnverified = true
			r.add("the torrent finished once, but a file of this book is incomplete now, so the finished file cannot be relied on")
		case !r.sourceIncomplete:
			r.sourceUnverified = !e.sourceOK(ctx, rc, r)
		}
	case byteLeg || r.timeLeg:
		// One leg alone: either the bytes look wrong but the copy was made after
		// the file was complete, or the copy predates the torrent's completion (or
		// came from an unfinished file) and its bytes show nothing wrong. Held, not
		// judged.
		r.verdict = pcFileUnproven
	default:
		r.verdict = pcFileClean
	}
	r.fp = append(r.fp, fmt.Sprint(r.sourceIncomplete), fmt.Sprint(r.sourceUnverified), fmt.Sprint(r.neverFinishes))
}

// sourceOK confirms the complete file on disk: it exists, has the size the
// torrent expects, and holds no run of zero bytes. The answer is recorded in
// the evidence.
func (e *pcEnv) sourceOK(ctx context.Context, rc *pcRowCtx, r *pcFileResult) bool {
	want := r.tf.Size
	p, ok := r.d.abs(*r.tf)
	if !ok {
		// The path the torrent lists for the file was refused when its detail was
		// read (pcSafeJoin): it is not looked for, so nothing outside the torrent's
		// folder is stat'ed or read.
		r.evidence = append(r.evidence, fmt.Sprintf("%s: the torrent lists this file at a path that is not inside its own folder, so the finished file is not looked for", filepath.Base(r.tf.Path)))
		return false
	}
	name := filepath.Base(p)
	st, err := e.f.stat(p)
	switch {
	case err != nil:
		r.evidence = append(r.evidence, fmt.Sprintf("%s: the finished file cannot be read at the torrent's path (%s)", name, pcErrKind(err)))
		return false
	case st.Size != want:
		r.evidence = append(r.evidence, fmt.Sprintf("%s: the finished file is %d bytes, not the %d the torrent expects", name, st.Size, want))
		return false
	}
	z, zerr := e.zeroScan(ctx, rc, p, st, pcMinRun(r.d.TorrentDetail))
	switch {
	case zerr != nil:
		r.evidence = append(r.evidence, fmt.Sprintf("%s: the finished file could not be scanned (%s)", name, pcErrKind(zerr)))
		return false
	case z:
		r.evidence = append(r.evidence, fmt.Sprintf("%s: the finished file holds a run of zero bytes", name))
		return false
	}
	r.evidence = append(r.evidence, fmt.Sprintf("%s: the finished file is complete on disk (%d bytes, no empty stretch)", name, st.Size))
	return true
}

// pcErrKind names an error without its text (a path would reach the lane).
func pcErrKind(err error) string {
	switch {
	case err == nil:
		return "no error"
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	}
	return "read error"
}

func pcFingerprint(r repairs.Row, parts []string) string {
	sum := sha256.Sum256([]byte(r.RowID + "\n" + r.Class + "\n" + r.Skipped + "\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])[:32]
}

// pcSameTrack reports whether two file rows are one track of the book: the same
// original file name, the same recorded torrent path, or the same disc and
// track number.
func pcSameTrack(a, b *database.BookFileCore) bool {
	switch {
	case a.OriginalFilename != "" && a.OriginalFilename == b.OriginalFilename:
		return true
	case a.DelugeOriginalPath != "" && a.DelugeOriginalPath == b.DelugeOriginalPath:
		return true
	case a.TrackNumber > 0 && a.TrackNumber == b.TrackNumber && a.DiscNumber == b.DiscNumber:
		return true
	}
	return false
}

// pcDownloadOf names the download a file row came from: its torrent hash, else
// the folder of its recorded torrent path; "" when it records neither.
func pcDownloadOf(f *database.BookFileCore) string {
	if f.DelugeHash != "" {
		return "h:" + strings.ToLower(f.DelugeHash)
	}
	if f.DelugeOriginalPath != "" {
		return "d:" + path.Dir(filepath.ToSlash(f.DelugeOriginalPath))
	}
	return ""
}

// pcFoldIn says whether a book's live file rows show another download folded
// into it, and why in words: a missing record that has a live twin (the track is
// there, under another record), or two live records of one track that come from
// different downloads. "" when neither.
func pcFoldIn(rows []database.BookFileCore) []string {
	var out []string
	for i := range rows {
		a := &rows[i]
		for j := range rows {
			b := &rows[j]
			if i == j || !pcSameTrack(a, b) {
				continue
			}
			switch {
			case a.Missing && !b.Missing:
				out = append(out, "a file record marked missing has a live twin for the same track")
			case !a.Missing && !b.Missing && i < j:
				da, db := pcDownloadOf(a), pcDownloadOf(b)
				if da != "" && db != "" && da != db {
					out = append(out, "two live file records of one track come from different downloads")
				}
			}
		}
	}
	if len(out) > 1 {
		// One sentence per kind is enough: the rows are the evidence's subject, not
		// its count.
		seen := map[string]bool{}
		uniq := out[:0]
		for _, s := range out {
			if !seen[s] {
				seen[s] = true
				uniq = append(uniq, s)
			}
		}
		out = uniq
	}
	return out
}

// pcHeldOrder is the order in which a row's held verdicts name it: what a
// reader should look at first.
var pcHeldOrder = []struct {
	v     pcFileVerdict
	class string
	what  string
}{
	{pcFileDown, pcClassUnreachable, "could not be read from Deluge"},
	{pcFileUnverifiable, pcClassUnverifiable, "cannot be checked (a file that cannot be read, no completion or creation time, an unreliable torrent state, or a record marked missing)"},
	{pcFileGone, pcClassGone, "belong to a torrent Deluge no longer knows"},
	{pcFileUnproven, pcClassUnproven, "show one sign of a partial copy but not both (made before the torrent finished or from an unfinished file, and bytes that are wrong)"},
	{pcFileUnlinked, pcClassUnlinked, "lie under the download folder with no torrent claiming them"},
	{pcFileBadHash, pcClassBadHash, "name a torrent hash that is not a hash"},
}

// pcAggregate folds a copy's file verdicts into one class and a sentence ("" =
// not a row), and names the first held verdict among files that are not proven,
// which keeps a proven row from being applicable while any file of it is not
// known. The order is the order of what the owner has to act on first: a proven
// partial file decides the row.
func pcAggregate(rs []pcFileResult) (class, why, heldClass, heldWhy string) {
	count := func(v pcFileVerdict) int {
		n := 0
		for i := range rs {
			if rs[i].verdict == v {
				n++
			}
		}
		return n
	}
	for _, h := range pcHeldOrder {
		if n := count(h.v); n > 0 {
			heldClass = h.class
			heldWhy = fmt.Sprintf("%d of %d file(s) %s", n, len(rs), h.what)
			break
		}
	}
	proven := count(pcFileProven)
	waiting, unverified := 0, 0
	for i := range rs {
		if rs[i].verdict == pcFileProven {
			if rs[i].sourceIncomplete {
				waiting++
			} else if rs[i].sourceUnverified {
				unverified++
			}
		}
	}
	switch {
	case proven > 0 && waiting > 0:
		return pcClassHold, fmt.Sprintf("%d of %d torrent file(s) were copied before they were complete and the torrent has not finished; the copy should wait", proven, len(rs)), heldClass, heldWhy
	case proven > 0 && unverified > 0:
		return pcClassSourceUnverified, fmt.Sprintf("%d of %d torrent file(s) were copied partial, but the complete file cannot be confirmed on disk or will not arrive", proven, len(rs)), heldClass, heldWhy
	case proven > 0:
		return pcClassRecopy, fmt.Sprintf("%d of %d torrent file(s) were copied partial; the torrent has finished and the complete file checks out on disk", proven, len(rs)), heldClass, heldWhy
	case heldClass != "":
		return heldClass, heldWhy, "", ""
	}
	return "", "", "", ""
}

// decide judges one copy. The bool is false when the copy is not a row: none
// of its files is tied to a torrent or the download folder, or every one reads
// as a clean copy.
func (e *pcEnv) decide(ctx context.Context, c *database.BookCore) (repairs.Row, bool) {
	row := repairs.Row{RowID: c.ID, BookIDs: []string{c.ID}, Title: c.Title, Risk: repairs.RiskReview}
	rc := &pcRowCtx{fresh: map[string]pcMemo{}}
	fail := func(err error) (repairs.Row, bool) {
		row.Skipped, row.SkipReason, row.Reason = pcSkipError, err.Error(), err.Error()
		row.Fingerprint = pcFingerprint(row, nil)
		return row, true
	}
	copyRows, err := e.files(c.ID)
	if err != nil {
		return fail(fmt.Errorf("read the files of %s: %w", c.ID, err))
	}
	copyFiles := pcLive(copyRows)

	// The source row: a copy whose own rows name no torrent may still have a
	// source that does, and the row guards both books.
	var src *database.BookCore
	var srcFiles []database.BookFileCore
	srcID, basis, serr := pcSourceOf(e.reader, c)
	if serr != nil {
		return fail(serr)
	}
	if srcID != "" {
		b, berr := e.reader.book(srcID)
		if berr != nil {
			return fail(fmt.Errorf("read source %s: %w", srcID, berr))
		}
		if b != nil && !b.IsRetired() {
			src = b
			sr, ferr := e.files(src.ID)
			if ferr != nil {
				return fail(fmt.Errorf("read the files of %s: %w", src.ID, ferr))
			}
			srcFiles = pcLive(sr)
			row.BookIDs = append(row.BookIDs, src.ID)
		}
	}
	pairs := pcPairSource(copyFiles, srcFiles)
	bookArea := e.bookInArea(c) || e.bookInArea(src)

	type linkedFile struct {
		cf  database.BookFileCore
		ref pcRef
	}
	var linked []linkedFile
	for i := range copyFiles {
		cf := copyFiles[i]
		if ref := e.refOf(cf, pairs[cf.ID], bookArea); !ref.none() {
			linked = append(linked, linkedFile{cf, ref})
		}
	}
	// With Deluge unreadable the path and folder legs find nothing (the index is
	// blind), so "no linked file" is not "not a copy of a torrent": the row is held
	// as unreachable below, never reported as not partial.
	if len(linked) == 0 && e.dl.down == "" {
		return repairs.Row{}, false
	}
	row.Current = map[string]string{"files": fmt.Sprint(len(copyFiles)), "torrent_files": fmt.Sprint(len(linked))}
	if src != nil {
		row.Current["source"] = src.ID
	}
	fp := []string{c.ID, aaTime(c.CreatedAt), aaStr(c.LibraryState)}
	if src != nil {
		fp = append(fp, src.ID, basis)
	}
	for i := range linked {
		fp = append(fp, linked[i].cf.ID, linked[i].ref.hash, fmt.Sprint(linked[i].ref.area))
	}
	finishHeld := func(class, why string) (repairs.Row, bool) {
		row.Class, row.Skipped, row.SkipReason, row.Reason = class, class, why, why
		row.Fingerprint = pcFingerprint(row, fp)
		return row, true
	}

	// A fold-in decides first, from the rows alone: nothing about Deluge or the
	// bytes makes a re-copy over it right.
	if why := pcFoldIn(copyFiles); len(why) > 0 {
		row.Evidence = append(row.Evidence, why...)
		fp = append(fp, why...)
		return finishHeld(pcClassSuperseded, "this book holds the files of more than one download for the same track, so a re-copy is never offered; the superseded records are to be detached")
	}

	if e.dl.down != "" {
		return finishHeld(pcClassUnreachable, "Deluge cannot be read ("+e.dl.down+"), so this copy is not judged")
	}

	torrents := map[string]bool{}
	results := make([]pcFileResult, 0, len(linked))
	for i := range linked {
		r := e.pcFile(ctx, rc, linked[i].cf, pairs[linked[i].cf.ID], linked[i].ref, c.CreatedAt)
		results = append(results, r)
		if r.torrent != "" {
			torrents[r.torrent] = true
		}
	}
	row.Current["torrents"] = fmt.Sprint(len(torrents))

	scopes := e.scopes(results, srcFiles)
	ids := make([]string, 0, len(scopes))
	for id := range scopes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := scopes[id]
		if s.sourceFilesMissing {
			held := 0
			for idx := range s.want {
				if s.covered[idx] {
					held++
				}
			}
			row.Evidence = append(row.Evidence, fmt.Sprintf("torrent %s: the copy holds %d of the %d file(s) its source holds (not counted as a sign of a partial copy)", id[:8], held, len(s.want)))
		}
		if s.siblings > 0 {
			row.Evidence = append(row.Evidence, fmt.Sprintf("torrent %s: lists %d more audio file(s) in the same folder, which may be other books (not counted)", id[:8], s.siblings))
		}
		fp = append(fp, "scope:"+id, fmt.Sprint(len(s.want)), fmt.Sprint(len(s.covered)), fmt.Sprint(s.sourceFilesMissing), fmt.Sprint(s.siblings), fmt.Sprint(s.wantedIncomplete), fmt.Sprint(s.wantedRegressed))
	}
	for i := range results {
		e.settle(ctx, rc, &results[i], scopes[results[i].torrent])
		row.Evidence = append(row.Evidence, results[i].evidence...)
		fp = append(fp, results[i].fp...)
	}

	class, why, heldClass, heldWhy := pcAggregate(results)
	if class == "" {
		return repairs.Row{}, false
	}
	row.Class, row.Reason = class, why
	switch class {
	case pcClassRecopy:
		row.Proposed = map[string]string{"action": "re-copy the complete file from the finished torrent and keep the broken copy aside"}
	case pcClassHold:
		row.Proposed = map[string]string{"action": "hand the primary version back to the source until the torrent finishes"}
		if src != nil {
			row.Proposed["primary_version"] = src.ID
		}
	default:
		row.Skipped, row.SkipReason = class, why
	}
	if heldClass != "" && row.Applicable() {
		// A file of the row that could not be judged keeps the row from an apply,
		// whatever its other files showed.
		row.Skipped, row.SkipReason = heldClass, heldWhy
	}
	if row.Applicable() {
		// A later apply hands things back to the source row, so it must be
		// known by a strong link, and it must not be a Battlestar Galactica book.
		switch {
		case src == nil:
			row.Skipped, row.SkipReason = pcSkipSourceLink, "no source row is recorded for this copy, so nothing can be handed back to it"
		case basis == aaBasisGroup:
			row.Flags = append(row.Flags, pcFlagGroupFallback)
			row.Skipped, row.SkipReason = pcSkipSourceLink, "the source row is known only as the group's one older source (nothing records it), so the row is held"
		}
		for _, b := range []*database.BookCore{c, src} {
			if b == nil || !row.Applicable() {
				continue
			}
			if what := aaBSG(e.reader, b); what != "" {
				row.Skipped, row.SkipReason = aaSkipManualBSG, "Battlestar Galactica ("+what+") is applied by hand by the owner"
			}
		}
	}
	row.Fingerprint = pcFingerprint(row, fp)
	if len(rc.fresh) > 0 {
		if raw, merr := json.Marshal(pcRowState{Scans: rc.fresh}); merr == nil {
			row.State = raw
		}
	}
	return row, true
}

// pcDownReason words a failed Deluge read without its text.
func pcDownReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "the read timed out"
	case errors.Is(err, context.Canceled):
		return "the read was canceled"
	}
	return "the read failed: " + logger.SanitizeLogValue(err.Error())
}

// pcLoadIndex reads what discovery needs from Deluge: the torrent listing (every
// torrent's content path) and the download-folder setting, each under its own
// deadline. Either failing is a "down" answer for the whole plan, never a
// smaller discovery that would read as "no such copies".
func (f *partialCopiesFixer) pcLoadIndex(ctx context.Context) pcDeluge {
	out := pcDeluge{byHash: map[string]*pcTorrent{}, chunkDown: map[string]string{}}
	var rd pcTorrentReader
	if f.torrents != nil {
		rd = f.torrents()
	}
	if rd == nil {
		out.down, out.notConfigured = "Deluge is not configured", true
		return out
	}
	limit := f.delugeTimeout
	if limit <= 0 {
		limit = partialCopiesDelugeTimeout
	}
	lctx, cancel := context.WithTimeout(ctx, limit)
	torrents, err := rd.ListTorrentsContext(lctx)
	cancel()
	if err != nil {
		out.down = "the torrent listing could not be read: " + pcDownReason(err)
		return out
	}
	sctx, cancel := context.WithTimeout(ctx, limit)
	locs, err := rd.DownloadLocationsContext(sctx)
	cancel()
	if err != nil {
		out.down = "the download folder setting could not be read: " + pcDownReason(err)
		return out
	}
	ix := &pcIndex{content: map[string]string{}, roots: map[string]bool{}}
	libRoot := ""
	if f.p != nil && f.p.deps != nil {
		if r := f.p.deps.RootDir(); r != "" {
			libRoot = filepath.Clean(r)
		}
	}
	// The mapper is built once, here, and kept for the detail reads of the same
	// plan: deluge.LocalPath takes a config snapshot and sorts the mapping rows on
	// every call, and the listing can be thousands of torrents with a file list
	// each.
	mapFn := f.pathMapper
	if mapFn == nil {
		mapFn = deluge.ConfiguredPathMapper
	}
	mapper := mapFn()
	out.mapper = mapper
	unplaced := map[string]bool{}
	local := func(remote string) string {
		p, _ := mapper.ToLocal(remote)
		if remote != "" && !filepath.IsAbs(p) {
			unplaced[remote] = true
		}
		return p
	}
	// addRoot takes a path as Deluge spells it. A folder that is, or holds, the
	// library root is refused: the organizer's own library is not a download
	// area, and with it in the area every copy would read as lying in one.
	addRoot := func(remote string) {
		p := filepath.Clean(local(remote))
		if remote == "" || p == "." || p == string(filepath.Separator) || !filepath.IsAbs(p) {
			return
		}
		if libRoot != "" && (p == libRoot || pathutil.IsUnderRoot(p, libRoot)) {
			if !slices.Contains(ix.refused, p) {
				ix.refused = append(ix.refused, p)
			}
			return
		}
		ix.roots[p] = true
	}
	addRoot(locs.Incomplete)
	for key, t := range torrents {
		h := strings.ToLower(t.Hash)
		if h == "" {
			h = strings.ToLower(key)
		}
		if cp, ok := deluge.TorrentContentPath(local(t.SavePath), t.Name); ok {
			if prev, dup := ix.content[cp]; dup && prev != h {
				ix.content[cp] = pcAmbiguous
			} else {
				ix.content[cp] = h
			}
		}
		// The save path of a torrent that is still downloading is where its
		// unfinished data sits; a finished torrent's is not part of the area.
		if t.SavePath != "" && t.Progress < 100 {
			addRoot(t.SavePath)
		}
	}
	sort.Strings(ix.refused)
	ix.unplaced = len(unplaced)
	out.ix = ix
	return out
}

// pcLoadDetails reads the detail of the given torrents in chunks, each under its
// own deadline. A chunk that fails marks only its own torrents unreachable. A
// chunk that TIMES OUT also marks every torrent not yet asked for unreachable
// and stops: Deluge is not answering, and one deadline per remaining chunk
// would add up to a plan that sits for minutes (a 5,000 torrent library is 100
// chunks). A torrent missing from a chunk that answered is absent from byHash, which the
// rows read as torrent_gone. A hash that is not a hash is left out of the
// request, so it holds only its own row. Every torrent that answers has the path
// of each of its files mapped to this host and guarded once, here, with the
// mapper of the plan's listing (see pcMapTorrent); the files whose path was
// refused are counted in dl.refusedFiles.
func (f *partialCopiesFixer) pcLoadDetails(ctx context.Context, dl *pcDeluge, hashes []string) {
	valid := map[string]bool{}
	for _, h := range hashes {
		if id, err := deluge.NormalizeTorrentID(h); err == nil {
			valid[id] = true
		}
	}
	if len(valid) == 0 {
		return
	}
	var rd pcTorrentReader
	if f.torrents != nil {
		rd = f.torrents()
	}
	if rd == nil {
		dl.down = "Deluge is not configured"
		return
	}
	ids := make([]string, 0, len(valid))
	for id := range valid {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	limit := f.delugeTimeout
	if limit <= 0 {
		limit = partialCopiesDelugeTimeout
	}
	for start := 0; start < len(ids); start += pcDetailChunk {
		chunk := ids[start:min(start+pcDetailChunk, len(ids))]
		cctx, cancel := context.WithTimeout(ctx, limit)
		details, err := rd.ListTorrentDetailsContext(cctx, chunk)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			why := pcDownReason(err)
			for _, id := range chunk {
				dl.chunkDown[id] = why
			}
			// The chunk's own context says whether ITS deadline fired, however the
			// client worded the error it returned.
			if errors.Is(cctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				for _, id := range ids[start+len(chunk):] {
					dl.chunkDown[id] = why + "; Deluge had already timed out on an earlier read of this plan, so this one was not tried"
				}
				return
			}
			continue
		}
		for i := range details {
			t, refused := pcMapTorrent(details[i], dl.mapper)
			dl.refusedFiles += refused
			dl.byHash[strings.ToLower(details[i].Hash)] = t
		}
	}
}

// Plan lists every organized copy tied to a torrent or the download folder that
// is not a clean copy. It is the whole preview: nothing is written.
func (f *partialCopiesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	store, hist := st.OpsStore(), st.FragmentRepairReader()
	if store == nil || hist == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	allFiles, err := store.GetAllBookFilesCoreComplete()
	if err != nil {
		return nil, fmt.Errorf("GetAllBookFilesCoreComplete: %w", err)
	}
	seriesRows, err := store.GetAllSeries()
	if err != nil {
		return nil, fmt.Errorf("GetAllSeries: %w", err)
	}
	seriesName := make(map[int]string, len(seriesRows))
	for i := range seriesRows {
		seriesName[seriesRows[i].ID] = seriesRows[i].Name
	}

	filesBy := make(map[string][]database.BookFileCore)
	for i := range allFiles {
		filesBy[allFiles[i].BookID] = append(filesBy[allFiles[i].BookID], allFiles[i])
	}
	byID := make(map[string]*database.BookCore, len(all))
	groups := map[string][]database.BookCore{}
	for i := range all {
		b := &all[i]
		byID[b.ID] = b
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			groups[*b.VersionGroupID] = append(groups[*b.VersionGroupID], *b)
		}
	}

	env := &pcEnv{
		f: f,
		reader: aaReader{
			book:    func(id string) (*database.BookCore, error) { return byID[id], nil },
			members: func(gid string) ([]database.BookCore, error) { return groups[gid], nil },
			series:  func(id int) string { return seriesName[id] },
			hist:    hist,
			journal: newAAJournal(ctx, hist),
		},
		files: func(id string) ([]database.BookFileCore, error) { return filesBy[id], nil },
	}
	// Deluge's own view of where data lives comes first: two of the three
	// discovery legs read it.
	env.dl = f.pcLoadIndex(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if env.dl.down != "" && !env.dl.notConfigured {
		// Two of the three discovery legs read Deluge. Without them a plan would
		// find only the copies whose file records carry a torrent hash, and the
		// copies found by torrent path or by the download folder would vanish
		// from the preview with nothing saying so. The plan fails instead, and
		// the owner reruns it when Deluge answers. (A torrent whose DETAIL cannot
		// be read, below, is a different case: its own copies are listed held.)
		//
		// A Deluge that is not configured at all is the one exception: there is
		// nothing to ask and nothing the owner could rerun, so a trial of the
		// preview must not fail on it. It is handled below: the copies whose file
		// records name a torrent are held as unreachable, and with none the plan is
		// empty.
		return nil, fmt.Errorf("partial-download copies: Deluge cannot be read, so the copies tied to a torrent path or the download folder cannot be found and the plan did not run: %s", env.dl.down)
	}
	if env.dl.ix != nil {
		if n := len(env.dl.ix.refused); n > 0 {
			// A count, not the folders: this fixer keeps paths out of the lane.
			_ = rep.Log(slog.LevelWarn, "partial-download copies: a Deluge download folder holds the library root, so it is not treated as a download area",
				slog.Int("folders", n))
		}
		if n := env.dl.ix.unplaced; n > 0 {
			// Counted, never named. These save paths (and a download folder
			// setting) are not absolute on this host, often because Deluge spells
			// them the way another operating system does and no mapping covers
			// them; torrents saved there are not found by path and their folders
			// are not part of the download area.
			_ = rep.Log(slog.LevelWarn, "partial-download copies: some Deluge save paths are not absolute paths on this host (not mapped, or spelled for another operating system), so copies found only through them are not found",
				slog.Int("paths", n))
		}
	}

	// The journal is read for every candidate (the source an organize recorded
	// may lie outside the version group), so its pass runs before the candidate
	// loop, not after it.
	if err := env.reader.journal.prime(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	// Candidates: the union of the three legs, over the book and its sources.
	var cands []*database.BookCore
	var hashes []string
	var byRow, byPath, byArea int
	for i := range all {
		b := &all[i]
		if !pcCandidate(b) {
			continue
		}
		links, lerr := env.linksOf(b)
		if lerr != nil {
			return nil, lerr
		}
		if !links.found() {
			continue
		}
		cands = append(cands, b)
		hashes = append(hashes, links.hashes...)
		if links.rowHash {
			byRow++
		}
		if links.pathHash {
			byPath++
		}
		if links.area {
			byArea++
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].ID < cands[j].ID })
	if env.dl.notConfigured {
		// Only a file record's torrent hash could link a copy: the path and folder
		// legs read Deluge's listing, and there is none.
		if len(cands) == 0 {
			_ = rep.Log(slog.LevelInfo, "partial-download copies: Deluge is not configured and no file record names a torrent, so there is nothing to judge")
			return []repairs.Row{}, nil
		}
		_ = rep.Log(slog.LevelWarn, "partial-download copies: Deluge is not configured, so the copies whose file records name a torrent are listed as not judged, and copies tied to a torrent only by a path or the download folder cannot be found",
			slog.Int("copies", len(cands)))
	}
	if len(cands) == 0 {
		_ = rep.Log(slog.LevelInfo, "partial-download copies: no copy is tied to a torrent or the download folder")
		return []repairs.Row{}, nil
	}
	if !env.dl.notConfigured {
		f.pcLoadDetails(ctx, &env.dl, hashes)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if env.dl.down != "" {
			_ = rep.Log(slog.LevelWarn, "partial-download copies: Deluge cannot be read", slog.String("why", env.dl.down))
		}
		if n := len(env.dl.chunkDown); n > 0 {
			_ = rep.Log(slog.LevelWarn, "partial-download copies: some torrent details could not be read, so their copies are listed as not judged",
				slog.Int("torrents", n))
		}
		if n := env.dl.refusedFiles; n > 0 {
			// A count, not the paths: a torrent file list is remote data.
			_ = rep.Log(slog.LevelWarn, "partial-download copies: some torrent files are listed at a path outside their torrent's folder, so they are not looked for on disk",
				slog.Int("files", n))
		}
	}

	rows := make([]repairs.Row, len(cands))
	keep := make([]bool, len(cands))
	var done atomic.Int64
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(cands)), func(ctx context.Context, i int) error {
		defer done.Add(1)
		rows[i], keep[i] = env.decide(ctx, cands[i])
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: partialCopiesWorkers,
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Partial-download copies %d/%d", done.Load(), total) },
	})
	if runErr != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := make([]repairs.Row, 0, len(cands))
	for i := range rows {
		if keep[i] {
			out = append(out, rows[i])
		}
	}
	_ = rep.Log(slog.LevelInfo, "partial-download copies: plan finished",
		slog.Int("candidates", len(cands)), slog.Int("by_file_record_hash", byRow), slog.Int("by_torrent_path", byPath),
		slog.Int("by_download_folder", byArea), slog.Int("listed", len(out)), slog.Int("clean", len(cands)-len(out)))
	return out, nil
}

// pcRunKey carries the apply run's session on the context BeginApply returns.
type pcRunKey struct{}

// pcRunSession is what one apply run shares between its rows' Replans: the
// torrent listing and Deluge's settings, read once for the run instead of once
// per row (a listing of the whole library each time).
type pcRunSession struct {
	mu sync.Mutex
	// dl is the index of the run, kept only when Deluge answered: a read that
	// failed (this row's context ran out, a hiccup) is retried by the next row,
	// not held against every later one.
	dl pcDeluge
	ok bool
}

// BeginApply implements repairs.ApplyScoped.
func (f *partialCopiesFixer) BeginApply(ctx context.Context, _ bool) (context.Context, func()) {
	return context.WithValue(ctx, pcRunKey{}, &pcRunSession{}), func() {}
}

var _ repairs.ApplyScoped = (*partialCopiesFixer)(nil)

// pcIndexFor is the Deluge index for one Replan: the run's shared one when ctx
// carries a session, else a fresh read. The index (read only) is shared; the
// maps a row's detail read fills are its own.
func (f *partialCopiesFixer) pcIndexFor(ctx context.Context) pcDeluge {
	sess, _ := ctx.Value(pcRunKey{}).(*pcRunSession)
	if sess == nil {
		return f.pcLoadIndex(ctx)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if !sess.ok {
		dl := f.pcLoadIndex(ctx)
		if dl.down != "" {
			return dl
		}
		sess.dl, sess.ok = dl, true
	}
	return pcDeluge{ix: sess.dl.ix, mapper: sess.dl.mapper, byHash: map[string]*pcTorrent{}, chunkDown: map[string]string{}}
}

// Replan reads the copy, its source and Deluge again for the one row, with the
// same discovery as the plan.
func (f *partialCopiesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, rep repairs.Reporter) (repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	store, hist := st.OpsStore(), st.FragmentRepairReader()
	if store == nil || hist == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	held := func(kind, why, title string) repairs.Row {
		r := repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: title, Skipped: kind, SkipReason: why,
			Reason: why, Risk: repairs.RiskReview}
		r.Fingerprint = pcFingerprint(r, nil)
		return r
	}
	b, err := store.GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	if b == nil {
		return held(pcSkipGone, "the book no longer exists", planned.Title), nil
	}
	core := b.Core()
	if core.IsRetired() {
		return held(pcSkipRetired, "the book was moved to the trash or merged into another book", b.Title), nil
	}
	if !pcCandidate(&core) {
		return held(pcSkipNotPartial, "the book is no longer a live organized copy in a version group", b.Title), nil
	}
	env := &pcEnv{
		f: f,
		reader: aaReader{
			book: func(id string) (*database.BookCore, error) {
				x, err := store.GetBookByID(id)
				if err != nil || x == nil {
					return nil, err
				}
				c := x.Core()
				return &c, nil
			},
			members: func(gid string) ([]database.BookCore, error) {
				ms, err := store.GetBooksByVersionGroup(gid)
				if err != nil {
					return nil, err
				}
				out := make([]database.BookCore, len(ms))
				for i := range ms {
					out[i] = ms[i].Core()
				}
				return out, nil
			},
			series: func(id int) string {
				s, err := store.GetSeriesByID(id)
				if err != nil || s == nil {
					return ""
				}
				return s.Name
			},
			hist:    hist,
			journal: aaJournalFor(ctx, hist),
		},
		files: func(id string) ([]database.BookFileCore, error) {
			m, err := store.GetBookFilesForIDsCore([]string{id})
			if err != nil {
				return nil, err
			}
			return m[id], nil
		},
	}
	if len(planned.State) > 0 {
		var ps pcRowState
		if json.Unmarshal(planned.State, &ps) == nil {
			env.memo = ps.Scans
		}
	}
	env.dl = f.pcIndexFor(ctx)
	if ctx.Err() != nil {
		return repairs.Row{}, ctx.Err()
	}
	links, err := env.linksOf(&core)
	if err != nil {
		return repairs.Row{}, err
	}
	if env.dl.down == "" {
		f.pcLoadDetails(ctx, &env.dl, links.hashes)
		if ctx.Err() != nil {
			return repairs.Row{}, ctx.Err()
		}
	}
	row, ok := env.decide(ctx, &core)
	if !ok {
		return held(pcSkipNotPartial, "no file of the copy is tied to a torrent or the download folder, or every one reads as a clean copy", b.Title), nil
	}
	return row, nil
}
