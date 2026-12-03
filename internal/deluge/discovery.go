// file: internal/deluge/discovery.go
// version: 1.4.1
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890
// last-edited: 2026-11-09
//
// Four-tier matching to decide if a labeled Deluge torrent is already in
// the library — run in order, stop on first hit:
//
//  1. Hash    — GetBookVersionByTorrentHash: exact, works regardless of where
//               the file moved after organize.
//  2. Path    — filepath.Join(save_path, name) is a prefix of Book.FilePath:
//               catches books still sitting in the download directory.
//  3. Title   — parse the torrent name into candidate title strings, check
//               against a normalised set of Book.Title values. When a title
//               match fires, Tier 4 SHA-verifies the actual files.
//  4. SHA256  — SHA256 each audio file found under content_path, query
//               GetBookByFileHash for each. A hash hit confirms the fuzzy
//               title match; a miss means it's a different edition/version.
//
// A torrent that passes all four tiers is returned as a discovery candidate.

package deluge

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

// DiscoveredTorrent is a Deluge torrent not yet tracked in the library.
type DiscoveredTorrent struct {
	Hash     string `json:"hash"`
	Name     string `json:"name"`
	SavePath string `json:"save_path"` // as Deluge reports it
	// ContentPath is the torrent's content on THIS host (save_path mapped
	// through deluge_path_mappings, joined with the name) — import this.
	ContentPath string `json:"content_path"`
	// RemoteContentPath is the same content as Deluge spells it; it differs
	// from ContentPath only when a mapping applied.
	RemoteContentPath string  `json:"remote_content_path"`
	Label             string  `json:"label"`
	State             string  `json:"state"`
	Progress          float64 `json:"progress"`
	TotalSize         int64   `json:"total_size"`
	MatchTier         string  `json:"match_tier,omitempty"` // debug: which tier matched (empty = new)
	// Status classifies the candidate (DiscoveryStatus*). It is computed from
	// what is on this host's disk and what Deluge still knows, never from the
	// torrent state alone: a torrent whose metadata Deluge lost stays
	// "Downloading" forever whatever is on disk.
	Status string `json:"status"`
	// Reason is one sentence saying why Status is what it is.
	Reason string `json:"reason"`
}

// Discovery statuses. Every status but DiscoveryStatusDownloading is a
// stranded download: Deluge is done with it (or can no longer say), and it is
// in no book. None of them is imported by discovery; it only reports.
const (
	// DiscoveryStatusFinished: Deluge reports it complete, its content is on
	// this host, and no book holds it. The ordinary stranded download (the
	// completion move never ran, or ran to a folder nothing imports from).
	DiscoveryStatusFinished = "finished"
	// DiscoveryStatusMetadataLost: Deluge lost the .torrent metadata (no size,
	// no file list), its content is on this host, and no book holds it.
	// Completeness cannot be verified from Deluge; review before importing.
	DiscoveryStatusMetadataLost = "metadata_lost"
	// DiscoveryStatusNotOnDisk: the content path does not exist on this host.
	// Usually a save path in Deluge's container namespace with no
	// deluge_path_mappings row for it.
	DiscoveryStatusNotOnDisk = "not_on_disk"
	// DiscoveryStatusDownloading: Deluge still has it below 100%, or is still
	// fetching a freshly added magnet's metadata. Not stranded.
	DiscoveryStatusDownloading = "downloading"
)

// Stranded reports whether the candidate is a stranded download rather than
// one still in progress.
func (d DiscoveredTorrent) Stranded() bool { return d.Status != DiscoveryStatusDownloading }

// classifyDiscovered sets Status and Reason. exists is whether ContentPath is
// on this host's disk; mapped is whether a deluge_path_mappings row applied.
// A metadata-lost torrent's progress is not trusted (Deluge reports anything
// from 0 to 100 for one), so only its disk state classifies it.
//
// fetching is a torrent with no size that was added moments ago (a magnet whose
// metadata the swarm has not supplied yet): it is in progress, so it is neither
// metadata-lost nor, because its content cannot exist yet, "not on disk" for a
// reason that would send the owner to fix a mapping.
func classifyDiscovered(d *DiscoveredTorrent, metadataLost, fetching, exists, mapped bool) {
	switch {
	case fetching:
		d.Status = DiscoveryStatusDownloading
		d.Reason = "Deluge is still fetching the torrent's metadata (added within the last hour)"
	case !metadataLost && d.Progress < torrentCompletePct:
		// Deluge still has the metadata, so its progress is trustworthy, and
		// a partial download's files need not exist yet. First, so an
		// in-progress torrent is never reported as stranded.
		d.Status = DiscoveryStatusDownloading
		d.Reason = "Deluge is still downloading it"
	case !exists && !mapped:
		d.Status = DiscoveryStatusNotOnDisk
		d.Reason = "the content path does not exist on this host and no deluge_path_mappings row covers its save path"
	case !exists:
		d.Status = DiscoveryStatusNotOnDisk
		d.Reason = "the mapped content path does not exist on this host"
	case metadataLost:
		d.Status = DiscoveryStatusMetadataLost
		d.Reason = "Deluge lost the torrent's metadata (no size, no file list), so it never completes or moves it; the content is on disk but its completeness is unverified"
	default:
		d.Status = DiscoveryStatusFinished
		d.Reason = "Deluge reports it complete and no book holds its content"
	}
}

// LibraryIndex is a pre-built lookup structure used by all match tiers.
type LibraryIndex struct {
	// Tier 2: normalised current file paths → present
	Paths map[string]struct{}
	// Tier 3: normalised book titles → present
	Titles map[string]struct{}
}

// BookLister is the narrow interface needed to build a library index.
//
// ListSoftDeletedBooks is part of it because this index answers "have I seen
// this before?", and a book in the trash has definitely been seen — see
// BuildLibraryIndex.
type BookLister interface {
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	ListSoftDeletedBooks(limit, offset int, olderThan *time.Time) ([]database.Book, error)
}

// BuildLibraryIndex builds a LibraryIndex from all books in the store,
// INCLUDING soft-deleted ones.
//
// The index feeds DiscoverUnimported, which reports labeled torrents that are
// not already in the library. Soft-deleted books must count as "already in the
// library" for that question: the user trashed those books on purpose, and
// re-offering them as fresh discoveries invites re-importing exactly what was
// just removed. Restore (POST /api/v1/audiobooks/:id/restore) is the intended
// way back, not a re-download.
//
// Before 2026-08-13 they were included by accident — GetAllBooksCore's memdb
// implementation leaked soft-deleted rows. Fixing that leak would silently have
// turned every trashed book into a discovery candidate (3,953 of them on prod,
// the losers of the July dedup drain), so the inclusion is now explicit.
func BuildLibraryIndex(store BookLister) LibraryIndex {
	idx := LibraryIndex{
		Paths:  make(map[string]struct{}),
		Titles: make(map[string]struct{}),
	}
	add := func(filePath, title string) {
		if filePath != "" {
			idx.Paths[filePath] = struct{}{}
		}
		if title != "" {
			idx.Titles[NormalizeTitle(title)] = struct{}{}
		}
	}

	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		slog.Warn("deluge discovery failed to load books", "err", err)
		return idx
	}
	for _, b := range books {
		add(b.FilePath, b.Title)
	}

	// Fail SOFT here, unlike findOrphanBookFiles: a short index only causes a
	// spurious "unimported" suggestion for a human to review, whereas the
	// orphan scan's output is fed to a delete. Log loudly and carry on.
	trashed, terr := store.ListSoftDeletedBooks(0, 0, nil)
	if terr != nil {
		slog.Warn("deluge discovery could not load soft-deleted books; "+
			"trashed titles may be re-offered as unimported", "err", terr)
		return idx
	}
	for i := range trashed {
		add(trashed[i].FilePath, trashed[i].Title)
	}
	return idx
}

// ContentFingerprintStore is the subset of database.Store needed for
// content fingerprint / hash lookups.
type ContentFingerprintStore interface {
	GetBookByFileHash(hash string) (*database.Book, error)
	GetBookFileByAcoustID(fp string) (*database.BookFile, error)
	GetBookFileByAcoustIDFuzzy(fp string, minSim float64) (*database.BookFile, error)
}

// DiscoveryStore is the subset of database.Store needed by DiscoverUnimported.
type DiscoveryStore interface {
	BookLister
	GetBookVersionByTorrentHash(hash string) (*database.BookVersion, error)
	ContentFingerprintStore
}

// DiscoverUnimported fetches labeled torrents and returns those not already
// in the library according to the four-tier matching strategy.
func DiscoverUnimported(store DiscoveryStore, client *Client, label string) ([]DiscoveredTorrent, error) {
	torrents, err := client.ListTorrentsByLabel(label)
	if err != nil {
		return nil, err
	}
	if len(torrents) == 0 {
		return []DiscoveredTorrent{}, nil
	}

	idx := BuildLibraryIndex(store)
	mapper := ConfiguredPathMapper()
	now := time.Now()

	var unimported []DiscoveredTorrent
	for _, t := range torrents {
		// Tier 1: torrent hash lookup (O(1), authoritative).
		if t.Hash != "" {
			if ver, _ := store.GetBookVersionByTorrentHash(t.Hash); ver != nil {
				continue // already tracked
			}
		}

		// Tier 2: content path prefix against current file paths. The
		// path is mapped to this host first (deluge_path_mappings): book
		// rows hold host paths, so a container-spelled save path never
		// matched one. The spelled form is still tried, so a missing
		// mapping never hides a tracked torrent that matched before.
		remotePath := filepath.Join(t.SavePath, t.Name)
		contentPath, mapped := mapper.ToLocal(remotePath)
		if IsPathTracked(contentPath, idx.Paths) || (mapped && IsPathTracked(remotePath, idx.Paths)) {
			continue
		}

		// Tier 3: torrent name → title candidates against known titles.
		// When a title match fires, Tier 4 verifies actual file content.
		if IsTitleTracked(t.Name, idx.Titles) {
			if IsContentFingerprintTracked(store, contentPath) {
				continue // same audio stream — already in library
			}
			// Title matched but audio differs → different edition, surface it.
		}

		d := DiscoveredTorrent{
			Hash:              t.Hash,
			Name:              t.Name,
			SavePath:          t.SavePath,
			ContentPath:       contentPath,
			RemoteContentPath: remotePath,
			Label:             t.Label,
			State:             t.State,
			Progress:          t.Progress,
			TotalSize:         t.TotalSize,
		}
		_, statErr := os.Stat(contentPath)
		classifyDiscovered(&d, t.MetadataLost(), t.FetchingMetadata(now), statErr == nil, mapped)
		unimported = append(unimported, d)
	}
	return unimported, nil
}

// StrandedOnly keeps the candidates that are stranded downloads (every status
// but DiscoveryStatusDownloading), in order.
func StrandedOnly(in []DiscoveredTorrent) []DiscoveredTorrent {
	out := make([]DiscoveredTorrent, 0, len(in))
	for _, d := range in {
		if d.Stranded() {
			out = append(out, d)
		}
	}
	return out
}

// IsContentFingerprintTracked walks contentPath for the first audio file,
// fingerprints it with fpcalc, and checks the library via exact then fuzzy
// AcoustID match. Returns true if the audio stream is already tracked.
//
// Falls back to SHA-256 walking when fpcalc is not installed so the pipeline
// is never blocked by a missing dependency.
func IsContentFingerprintTracked(store ContentFingerprintStore, contentPath string) bool {
	if !fingerprint.Available() {
		// fpcalc not installed — fall back to SHA-256 content walk.
		hashLookup := func(hash string) bool {
			b, _ := store.GetBookByFileHash(hash)
			return b != nil
		}
		return IsContentHashTracked(contentPath, hashLookup)
	}

	// Find the first audio file under contentPath to fingerprint.
	audioExts := AudioExtensions()
	var firstAudio string
	_ = filepath.Walk(contentPath, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || firstAudio != "" {
			return nil
		}
		if audioExts.MatchPath(path) {
			firstAudio = path
		}
		return nil
	})
	if firstAudio == "" {
		return false
	}

	// Only the intro segment is compared, so only it is computed: the full
	// FileSegments set costs a duration probe plus six 300 s decodes that
	// this check would discard.
	introFP, err := fingerprint.FileHeadSegment(firstAudio)
	if err != nil {
		slog.Warn("deluge discovery fingerprint", "firstAudio", firstAudio, "err", err)
		return false
	}
	if introFP == "" {
		return false
	}

	// Exact match first (O(1) index lookup).
	if f, _ := store.GetBookFileByAcoustID(introFP); f != nil {
		return true
	}

	// Fuzzy fallback — catches minor encoding variations.
	f, _ := store.GetBookFileByAcoustIDFuzzy(introFP, fingerprint.FuzzyMinSimilarity)
	return f != nil
}

// IsPathTracked returns true if contentPath is a prefix of any known file path.
//
// Callers MUST pass filepath.Join(save_path, torrent_name) — NOT save_path
// alone. A shared download directory is a prefix of everything in it, so
// using raw save_path would mark every torrent as tracked once any file from
// that directory exists in the DB.
func IsPathTracked(contentPath string, known map[string]struct{}) bool {
	if contentPath == "" {
		return false
	}
	prefix := strings.TrimRight(contentPath, "/") + "/"
	for p := range known {
		if strings.HasPrefix(p, prefix) || p == contentPath {
			return true
		}
	}
	return false
}

// IsTitleTracked parses a torrent name into candidate titles and checks each
// against the normalised DB title set.
func IsTitleTracked(torrentName string, titles map[string]struct{}) bool {
	for _, candidate := range ParseTorrentNameCandidates(torrentName) {
		if _, ok := titles[candidate]; ok {
			return true
		}
	}
	return false
}

// AudioExtensions returns the set of file extensions we hash for content
// matching. This asks "is this file one the library would track?" — it reads
// raw bytes and decodes nothing — so it follows supported_extensions rather
// than a private list. A torrent whose payload is .aiff/.mka/.oga/.wma used to
// be reported as untracked no matter how many times it had been imported.
func AudioExtensions() audioext.Set { return config.SupportedExtensionSet() }

// IsContentHashTracked walks contentPath, SHA256s each audio file, and calls
// lookup for each hash. Returns true as soon as any hash is found in the DB.
func IsContentHashTracked(contentPath string, lookup func(string) bool) bool {
	audioExts := AudioExtensions()
	found := false
	_ = filepath.Walk(contentPath, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || found {
			return nil
		}
		if !audioExts.MatchPath(path) {
			return nil
		}
		hash, hashErr := SHA256File(path)
		if hashErr != nil {
			slog.Warn("deluge discovery sha256", "path", path, "hashErr", hashErr)
			return nil
		}
		if lookup(hash) {
			found = true
		}
		return nil
	})
	return found
}

// SHA256File returns the hex-encoded SHA256 of a file's contents.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// stripBrackets removes common annotation brackets: [Unabridged], {MP3}, (2023).
var stripBrackets = regexp.MustCompile(`[\[\]{}(][^\[\]{}()]*[\]\})]`)

// metaSuffixes are noise tokens appended to torrent names.
var metaSuffixes = regexp.MustCompile(`(?i)\b(unabridged|abridged|m4b|mp3|aax|flac|aac|ogg|retail|repack|\d{4})\b.*$`)

// ParseTorrentNameCandidates returns a set of normalised title strings derived
// from a torrent name. The typical formats handled:
//
//	"Author - Title"              → ["title", "author"]
//	"Title - Author"              → ["title", "author"]
//	"Title by Author [M4B]"       → ["title"]
//	"Author.Title.Year.M4B"       → ["author title"] (dots-as-spaces)
//	"Title (Author) [Unabridged]" → ["title"]
func ParseTorrentNameCandidates(name string) []string {
	seen := make(map[string]struct{})
	add := func(s string) {
		s = NormalizeTitle(s)
		if len(s) >= 3 {
			seen[s] = struct{}{}
		}
	}

	// Strip bracket annotations first.
	clean := stripBrackets.ReplaceAllString(name, " ")
	// Remove file-format / year suffixes.
	clean = metaSuffixes.ReplaceAllString(clean, "")
	clean = strings.TrimSpace(clean)

	// Try dash-separated "Author - Title" or "Title - Author".
	if parts := strings.SplitN(clean, " - ", 2); len(parts) == 2 {
		add(parts[0])
		add(parts[1])
	}

	// Try "Title by Author".
	if idx := strings.Index(strings.ToLower(clean), " by "); idx > 0 {
		add(clean[:idx])
	}

	// Try dot-separated names (common for scene releases).
	if strings.ContainsRune(clean, '.') && !strings.ContainsRune(clean, ' ') {
		add(strings.ReplaceAll(clean, ".", " "))
	}

	// Always include the whole cleaned name as a fallback candidate.
	add(clean)

	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	return out
}

// NormalizeTitle lowercases, strips punctuation, and collapses whitespace so
// that "The Way of Kings" and "the way of kings!" both normalise to the same
// string for comparison.
func NormalizeTitle(s string) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteRune(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}
