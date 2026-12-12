// file: internal/reconcile/itunes_heal.go
// version: 1.19.2
// guid: 7f3a1b2c-4d5e-6f7a-8b9c-0d1e2f3a4b5c
// last-edited: 2026-11-14

package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"howett.net/plist"

	"github.com/falkcorp/audiobook-organizer/internal/acoustid"
	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// resolverFailureCounters (H3, 2026-07 error-correction sweep) tracks
// per-resolver failures inside resolveAmbiguousByAcoustID and
// resolveAmbiguousByTranscription that used to be bare `continue`s —
// indistinguishable from "this candidate just isn't a match", silently
// inflating the `ambiguous` bucket in RunITunesHeal's summary. Shared by
// pointer across the RunItems worker pool (Concurrency: 16), so every field
// is an atomic counter.
type resolverFailureCounters struct {
	fpcalcFailed         atomic.Int64 // FileWholeFingerprint error/nil result
	acoustidLookupFailed atomic.Int64 // ac.Lookup error or empty title
	acoustidBelowFloor   atomic.Int64 // match scored under acoustIDHealMinScore, ignored
	whisperFailed        atomic.Int64 // pool/ffmpeg error or empty text (no stored transcript to use)
}

// warnRateLimited logs msg at Warn on the first occurrence and every 100th
// occurrence thereafter (n is the post-increment count), so a systemic
// failure (fpcalc missing, AcoustID down, Whisper model unavailable) is
// visible without spamming one line per track across a multi-thousand-track
// heal run.
func warnRateLimited(n int64, msg string, args ...any) {
	if n == 1 || n%100 == 0 {
		slog.Warn(msg, append(args, "occurrence", n)...)
	}
}

// iTunesTrack is the minimal set of fields we need from an iTunes XML track entry.
type iTunesTrack struct {
	Name         string // track/chapter title
	Artist       string // narrator or author
	Album        string // book title (used for disambiguation)
	Location     string // file://localhost/W:/... URL
	PersistentID string // unique iTunes PID
	TrackNumber  int    // chapter order number
}

// ITunesHealResult summarises a completed heal run.
type ITunesHealResult struct {
	TotalTracks int `json:"total_tracks"`
	Missing     int `json:"missing"`      // tracks whose expected path didn't exist
	Healed      int `json:"healed"`       // successfully reflinked/copied
	AlreadyGood int `json:"already_good"` // expected path already existed
	Ambiguous   int `json:"ambiguous"`    // multiple candidates, could not pick one
	NotFound    int `json:"not_found"`    // no candidate on disk at all
	Merged      int `json:"merged"`       // duplicate books collapsed during heal
	Errors      int `json:"errors"`       // reflink/copy failures
}

// ITunesHealParams is the checkpoint state for a heal run.
type ITunesHealParams struct {
	LastProcessedPID string `json:"last_processed_pid,omitempty"`
}

// ParseITunesXML reads the iTunes Library.xml plist and returns all audio tracks.
func ParseITunesXML(xmlPath string) ([]iTunesTrack, error) {
	f, err := os.Open(xmlPath)
	if err != nil {
		return nil, fmt.Errorf("open iTunes XML: %w", err)
	}
	defer f.Close()

	var lib struct {
		Tracks map[string]map[string]any `plist:"Tracks"`
	}
	if err := plist.NewDecoder(f).Decode(&lib); err != nil {
		return nil, fmt.Errorf("parse iTunes plist: %w", err)
	}

	// Follows supported_extensions; a private list here silently dropped
	// iTunes tracks whose container the library is configured to accept.
	extSet := config.SupportedExtensionSet()
	var tracks []iTunesTrack
	for _, raw := range lib.Tracks {
		loc, _ := raw["Location"].(string)
		if loc == "" {
			continue
		}
		if !extSet[strings.ToLower(filepath.Ext(loc))] {
			continue
		}
		t := iTunesTrack{Location: loc}
		t.Name, _ = raw["Name"].(string)
		t.Artist, _ = raw["Artist"].(string)
		t.Album, _ = raw["Album"].(string)
		t.PersistentID, _ = raw["Persistent ID"].(string)
		if n, ok := raw["Track Number"].(uint64); ok {
			t.TrackNumber = int(n)
		}
		tracks = append(tracks, t)
	}
	return tracks, nil
}

// TranslateITunesPath converts a file://localhost/W:/... URL to its Linux path.
//
// Translation priority:
//  1. PathMappings from config (first match wins in config order, From is the
//     Windows path prefix, matched only on a path-separator boundary).
//  2. Hardcoded W:\ → /mnt/bigdata/books/ (production constant; W:\ IS the NAS root).
//
// Returns the original location unchanged if no translation applies.
func TranslateITunesPath(location string, mappings []config.ITunesPathMap) string {
	s := strings.TrimPrefix(location, "file://localhost")
	s = strings.ReplaceAll(s, "\\", "/")
	if decoded, err := url.PathUnescape(s); err == nil {
		s = decoded
	}
	stripped := strings.TrimPrefix(s, "/")

	for _, m := range mappings {
		from := strings.ReplaceAll(m.From, "\\", "/")
		if from == "" || m.To == "" {
			continue
		}
		from = strings.TrimPrefix(from, "/")
		if from == "" {
			// A From of "/" trims to "" and has always mapped every location.
			return m.To + stripped
		}
		// Separator-boundary match: From "C:/lib" must not rewrite "C:/lib2/…".
		if rest, ok := pathutil.CutPathPrefix(stripped, from); ok {
			return m.To + rest
		}
	}

	// The literal ends in a separator, so a bare HasPrefix is already
	// boundary-safe here.
	if strings.HasPrefix(stripped, "W:/") {
		return "/mnt/bigdata/books/" + stripped[3:]
	}

	return location
}

// BuildFileIndex walks dirs in parallel and returns filename → []absolutepath.
//
// `app` names the application-owned directories that must not be indexed, and
// is a REQUIRED parameter for the reason pathutil.AppDirs documents. dirs[0]
// is the library root, inside which the application keeps a backup directory
// and an OpenLibrary dump directory; a file indexed from either becomes a
// candidate destination for HEALING an iTunes track's path, which would point
// the library at application state.
//
// The exported signature takes a resolved value rather than calling
// appdirs.Current() internally so the guard is testable without mutating
// process-wide config.
func BuildFileIndex(dirs []string, extSet map[string]bool, app pathutil.AppDirs) map[string][]string {
	var mu sync.Mutex
	index := make(map[string][]string, 200_000)

	var wg sync.WaitGroup
	for _, dir := range dirs {
		wg.Go(func() {
			_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return nil
				}
				if info.IsDir() {
					if pathutil.ShouldSkipDir(dir, path, app) {
						return filepath.SkipDir
					}
					return nil
				}
				if !extSet[strings.ToLower(filepath.Ext(path))] {
					return nil
				}
				base := filepath.Base(path)
				mu.Lock()
				index[base] = append(index[base], path)
				mu.Unlock()
				return nil
			})
		})
	}
	wg.Wait()
	return index
}

// DisambiguateMatch picks the best candidate for a track's expected path.
//
// Scoring (higher = better):
//   - Author directory in candidate path: 10 pts
//   - Album/book title word in candidate path: 1 pt each
//   - Track number embedded in candidate filename: 5 pts
//
// Returns ("", "") when no unique winner can be determined.
func DisambiguateMatch(expectedPath, artist, album string, trackNum int, candidates []string) (string, string) {
	if len(candidates) == 0 {
		return "", ""
	}
	if len(candidates) == 1 {
		return candidates[0], "high"
	}

	parts := strings.Split(expectedPath, "/")
	var expectedAuthor string
	for i, p := range parts {
		if p == "Audiobooks" && i+1 < len(parts) {
			expectedAuthor = strings.ToLower(parts[i+1])
			break
		}
	}

	type entry struct {
		path  string
		score int
	}
	scored := make([]entry, len(candidates))
	for i, h := range candidates {
		hl := strings.ToLower(h)
		score := 0
		if expectedAuthor != "" && strings.Contains(hl, expectedAuthor) {
			score += 10
		}
		for _, w := range titleWords(album) {
			if strings.Contains(hl, w) {
				score++
			}
		}
		if trackNum > 0 {
			base := strings.ToLower(filepath.Base(h))
			if strings.Contains(base, fmt.Sprintf("%03d", trackNum)) ||
				strings.Contains(base, fmt.Sprintf("%02d", trackNum)) {
				score += 5
			}
		}
		scored[i] = entry{h, score}
	}

	best, second := scored[0], entry{score: -1}
	for _, e := range scored[1:] {
		if e.score > best.score {
			second = best
			best = e
		} else if e.score > second.score {
			second = e
		}
	}
	if best.score > second.score {
		conf := "medium"
		if best.score >= 10 {
			conf = "high"
		}
		return best.path, conf
	}
	return "", ""
}

// acoustIDHealMinScore mirrors plugins/acoustid.AcoustIDOnlineMinScore (not
// imported: reconcile must not depend on a plugin package).
const acoustIDHealMinScore = 0.85

// resolveAmbiguousByDB looks up stored AcoustID fingerprints for each candidate
// from the DB (no fpcalc — data is already there from the backfill).
//
// If all candidates are acoustically identical (similarity ≥ 0.9), they are
// duplicate books from the organize bug. MergeBooks collapses them and returns
// the surviving path. Acoustically distinct candidates return ("", 0). collapse
// is the heal's one duplicate-collapse write (HealWriter.CollapseHealDuplicates,
// bound to the heal operation the undo pointer is journaled under).
func resolveAmbiguousByDB(ctx context.Context, store HealReader, collapse func(keepID string, dupIDs []string) error, candidates []string) (string, int) {
	if len(candidates) == 0 {
		return "", 0
	}
	type row struct {
		bookID string
		fp     []byte
		path   string
	}
	rows := make([]row, 0, len(candidates))
	for _, path := range candidates {
		f, err := store.GetBookFileByPath(path)
		// A legacy-era print (misdecoded bytes) is unknown, like no print. A retired
		// row is not a live candidate: GetBookFileByPath answers nil for a path only
		// a retired row holds, and the Retired test keeps this correct on a store
		// that does not filter. Its BookID is the holder, so a collapse built from it
		// would merge the holder into a book it already absorbed.
		if err != nil || f == nil || f.Retired || len(f.AcoustIDFingerprint) == 0 || !f.HasCurrentPrint() {
			return "", 0
		}
		rows = append(rows, row{f.BookID, f.AcoustIDFingerprint, path})
	}

	ref := rows[0].fp
	for _, r := range rows[1:] {
		sim, err := fingerprint.WholeFileSimilarity(ref, r.fp)
		if err != nil {
			// Unreadable stored print (empty or not whole uint32 frames):
			// that is UNKNOWN, not "acoustically distinct". Returning
			// ("", 0) is the fail-safe for both — no merge, and the
			// candidate falls through to the next resolver layer — so the
			// two outcomes must stay identical; never turn this into a
			// negative verdict that blocks later layers.
			return "", 0
		}
		if sim < 0.9 {
			return "", 0
		}
	}

	keepID := rows[0].bookID
	var dupIDs []string
	seen := map[string]bool{keepID: true}
	for _, r := range rows[1:] {
		if !seen[r.bookID] {
			dupIDs = append(dupIDs, r.bookID)
			seen[r.bookID] = true
		}
	}
	if len(dupIDs) > 0 {
		if err := collapse(keepID, dupIDs); err != nil {
			// Returning ("", 0) already fails closed — this candidate stays
			// unresolved and the heal falls through to its next layer rather
			// than repointing at a collapse that never happened. What was
			// missing is any trace of WHY: a refused collapse (a file-less
			// keeper whose losers carry the only audio route,
			// merge.FilelessPrimaryError) looked identical to "these files
			// just aren't acoustically identical". Logged with both sides so
			// the refusal is visible in the op's log instead of being
			// swallowed by the bare return.
			slog.Warn("itunes heal: refusing to collapse acoustically identical duplicates",
				"keep_book_id", keepID,
				"duplicate_book_ids", dupIDs,
				"refusal", merge.IsRefusal(err),
				"error", err)
			return "", 0
		}
	}
	return rows[0].path, len(dupIDs)
}

// collapseHealDuplicates merges dupIDs into keepID through merge.Service, the
// one merge chokepoint, so the collapse unites version groups (MergeBooks item
// 6: a duplicate's other versions follow it into the kept book's group, with
// a sibling-move journal to undo that) and writes rows through ModifyBook
// rather than a whole-row write of the kept book. It used to call the legacy
// dedup.MergeBooks, which soft-deleted each duplicate where it stood and left
// its versions behind in a group of their own.
//
// The legacy path's refusals are kept: keepID is the explicit primary, so a
// file-less keeper with a file-bearing duplicate is refused
// (FilelessPrimaryError), as is a soft-deleted keeper and any book under the
// active iTunes library; RefuseSharedAudioPaths keeps its shared-audio-path
// refusal; CarryITunesFields keeps its iTunes-provenance carry. Two changes,
// both toward refusing: a refusal now stops the whole collapse rather than
// leaving one duplicate live and carrying on, and a book with an unscanned
// file is refused (ProvisionalScanError). A duplicate already soft-deleted
// (collapsed by an earlier heal, or deleted by the user) is left as it is, as
// before; merge.Service would refuse it outright.
//
// merge.Service queues no ITL removal here (no write-back batcher), which is
// what the legacy path did too.
//
// A collapse that moves version-group siblings journals the undo pointer to
// its sibling-move journal under opID, the heal operation, so reverting the
// heal puts those siblings back (merge.MergeOptions.OperationID).
func collapseHealDuplicates(store reconcileStore, opID, keepID string, dupIDs []string) error {
	ids := []string{keepID}
	for _, id := range dupIDs {
		b, err := store.GetBookByID(id)
		if err != nil {
			return fmt.Errorf("read duplicate %s: %w", id, err)
		}
		if b == nil || b.IsSoftDeleted() {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) < 2 {
		return nil
	}
	_, err := merge.NewService(store).MergeBooksWithOptions(ids, keepID, merge.MergeOptions{
		CarryITunesFields:      true,
		RefuseSharedAudioPaths: true,
		OperationID:            opID,
	})
	return err
}

// resolveAmbiguousByBookMeta looks up each candidate's Book in the DB and
// scores its title and file path (which encodes the author directory) against
// the iTunes track's Album and Artist via word overlap. Pure DB — no API calls.
func resolveAmbiguousByBookMeta(store HealReader, track iTunesTrack, candidates []string) string {
	albumWords := titleWords(track.Album)
	artistWords := titleWords(track.Artist)
	if len(albumWords) == 0 {
		return ""
	}

	type entry struct {
		path  string
		score int
	}
	scored := make([]entry, 0, len(candidates))
	for _, path := range candidates {
		bf, err := store.GetBookFileByPath(path)
		if err != nil || bf == nil || bf.Retired {
			// A retired row's BookID is its holder, not the book the path was
			// ever scored against: it is not a candidate.
			continue
		}
		book, err := store.GetBookByID(bf.BookID)
		if err != nil || book == nil {
			continue
		}

		score := 0
		titleL := strings.ToLower(book.Title)
		for _, w := range albumWords {
			if strings.Contains(titleL, w) {
				score += 2
			}
		}
		// book.FilePath encodes the author directory; extract it for artist matching.
		pathL := strings.ToLower(book.FilePath)
		for _, w := range artistWords {
			if strings.Contains(pathL, w) {
				score++
			}
		}
		scored = append(scored, entry{path, score})
	}

	if len(scored) == 0 {
		return ""
	}
	best, second := scored[0], entry{score: -1}
	for _, e := range scored[1:] {
		if e.score > best.score {
			second = best
			best = e
		} else if e.score > second.score {
			second = e
		}
	}
	if best.score > second.score && best.score >= 4 {
		return best.path
	}
	return ""
}

// resolveAmbiguousByAcoustID fingerprints each candidate (using the stored DB
// fingerprint when available, falling back to fpcalc), submits to AcoustID,
// and picks the candidate whose returned title/artist best matches the iTunes
// track. Only invoked when layers 1–3 fail and an API key is configured.
//
// failures may be nil (tests / call sites that don't care about the counters);
// when non-nil, fpcalc failures and AcoustID lookup failures are tallied and
// rate-limited-Warn logged instead of silently `continue`-ing — before H3
// these were indistinguishable from "no match", inflating `ambiguous`.
func resolveAmbiguousByAcoustID(ctx context.Context, store HealReader, ac *acoustid.Client, track iTunesTrack, candidates []string, failures *resolverFailureCounters) string {
	albumWords := titleWords(track.Album)
	artistWords := titleWords(track.Artist)

	type entry struct {
		path  string
		score int
	}
	scored := make([]entry, 0, len(candidates))

	for _, path := range candidates {
		select {
		case <-ctx.Done():
			return ""
		default:
		}

		var rawFP []byte
		var durationSec int

		// Stored print only when it is current-era; a legacy one is not a
		// valid AcoustID submission, so fingerprint the file afresh instead.
		if bf, err := store.GetBookFileByPath(path); err == nil && bf != nil && !bf.Retired && len(bf.AcoustIDFingerprint) > 0 && bf.HasCurrentPrint() {
			rawFP = bf.AcoustIDFingerprint
			durationSec = int(bf.AcoustIDFingerprintDurationSec)
		} else {
			wf, err := fingerprint.FileWholeFingerprint(path)
			if err != nil || wf == nil {
				if failures != nil {
					n := failures.fpcalcFailed.Add(1)
					warnRateLimited(n, "itunes-heal: fpcalc fallback failed", "path", path, "err", err)
				}
				continue
			}
			rawFP = wf.Raw
			durationSec = int(wf.DurationSec)
		}

		// AcoustID's lookup needs Chromaprint's compressed form, not the
		// app's uncompressed EncodeWholeFingerprint storage form.
		encoded, encErr := fingerprint.EncodeCompressedFingerprint(rawFP)
		if encErr != nil {
			if failures != nil {
				n := failures.acoustidLookupFailed.Add(1)
				warnRateLimited(n, "itunes-heal: stored fingerprint not encodable for AcoustID", "path", path, "err", encErr)
			}
			continue
		}
		result, err := ac.Lookup(ctx, encoded, durationSec)
		// The resolver ranks candidates by the matched title, so a weak
		// match would pick a winner on noise: require the same floor as the
		// online-lookup op (AcoustIDOnlineMinScore, 0.85).
		if err == nil && result.Title != "" && result.Score < acoustIDHealMinScore {
			if failures != nil {
				n := failures.acoustidBelowFloor.Add(1)
				warnRateLimited(n, "itunes-heal: AcoustID match below score floor ignored",
					"path", path, "score", result.Score, "floor", acoustIDHealMinScore)
			}
			continue
		}
		if err != nil || result.Title == "" {
			if failures != nil {
				n := failures.acoustidLookupFailed.Add(1)
				warnRateLimited(n, "itunes-heal: AcoustID lookup failed", "path", path, "err", err)
			}
			continue
		}

		score := 0
		titleL := strings.ToLower(result.Title)
		for _, w := range albumWords {
			if strings.Contains(titleL, w) {
				score += 2
			}
		}
		for _, artist := range result.Artists {
			artistL := strings.ToLower(artist)
			for _, w := range artistWords {
				if strings.Contains(artistL, w) {
					score++
				}
			}
		}
		scored = append(scored, entry{path, score})
	}

	if len(scored) == 0 {
		return ""
	}
	best, second := scored[0], entry{score: -1}
	for _, e := range scored[1:] {
		if e.score > best.score {
			second = best
			best = e
		} else if e.score > second.score {
			second = e
		}
	}
	if best.score > second.score && best.score >= 4 {
		return best.path
	}
	return ""
}

// resolveNotFoundByPID looks up the track's iTunes Persistent ID in the DB to
// find the book's current file path. This is the most reliable not-found
// resolver: if the file was organized to a different name/location, the PID
// stored on the BookFile points directly to it — no filesystem scan needed.
func resolveNotFoundByPID(store HealReader, pid string) string {
	if pid == "" || store == nil {
		return ""
	}
	bf, err := store.GetBookFileByPID(pid)
	// GetBookFileByPID answers nil for a PID only a retired row holds; a retired
	// row's path is a retired version, never "the book's current file", so it is
	// refused here too rather than relying on the store's filter alone.
	if err != nil || bf == nil || bf.Retired || bf.FilePath == "" {
		return ""
	}
	if _, err := os.Stat(bf.FilePath); err != nil {
		return ""
	}
	return bf.FilePath
}

// transcribeClipFn is the test seam over transcribe.TranscribeIntroClip (ffmpeg
// plus one Whisper-pool request). Production code never reassigns it.
var transcribeClipFn = transcribe.TranscribeIntroClip

// storedIntroText returns the intro transcript the intro-transcribe ops already
// stored for a candidate, so heal need not transcribe the audio again.
//
// Sources, in order: the first file's own row (valid only while its
// IntroSourceHash still matches its FileHash, the ops' done marker, so a file
// replaced since is not read), then the book-level transcript. The first usable
// text wins.
//
// silent reports that the only thing stored was transcribe.SilenceSentinel. That
// is an answer, not text: every retry of the intro op got zero characters from
// the audio, so another 30 s attempt would come back empty too. The caller skips
// the candidate without a pool call and without counting a failure.
func storedIntroText(file *database.BookFile, book *database.Book) (text string, silent bool) {
	check := func(p *string) bool {
		if p == nil {
			return false
		}
		t := strings.TrimSpace(*p)
		switch t {
		case "":
			return false
		case transcribe.SilenceSentinel:
			silent = true
			return false
		}
		text = t
		return true
	}
	if file != nil && file.FileHash != "" && file.IntroSourceHash == file.FileHash && check(file.IntroTranscription) {
		return text, false
	}
	if book != nil && check(book.IntroTranscription) {
		return text, false
	}
	return "", silent
}

// resolveAmbiguousByTranscription reads the "TITLE by AUTHOR. Read by
// NARRATOR." announcement that every commercial audiobook opens with, from each
// candidate's first audio file, and picks the candidate whose parsed
// title/author best matches the iTunes track Album/Artist. This is definitive
// when all other layers have tied.
//
// The transcript comes from the intro the intro-transcribe ops already stored
// (see storedIntroText). Only a candidate with none has its first 30 seconds cut
// and sent to the self-hosted Whisper pool; heal never loads a model in this
// process and never calls a paid API.
//
// Only called when there are <=5 candidates (more indicate a structural problem
// better handled by the triage op).
//
// failures may be nil; when non-nil, pool/ffmpeg failures are tallied and
// rate-limited-Warn logged instead of a silent `continue` (see
// resolveAmbiguousByAcoustID's doc comment for why this matters, H3). A pool
// outage lands here as a failure: the candidate is unscored and nothing is
// stored. journal may be nil; when set it is the Whisper result journal the
// intro ops share.
func resolveAmbiguousByTranscription(ctx context.Context, store HealReader, track iTunesTrack, candidates []string, failures *resolverFailureCounters, journal transcribe.ResultJournal) string {
	if len(candidates) == 0 || len(candidates) > 5 {
		return ""
	}

	type entry struct {
		path  string
		score int
	}
	scored := make([]entry, 0, len(candidates))

	for _, candidatePath := range candidates {
		select {
		case <-ctx.Done():
			return ""
		default:
		}

		// Find the first audio file of this candidate's book, and the rows that
		// may already hold its intro transcript.
		firstFile := candidatePath
		var firstRow *database.BookFile
		var book *database.Book
		if bf, err := store.GetBookFileByPath(candidatePath); err == nil && bf != nil && !bf.Retired {
			if b, err := store.GetBookByID(bf.BookID); err == nil {
				book = b
			}
			files, err := store.GetBookFiles(bf.BookID)
			if err == nil && len(files) > 0 {
				if f := pickFirstFile(files); f != "" {
					firstFile = f
					for i := range files {
						if files[i].FilePath == f {
							firstRow = &files[i]
							break
						}
					}
				}
			}
		}

		text, silent := storedIntroText(firstRow, book)
		if silent {
			pkgLog.Debug("itunes-heal: stored intro is the silence sentinel, candidate unscored: %s", logger.SanitizeLogValue(firstFile))
			continue
		}
		if text == "" {
			var err error
			text, err = transcribeClipFn(ctx, firstFile, journal)
			if err != nil || text == "" {
				if failures != nil {
					n := failures.whisperFailed.Add(1)
					warnRateLimited(n, "itunes-heal: transcription failed", "path", firstFile, "err", err)
				}
				continue
			}
		}

		fields := transcribe.ParseAudiobookIntro(text)
		score := fields.MatchesTrack(track.Album, track.Artist)
		if score > 0 {
			scored = append(scored, entry{candidatePath, score})
		}
	}

	if len(scored) == 0 {
		return ""
	}
	best, second := scored[0], entry{score: -1}
	for _, e := range scored[1:] {
		if e.score > best.score {
			second = best
			best = e
		} else if e.score > second.score {
			second = e
		}
	}
	if best.score > second.score {
		return best.path
	}
	return ""
}

// pickFirstFile returns the FilePath of the first audio file in the slice
// (lowest TrackNumber, then alphabetical). Returns "" if none are audio files.
func pickFirstFile(files []database.BookFile) string {
	extSet := config.SupportedExtensionSet()
	best := ""
	bestTrack := -1
	for _, f := range files {
		if !extSet[strings.ToLower(filepath.Ext(f.FilePath))] || f.FilePath == "" {
			continue
		}
		tn := f.TrackNumber
		if best == "" || tn < bestTrack || (tn == bestTrack && f.FilePath < best) {
			best = f.FilePath
			bestTrack = tn
		}
	}
	return best
}

// fuzzyFindByAlbum searches the whole file index for a file whose PATH
// contains enough words from the iTunes album/artist to strongly suggest the
// same book. Used for not-found tracks (zero filename matches in the index).
func fuzzyFindByAlbum(track iTunesTrack, fileIndex map[string][]string) string {
	albumWords := titleWords(track.Album)
	if len(albumWords) < 2 {
		return ""
	}

	type entry struct {
		path  string
		score int
	}
	var best entry

	for _, paths := range fileIndex {
		for _, path := range paths {
			pl := strings.ToLower(path)
			score := 0
			for _, w := range albumWords {
				if strings.Contains(pl, w) {
					score += 2
				}
			}
			for _, w := range titleWords(track.Artist) {
				if strings.Contains(pl, w) {
					score++
				}
			}
			if track.TrackNumber > 0 {
				base := strings.ToLower(filepath.Base(path))
				if strings.Contains(base, fmt.Sprintf("%03d", track.TrackNumber)) ||
					strings.Contains(base, fmt.Sprintf("%02d", track.TrackNumber)) {
					score += 5
				}
			}
			if score > best.score {
				best = entry{path, score}
			}
		}
	}
	// Require at least (all album words × 2) − 2 to avoid short-title false positives.
	minScore := max(len(albumWords)*2-2, 8)
	if best.score >= minScore {
		return best.path
	}
	return ""
}

// healTrack restores a missing iTunes track by cloning it back from the
// library, falling back to a byte copy when the filesystem cannot clone.
//
// This used to shell out to `cp --reflink=always` and then to a plain `cp`.
// The plain `cp` OVERWROTE an existing destination; fileops.ReflinkOrCopy
// refuses one instead. That is the safer contract here by construction: this
// function only runs for a track the reconciler found MISSING, so a
// destination that exists means the premise no longer holds and healing it
// would clobber whatever is actually there.
func healTrack(dst, src string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o775); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	if err := fileops.ReflinkOrCopy(src, dst); err != nil {
		return fmt.Errorf("heal %s -> %s: %w", src, dst, err)
	}
	return nil
}

// titleWords returns lowercase words >3 chars from s, for overlap scoring.
func titleWords(s string) []string {
	var out []string
	for w := range strings.FieldsSeq(strings.ToLower(s)) {
		if len(w) > 3 {
			out = append(out, w)
		}
	}
	return out
}

// HealConcurrency is the heal's worker count: HEAD's RunItems Concurrency.
const HealConcurrency = 16

// HealReader is every read the heal makes: the resolvers' lookups of the rows a
// candidate path or iTunes persistent id points at.
type HealReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookFileByPath(filePath string) (*database.BookFile, error)
	GetBookFileByPID(itunesPID string) (*database.BookFile, error)
}

// HealWriter is every write the heal makes, so a shell can route them through a
// gated writer: the duplicate collapse (rows), the track reflink (a file) and the
// whisper-result journal the transcription layer records into (KV rows).
type HealWriter interface {
	// CollapseHealDuplicates merges dupIDs into keepID through merge.Service,
	// journaling the collapse's undo pointer under opID.
	CollapseHealDuplicates(opID, keepID string, dupIDs []string) error
	// HealTrack clones src to dst (or copies it when the filesystem cannot clone);
	// it refuses an existing dst.
	HealTrack(dst, src string) error
	// HealWhisperJournal is the journal shared with the intro-transcribe ops, or
	// nil when the store has no raw KV surface (the heal then runs without it).
	HealWhisperJournal() transcribe.ResultJournal
}

// HealItemsOptions are the per-loop settings the heal hands its pool: every item
// runs and the item errors are joined (HEAD's ErrModeCollect).
type HealItemsOptions struct {
	// ProgressOffset and ProgressTotal place the slice on the progress bar.
	ProgressOffset, ProgressTotal int
	// Label is the per-item progress label; called inside the worker goroutines,
	// so it reads counters atomically.
	Label func(i, total int) string
}

// HealEnv is what RunITunesHealVia takes from its shell.
type HealEnv struct {
	// Logger is the run's logger.
	Logger *slog.Logger
	// Progress reports done out of total with a note.
	Progress func(done, total int, msg string)
	// OpID is the run the duplicate collapses are journaled under.
	OpID string
	// Reader may be nil: the layers that read rows are then skipped, as HEAD
	// skipped them for a nil store.
	Reader HealReader
	// Writer carries every write.
	Writer HealWriter
	// Items runs fn over the indexes 0..n-1 on the shell's pool with
	// HealConcurrency workers.
	Items func(ctx context.Context, n int, o HealItemsOptions, fn func(ctx context.Context, i int) error) error
}

// headHealWriter is HEAD's writer: the collapse and the reflink as HEAD ran them,
// over the plugin's reconcile store.
type headHealWriter struct{ store reconcileStore }

// NewHeadHealWriter is HEAD's HealWriter over store (which may be nil).
func NewHeadHealWriter(store reconcileStore) HealWriter { return headHealWriter{store: store} }

func (w headHealWriter) CollapseHealDuplicates(opID, keepID string, dupIDs []string) error {
	return collapseHealDuplicates(w.store, opID, keepID, dupIDs)
}

func (w headHealWriter) HealTrack(dst, src string) error { return healTrack(dst, src) }

func (w headHealWriter) HealWhisperJournal() transcribe.ResultJournal {
	if w.store == nil {
		return nil
	}
	if kv, ok := any(w.store).(resultjournal.KVStore); ok {
		if j, jerr := resultjournal.New(kv, resultjournal.KindWhisperIntro); jerr == nil {
			return j
		}
	}
	return nil
}

// RunITunesHeal is HEAD's entry point called by the maintenance plugin op: the
// heal over the reporter's pool, log and progress, with the store as both halves.
func RunITunesHeal(ctx context.Context, store reconcileStore, reporter sdk.Reporter, params json.RawMessage) error {
	var cp ITunesHealParams
	if len(params) > 0 {
		_ = json.Unmarshal(params, &cp)
	}
	env := HealEnv{
		Logger: reporter.Logger(),
		Progress: func(done, total int, msg string) {
			_ = reporter.UpdateProgress(done, total, msg)
		},
		// The duplicate collapse journals its undo pointers under this run.
		OpID:   registry.ReporterOpID(reporter),
		Writer: NewHeadHealWriter(store),
		Items: func(ctx context.Context, n int, o HealItemsOptions, fn func(ctx context.Context, i int) error) error {
			idx := make([]int, n)
			for i := range idx {
				idx[i] = i
			}
			return registry.RunItems(ctx, reporter, idx, func(ctx context.Context, i int) error { return fn(ctx, i) },
				registry.RunItemsOptions{
					Concurrency:    HealConcurrency,
					ErrMode:        registry.ErrModeCollect,
					ProgressOffset: o.ProgressOffset,
					ProgressTotal:  o.ProgressTotal,
					Label:          o.Label,
				})
		},
	}
	// A nil store must leave the reader nil (a typed-nil interface would hide it).
	if store != nil {
		env.Reader = store
	}
	return RunITunesHealVia(ctx, env, cp)
}

// RunITunesHealVia is the body of RunITunesHeal over the env its shell hands it.
//
// Disambiguation pipeline (each layer only runs if the previous one tied):
//  1. DisambiguateMatch — author dir + album title words + track number in filename
//  2. resolveAmbiguousByDB — stored chromaprint byte comparison (no fpcalc);
//     identical audio → MergeBooks + heal
//  3. resolveAmbiguousByBookMeta — DB book title / file-path word overlap vs iTunes
//     Album/Artist; clear winner → heal (no API calls)
//  4. resolveAmbiguousByAcoustID — stored fingerprint (fallback fpcalc) →
//     AcoustID title+artists lookup → metadata match; rate-limited, API key required
//  5. fuzzyFindByAlbum — full index path-content scan for tracks with zero filename
//     matches; finds files in correctly-named book folders with different filenames
func RunITunesHealVia(ctx context.Context, env HealEnv, cp ITunesHealParams) error {
	cfg := config.AppConfig.ITunes
	if cfg.LibraryReadPath == "" {
		return fmt.Errorf("itunes.library_read_path not configured")
	}
	rootDir := libroot.Dir()
	if rootDir == "" {
		return fmt.Errorf("root_dir not configured")
	}

	// AcoustID client for layer 4 — nil when no key configured (layers 1–3 still work).
	var ac *acoustid.Client
	if key := config.AppConfig.AcoustIDAPIKey; key != "" {
		ac = acoustid.NewClient(key)
	}

	// Whisper result journal shared with the intro-transcribe ops, so a clip heal
	// sends is restart-safe like theirs. nil (no journal) when the store has no
	// raw KV surface; heal then runs without it.
	whisperJournal := env.Writer.HealWhisperJournal()

	log := env.Logger
	store := env.Reader
	opID := env.OpID
	log.Info("itunes-heal: parsing iTunes XML", "path", cfg.LibraryReadPath)

	allTracks, err := ParseITunesXML(cfg.LibraryReadPath)
	if err != nil {
		return fmt.Errorf("parse iTunes XML: %w", err)
	}
	log.Info("itunes-heal: parsed tracks", "count", len(allTracks))

	extSet := config.SupportedExtensionSet()
	var missing []iTunesTrack
	alreadyGood, untranslatable := 0, 0
	for _, t := range allTracks {
		expected := TranslateITunesPath(t.Location, cfg.PathMappings)
		if expected == t.Location {
			untranslatable++
			continue
		}
		if _, err := os.Stat(expected); err == nil {
			alreadyGood++
			continue
		}
		if !extSet[strings.ToLower(filepath.Ext(expected))] {
			continue
		}
		missing = append(missing, t)
	}

	env.Progress(0, 1, fmt.Sprintf(
		"iTunes XML: %d tracks | %d good | %d missing | %d untranslatable — building file index…",
		len(allTracks), alreadyGood, len(missing), untranslatable,
	))
	log.Info("itunes-heal: path check complete",
		"missing", len(missing), "already_good", alreadyGood, "untranslatable", untranslatable)

	if len(missing) == 0 {
		env.Progress(1, 1, fmt.Sprintf(
			"All %d iTunes tracks already present — nothing to heal", len(allTracks),
		))
		return nil
	}

	// Build file index: rootDir + every sibling audio directory under booksRoot.
	// Skip the iTunes source tree (itunes/) and non-audio directories.
	booksRoot := filepath.Dir(rootDir)
	indexDirs := []string{rootDir}
	// itunes/ is intentionally NOT skipped here — original iTunes media files
	// may still live there and are valid heal sources. Only the library scanner
	// must avoid it (to prevent importing iTunes source files as library books).
	skipDirs := map[string]bool{
		rootDir:                                      true,
		filepath.Join(booksRoot, "bkup"):             true,
		filepath.Join(booksRoot, "logs"):             true,
		filepath.Join(booksRoot, "playlists"):        true,
		filepath.Join(booksRoot, "snapshot-list-v1"): true,
	}
	if entries, err := os.ReadDir(booksRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			full := filepath.Join(booksRoot, e.Name())
			if !skipDirs[full] {
				indexDirs = append(indexDirs, full)
			}
		}
	}
	log.Info("itunes-heal: building file index", "dirs", len(indexDirs))
	// NOTE: skipDirs above is a hand-rolled inventory of sibling directories
	// (bkup/, logs/, playlists/, snapshot-list-v1/) under booksRoot. It is
	// deliberately left alone here -- those are siblings of the library root,
	// not children of it, and are outside what AppDirs describes. The AppDirs
	// guard covers what is found INSIDE indexDirs[0] (the library root), which
	// that inventory never addressed at all.
	fileIndex := BuildFileIndex(indexDirs, extSet, appdirs.Current())
	log.Info("itunes-heal: file index built", "unique_filenames", len(fileIndex))

	startIdx := 0
	if cp.LastProcessedPID != "" {
		for i, t := range missing {
			if t.PersistentID == cp.LastProcessedPID {
				startIdx = i + 1
				break
			}
		}
	}
	slice := missing[startIdx:]

	var (
		healed    atomic.Int64
		ambiguous atomic.Int64
		notFound  atomic.Int64
		merged    atomic.Int64
		healErrs  atomic.Int64
	)
	var resolverFailures resolverFailureCounters

	err = env.Items(ctx, len(slice), HealItemsOptions{
		ProgressOffset: startIdx,
		ProgressTotal:  len(missing),
		Label: func(i, total int) string {
			return fmt.Sprintf("Track %d/%d  healed=%d merged=%d ambig=%d missing=%d err=%d  resolver_fails(fpcalc=%d acoustid=%d whisper=%d)",
				i+1, total, healed.Load(), merged.Load(), ambiguous.Load(), notFound.Load(), healErrs.Load(),
				resolverFailures.fpcalcFailed.Load(), resolverFailures.acoustidLookupFailed.Load(), resolverFailures.whisperFailed.Load())
		},
	},
		func(ctx context.Context, i int) error {
			t := slice[i]
			expected := TranslateITunesPath(t.Location, cfg.PathMappings)

			if _, err := os.Stat(expected); err == nil {
				healed.Add(1)
				return nil
			}

			candidates := fileIndex[filepath.Base(expected)]

			// Layer 1: metadata scoring (author dir + title words + track number).
			src, _ := DisambiguateMatch(expected, t.Artist, t.Album, t.TrackNumber, candidates)

			// Layer 2: stored fingerprint comparison — no fpcalc.
			if src == "" && len(candidates) > 0 && store != nil {
				var n int
				src, n = resolveAmbiguousByDB(ctx, store, func(keepID string, dupIDs []string) error {
					return env.Writer.CollapseHealDuplicates(opID, keepID, dupIDs)
				}, candidates)
				merged.Add(int64(n))
			}

			// Layer 3: DB book title / path word-overlap — no API calls.
			if src == "" && len(candidates) > 0 && store != nil {
				src = resolveAmbiguousByBookMeta(store, t, candidates)
			}

			// Layer 4: AcoustID title lookup — only when API key is configured.
			if src == "" && len(candidates) > 0 && ac != nil {
				src = resolveAmbiguousByAcoustID(ctx, store, ac, t, candidates, &resolverFailures)
			}

			// Layer 5: PID lookup — authoritative for both ambiguous and not-found.
			// The BookFile.ITunesPersistentID index points directly to the current
			// on-disk path, bypassing filename/metadata guessing entirely.
			if src == "" && t.PersistentID != "" && store != nil {
				src = resolveNotFoundByPID(store, t.PersistentID)
			}

			// Layer 6: transcription — Whisper on the first 30s of each candidate's
			// first file; parses "TITLE by AUTHOR. Read by NARRATOR." and picks the
			// candidate whose title/author best matches the iTunes track. Definitive
			// but expensive; only runs for ≤5 still-ambiguous candidates.
			if src == "" && len(candidates) > 0 && store != nil {
				src = resolveAmbiguousByTranscription(ctx, store, t, candidates, &resolverFailures, whisperJournal)
			}

			// Layer 7: fuzzy album/artist path scan for zero-candidate not-found tracks.
			if src == "" && len(candidates) == 0 {
				src = fuzzyFindByAlbum(t, fileIndex)
			}

			switch {
			case src == "" && len(candidates) > 0:
				ambiguous.Add(1)
				log.Debug("itunes-heal: ambiguous", "expected", expected, "candidates", len(candidates))
			case src == "":
				notFound.Add(1)
				log.Debug("itunes-heal: not found on disk", "expected", expected)
			default:
				if err := env.Writer.HealTrack(expected, src); err != nil {
					healErrs.Add(1)
					log.Warn("itunes-heal: reflink failed", "dst", expected, "src", src, "err", err)
				} else {
					healed.Add(1)
				}
			}
			return nil
		},
	)
	if err != nil {
		return err
	}

	result := ITunesHealResult{
		TotalTracks: len(allTracks),
		Missing:     len(missing),
		AlreadyGood: alreadyGood,
		Healed:      int(healed.Load()),
		Ambiguous:   int(ambiguous.Load()),
		NotFound:    int(notFound.Load()),
		Merged:      int(merged.Load()),
		Errors:      int(healErrs.Load()),
	}
	resultJSON, _ := json.Marshal(result)
	log.Info("itunes-heal: complete", "result", string(resultJSON),
		"resolver_fpcalc_failed", resolverFailures.fpcalcFailed.Load(),
		"resolver_acoustid_failed", resolverFailures.acoustidLookupFailed.Load(),
		"resolver_acoustid_below_floor", resolverFailures.acoustidBelowFloor.Load(),
		"resolver_whisper_failed", resolverFailures.whisperFailed.Load(),
	)
	env.Progress(len(missing), len(missing), fmt.Sprintf(
		"Done: healed=%d  merged=%d  ambig=%d  not_found=%d  err=%d",
		result.Healed, result.Merged, result.Ambiguous, result.NotFound, result.Errors,
	))
	return nil
}
