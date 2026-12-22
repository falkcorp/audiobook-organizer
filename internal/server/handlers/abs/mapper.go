// file: internal/server/handlers/abs/mapper.go
// guid: 7a2f58d1-0b64-4e93-8c1d-6f9047b5e2a3

package abs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"golang.org/x/sync/errgroup"
)

// itemView is everything the DTO layer needs about one book, gathered once so the
// minified, expanded and play-session shapes are all rendered from the SAME numbers.
// That is not tidiness: spec §5b requires ONE authoritative duration per book used
// consistently in media.duration, the play session and progress math, because the
// three legitimate sources disagree by ~52 ms and mixing them leaves a finished book
// stuck at 99% forever.
type itemView struct {
	Book   *database.Book
	SyncID string
	Files  []fileView

	// Chapters is the whole-book chapter timeline: the persisted chapters when
	// they fit the book's files, otherwise one synthesized chapter per track.
	Chapters []audioutil.Chapter

	// DurationSec is THE authoritative duration: the sum of the per-file durations.
	// It matches the timeline clients seek within and reproduces real ABS's
	// startOffset values exactly. Book.Duration is only a fallback for a book with
	// no files at all.
	DurationSec float64

	// SizeBytes is the sum of the per-file sizes.
	SizeBytes int64

	Authors   []database.Author
	Narrators []string
	Series    *database.Series
}

// fileView is one BookFile plus the durable file id and the on-disk facts.
type fileView struct {
	File database.BookFile
	// SyncFileID is the value exposed as `ino`. It comes from the sync_file
	// keyspace, NEVER from a real filesystem inode: this app moves and reorganizes
	// files as its core function, and an inode is not stable across a move to
	// another filesystem or a copy-then-replace, which would break every offline
	// client's cached download URL (spec §4.2b).
	SyncFileID string
	// StartOffsetSec is the cumulative offset of this file on the whole-book
	// timeline. Unrounded.
	StartOffsetSec float64
	DurationSec    float64
	SizeBytes      int64
	BirthtimeMs    int64
	MtimeMs        int64
	CtimeMs        int64
	// Exists records whether the path resolved on disk at load time. A missing file
	// still gets a track entry, because omitting it would renumber the timeline.
	Exists bool
}

// ── loading ─────────────────────────────────────────────────────────────────

// loadItemViews gathers the per-book data for a page of books.
//
// The per-book work (file listing, chapter read, and minting two kinds of durable
// id) is real I/O, so it runs in a bounded worker pool sized to runtime.NumCPU()
// rather than a serial loop — CLAUDE.md's concurrency rule. The relation lookups in
// front of it are BATCHED (one call for all authors, one for all narrators, one for
// all series) so a page never issues a query per book for them.
//
// Order is preserved: results are written into a pre-sized slice by index, never
// appended, so concurrency cannot reorder the page.
func (h *Handler) loadItemViews(ctx context.Context, books []database.Book) ([]itemView, error) {
	if len(books) == 0 {
		return nil, nil
	}

	ids := make([]string, len(books))
	seriesIDs := make([]int, 0, len(books))
	for i := range books {
		ids[i] = books[i].ID
		if books[i].SeriesID != nil {
			seriesIDs = append(seriesIDs, *books[i].SeriesID)
		}
	}

	authorsByBook, err := h.library.GetAuthorsByBookIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("load authors: %w", err)
	}
	narratorsByBook, err := h.library.GetNarratorsByBookIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("load narrators: %w", err)
	}
	seriesByID := map[int]*database.Series{}
	if len(seriesIDs) > 0 {
		seriesByID, err = h.library.GetSeriesByIDs(seriesIDs)
		if err != nil {
			return nil, fmt.Errorf("load series: %w", err)
		}
	}

	out := make([]itemView, len(books))
	dropped := make([]bool, len(books))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i := range books {
		g.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			view, err := h.loadOneItemView(&books[i], authorsByBook[books[i].ID], narratorsByBook[books[i].ID], seriesByID)
			if errors.Is(err, errRedirectedSyncID) {
				dropped[i] = true
				return nil
			}
			if err != nil {
				return err
			}
			out[i] = *view
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	kept := out[:0]
	for i := range out {
		if !dropped[i] {
			kept = append(kept, out[i])
		} else {
			warnRedirectedItemDropped(books[i].ID)
		}
	}
	return kept, nil
}

// mapperLog is the mapper's logger.
var mapperLog = logger.New("abs")

// absRedirectDropLastWarn rate-limits warnRedirectedItemDropped.
var absRedirectDropLastWarn atomic.Int64

// warnRedirectedItemDropped reports a list that tried to render a merge loser.
// Every such drop is a book whose row still passes a visibility filter while
// its sync id redirects (a contradictory primary+organized merge loser — the S1
// shape), or a caller rendering an unfiltered source; either is worth fixing at
// the source. One line per minute at most: a whole page of losers must not
// flood the journal, and the line is a signal, not a census.
func warnRedirectedItemDropped(bookID string) {
	now := time.Now().UnixMilli()
	last := absRedirectDropLastWarn.Load()
	if now-last < time.Minute.Milliseconds() || !absRedirectDropLastWarn.CompareAndSwap(last, now) {
		return
	}
	mapperLog.Warn("abs: dropped a merge loser from a list: its sync id redirects to another item: book_id=%s (rate-limited to 1/min)", bookID)
}

// errRedirectedSyncID marks a book whose sync id is a merge REDIRECT: the book
// lost a merge, and its sync item now forwards to the survivor's.
//
// 🔴 SUCH A BOOK MUST NEVER BE RENDERED AS AN ITEM (item-6 B6, 2026-09-19). Its
// libraryItemId would be the redirect id, so GET /api/items/<that id> answers a
// DIFFERENT id (the survivor's), and progress, bookmarks and downloads keyed by
// the rendered id land on another book. The ABS search did exactly this for 96
// of 652 prod hits. List callers (search, collections, playlists, sessions,
// personalized shelves) DROP the book; the single-item route is unaffected
// because it starts from the client's id and resolves forward to the survivor.
//
// Membership lists (collections, playlists) never reach this drop: they map a
// loser to its survivor first (canonicalMembers). What can reach it is a paged
// list whose source still admits a loser — only the contradictory
// primary+organized loser (absItemFilterBase excludes ordinary ones). On such a
// page `total` was computed before the drop and can exceed the rendered rows by
// the number dropped. That is accepted rather than re-counted: re-counting would
// need the guard's point-get for every book in the library on every page, and
// the discrepancy is bounded by rows that are themselves data errors, each of
// which warnRedirectedItemDropped reports.
var errRedirectedSyncID = errors.New("abs: book's sync id redirects to another item (merge loser)")

// loadItemView is the single-book path (GET /api/items/:id, play sessions).
func (h *Handler) loadItemView(ctx context.Context, book *database.Book) (*itemView, error) {
	views, err := h.loadItemViews(ctx, []database.Book{*book})
	if err != nil {
		return nil, err
	}
	if len(views) == 0 {
		// The book is a merge loser (loadItemViews dropped it). Callers answer
		// 404, not 500: the item behind this id no longer exists as itself.
		return nil, errRedirectedSyncID
	}
	if len(views) != 1 {
		return nil, fmt.Errorf("abs: loadItemView: expected 1 view, got %d", len(views))
	}
	return &views[0], nil
}

func (h *Handler) loadOneItemView(
	book *database.Book,
	authors []database.Author,
	narrators []database.Narrator,
	seriesByID map[int]*database.Series,
) (*itemView, error) {
	syncID, err := h.identity.MintOrGetSyncID(book.ID)
	if err != nil {
		return nil, fmt.Errorf("mint sync id for %s: %w", book.ID, err)
	}
	// One point-get per item. A resolve ERROR is not treated as a redirect: the
	// id is then no worse than it was before this guard existed, and failing the
	// whole page over one unreadable sync record would blank the client's grid.
	if item, rerr := h.identity.ResolveSyncItem(syncID); rerr == nil && item != nil && item.SyncID != syncID {
		return nil, errRedirectedSyncID
	}

	files, err := h.library.GetBookFiles(book.ID)
	if err != nil {
		return nil, fmt.Errorf("load files for %s: %w", book.ID, err)
	}
	// A book whose rows span its own folder and somewhere else (the iTunes
	// copy, the library copy, old chapter files) neither lists nor sums the
	// rows that are copies of a counted row — out-of-folder copies and
	// `_copyN` twins in its own folder (database.OwnFolderFiles /
	// IsBookFileCopy): they are the same content
	// again. Out-of-folder rows that are not copies (a merge's moved rows)
	// are real content and stay. The filter runs BEFORE the loop, not on the
	// sum alone, so the track list, start offsets, size and synthesized
	// chapters all describe the same timeline as DurationSec (§5b).
	// durationFor (userdata.go) and durationForBook / durationBoundsForBook
	// (progress.go) apply the same rule through countedBookFiles.
	files = database.OwnFolderFiles(book, files)
	// Track order is the playback timeline, so it must be deterministic and it must
	// match what the listener expects: disc, then track, then path as a last-resort
	// tiebreak for files with no numbering at all.
	sort.SliceStable(files, func(a, b int) bool {
		if files[a].DiscNumber != files[b].DiscNumber {
			return files[a].DiscNumber < files[b].DiscNumber
		}
		if files[a].TrackNumber != files[b].TrackNumber {
			return files[a].TrackNumber < files[b].TrackNumber
		}
		return util.NaturalLess(files[a].FilePath, files[b].FilePath)
	})

	// Mint every file's sync id in ONE call rather than one per file inside the
	// loop below. The singular form takes a process-global mutex that is held
	// across a pebble.Sync fsync, so the per-file version made a 40-file book pay
	// 40 lock acquisitions — and a 12-result search page ~480, all serialized
	// against each other AND against the metadata apply job doing the same thing.
	// That, not os.Stat (0.01 ms median on prod) and not response size, is what
	// made a broad search take 13.8-28.0 s.
	fileIDs := make([]string, 0, len(files))
	for i := range files {
		fileIDs = append(fileIDs, files[i].ID)
	}
	syncFileIDs, err := h.identity.MintOrGetSyncFileIDs(book.ID, fileIDs)
	if err != nil {
		return nil, fmt.Errorf("mint sync file ids for %s: %w", book.ID, err)
	}

	view := &itemView{Book: book, SyncID: syncID, Authors: authors}
	for i := range files {
		fv, err := h.loadFileView(files[i], syncFileIDs[files[i].ID])
		if err != nil {
			return nil, err
		}
		fv.StartOffsetSec = view.DurationSec
		view.DurationSec += fv.DurationSec
		view.SizeBytes += fv.SizeBytes
		view.Files = append(view.Files, *fv)
	}
	// A book with no BookFile rows still needs a positive duration, or Absorb
	// classifies it ebook-only and hides the play button (requirement 13).
	if len(view.Files) == 0 && book.Duration != nil {
		view.DurationSec = float64(*book.Duration)
	}
	if view.SizeBytes == 0 && book.FileSize != nil {
		view.SizeBytes = *book.FileSize
	}

	view.Chapters = h.loadChapters(book.ID, view.Files)
	view.Narrators = resolveNarrators(book, narrators)
	if book.SeriesID != nil {
		view.Series = seriesByID[*book.SeriesID]
	}
	return view, nil
}

// absBookFileLoader is the two reads countedBookFiles needs; both the
// handler's library and the userdata provider's satisfy it.
type absBookFileLoader interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
	GetBookByID(id string) (*database.Book, error)
}

// countedBookFiles returns the book (nil when it does not exist) and the file
// rows its ABS duration counts: database.OwnFolderFiles (every row except the
// copies), the same rows
// loadOneItemView lists. Every ABS duration path must go through this or
// loadOneItemView — §5b's one-duration rule breaks the moment one of them
// sums a different set of rows.
func countedBookFiles(lib absBookFileLoader, bookID string) (*database.Book, []database.BookFile, error) {
	files, err := lib.GetBookFiles(bookID)
	if err != nil {
		return nil, nil, fmt.Errorf("files for %s: %w", bookID, err)
	}
	book, err := lib.GetBookByID(bookID)
	if err != nil {
		return nil, nil, fmt.Errorf("book %s: %w", bookID, err)
	}
	return book, database.OwnFolderFiles(book, files), nil
}

// loadFileView builds one file's view. syncFileID is resolved by the caller's
// batch mint rather than minted here: this used to do its own
// MintOrGetSyncFileID, which is what put a global-mutex-plus-fsync on the
// innermost loop of every item response.
func (h *Handler) loadFileView(f database.BookFile, syncFileID string) (*fileView, error) {
	durSec, _ := f.DurationSec() // unknown is reported as 0, as before
	fv := &fileView{
		File:        f,
		SyncFileID:  syncFileID,
		DurationSec: float64(durSec),
		SizeBytes:   f.FileSize,
		BirthtimeMs: msEpoch(f.CreatedAt),
		MtimeMs:     msEpoch(f.UpdatedAt),
		CtimeMs:     msEpoch(f.UpdatedAt),
	}
	// Stat is best-effort: a missing file must not fail the whole response, because
	// one unreadable file in a 50-item page would blank the client's entire grid.
	if st, statErr := os.Stat(f.FilePath); statErr == nil {
		fv.Exists = true
		fv.SizeBytes = st.Size()
		fv.MtimeMs = st.ModTime().UnixMilli()
		if fv.CtimeMs == 0 {
			fv.CtimeMs = fv.MtimeMs
		}
	}
	return fv, nil
}

// loadChapters returns the whole-book chapter timeline.
//
// Persisted chapters win when they describe the files the book has now
// (storedChaptersFit). Otherwise one chapter per track is synthesized with
// cumulative offsets — which is exactly what real ABS does for a multi-file
// book, titling each chapter from the embedded track title rather than the
// filename (testdata/abs-fixtures/README.md item 4).
func (h *Handler) loadChapters(bookID string, files []fileView) []audioutil.Chapter {
	if h.chapters != nil {
		if stored, err := h.chapters.GetChaptersForBook(bookID); err == nil && storedChaptersFit(stored, files) {
			out := make([]audioutil.Chapter, len(stored))
			for i, c := range stored {
				out[i] = audioutil.Chapter{ID: i, StartSec: c.StartSec, EndSec: c.EndSec, Title: c.Title}
			}
			return out
		}
	}
	if len(files) == 0 {
		return nil
	}
	tracks := make([]audioutil.TrackInfo, len(files))
	for i, f := range files {
		tracks[i] = audioutil.TrackInfo{
			Title:       f.File.Title,
			Filename:    filepath.Base(f.File.FilePath),
			DurationSec: f.DurationSec,
		}
	}
	return audioutil.SynthesizeChapters(tracks)
}

// storedChaptersFit reports whether a book's persisted chapters still describe
// its files.
//
// A chapter set is saved once and no later change of the book's files updates
// it: combining, splitting, restoring or removing copies leaves the old set. A
// combined book then showed chapters for its first file only, and a split book
// kept chapters past its own end. Judging the set against the files at read
// time covers every such path, including the ones that ran before this rule.
//
//   - A set that was itself one chapter per file is never served for a
//     multi-file book: rebuilding it from the current rows gives the same
//     chapters with the current titles, and with the start offsets the tracks
//     are served with. The stored ones came from unrounded probes, while track
//     offsets add up whole seconds, so they drift apart over many files and
//     "next chapter" lands inside a track.
//   - Any other set must end where the audio ends. On a single file a set that
//     ends EARLY is kept (a container may stop marking chapters before its
//     end); one that ends late belongs to audio the book no longer has.
//
// When a file's duration is unknown the total is an undercount, so nothing can
// be judged and the stored set is kept.
func storedChaptersFit(stored []database.Chapter, files []fileView) bool {
	if len(stored) == 0 {
		return false
	}
	if len(files) == 0 {
		return true
	}
	total := 0.0
	for i := range files {
		if files[i].DurationSec <= 0 {
			return true
		}
		total += files[i].DurationSec
	}
	end := 0.0
	for i := range stored {
		end = max(end, stored[i].EndSec)
	}
	slack := max(60, total*0.02)
	if end > total+slack {
		return false
	}
	if len(files) == 1 {
		return true
	}
	if end < total-slack {
		return false
	}
	switch database.ChapterSetSource(stored) {
	case chaptersource.Synthesized:
		return false
	case chaptersource.Unknown:
		// Stored before sources were recorded: one chapter per file is what
		// the scanner built for a multi-file book.
		return len(stored) != len(files)
	}
	return true
}

// resolveNarrators picks the AUTHORITATIVE narrator source.
//
// internal/books/store holds narrators three ways (spec §12 leaves the choice to this
// phase). The decision, and the reason:
//
//	1st  the BookNarrator junction (via GetNarratorsByBookIDs) — the normalized
//	     relational source, the only one that can express multiple narrators
//	     cleanly, and the only one with a batched getter, so a page of 50 books
//	     costs one query instead of fifty.
//	2nd  Book.NarratorsJSON — a JSON array written by the importer; used only when
//	     the junction is empty, for rows written before the junction existed.
//	3rd  Book.Narrator — the single-string legacy column, last resort, split
//	     into people with util.SplitCreditNames.
//
// The fallbacks are read-only: nothing here writes back, so this function cannot
// change stored data. If the junction is ever backfilled from the other two, the
// fallbacks become dead code and can be deleted without touching callers.
// resolveNarratorsFromSummary is resolveNarrators for callers that hold a
// BookSummary rather than a full Book — the contributor-list pass, which walks
// every visible book and must not fetch 16,000 full records to read two fields.
//
// It MUST apply the same three tiers in the same order. When the tab and the book
// page disagree about who narrated a book, the tab is wrong; keeping both rules in
// this file is what makes a divergence obvious in review.
func resolveNarratorsFromSummary(s *database.BookSummary, junction []database.Narrator) []string {
	if s == nil {
		return nil
	}
	return resolveNarratorTiers(junction, s.NarratorsJSON, s.Narrator)
}

// resolveNarratorTiers holds the actual tier order, shared by both resolvers so
// there is exactly one place the precedence is defined.
func resolveNarratorTiers(junction []database.Narrator, narratorsJSON, narrator *string) []string {
	if len(junction) > 0 {
		out := make([]string, 0, len(junction))
		for _, n := range junction {
			if name := strings.TrimSpace(n.Name); name != "" {
				out = append(out, name)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if narratorsJSON != nil {
		if names := parseNarratorsJSON(*narratorsJSON); len(names) > 0 {
			return names
		}
	}
	if narrator != nil {
		if name := strings.TrimSpace(*narrator); name != "" {
			// Split the legacy column the same way every writer that DOES fill
			// the junction splits it. Metadata providers hand us a narrator
			// LIST and metafetch joins it with ", " into this column without
			// touching the junction, so a book whose cast came from Audible
			// reached the app as one "person" named "Dorrie Sacks, Justin
			// Thomas James, …" (2026-09-22). SplitCreditNames keeps
			// "Surname, Given" as one person.
			return util.SplitCreditNames(name)
		}
	}
	return nil
}

func resolveNarrators(book *database.Book, junction []database.Narrator) []string {
	if book == nil {
		return nil
	}
	return resolveNarratorTiers(junction, book.NarratorsJSON, book.Narrator)
}

// parseNarratorsJSON tolerates both shapes the column has held: a JSON array of
// strings, and a bare comma-separated string. A parse failure yields no narrators
// rather than an error — a malformed legacy value must not fail a whole page.
func parseNarratorsJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var arr []string
	if err := json.Unmarshal([]byte(raw), &arr); err == nil {
		out := make([]string, 0, len(arr))
		for _, n := range arr {
			if n = strings.TrimSpace(n); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	// A bare string, not JSON: the same splitter as the legacy column, so
	// "Surname, Given" survives here too.
	return util.SplitCreditNames(raw)
}

// ── rendering ───────────────────────────────────────────────────────────────

// metadata renders media.metadata, emitting BOTH forms of every relation.
func (h *Handler) metadata(v *itemView) bookMetadataDTO {
	b := v.Book

	authorNames := make([]string, 0, len(v.Authors))
	authorObjs := make([]idNameDTO, 0, len(v.Authors))
	for _, a := range v.Authors {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		authorNames = append(authorNames, name)
		authorObjs = append(authorObjs, idNameDTO{ID: strconv.Itoa(a.ID), Name: name})
	}

	seriesRefs := []seriesRefDTO{}
	seriesName := ""
	if v.Series != nil {
		seq, _ := seriesSequence(b)
		seriesRefs = append(seriesRefs, seriesRefDTO{
			ID: strconv.Itoa(v.Series.ID), Name: v.Series.Name, Sequence: seq,
		})
		seriesName = v.Series.Name
		if seq != nil {
			seriesName = v.Series.Name + " #" + *seq
		}
	}

	narrators := v.Narrators
	if narrators == nil {
		narrators = []string{}
	}

	title := strings.TrimSpace(b.Title)
	if title == "" {
		// §1.8.5 item 4: Book.swift:196 decodes title NON-optionally, so one null
		// title blanks the entire page. Fall back to the filename, which is what the
		// spec prescribes and abs-shim gets wrong.
		title = fallbackTitle(b, v.Files)
	}

	return bookMetadataDTO{
		Abridged:         b.Abridged != nil && *b.Abridged,
		ASIN:             b.ASIN,
		AuthorName:       strings.Join(authorNames, ", "),
		AuthorNameLF:     lastFirstJoin(authorNames),
		Authors:          authorObjs,
		Description:      b.Description,
		DescriptionPlain: b.Description,
		// The book's explicit flag (Book.Explicit; nil = not reported), so the
		// app can badge it. Who may see an explicit book at all is decided
		// server-side before anything is rendered (internal/audience).
		Explicit:      b.Explicit != nil && *b.Explicit,
		Genres:        genreList(b.Genre),
		ISBN:          firstNonEmpty(b.ISBN13, b.ISBN10),
		Language:      b.Language,
		NarratorName:  strings.Join(narrators, ", "),
		Narrators:     narrators,
		PublishedDate: nil,
		PublishedYear: yearString(b),
		Publisher:     b.Publisher,
		Series:        seriesRefs,
		SeriesName:    seriesName,
		// null when the book has none: the key must always exist (requirement 14).
		Subtitle:          firstNonEmpty(b.Subtitle),
		Title:             title,
		TitleIgnorePrefix: titleIgnorePrefix(title),
	}
}

// fallbackTitle derives a human title from the first file's name, then the book's
// own path, so `title` is never empty.
func fallbackTitle(b *database.Book, files []fileView) string {
	if len(files) > 0 && files[0].File.FilePath != "" {
		base := filepath.Base(files[0].File.FilePath)
		return strings.TrimSuffix(base, filepath.Ext(base))
	}
	if b.FilePath != "" {
		base := filepath.Base(b.FilePath)
		return strings.TrimSuffix(base, filepath.Ext(base))
	}
	return "Untitled"
}

// yearString renders publishedYear as a STRING or null — never a number.
// §1.7.2: in Dart `as String?` on a number THROWS inside a widget build(), so a
// numeric year red-screens the book detail sheet outright.
func yearString(b *database.Book) *string {
	year := b.AudiobookReleaseYear
	if year == nil {
		year = b.PrintYear
	}
	if year == nil || *year == 0 {
		return nil
	}
	s := strconv.Itoa(*year)
	return &s
}

// lastFirstJoin renders the "Last, First" author form ABS calls authorNameLF. The
// oracle turns "transl. Samuel Butler Homer" into "Homer, transl. Samuel Butler",
// i.e. the final whitespace-separated token moves to the front.
func lastFirstJoin(names []string) string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, lastFirst(n))
	}
	return strings.Join(out, ", ")
}

func lastFirst(name string) string {
	parts := strings.Fields(name)
	if len(parts) < 2 {
		return name
	}
	last := parts[len(parts)-1]
	return last + ", " + strings.Join(parts[:len(parts)-1], " ")
}

// ignorePrefixes are the leading articles ABS moves to the end for sorting. Kept in
// sync with serverSettings.sortingPrefixes, which advertises the same list.
var ignorePrefixes = []string{"the ", "a ", "an "}

// ignorePrefix renders titleIgnorePrefix: "The Odyssey" -> "Odyssey, The".
//
// It is the SERIES form (nameIgnorePrefix, the series sort): a series name is
// rewritten to its numbered-book sort form only when the whole name is a
// numbered book ("I Corinthians" → "Corinthians 1", util.SeriesSortForm), so
// "1 John Study Series" keeps its ordinary handling. Book titles use
// titleIgnorePrefix.
func ignorePrefix(name string) string {
	if form, ok := util.SeriesSortForm(name); ok {
		return form
	}
	return articleIgnorePrefix(name)
}

// titleIgnorePrefix is a BOOK title's titleIgnorePrefix. A numbered-book
// title is first rewritten to its sort form (util.NumberedBookSortForm), so
// "I Corinthians", "1 Corinthians", "First Corinthians" and the
// glyph-confused "l Corinthians" all render "Corinthians 1" and sort, and
// letter-jump, under C together instead of under I, 1, F and L; "1 John:
// Commentary" renders "John 1: Commentary". The library's own title sort
// uses the same rewrite (util.TitleSortKey).
func titleIgnorePrefix(title string) string {
	if form, ok := util.NumberedBookSortForm(title); ok {
		return form
	}
	return articleIgnorePrefix(title)
}

// articleIgnorePrefix moves a leading article to the end: "The Hobbit" →
// "Hobbit, The".
func articleIgnorePrefix(title string) string {
	lower := strings.ToLower(title)
	for _, p := range ignorePrefixes {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(title[len(p):]) + ", " + strings.TrimSpace(title[:len(p)])
		}
	}
	return title
}

// genreList is the book's genres as Audiobookshelf lists them: the stored
// genre field read by util.SplitGenres, which takes the "; " lists the
// Audible genres are written as ("Mystery, Thriller & Suspense; Romance")
// and the older comma lists from file tags alike.
func genreList(raw *string) []string {
	if raw == nil {
		return []string{}
	}
	return util.SplitGenres(*raw)
}

func firstNonEmpty(vals ...*string) *string {
	for _, v := range vals {
		if v != nil && strings.TrimSpace(*v) != "" {
			return v
		}
	}
	return nil
}

// coverPath returns the media.coverPath value: the on-disk cover if one exists, else
// null. It resolves through coverFile, so it is non-null exactly when GET
// /api/items/:id/cover would serve an image.
func (h *Handler) coverPath(book *database.Book) *string {
	p := h.coverFile(book)
	if p == "" {
		return nil
	}
	return &p
}

// minifiedMedia renders the list-response media block.
func (h *Handler) minifiedMedia(v *itemView) bookMediaDTO {
	return bookMediaDTO{
		CoverPath: h.coverPath(v.Book),
		Duration:  v.DurationSec,
		// media.id is the same 36-char sync id as the item. Keeping them equal means
		// the `mediaItemId` a client stores against progress inherits the same
		// merge-following durability as libraryItemId, instead of being a second,
		// unmanaged identity that dedup would orphan.
		ID:            v.SyncID,
		Metadata:      h.metadata(v),
		NumAudioFiles: len(v.Files),
		NumChapters:   len(v.Chapters),
		NumTracks:     len(v.Files),
		Size:          v.SizeBytes,
		Tags:          []string{},
	}
}

// expandedMedia renders the ?expanded=1 media block, including the playback timeline.
func (h *Handler) expandedMedia(v *itemView) bookMediaExpandedDTO {
	return bookMediaExpandedDTO{
		bookMediaDTO:  h.minifiedMedia(v),
		AudioFiles:    h.audioFiles(v),
		Chapters:      chapterDTOs(v.Chapters),
		EbookFile:     nil,
		LibraryItemID: v.SyncID,
		Tracks:        h.audioTracks(v),
	}
}

func chapterDTOs(chs []audioutil.Chapter) []chapterDTO {
	out := make([]chapterDTO, 0, len(chs))
	for i, c := range chs {
		// The id is re-derived from the position rather than copied, so it is always
		// the contiguous array index the client expects (§1.8.5 item 7).
		out = append(out, chapterDTO{ID: i, Start: c.StartSec, End: c.EndSec, Title: c.Title})
	}
	return out
}

func (h *Handler) audioFiles(v *itemView) []audioFileDTO {
	out := make([]audioFileDTO, 0, len(v.Files))
	for i := range v.Files {
		out = append(out, h.audioFile(v, i))
	}
	return out
}

// audioTracks renders media.tracks / the play session's audioTracks.
//
// Returns NIL, never an empty slice, when there are no files. Callers rely on that:
// an explicit "audioTracks": [] defeats AudioBooth's local-track fallback and kills
// playback of an already-downloaded book (§1.8.5 item 3).
func (h *Handler) audioTracks(v *itemView) []audioTrackDTO {
	if len(v.Files) == 0 {
		return nil
	}
	out := make([]audioTrackDTO, 0, len(v.Files))
	for i := range v.Files {
		f := &v.Files[i]
		out = append(out, audioTrackDTO{
			audioFileDTO: h.audioFile(v, i),
			// EXACTLY /api/items/{itemId}/file/{ino} with {ino} LAST. Absorb enforces
			// the segment count and a mismatch fails the ENTIRE download
			// (download_service.dart:1629-1660). Never session-scoped, never a
			// transcode URL.
			ContentURL:  fmt.Sprintf("/api/items/%s/file/%s", v.SyncID, f.SyncFileID),
			StartOffset: f.StartOffsetSec,
			Title:       trackTitle(f),
		})
	}
	return out
}

func trackTitle(f *fileView) string {
	if t := strings.TrimSpace(f.File.Title); t != "" {
		return t
	}
	return filepath.Base(f.File.FilePath)
}

func (h *Handler) audioFile(v *itemView, i int) audioFileDTO {
	f := &v.Files[i]
	disc := discPtr(f.File.DiscNumber)
	return audioFileDTO{
		AddedAt:       msEpoch(f.File.CreatedAt),
		BitRate:       f.File.BitrateKbps * 1000,
		ChannelLayout: channelLayout(f.File.Channels),
		Channels:      f.File.Channels,
		// A file's `chapters` are the chapters embedded in THAT file, which is a
		// narrower thing than the book's timeline. We only persist chapters per BOOK,
		// so the only case where we can honestly fill this in is a single-file book:
		// there, the book's chapters ARE that file's chapters. For a multi-file book we
		// cannot attribute a book-level chapter to a particular track, so it stays
		// empty — which is exactly what real ABS returns for the oracle's 6-mp3 set.
		Chapters:            h.audioFileChapters(v),
		Codec:               f.File.Codec,
		DiscNumFromFilename: disc,
		DiscNumFromMeta:     disc,
		Duration:            f.DurationSec,
		EmbeddedCoverArt:    nil,
		Error:               nil,
		Exclude:             f.File.SkipScan,
		Format:              f.File.Format,
		// ABS indexes tracks from 1, not 0. AudioBooth uses this index as the track
		// segment of /public/session/:id/track/:index, so an off-by-one here streams
		// the wrong file.
		Index:            i + 1,
		Ino:              f.SyncFileID,
		Language:         fileLanguage(v),
		ManuallyVerified: false,
		MetaTags:         h.metaTags(v, f),
		Metadata:         h.fileMetadata(f),
		MimeType:         mimeTypeForPath(f.File.FilePath),
		// TimeBase is a fixed placeholder: real ABS reports ffprobe's actual stream
		// time_base (e.g. 1/14112000), but this codebase does not capture time_base
		// at import, and no known client divides by this value. Owner-approved
		// 2026-08-12 as a permanent allowance instead of adding an ingest field and
		// backfill. Revisit only if a client is found to use timeBase.
		TimeBase:             "1/1000",
		TrackNumFromFilename: trackNumPtr(f.File.TrackNumber),
		TrackNumFromMeta:     trackNumFromTags(f.File.RawTags),
		UpdatedAt:            msEpoch(f.File.UpdatedAt),
	}
}

// audioFileChapters returns the per-file chapter list. See the note at its call site:
// only a single-file book can be attributed honestly.
func (h *Handler) audioFileChapters(v *itemView) []chapterDTO {
	if len(v.Files) != 1 {
		return []chapterDTO{}
	}
	return chapterDTOs(v.Chapters)
}

// fileLanguage reports the per-file STREAM language.
//
// ⚠️ FLAGGED DEVIATION, and a real data gap rather than a mapping choice. Real ABS
// fills this from ffprobe's stream language ("und" on the oracle's m4b, absent on its
// mp3s), but our scan pipeline runs ffprobe for duration only and persists no
// per-stream language, and BookFile has no column for one. So this is always null.
//
// Deliberately NOT backfilled from Book.Language: that is the CURATED metadata
// language shown in the UI (media.metadata.language), a different fact from what a
// container's audio stream declares — the oracle proves they differ, reporting
// metadata.language null and the stream "und" for the same file. Copying one into the
// other would make a curated value look like it came off the file.
//
// Zero client impact: neither AudioBooth nor Absorb reads audioFiles[].language. The
// fix belongs in the scanner (capture the ffprobe stream language), not here.
func fileLanguage(v *itemView) *string { return nil }

// trackNumPtr returns nil for an unset track number rather than a misleading 0.
func trackNumPtr(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

// trackNumFromTags reads the track number out of the LOSSLESS embedded-tag capture,
// handling the "3/24" form. It returns nil when the file carries no track tag — which
// is a real and common state, and is different from "track 0".
func trackNumFromTags(tags map[string]string) *int {
	raw, ok := tags["track"]
	if !ok {
		return nil
	}
	if slash := strings.Index(raw, "/"); slash >= 0 {
		raw = raw[:slash]
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return nil
	}
	return &n
}

// discPtr returns nil for an unset disc number so the field marshals as null,
// matching real ABS, rather than as a misleading 0.
func discPtr(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

func channelLayout(channels int) string {
	switch channels {
	case 0:
		return ""
	case 1:
		return "mono"
	case 2:
		return "stereo"
	default:
		return strconv.Itoa(channels) + " channels"
	}
}

// metaTags renders the embedded-tag block.
//
// RawTags is the LOSSLESS capture of what the file actually carried at import, so it
// WINS wherever it has a value; the book-level values are only a fallback for rows
// imported before lossless capture existed. Doing it the other way round would report
// our curated metadata as though it were embedded in the file, which is precisely the
// confusion the metadata-editor screens exist to resolve.
func (h *Handler) metaTags(v *itemView, f *fileView) metaTagsDTO {
	tags := metaTagsDTO{
		TagAlbum:  v.Book.Title,
		TagArtist: strings.Join(authorNamesOf(v), ", "),
		TagGenre:  strings.Join(genreList(v.Book.Genre), ", "),
		TagTitle:  trackTitle(f),
	}
	if v.Book.Description != nil {
		tags.TagComment = *v.Book.Description
	}
	if f.File.TrackCount > 0 && f.File.TrackNumber > 0 {
		tags.TagTrack = fmt.Sprintf("%d/%d", f.File.TrackNumber, f.File.TrackCount)
	} else if f.File.TrackNumber > 0 {
		tags.TagTrack = strconv.Itoa(f.File.TrackNumber)
	}
	for key, dst := range map[string]*string{
		"album":   &tags.TagAlbum,
		"artist":  &tags.TagArtist,
		"comment": &tags.TagComment,
		"date":    &tags.TagDate,
		"encoder": &tags.TagEncoder,
		"genre":   &tags.TagGenre,
		"title":   &tags.TagTitle,
		"track":   &tags.TagTrack,
	} {
		if val, ok := f.File.RawTags[key]; ok && strings.TrimSpace(val) != "" {
			*dst = val
		}
	}
	return tags
}

func authorNamesOf(v *itemView) []string {
	out := make([]string, 0, len(v.Authors))
	for _, a := range v.Authors {
		if n := strings.TrimSpace(a.Name); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func (h *Handler) fileMetadata(f *fileView) fileMetadataDTO {
	path := f.File.FilePath
	return fileMetadataDTO{
		BirthtimeMs: f.BirthtimeMs,
		CtimeMs:     f.CtimeMs,
		Ext:         strings.ToLower(filepath.Ext(path)),
		Filename:    filepath.Base(path),
		MtimeMs:     f.MtimeMs,
		Path:        path,
		RelPath:     filepath.Base(path),
		Size:        f.SizeBytes,
	}
}

// mimeTypeForPath maps an audiobook extension to the MIME type clients expect.
// Deliberately not mime.TypeByExtension: on some platforms that consults OS
// registries that map .m4b to a generic or wrong type, and iOS players care about
// getting exactly audio/mp4 for an MPEG-4 container.
func mimeTypeForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4b", ".m4a", ".mp4":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".opus", ".ogg":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".aax", ".aaxc":
		// DRM-protected; still reported honestly so a client can show something
		// rather than silently treating the track as absent.
		return "audio/vnd.audible.aax"
	default:
		return "application/octet-stream"
	}
}

// ── item envelopes ──────────────────────────────────────────────────────────

// minifiedItem renders the list-response library item.
func (h *Handler) minifiedItem(v *itemView) libraryItemDTO {
	dir := itemDir(v)
	return libraryItemDTO{
		// When the user added the book, not when this row was made (an
		// organize copy's row is made at organize time). The addedAt sort and
		// the Recently Added shelf order by the same value (added_at).
		AddedAt:     msEpochPtr(v.Book.EffectiveAddedAt()),
		BirthtimeMs: msEpochPtr(v.Book.CreatedAt),
		CtimeMs:     msEpochPtr(v.Book.UpdatedAt),
		FolderID:    h.folderID(),
		ID:          v.SyncID,
		// The item-level `ino` is the same durable sync id, not a filesystem inode
		// (spec §4.2b). Clients treat it as opaque.
		Ino: v.SyncID,
		// Always false: this app stores every book as a directory of one or more
		// files, and `path` above is that directory. ABS only sets isFile for a
		// loose file sitting directly in a library folder.
		IsFile:           false,
		IsInvalid:        false,
		IsMissing:        itemMissing(v),
		LibraryID:        h.libraryID(),
		Media:            h.minifiedMedia(v),
		MediaType:        "book",
		MtimeMs:          msEpochPtr(v.Book.UpdatedAt),
		NumFiles:         len(v.Files),
		OldLibraryItemID: nil,
		Path:             dir,
		RelPath:          h.relPath(dir),
		Size:             v.SizeBytes,
		UpdatedAt:        msEpochPtr(v.Book.UpdatedAt),
	}
}

// expandedItem renders the ?expanded=1 library item, including libraryFiles.
func (h *Handler) expandedItem(v *itemView) libraryItemExpandedDTO {
	base := h.minifiedItem(v)
	base.Media = h.expandedMedia(v)
	return libraryItemExpandedDTO{
		libraryItemDTO: base,
		LastScan:       msEpochPtr(v.Book.UpdatedAt),
		LibraryFiles:   h.libraryFiles(v),
		ScanVersion:    h.cfg.ServerVersion,
	}
}

func (h *Handler) libraryFiles(v *itemView) []libraryFileDTO {
	out := make([]libraryFileDTO, 0, len(v.Files))
	for i := range v.Files {
		f := &v.Files[i]
		out = append(out, libraryFileDTO{
			AddedAt:  msEpoch(f.File.CreatedAt),
			FileType: "audio",
			Ino:      f.SyncFileID,
			// null, matching real ABS: the flag is tri-state there (an ebook or a
			// cover can be marked supplementary), and every file we list is a primary
			// audio track, so "not applicable" is the honest value rather than false.
			IsSupplementary: nil,
			Metadata:        h.fileMetadata(f),
			UpdatedAt:       msEpoch(f.File.UpdatedAt),
		})
	}
	return out
}

// itemMissing reports whether NONE of the book's files resolve on disk. A partially
// missing book is still playable, so it is not reported missing — that flag greys the
// item out in both clients.
func itemMissing(v *itemView) bool {
	if len(v.Files) == 0 {
		return false
	}
	for i := range v.Files {
		if v.Files[i].Exists {
			return false
		}
	}
	return true
}

// itemDir is the directory that holds the book, which is what ABS reports as the
// item path.
//
// 🔴 THE PATH COMES FROM A PRESENT TRACK WHEN THE BOOK HAS ONE (item-6 S4,
// 2026-09-19). It used to be the first track in playback order even when that
// row was missing=true — a stale organize-destination row. For the B6 book that
// put a "Reckoners - 2 - Firefight" directory on a White Sand item and made an
// id bug look like cross-book corruption. Preference: a file the DB does not
// flag missing AND that exists on disk, then one not flagged missing, then the
// first track, then the book's own path.
func itemDir(v *itemView) string {
	pick := func(ok func(f *fileView) bool) string {
		for i := range v.Files {
			if f := &v.Files[i]; f.File.FilePath != "" && ok(f) {
				return filepath.Dir(f.File.FilePath)
			}
		}
		return ""
	}
	if dir := pick(func(f *fileView) bool { return !f.File.Missing && f.Exists }); dir != "" {
		return dir
	}
	if dir := pick(func(f *fileView) bool { return !f.File.Missing }); dir != "" {
		return dir
	}
	if dir := pick(func(*fileView) bool { return true }); dir != "" {
		return dir
	}
	if v.Book.FilePath != "" {
		return filepath.Dir(v.Book.FilePath)
	}
	return ""
}

// relPath renders the item path relative to the configured library root, falling
// back to the base name when the path lies outside it.
func (h *Handler) relPath(dir string) string {
	if h.coverRoot != "" {
		if rel, err := filepath.Rel(h.coverRoot, dir); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return filepath.Base(dir)
}

// msEpochPtr is msEpoch for the *time.Time columns the Book model uses. A nil
// column becomes 0 rather than a negative epoch, matching msEpoch's contract.
func msEpochPtr(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return msEpoch(*t)
}
