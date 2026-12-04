// file: internal/plugins/maintenance/partial_copies_fixer.go
// version: 1.0.0
// guid: 4e7a2c93-1b58-4d06-a3f1-8c5d90e2b647
// last-edited: 2026-12-03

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
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// partialCopiesFixerID is the Repairs-lane id of the partial-download-copies
// preview.
const partialCopiesFixerID = "maintenance.partial-download-copies"

// partialCopiesWorkers is the RunItems pool of the plan. The per-copy work is
// stat, a bounded read and a head-and-tail hash on a download volume, so more
// workers only thrash the disk; every worker takes a disjoint copy and writes
// only its own rows[i].
const partialCopiesWorkers = 4

// partialCopiesDelugeTimeout is the default bound of the one Deluge read of a plan or re-plan,
// far below the client's own 5-minute transport timeout: a Deluge that hangs
// must end as "unreachable" rows, not as a plan that never finishes.
const partialCopiesDelugeTimeout = 2 * time.Minute

// pcZeroRunMin is the shortest run of 0x00 bytes that counts as a hole. A
// preallocated, unfinished download file has them; audio does not.
const pcZeroRunMin = 1 << 20

// Classes of a row. The first two are the ones a later apply would act on
// (Skipped is empty on them); every other class is held, and is its own
// skip kind.
const (
	// pcClassRecopy: proven partial; the torrent has finished, the source file
	// is complete and checked on disk. The fix is a re-copy of the complete
	// file (a later PR, behind the owner's sign-off on the disk step).
	pcClassRecopy = "recopy"
	// pcClassHold: proven or suspected partial, and the source file is still
	// incomplete. The fix is database only: hand the version group's primary
	// back to the source until the torrent finishes (a later PR).
	pcClassHold = "hold_incomplete"
	// pcClassGone: Deluge no longer knows the torrent, so nothing says whether
	// the file the copy was made from was complete.
	pcClassGone = "torrent_gone"
	// pcClassUnproven: evidence for one leg of the proof only.
	pcClassUnproven = "partial_unproven"
	// pcClassUnreachable: Deluge could not be read (not configured, refused,
	// timed out), so no row is judged.
	pcClassUnreachable = "deluge_unreachable"
	// pcClassSourceUnverified: the copy is proven partial and the torrent is
	// finished, but the complete file cannot be confirmed on disk (missing,
	// the wrong size, or holes), so a re-copy would not be safe.
	pcClassSourceUnverified = "source_unverified"
	// pcClassBadHash: a book file carries a torrent hash that is not a hash.
	pcClassBadHash = "bad_torrent_hash"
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

// pcTorrentReader is the one Deluge read the fixer makes. *deluge.Client
// satisfies it. It is a field of the fixer, not a FixerStores accessor: the
// plan reads Deluge once and does not need the stores' width pins to move.
type pcTorrentReader interface {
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
// (about 226 library copies, 2026-12-02). The scanner now skips the content
// of unfinished torrents (internal/deluge UnfinishedContentPaths); this finds
// the copies made before.
//
// WHICH COPIES. A live organized book in a version group, at least one of
// whose live book_file rows names a torrent (DelugeHash), or whose version
// group holds a source row (organized_source) with such a row. An organize
// copies the source's book_file rows, so the copy normally names the torrent
// itself; the source's row is the fallback for a copy whose own row does not.
// A copy none of whose rows names a torrent is not found: nothing ties it to
// a torrent without guessing. The source row is found as the added-at
// backfill finds it (its organize record, then its organize path; the version
// group alone is flagged and held).
//
// THE PROOF, per file, fail closed. A copy file is proven partial when BOTH
// hold:
//   - the time leg: the copy was made before Deluge finished the torrent, or
//     the file the copy was made from is still incomplete; and
//   - a byte leg: the copy is smaller than the size Deluge expects, or (when
//     the sizes match) holds a run of 1 MiB of zero bytes, or its recorded
//     original hash equals its source's and the source's file hashes
//     differently now (the source changed after the copy).
//
// One leg alone is partial_unproven and held. In particular a copy that is
// merely short, of a torrent Deluge says is complete and which was made after
// that completion, is never called partial on its size: tag writes change a
// file's size.
//
// Whether a file is complete comes from Deluge's per-file progress when it
// has it (file_progress, a 0 to 1 fraction, one entry per file), else from the
// torrent's own state (progress is a percentage, 0 to 100, with is_finished).
//
// FAILS CLOSED on Deluge. The plan reads Deluge once, bounded in time. When it
// is not configured, or the read fails, every torrent-linked copy is listed
// held as deluge_unreachable and none is judged; a torrent Deluge does not
// return is torrent_gone, never assumed complete; a malformed torrent hash
// holds only its own copy.
//
// Nothing is written: no row, no file, no journal. Rows read the framework's
// guards over the copy and its source (iTunes, Doctor Who, Big Finish,
// Torchwood); Battlestar Galactica is held here, as the added-at backfill does.
//
// CONCURRENCY. The per-copy evidence (stat, a zero-run scan of the copy and of
// the finished source, a head-and-tail hash) runs on a registry.RunItems pool
// of partialCopiesWorkers; each worker reads shared maps that nothing writes
// during the run and writes only its own slot.
type partialCopiesFixer struct {
	p *Plugin
	// torrents is the Deluge reader; nil result means Deluge is not configured.
	torrents func() pcTorrentReader
	// delugeTimeout bounds the Deluge read; zero means partialCopiesDelugeTimeout.
	delugeTimeout time.Duration
	// stat answers a file's size; tests count and gate its callers.
	stat func(path string) (int64, error)
	// hash is filehash.BookFileHash; replaceable by tests.
	hash func(path string) (string, error)
}

func newPartialCopiesFixer(p *Plugin) *partialCopiesFixer {
	return &partialCopiesFixer{p: p, torrents: pcDefaultTorrents, stat: pcStatSize, hash: filehash.BookFileHash}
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
		"(smaller than the size the torrent expects, a stretch of a million empty bytes, or a source file that has " +
		"changed since). One of the two alone is listed as not proven. A copy of a still-unfinished file is listed " +
		"as waiting: the fix will hand the book back to its source until the torrent finishes. A partial copy of a " +
		"finished torrent whose complete file checks out on disk is listed as re-copyable: the fix will re-copy the " +
		"complete file and keep the broken one aside. Torrents Deluge no longer knows are listed, never assumed " +
		"complete. If Deluge cannot be reached every linked copy is listed as not judged, and nothing is guessed. " +
		"Only copies whose file records name a torrent are found. Nothing is written; this fixer has no Apply " +
		"control yet. Doctor Who, Big Finish, Torchwood and Battlestar Galactica books are left for the owner."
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

// Apply refuses: this release is the preview.
func (f *partialCopiesFixer) Apply(_ context.Context, _ *repairs.Writer, fresh repairs.Row) error {
	return fmt.Errorf("%s: plan-only; row %s was not applied", partialCopiesFixerID, fresh.RowID)
}

func pcStatSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// pcDeluge is what one plan (or re-plan) learned from Deluge.
type pcDeluge struct {
	// byHash holds the torrents Deluge returned, by lower-case hash.
	byHash map[string]*deluge.TorrentDetail
	// down says why Deluge could not be read; "" means it answered.
	down string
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
}

// pcCandidate reports whether a book is a possible partial copy: a live
// organized row in a version group.
func pcCandidate(b *database.BookCore) bool {
	return b != nil && !b.IsRetired() && b.LibraryState != nil && *b.LibraryState == "organized" &&
		b.VersionGroupID != nil && *b.VersionGroupID != ""
}

// pcLive keeps a book's live (not retired) file rows, in path order so a row
// reads the same on every run.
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

func pcHasHash(rows []database.BookFileCore) bool {
	for i := range rows {
		if !rows[i].Retired && rows[i].DelugeHash != "" {
			return true
		}
	}
	return false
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

// pcTorrentRef is how one copy file names its torrent: through its own row,
// else through the paired source row.
type pcTorrentRef struct {
	hash     string // as stored
	origPath string // DelugeOriginalPath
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
	pcFileSuspected
	pcFileUnproven
	pcFileGone
	pcFileBadHash
)

// pcFileResult is one copy file's verdict and what it was decided from.
type pcFileResult struct {
	verdict pcFileVerdict
	// sourceIncomplete: the file the copy was made from is not complete now
	// (or Deluge's state cannot say it is), so the repair has to wait.
	sourceIncomplete bool
	// sourceUnverified: proven partial, the torrent finished, but the complete
	// file could not be confirmed on disk.
	sourceUnverified bool
	// torrent is the (lower-case) hash, "" when the file names none.
	torrent  string
	evidence []string
	fp       []string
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

// pcMatchTorrentFile finds which file of the torrent a book file is: by the
// recorded original path, else the source file's path, else a file name that
// exactly one torrent file has. The recorded original path goes stale when
// Deluge's storage is moved after an organize, which is why it is not the
// only rule. Nil when no rule gives one certain file.
func pcMatchTorrentFile(d *deluge.TorrentDetail, origPath, srcPath, name string) (*deluge.TorrentFile, string) {
	for _, rule := range []struct{ path, why string }{{origPath, "the recorded torrent path"}, {srcPath, "the source file's path"}} {
		if rule.path == "" {
			continue
		}
		want := filepath.Clean(rule.path)
		for i := range d.Files {
			if filepath.Clean(d.AbsPath(d.Files[i])) == want {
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

// pcFile decides one copy file. cf is the copy's row, sf its paired source row
// (nil when none), created the copy book's created_at.
func (e *pcEnv) pcFile(ctx context.Context, cf database.BookFileCore, sf *database.BookFileCore, created *time.Time) pcFileResult {
	ref := pcTorrentRef{hash: cf.DelugeHash, origPath: cf.DelugeOriginalPath}
	if ref.hash == "" && sf != nil {
		ref = pcTorrentRef{hash: sf.DelugeHash, origPath: sf.DelugeOriginalPath}
	}
	name := filepath.Base(cf.FilePath)
	res := pcFileResult{fp: []string{cf.ID, cf.FilePath}}
	add := func(format string, args ...any) {
		res.evidence = append(res.evidence, name+": "+fmt.Sprintf(format, args...))
	}

	id, err := deluge.NormalizeTorrentID(ref.hash)
	if err != nil {
		res.verdict = pcFileBadHash
		add("the torrent hash %q is not a hash", logger.SanitizeLogValue(ref.hash))
		res.fp = append(res.fp, "badhash:"+ref.hash)
		return res
	}
	res.torrent = id
	short := id[:8]
	d := e.dl.byHash[id]
	if d == nil {
		res.verdict = pcFileGone
		add("Deluge does not know torrent %s, so nothing says whether the file it was copied from was complete", short)
		res.fp = append(res.fp, "gone:"+id)
		return res
	}
	srcPath := ""
	if sf != nil {
		srcPath = sf.FilePath
	}
	tf, via := pcMatchTorrentFile(d, ref.origPath, srcPath, cf.OriginalFilename)
	if tf == nil {
		res.verdict = pcFileUnproven
		add("no file of torrent %s can be told to be this one", short)
		res.fp = append(res.fp, "nomatch:"+id)
		return res
	}

	torrentDone := d.IsFinished && d.Progress >= 100
	prog, haveProg := pcFileProgress(d, *tf)
	var srcComplete bool
	if haveProg {
		srcComplete = prog >= 1
	} else {
		srcComplete = torrentDone
	}
	srcIncomplete := !srcComplete
	res.sourceIncomplete = srcIncomplete || !torrentDone

	// The time leg.
	timeLeg := srcIncomplete
	var completed time.Time
	if d.CompletedTime > 0 {
		completed = pcUnixTime(d.CompletedTime)
		if created != nil && created.Before(completed) {
			timeLeg = true
		}
	}

	// The byte legs. The size is one stat; the reads (zero-run, hash) are only
	// made when the time leg holds, which is when their answer can decide.
	size, serr := e.f.stat(cf.FilePath)
	sizeKnown := serr == nil
	sizeLeg := sizeKnown && tf.Size > 0 && size < tf.Size
	var zeroLeg, lineageLeg, unverifiable bool
	if !sizeKnown {
		unverifiable = true
	}
	if timeLeg && sizeKnown && !sizeLeg && tf.Size > 0 && size == tf.Size {
		z, zerr := pcHasZeroRun(ctx, cf.FilePath, pcZeroRunMin)
		switch {
		case zerr != nil:
			unverifiable = true
		default:
			zeroLeg = z
		}
	}
	if timeLeg && !sizeLeg && !zeroLeg && sf != nil && cf.OriginalFileHash != "" &&
		cf.OriginalFileHash == sf.OriginalFileHash &&
		cf.OriginalFileHashKind == database.FileHashKindSampled && sf.OriginalFileHashKind == database.FileHashKindSampled {
		now, herr := e.f.hash(sf.FilePath)
		switch {
		case herr != nil:
			unverifiable = true
		default:
			lineageLeg = now != cf.OriginalFileHash
		}
	}
	byteLeg := sizeLeg || zeroLeg || lineageLeg

	// Evidence, in words.
	progText := fmt.Sprintf("torrent %.0f%%", d.Progress)
	if haveProg {
		progText += fmt.Sprintf(", this file %.0f%%", prog*100)
	} else {
		progText += ", no per-file progress"
	}
	add("matched to a file of torrent %s by %s; expected %d bytes; %s", short, via, tf.Size, progText)
	if sizeKnown {
		add("the copy is %d bytes", size)
	} else {
		add("the copy cannot be read (%s)", pcErrKind(serr))
	}
	if completed.IsZero() {
		add("Deluge has no completion time for the torrent")
	} else if created != nil {
		add("the copy was made %s; the torrent finished %s", created.UTC().Format(time.RFC3339), completed.UTC().Format(time.RFC3339))
	}
	if sizeLeg {
		add("the copy is smaller than the torrent's file")
	}
	if zeroLeg {
		add("the copy holds a run of at least %d zero bytes", pcZeroRunMin)
	}
	if lineageLeg {
		add("the source file has changed since the copy was made (its hash differs from the recorded original)")
	}
	if i := slices.IndexFunc(d.Files, func(x deluge.TorrentFile) bool { return x.Index == tf.Index }); i >= 0 &&
		i < len(d.FilePriorities) && d.FilePriorities[i] == 0 && srcIncomplete {
		add("Deluge is not downloading this file (priority 0)")
	}
	res.fp = append(res.fp, id, fmt.Sprint(tf.Index), fmt.Sprint(tf.Size), fmt.Sprint(prog), fmt.Sprint(haveProg),
		fmt.Sprint(size), fmt.Sprint(sizeKnown), fmt.Sprint(d.Progress), fmt.Sprint(d.IsFinished), fmt.Sprint(d.CompletedTime),
		fmt.Sprint(timeLeg), fmt.Sprint(sizeLeg), fmt.Sprint(zeroLeg), fmt.Sprint(lineageLeg), fmt.Sprint(unverifiable))

	switch {
	case timeLeg && byteLeg:
		res.verdict = pcFileProven
		if !res.sourceIncomplete {
			res.sourceUnverified = !e.sourceOK(ctx, d.AbsPath(*tf), tf.Size, &res)
			res.fp = append(res.fp, "srcok:"+fmt.Sprint(!res.sourceUnverified))
		}
	case srcIncomplete:
		// The file the copy came from is not finished and nothing proves the
		// copy short: still suspect, because it was copied from unfinished data.
		res.verdict = pcFileSuspected
	case byteLeg, timeLeg:
		// One leg alone: either the bytes look wrong but the copy was made after
		// the file was complete, or the copy predates the torrent's completion
		// and its bytes show nothing wrong (or could not be checked). Held, not
		// judged.
		res.verdict = pcFileUnproven
	default:
		res.verdict = pcFileClean
	}
	return res
}

// sourceOK confirms the complete file on disk: it exists, has the size the
// torrent expects, and holds no run of zero bytes. The answer is recorded in
// the evidence.
func (e *pcEnv) sourceOK(ctx context.Context, path string, want int64, res *pcFileResult) bool {
	name := filepath.Base(path)
	size, err := e.f.stat(path)
	switch {
	case err != nil:
		res.evidence = append(res.evidence, fmt.Sprintf("%s: the finished file cannot be read at the torrent's path (%s)", name, pcErrKind(err)))
		return false
	case size != want:
		res.evidence = append(res.evidence, fmt.Sprintf("%s: the finished file is %d bytes, not the %d the torrent expects", name, size, want))
		return false
	}
	z, zerr := pcHasZeroRun(ctx, path, pcZeroRunMin)
	switch {
	case zerr != nil:
		res.evidence = append(res.evidence, fmt.Sprintf("%s: the finished file could not be scanned (%s)", name, pcErrKind(zerr)))
		return false
	case z:
		res.evidence = append(res.evidence, fmt.Sprintf("%s: the finished file holds a run of zero bytes", name))
		return false
	}
	res.evidence = append(res.evidence, fmt.Sprintf("%s: the finished file is complete on disk (%d bytes, no empty stretch)", name, size))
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

// decide judges one copy. The bool is false when the copy is not a row: none
// of its files names a torrent, or every one reads as a complete copy.
func (e *pcEnv) decide(ctx context.Context, c *database.BookCore) (repairs.Row, bool) {
	row := repairs.Row{RowID: c.ID, BookIDs: []string{c.ID}, Title: c.Title, Risk: repairs.RiskReview}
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

	var linked []database.BookFileCore
	for i := range copyFiles {
		cf := copyFiles[i]
		if cf.DelugeHash != "" || (pairs[cf.ID] != nil && pairs[cf.ID].DelugeHash != "") {
			linked = append(linked, cf)
		}
	}
	if len(linked) == 0 {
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

	if e.dl.down != "" {
		row.Class = pcClassUnreachable
		row.Skipped = pcClassUnreachable
		row.SkipReason = "Deluge cannot be read (" + e.dl.down + "), so this copy is not judged"
		row.Reason = row.SkipReason
		for i := range linked {
			fp = append(fp, linked[i].ID)
		}
		row.Fingerprint = pcFingerprint(row, fp)
		return row, true
	}

	torrents := map[string]bool{}
	var results []pcFileResult
	for i := range linked {
		r := e.pcFile(ctx, linked[i], pairs[linked[i].ID], c.CreatedAt)
		results = append(results, r)
		if r.torrent != "" {
			torrents[r.torrent] = true
		}
		row.Evidence = append(row.Evidence, r.evidence...)
		fp = append(fp, r.fp...)
	}
	row.Current["torrents"] = fmt.Sprint(len(torrents))

	class, why := pcAggregate(results)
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
	return row, true
}

// pcAggregate folds a copy's file verdicts into one class and a sentence.
// "" means the copy is not a row. The order is the order of what the owner has
// to act on first: a proven partial file decides the row.
func pcAggregate(rs []pcFileResult) (string, string) {
	count := func(v pcFileVerdict) int {
		n := 0
		for i := range rs {
			if rs[i].verdict == v {
				n++
			}
		}
		return n
	}
	proven, suspected, gone, unproven, bad := count(pcFileProven), count(pcFileSuspected), count(pcFileGone), count(pcFileUnproven), count(pcFileBadHash)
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
		return pcClassHold, fmt.Sprintf("%d of %d torrent file(s) were copied before they were complete and the torrent has not finished; the copy should wait", proven, len(rs))
	case proven > 0 && unverified > 0:
		return pcClassSourceUnverified, fmt.Sprintf("%d of %d torrent file(s) were copied partial and the torrent has finished, but the complete file cannot be confirmed on disk", proven, len(rs))
	case proven > 0:
		return pcClassRecopy, fmt.Sprintf("%d of %d torrent file(s) were copied partial; the torrent has finished and the complete file checks out on disk", proven, len(rs))
	case suspected > 0:
		return pcClassHold, fmt.Sprintf("%d of %d torrent file(s) were copied from unfinished files; nothing proves the copy short, but the torrent has not finished", suspected, len(rs))
	case gone > 0:
		return pcClassGone, fmt.Sprintf("Deluge no longer knows the torrent of %d of %d file(s); nothing says the file was complete when copied", gone, len(rs))
	case unproven > 0:
		return pcClassUnproven, fmt.Sprintf("%d of %d file(s) show one sign of a partial copy but not both (made before the torrent finished, and bytes that are wrong)", unproven, len(rs))
	case bad > 0:
		return pcClassBadHash, fmt.Sprintf("%d of %d file(s) name a torrent hash that is not a hash", bad, len(rs))
	}
	return "", ""
}

// pcLoadTorrents reads Deluge once for the given hashes. Every failure is a
// "down" answer (never an empty one that would read as "no torrents"). A hash
// that is not a hash is left out of the request, so it holds only its own row;
// a valid hash Deluge omits is simply absent from byHash, which the rows read
// as torrent_gone.
func (f *partialCopiesFixer) pcLoadTorrents(ctx context.Context, hashes []string) pcDeluge {
	valid := map[string]bool{}
	for _, h := range hashes {
		if id, err := deluge.NormalizeTorrentID(h); err == nil {
			valid[id] = true
		}
	}
	out := pcDeluge{byHash: map[string]*deluge.TorrentDetail{}}
	if len(valid) == 0 {
		return out
	}
	var rd pcTorrentReader
	if f.torrents != nil {
		rd = f.torrents()
	}
	if rd == nil {
		out.down = "Deluge is not configured"
		return out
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
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	details, err := rd.ListTorrentDetailsContext(rctx, ids)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			out.down = "the read timed out"
		case errors.Is(err, context.Canceled):
			out.down = "the read was canceled"
		default:
			out.down = "the read failed: " + logger.SanitizeLogValue(err.Error())
		}
		return out
	}
	for i := range details {
		d := details[i]
		out.byHash[strings.ToLower(d.Hash)] = &d
	}
	return out
}

// Plan lists every torrent-linked organized copy that is not a clean copy. It
// is the whole preview: nothing is written.
func (f *partialCopiesFixer) Plan(ctx context.Context, _ json.RawMessage, rep registry.Reporter) ([]repairs.Row, error) {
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

	// Candidates: organized copies that name a torrent themselves, or whose
	// group holds a source that does. Hashes of both go to the one Deluge read.
	var cands []*database.BookCore
	var hashes []string
	collect := func(rows []database.BookFileCore) {
		for i := range rows {
			if !rows[i].Retired && rows[i].DelugeHash != "" {
				hashes = append(hashes, rows[i].DelugeHash)
			}
		}
	}
	for i := range all {
		b := &all[i]
		if !pcCandidate(b) {
			continue
		}
		linked := pcHasHash(filesBy[b.ID])
		var srcLinked [][]database.BookFileCore
		for _, m := range groups[*b.VersionGroupID] {
			if m.ID != b.ID && !m.IsRetired() && m.LibraryState != nil && *m.LibraryState == "organized_source" && pcHasHash(filesBy[m.ID]) {
				srcLinked = append(srcLinked, filesBy[m.ID])
			}
		}
		if !linked && len(srcLinked) == 0 {
			continue
		}
		cands = append(cands, b)
		collect(filesBy[b.ID])
		for _, rows := range srcLinked {
			collect(rows)
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].ID < cands[j].ID })
	if len(cands) == 0 {
		return []repairs.Row{}, nil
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
	if err := env.reader.journal.prime(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	env.dl = f.pcLoadTorrents(ctx, hashes)
	if env.dl.down != "" {
		_ = rep.Log(slog.LevelWarn, "partial-download copies: Deluge cannot be read, so every linked copy is listed as not judged",
			slog.String("why", env.dl.down), slog.Int("copies", len(cands)))
	}

	rows := make([]repairs.Row, len(cands))
	keep := make([]bool, len(cands))
	var done atomic.Int64
	runErr := registry.RunItems(ctx, rep, indexesOf(len(cands)), func(ctx context.Context, i int) error {
		defer done.Add(1)
		rows[i], keep[i] = env.decide(ctx, cands[i])
		return nil
	}, registry.RunItemsOptions{
		Concurrency: partialCopiesWorkers,
		ErrMode:     registry.ErrModeCollect,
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
		slog.Int("torrent_linked_copies", len(cands)), slog.Int("listed", len(out)), slog.Int("clean", len(cands)-len(out)))
	return out, nil
}

// Replan reads the copy, its source and Deluge again for the one row.
func (f *partialCopiesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, rep registry.Reporter) (repairs.Row, error) {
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
	// The hashes this one decision can need: the copy's rows and its source's.
	var hashes []string
	ids := []string{core.ID}
	if src, _, serr := pcSourceOf(env.reader, &core); serr == nil && src != "" {
		ids = append(ids, src)
	}
	for _, id := range ids {
		rows, ferr := env.files(id)
		if ferr != nil {
			return repairs.Row{}, fmt.Errorf("read the files of %s: %w", id, ferr)
		}
		for i := range rows {
			if !rows[i].Retired && rows[i].DelugeHash != "" {
				hashes = append(hashes, rows[i].DelugeHash)
			}
		}
	}
	env.dl = f.pcLoadTorrents(ctx, hashes)
	row, ok := env.decide(ctx, &core)
	if !ok {
		return held(pcSkipNotPartial, "no file of the copy is linked to a torrent, or every one reads as a complete copy", b.Title), nil
	}
	return row, nil
}
