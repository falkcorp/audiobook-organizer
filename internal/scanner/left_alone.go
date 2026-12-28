// file: internal/scanner/left_alone.go
// guid: 4188bf64-2b1f-4192-8b7c-776f3ff7bc92

package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// Files a scan leaves alone on purpose (a copy of a listed book, a trashed book's
// file) get no row, so nothing says they were read. On 2026-12-28 that was 128,000
// of 320,000 files, and every scan read their 12,600 folders again for hours.
//
// A scan therefore notes, per folder, which files it left alone and what the
// decision rested on (database.ScanLeftAlone). The walk does not queue a folder
// whose note still holds. The note never decides anything else: a folder that is
// queued is judged from the start, and a note that is missing, unreadable or in
// doubt means the folder is read.
//
// Only a decision is noted, never the absence of a row, which can be a failed
// save. A file that was busy, unreadable, too fresh, still arriving or waiting for
// the AI has no decision, and one such file keeps its folder without a note. So
// does a file a listed book has a record of (recordedByListed).

// leftAloneRules is the version of the rules that decide what a scan leaves alone.
// Raise it with every change to them: all folders are then read once more.
const leftAloneRules = 1

// leftAloneMaxAge is how long a note holds at most. It bounds what the note does
// not know about. leftAloneSpread spreads the folders, so they do not all fall due
// in one scan.
const (
	leftAloneMaxAge = 21 * 24 * time.Hour
	leftAloneSpread = 14
)

// leftAloneRun collects one batch's decisions: per file, the books it rested on
// with their state at that time.
type leftAloneRun struct {
	mu    sync.Mutex
	files map[string]map[string]string
	// books are the states read so far: the pieces of one trashed book ask for it
	// a thousand times. A state older than the decision is safe, since a book that
	// changed in between no longer matches it and the folder is read again.
	books bookStates
}

// bookStates reads each book's state once. An unreadable book has the state "".
type bookStates struct{ m sync.Map }

func (c *bookStates) of(store scannerStore, id string) string {
	v, _ := c.m.LoadOrStore(id, sync.OnceValue(func() string {
		s, err := leftAloneBookState(store, id)
		if err != nil {
			return ""
		}
		return s
	}))
	return v.(func() string)()
}

type leftAloneRunKey struct{}

func withLeftAloneRun(ctx context.Context) (context.Context, *leftAloneRun) {
	r := &leftAloneRun{files: map[string]map[string]string{}}
	return context.WithValue(ctx, leftAloneRunKey{}, r), r
}

// noteLeftAlone records the decision to leave files alone because of the books
// owners. Outside a batch, or when a book cannot be read, nothing is recorded.
func noteLeftAlone(ctx context.Context, files, owners []string) {
	r, _ := ctx.Value(leftAloneRunKey{}).(*leftAloneRun)
	store := getStore()
	if r == nil || store == nil || len(files) == 0 {
		return
	}
	books := make(map[string]string, len(owners))
	for _, id := range owners {
		if books[id] = r.books.of(store, id); books[id] == "" {
			return
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range files {
		r.files[f] = books
	}
}

// noteSkip is noteLeftAlone for a skipped save. A skip that names no book is
// noted only when it rests on the files and the settings alone.
func noteSkip(ctx context.Context, s *ownershipSkip, files []string) {
	owners := s.Owners
	if s.AppendTo != "" {
		owners = append(slices.Clone(owners), s.AppendTo)
	}
	for _, h := range s.held {
		if h.owner != "" {
			owners = append(slices.Clone(owners), h.owner)
		}
	}
	if len(owners) == 0 && s.hold != holdPieces && !s.frozen {
		return
	}
	noteLeftAlone(ctx, files, owners)
}

// leftAloneBookState is a digest of everything the rules read of a book: whether
// it exists and is listed, trashed or merged, its names and length, its files as
// recorded and whether they are on disk, and which versions its group lists.
// Fields a scan stamps on every read are not part of it.
func leftAloneBookState(store scannerStore, id string) (string, error) {
	type file struct {
		Path, Hash, Original, Version string
		Size, OnDisk                  int64
		Duration                      *int
		Missing                       bool
	}
	type version struct {
		ID              string
		Primary, Trash  *bool
		State, MergedIn *string
	}
	b, err := store.GetBookByID(id)
	if err != nil {
		return "", err
	}
	if b == nil {
		return "gone", nil
	}
	versionOf := func(b *database.Book) version {
		return version{b.ID, b.IsPrimaryVersion, b.MarkedForDeletion, b.LibraryState, b.MergedIntoBookID}
	}
	var group []version
	if b.VersionGroupID != nil && *b.VersionGroupID != "" {
		members, err := store.GetBooksByVersionGroup(*b.VersionGroupID)
		if err != nil {
			return "", err
		}
		for i := range members {
			group = append(group, versionOf(&members[i]))
		}
		slices.SortFunc(group, func(a, b version) int { return strings.Compare(a.ID, b.ID) })
	}
	var author, series string
	if b.AuthorID != nil {
		a, err := store.GetAuthorByID(*b.AuthorID)
		if err != nil {
			return "", err
		}
		if a != nil {
			author = a.Name
		}
	}
	if b.SeriesID != nil {
		s, err := store.GetSeriesByID(*b.SeriesID)
		if err != nil {
			return "", err
		}
		if s != nil {
			series = s.Name
		}
	}
	rows, err := database.BookFilesIncludingRetired(store, id)
	if err != nil {
		return "", err
	}
	onDisk := func(path string) int64 {
		if fi, err := os.Stat(path); err == nil {
			return fi.Size()
		}
		return -1
	}
	files := make([]file, 0, len(rows)+1)
	files = append(files, file{Path: b.FilePath, OnDisk: min(onDisk(b.FilePath), 0)})
	for _, r := range rows {
		files = append(files, file{Path: r.FilePath, Hash: r.FileHash, Original: r.OriginalFileHash, Version: r.VersionID,
			Size: r.FileSize, OnDisk: onDisk(r.FilePath), Duration: r.Duration, Missing: r.Missing})
	}
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.Path+a.Version, b.Path+b.Version) })
	return digestOf(versionOf(b), group, b.Title, b.AuthorID, author, b.SeriesID, series, b.Narrator, b.Duration, b.QuarantineReason,
		b.FileHash, b.OriginalFileHash, b.OrganizedFileHash, files)
}

// recordedByListed reports that a listed book has a record of the file. Such a file
// waits to be read, whatever the scan decided: a copy held back beside it skips the
// whole group, the book's own changed file with it. An error, or a lookup that is
// not complete yet after a start, is a yes.
func recordedByListed(store scannerStore, path string) bool {
	rows, err := database.BookFileRowsAtPathStrict(store, path)
	if err != nil {
		return true
	}
	for i := range rows {
		if rows[i].Retired {
			continue
		}
		b, err := store.GetBookByID(rows[i].BookID)
		if err != nil {
			return true
		}
		if b != nil && !isPutAway(b) && (b.IsPrimaryVersion == nil || *b.IsPrimaryVersion) {
			return true
		}
	}
	return false
}

func digestOf(parts ...any) (string, error) {
	data, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// leftAloneRulesNow stands for the rules and every setting they read.
func leftAloneRulesNow(ctx context.Context, c *config.Config) (string, error) {
	paths, err := roots.Installed().List(ctx)
	if err != nil {
		return "", err
	}
	var enabled []string
	for _, p := range paths {
		if p.Enabled {
			enabled = append(enabled, filepath.Clean(p.Path))
		}
	}
	slices.Sort(enabled)
	return digestOf(leftAloneRules, disabledGroupingRules.Load(), enabled, libroot.Dir(), c.SupportedExtensions,
		c.ExcludePatterns, c.MinBookSizeBytes, c.CoalesceShatteredSiblings, c.ResolveChapterConsolidationThresholdMin())
}

// folderListing is the folder's audio files as one value: a file added, removed,
// resized or rewritten changes it.
func folderListing(files []database.ScanPendingFile) (string, error) {
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b database.ScanPendingFile) int { return strings.Compare(a.Path, b.Path) })
	for i := range files {
		files[i].Reason = ""
	}
	return digestOf(files)
}

// remember writes the note of a folder a batch has read to the end, or removes
// the old one when a file of the folder has no decision. After an error the next
// scan reads the folder as before.
func (r *leftAloneRun) remember(ctx context.Context, db scanServiceStore, row database.ScanPending, rules string) error {
	notes, ok := db.(database.ScanLeftAloneStore)
	if !ok {
		return nil
	}
	n := database.ScanLeftAlone{Folder: row.Folder, Listing: row.Listing, Rules: rules, Books: map[string]string{}, JudgedAt: time.Now().UTC()}
	paths := make([]string, len(row.Files))
	for i, f := range row.Files {
		paths[i] = f.Path
	}
	stamped, err := db.GetScanCacheEntries(ctx, paths)
	if err != nil {
		return err
	}
	store := getStore()
	settled := row.Listing != "" && rules != "" && store != nil
	r.mu.Lock()
	for _, f := range row.Files {
		if !settled {
			break
		}
		if fastReason(stamped, f.Path, f.Size, f.Mtime, false) == "" {
			continue // it has a record now
		}
		books, decided := r.files[f.Path]
		if !decided || f.Reason == "dirty" || recordedByListed(store, f.Path) {
			settled = false
			break
		}
		n.Files = append(n.Files, filepath.Base(f.Path))
		maps.Copy(n.Books, books)
	}
	r.mu.Unlock()
	if !settled || len(n.Files) == 0 {
		return notes.DeleteScanLeftAlone(ctx, row.Folder)
	}
	return notes.PutScanLeftAlone(ctx, n)
}

// leftAloneNotes are the notes as a walk reads them.
type leftAloneNotes struct {
	store scannerStore
	notes map[string]database.ScanLeftAlone
	rules string
	now   time.Time
	books bookStates
}

// loadLeftAlone reads the notes. Nil, which holds nothing, when they cannot be
// read.
func loadLeftAlone(ctx context.Context, db scanServiceStore, c *config.Config, log logger.Logger) *leftAloneNotes {
	s, ok := db.(database.ScanLeftAloneStore)
	store := getStore()
	if !ok || store == nil {
		return nil
	}
	notes, err := s.ListScanLeftAlone(ctx)
	rules, rerr := leftAloneRulesNow(ctx, c)
	if err != nil || rerr != nil {
		log.Warn("The notes of files left alone cannot be read, so every such folder is read again: %v %v", err, rerr)
		return nil
	}
	return &leftAloneNotes{store: store, notes: notes, rules: rules, now: time.Now()}
}

// holds reports that the scan would only leave the same files alone again: the
// folder is as it was, every file without a valid record is one it decided on,
// and the rules and the books are unchanged.
func (l *leftAloneNotes) holds(folder, listing string, unread []database.ScanPendingFile) bool {
	n, ok := l.notes[folder]
	if !ok || listing == "" || n.Listing != listing || n.Rules != l.rules || n.JudgedAt.After(l.now) {
		return false
	}
	sum := sha256.Sum256([]byte(folder))
	if l.now.Sub(n.JudgedAt) > leftAloneMaxAge+time.Duration(int(sum[0])%leftAloneSpread)*24*time.Hour {
		return false
	}
	for _, f := range unread {
		if f.Reason == "dirty" || !slices.Contains(n.Files, filepath.Base(f.Path)) || recordedByListed(l.store, f.Path) {
			return false
		}
	}
	for id, was := range n.Books {
		if l.books.of(l.store, id) != was {
			return false
		}
	}
	return true
}

// settled returns the folders whose note holds. unread are the files without a
// valid record by folder, listings the folders' folderListing.
func (l *leftAloneNotes) settled(ctx context.Context, unread map[string][]database.ScanPendingFile, listings map[string]string) map[string]bool {
	out := map[string]bool{}
	if l == nil || len(l.notes) == 0 {
		return out
	}
	var mu sync.Mutex
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(pendingWorkers())
	for folder, files := range unread {
		g.Go(func() error {
			if ctx.Err() == nil && l.holds(folder, listings[folder], files) {
				mu.Lock()
				out[folder] = true
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait() // no worker returns an error
	return out
}

// dropGone removes the notes of folders under root that no longer hold audio.
func (l *leftAloneNotes) dropGone(ctx context.Context, db scanServiceStore, root string, direct bool, seen map[string][]database.ScanPendingFile, log logger.Logger) {
	if l == nil || direct {
		return
	}
	s, ok := db.(database.ScanLeftAloneStore)
	if !ok {
		return
	}
	for folder := range l.notes {
		if seen[folder] != nil || !pathutil.IsWithin(folder, root) {
			continue
		}
		if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
			continue // still there: only its files are out of the scan for now
		}
		if err := s.DeleteScanLeftAlone(ctx, folder); err != nil {
			log.Warn("The note of the removed folder %s could not be removed: %v", folder, err)
		}
	}
}
