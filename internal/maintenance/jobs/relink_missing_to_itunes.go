// file: internal/maintenance/jobs/relink_missing_to_itunes.go
// guid: e0f6a4d5-7b8c-9d0e-1f2a-3b4c5d6e7f80

package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/mediacore/library"
)

func init() { maintenance.Register(&relinkMissingToITunesJob{}) }

type relinkMissingToITunesJob struct{}

func (j *relinkMissingToITunesJob) ID() string       { return "relink-missing-to-itunes" }
func (j *relinkMissingToITunesJob) Name() string     { return "Relink Missing to iTunes" }
func (j *relinkMissingToITunesJob) Category() string { return "iTunes" }
func (j *relinkMissingToITunesJob) Description() string {
	return "Finds books whose path no longer exists on disk and searches the iTunes library to re-link them"
}
func (j *relinkMissingToITunesJob) DefaultParams() any {
	return struct {
		DryRun bool `json:"dry_run"`
	}{DryRun: true}
}
func (j *relinkMissingToITunesJob) CanResume() bool { return false }

func (j *relinkMissingToITunesJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	iTunesRoot := config.AppConfig.ITunes.MediaRoot
	organizerRoot := libroot.Dir()

	if iTunesRoot == "" {
		return fmt.Errorf("itunes_media_root not configured; set itunes_media_root in settings")
	}
	if organizerRoot == "" {
		return fmt.Errorf("root_dir is not configured")
	}

	allBooks, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("GetAllBooksCore: %w", err)
	}

	reporter.SetTotal(len(allBooks))

	// Filename-only test; follows supported_extensions. A private list here
	// meant a .aax or .wav book could never be relinked to its iTunes track.
	audioExts := config.SupportedExtensionSet()

	relinked, unresolved, ambiguous, skipped := 0, 0, 0, 0

	for i := range allBooks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reporter.Increment()

		core := &allBooks[i]
		fp := core.FilePath
		// CutPathPrefix matches on a separator boundary: a bare HasPrefix
		// counted a sibling such as "<root>2/..." as inside the organizer root.
		rel, inRoot := pathutil.CutPathPrefix(fp, organizerRoot)
		if !inRoot {
			skipped++
			continue
		}
		if _, err := os.Stat(fp); err == nil {
			skipped++
			continue
		}

		if lockErr := booklock.Do(ctx, []string{core.ID}, func() error {
			// Hydrate for the Author read below (a heavy field the Core listing
			// lacks). This row is NOT the write target: the relink writes only
			// FilePath through ModifyBook (rmt_writeFilePath), so an apply that
			// lands during the iTunes search is not reverted (audit A1#15).
			book, herr := store.GetBookByID(core.ID)
			if herr == nil && (book == nil || book.FilePath != fp) {
				skipped++
				return nil
			}
			if herr != nil {
				slog.Warn("relink-missing-to-itunes failed to hydrate book", "book", core.ID, "herr", herr)
				unresolved++
				return nil
			}

			// Derive author name from organizer path; fall back to DB.
			rel = strings.TrimPrefix(rel, string(os.PathSeparator))
			authorName, _, _ := strings.Cut(rel, string(os.PathSeparator))
			if authorName == "" || authorName == filepath.Base(fp) {
				if book.Author != nil {
					authorName = book.Author.Name
				} else if book.AuthorID != nil {
					if a, aerr := store.GetAuthorByID(*book.AuthorID); aerr == nil && a != nil {
						authorName = a.Name
					}
				}
			}
			if authorName == "" {
				unresolved++
				return nil
			}

			matches := rmt_findInITunes(iTunesRoot, authorName, book.Title, audioExts)

			switch len(matches) {
			case 0:
				unresolved++
			case 1:
				newFP := filepath.Clean(matches[0])
				if !library.WithinRoot(newFP, iTunesRoot) {
					slog.Warn("relink-missing-to-itunes match outside iTunesRoot, skipping", "match", newFP)
					unresolved++
					break
				}
				fi, fitErr := rmt_checkTarget(store, book.ID, newFP, organizerRoot)
				if fitErr != nil {
					rmtLog.Warn("match does not fit the book's file rows, skipping book=%s err=%s",
						logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(fitErr.Error()))
					unresolved++
					break
				}
				relinked++
				if !dryRun {
					if upErr := rmt_writeFilePath(store, book.ID, newFP); upErr != nil {
						slog.Warn("relink-missing-to-itunes ModifyBook", "book", book.ID, "upErr", upErr)
						relinked--
						unresolved++
						break
					}
					rmt_updateBookFiles(store, book.ID, newFP, fi, organizerRoot)
				}
			default:
				best := rmt_disambiguate(matches, authorName, book.Title)
				if best != "" {
					best = filepath.Clean(best)
					if !library.WithinRoot(best, iTunesRoot) {
						slog.Warn("relink-missing-to-itunes best match outside iTunesRoot, skipping", "match", best)
						unresolved++
						break
					}
					fi, fitErr := rmt_checkTarget(store, book.ID, best, organizerRoot)
					if fitErr != nil {
						rmtLog.Warn("match does not fit the book's file rows, skipping book=%s err=%s",
							logger.SanitizeLogValue(book.ID), logger.SanitizeLogValue(fitErr.Error()))
						unresolved++
						break
					}
					relinked++
					if !dryRun {
						if upErr := rmt_writeFilePath(store, book.ID, best); upErr != nil {
							slog.Warn("relink-missing-to-itunes ModifyBook", "book", book.ID, "upErr", upErr)
							relinked--
							unresolved++
							break
						}
						rmt_updateBookFiles(store, book.ID, best, fi, organizerRoot)
					}
				} else {
					ambiguous++
				}
			}
			return nil
		}); lockErr != nil {
			return lockErr
		}

	}

	slog.Info("relink-missing-to-itunes relinked ambiguous unresolved skipped", "relinked", relinked, "ambiguous", ambiguous, "unresolved", unresolved, "skipped", skipped)
	slog.Info("relinked ambiguous unresolved skipped", "relinked", relinked, "ambiguous", ambiguous, "unresolved", unresolved, "skipped", skipped)
	return nil
}

// rmt_writeFilePath records the relinked path on the book row. It sets only
// FilePath, under the book's write lock (ModifyBook), so columns another writer
// commits while this job walks the iTunes tree are kept. A book that vanished
// between the listing and the write is an error, exactly as a failed
// UpdateBook was: the caller undoes its relinked count.
func rmt_writeFilePath(store maintenance.JobStore, bookID, newFP string) error {
	written, retired, err := database.ModifyLiveBook(store, bookID, func(b *database.Book) error {
		if b.FilePath == newFP {
			return database.ErrSkipBookWrite
		}
		b.FilePath = newFP
		return nil
	})
	if err != nil {
		return err
	}
	if written == nil {
		return fmt.Errorf("book %s not found", bookID)
	}
	if retired {
		return fmt.Errorf("book %s is in the trash or merged into another book; its path is left as it is", bookID)
	}
	return nil
}

// rmtLog logs through internal/logger, not log/slog: the slog guard ratchets
// direct slog calls.
var rmtLog = logger.New("relink-missing-to-itunes")

// bookFileLister is what rmt_checkTarget reads.
type bookFileLister interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// rmt_checkTarget stats target and says whether the book's library rows can be
// pointed at it. rmt_updateBookFiles gives every one of them this one path, so
// target must be a file, and there must be at most one such row: a matched album
// folder used to become the path of every file record of the book. A book with no
// library rows may take a folder, which then only becomes the book's own path.
func rmt_checkTarget(store bookFileLister, bookID, target, organizerRoot string) (os.FileInfo, error) {
	fi, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	rows, err := store.GetBookFiles(bookID)
	if err != nil {
		return nil, fmt.Errorf("read file rows: %w", err)
	}
	inLibrary := 0
	for i := range rows {
		if pathutil.IsWithin(rows[i].FilePath, organizerRoot) {
			inLibrary++
		}
	}
	switch {
	case inLibrary > 0 && !fi.Mode().IsRegular():
		return nil, fmt.Errorf("the book has %d file rows and the match is a folder: %s", inLibrary, target)
	case inLibrary > 1:
		return nil, fmt.Errorf("the book has %d file rows and the match is one file: %s", inLibrary, target)
	}
	return fi, nil
}

// rmt_updateBookFiles updates the book_file row that pointed to the old organizer
// path. The caller has passed rmt_checkTarget: there is at most one, and newFP is
// a file when there is one.
func rmt_updateBookFiles(store bookFileMutator, bookID, newFP string, fi os.FileInfo, organizerRoot string) {
	bookFiles, bfErr := store.GetBookFiles(bookID)
	if bfErr != nil {
		return
	}
	for j := range bookFiles {
		bf := &bookFiles[j]
		if !pathutil.IsWithin(bf.FilePath, organizerRoot) {
			continue
		}
		bf.FilePath = newFP
		bf.OriginalFilename = filepath.Base(newFP)
		bf.Missing = false
		if fi != nil && !fi.IsDir() {
			bf.FileSize = fi.Size()
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(newFP), "."))
			if ext != "" {
				bf.Format = ext
			}
		}
		_ = store.UpdateBookFile(bf.ID, bf)
	}
}

// normalizeForFilename normalizes a string for iTunes/macOS filename comparison.
// macOS HFS+ and iTunes replace ": " and ":" with "_ " and "_" respectively
// because colons are illegal in filenames. This function applies the same
// transformation so that "Mistborn: The Final Empire" matches the file
// "Mistborn_ The Final Empire.m4b".
func normalizeForFilename(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, ": ", "_ ")
	s = strings.ReplaceAll(s, ":", "_")
	return strings.TrimSpace(s)
}

// rmt_findInITunes searches iTunesRoot for iTunes album directories matching author+title.
func rmt_findInITunes(iTunesRoot, authorName, title string, audioExts map[string]bool) []string {
	iTunesRoot = filepath.Clean(iTunesRoot)
	titlePrefix := title
	if len(titlePrefix) > 25 {
		titlePrefix = titlePrefix[:25]
	}
	// Normalize for macOS/iTunes filename encoding: ":" → "_", ": " → "_ "
	titlePrefixLower := normalizeForFilename(titlePrefix)

	authorWord := authorName
	if idx := strings.Index(authorName, " "); idx > 0 {
		authorWord = authorName[:idx]
	}
	authorWordLower := strings.ToLower(authorWord)

	dirMatches := map[string]struct{}{}

	entries, err := os.ReadDir(iTunesRoot)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if !strings.Contains(strings.ToLower(entry.Name()), authorWordLower) {
			continue
		}
		authorDir := filepath.Join(iTunesRoot, entry.Name())

		albumEntries, err := os.ReadDir(authorDir)
		if err != nil {
			continue
		}
		for _, album := range albumEntries {
			albumPath := filepath.Join(authorDir, album.Name())
			if album.IsDir() {
				if strings.Contains(normalizeForFilename(album.Name()), titlePrefixLower) {
					dirMatches[albumPath] = struct{}{}
					continue
				}
				_ = filepath.WalkDir(albumPath, func(path string, d os.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return nil
					}
					if !audioExts[strings.ToLower(filepath.Ext(path))] {
						return nil
					}
					if strings.Contains(normalizeForFilename(filepath.Base(path)), titlePrefixLower) {
						dirMatches[albumPath] = struct{}{}
						return filepath.SkipDir
					}
					return nil
				})
			} else {
				if !audioExts[strings.ToLower(filepath.Ext(albumPath))] {
					continue
				}
				if strings.Contains(normalizeForFilename(album.Name()), titlePrefixLower) {
					dirMatches[albumPath] = struct{}{}
				}
			}
		}
	}

	// Primary pass produced matches — return them directly.
	if len(dirMatches) > 0 {
		result := make([]string, 0, len(dirMatches))
		for d := range dirMatches {
			result = append(result, d)
		}
		sort.Strings(result)
		return result
	}

	// Surname fallback: when the primary (first-word) pass finds nothing,
	// try matching iTunes directories by the author's surname — the last
	// space-delimited word of the primary author name. This handles
	// co-author directories like "Robert Jordan, Brandon Sanderson".
	surname := authorName
	if idx := strings.LastIndex(authorName, " "); idx > 0 {
		surname = authorName[idx+1:]
	}
	surnameLower := strings.ToLower(surname)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if !strings.Contains(strings.ToLower(entry.Name()), surnameLower) {
			continue
		}
		authorDir := filepath.Join(iTunesRoot, entry.Name())

		albumEntries, err := os.ReadDir(authorDir)
		if err != nil {
			continue
		}
		for _, album := range albumEntries {
			albumPath := filepath.Join(authorDir, album.Name())
			if album.IsDir() {
				if strings.Contains(strings.ToLower(album.Name()), titlePrefixLower) {
					dirMatches[albumPath] = struct{}{}
					continue
				}
				_ = filepath.WalkDir(albumPath, func(path string, d os.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return nil
					}
					if !audioExts[strings.ToLower(filepath.Ext(path))] {
						return nil
					}
					if strings.Contains(strings.ToLower(filepath.Base(path)), titlePrefixLower) {
						dirMatches[albumPath] = struct{}{}
						return filepath.SkipDir
					}
					return nil
				})
			} else {
				if !audioExts[strings.ToLower(filepath.Ext(albumPath))] {
					continue
				}
				if strings.Contains(strings.ToLower(album.Name()), titlePrefixLower) {
					dirMatches[albumPath] = struct{}{}
				}
			}
		}
	}

	result := make([]string, 0, len(dirMatches))
	for d := range dirMatches {
		result = append(result, d)
	}
	sort.Strings(result)
	return result
}

var rmt_leadingNumRE = regexp.MustCompile(`^\d+\s*[-.]?\s*`)
var rmt_trailingNumRE = regexp.MustCompile(`\s+\d+$`)

// rmt_disambiguate narrows multiple iTunes matches to a single best match using a scoring heuristic.
func rmt_disambiguate(matches []string, authorName, title string) string {
	titleLower := strings.ToLower(title)

	type candidate struct {
		path  string
		score int
	}
	cands := make([]candidate, 0, len(matches))

	for _, p := range matches {
		base := filepath.Base(p)
		ext := filepath.Ext(base)
		stemRaw := strings.TrimSuffix(base, ext)
		leadingNum := rmt_leadingNumRE.FindString(stemRaw)
		stemNoNum := rmt_leadingNumRE.ReplaceAllString(stemRaw, "")
		stemLower := strings.ToLower(stemNoNum)
		stemNorm := strings.ReplaceAll(strings.ReplaceAll(stemLower, "_", " "), ":", " ")

		sc := 0

		switch {
		case stemNorm == titleLower:
			sc += 100
		case strings.HasPrefix(stemNorm, titleLower):
			rest := stemNorm[len(titleLower):]
			switch {
			case regexp.MustCompile(`^\s+book\s+\d`).MatchString(rest),
				regexp.MustCompile(`^\s+\d+$`).MatchString(rest):
				sc += 20
			default:
				sc += 60
			}
		case strings.HasPrefix(titleLower, stemNorm) && len(stemNorm) >= 10:
			sc += 80
		case strings.Contains(stemNorm, titleLower):
			sc += 10
		}

		if rmt_trailingNumRE.MatchString(stemNorm) {
			sc -= 30
		}
		if leadingNum == "" {
			sc += 20
		} else {
			if n, nerr := strconv.Atoi(strings.TrimSpace(
				strings.TrimRight(strings.TrimRight(leadingNum, " "), "-."))); nerr == nil {
				sc -= n * 2
			}
		}

		authorDir := filepath.Base(filepath.Dir(p))
		if strings.EqualFold(authorDir, authorName) {
			sc += 40
		} else if strings.Contains(strings.ToLower(authorDir), strings.ToLower(authorName)) {
			sc += 20
		}
		sc -= len(base) / 8

		cands = append(cands, candidate{path: p, score: sc})
	}

	sort.Slice(cands, func(i, j int) bool { return cands[i].score > cands[j].score })

	if len(cands) > 1 {
		stemOf := func(p string) string {
			b := filepath.Base(p)
			s := strings.TrimSuffix(b, filepath.Ext(b))
			s = strings.ToLower(rmt_leadingNumRE.ReplaceAllString(s, ""))
			s = strings.ReplaceAll(strings.ReplaceAll(s, "_", " "), ":", " ")
			return s
		}
		first := stemOf(cands[0].path)
		allSame := true
		for _, c := range cands[1:] {
			if stemOf(c.path) != first {
				allSame = false
				break
			}
		}
		if allSame {
			return cands[0].path
		}
	}

	if len(cands) >= 2 && cands[0].score-cands[1].score >= 15 {
		return cands[0].path
	}
	if len(cands) == 1 {
		return cands[0].path
	}
	return ""
}

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *relinkMissingToITunesJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
