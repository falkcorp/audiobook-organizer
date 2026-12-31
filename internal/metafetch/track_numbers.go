// file: internal/metafetch/track_numbers.go
// guid: d558033b-af34-4211-9c87-f9c62e0107f7

package metafetch

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// fileTrack is the track number a tag write gives one file of a multi-file book.
type fileTrack struct {
	num, total int    // for the generated chapter title; num 0 when unknown
	tag        string // the "track" tag to write; "" leaves the file's own alone
}

// copiesOf gives, for each file, the index of the file it is a copy of, or its
// own. The app plays one of a set of copies and finds the set by equal checksums,
// or by equal names, sizes and lengths. Tags that differ between copies end that,
// and the book then plays every copy: a 4 hour book with three copies became 12
// hours (2026-12-30).
func copiesOf(book *database.Book, files []database.BookFile) []int {
	skipped := map[string]bool{}
	for _, f := range database.SplitOwnFolderFiles(book, files).Copies {
		skipped[f.ID] = true
	}
	original := make([]int, len(files))
	for i := range files {
		original[i] = i
		if len(skipped) == 0 {
			continue
		}
		for j := range i {
			// Only a pair the app itself treats as copies: it knows reasons from the
			// whole book why two alike files are not.
			if original[j] == j && (skipped[files[i].ID] || skipped[files[j].ID]) && database.IsBookFileCopy(files[i], files[j]) {
				original[i] = j
				break
			}
		}
	}
	return original
}

// withChecksums returns files with the checksum filled in where a record has none
// and another file of the book has the same size on disk. Without it copiesOf
// misses that copy, and the write then makes the two differ for good. The records
// themselves are left alone: the tag write stores each file's new checksum.
func (mfs *Service) withChecksums(ctx context.Context, files []database.BookFile) []database.BookFile {
	sizes := make([]int64, len(files))
	count := map[int64]int{}
	for i, f := range files {
		if st, err := os.Stat(f.FilePath); err == nil && st.Mode().IsRegular() {
			sizes[i] = st.Size()
			count[sizes[i]]++
		}
	}
	var missing []int
	for i, f := range files {
		if f.FileHash == "" && count[sizes[i]] > 1 && sizes[i] > 0 {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return files
	}
	out := slices.Clone(files)
	mfs.runFileWrites(ctx, len(missing), func(n int) {
		i := missing[n]
		hash, err := filehash.BookFileHash(out[i].FilePath)
		if err != nil {
			trackNumberLog.Warn("no checksum for %s, a copy of it may get its own track number: %v",
				logger.SanitizeLogValue(out[i].FilePath), err)
			return
		}
		out[i].FileHash, out[i].FileSize = hash, sizes[i]
	})
	return out
}

// numberOriginals is numberTracks over the files that are no copies (copiesOf);
// a copy gets its original's number.
func numberOriginals(original []int, paths []string, tags []metadata.TagPlacement) (tracks []fileTrack, incomplete bool) {
	var ownPaths []string
	var ownTags []metadata.TagPlacement
	at := make([]int, len(original))
	for i, o := range original {
		if o == i {
			at[i] = len(ownPaths)
			ownPaths, ownTags = append(ownPaths, paths[i]), append(ownTags, tags[i])
		}
	}
	own, incomplete := numberTracks(ownPaths, ownTags)
	tracks = make([]fileTrack, len(original))
	for i, o := range original {
		tracks[i] = own[at[o]]
	}
	return tracks, incomplete
}

// numberTracks decides the track number of every file of a book, given in play
// order with what each file's tags say (zero when unreadable). incomplete
// reports a book shown to be missing parts.
//
// Files are numbered by their place, 1/N to N/N, unless their own numbers show
// that parts are missing. Then place numbers would make parts 1-9 and 20-40 of
// 40 look like a whole book of 30, and nothing left could say which parts are
// gone. Such a book keeps the numbers its files have, in the tags or else in the
// names, and a file with none is given none.
func numberTracks(paths []string, tags []metadata.TagPlacement) (tracks []fileTrack, incomplete bool) {
	tracks = make([]fileTrack, len(paths))
	if missing, trusted := missingParts(tags); missing {
		for i, p := range tags {
			tracks[i] = fileTrack{num: p.Track, total: max(p.TrackTotal, len(paths))}
		}
		return tracks, true
	} else if !trusted {
		names := make([]metadata.TagPlacement, len(paths))
		for i, p := range paths {
			names[i] = placementFromName(p)
		}
		if missing, _ := missingParts(names); missing {
			for i, p := range names {
				tracks[i] = fileTrack{num: p.Track, total: max(p.TrackTotal, len(paths))}
				if p.Track > 0 {
					tracks[i].tag = strconv.Itoa(p.Track)
				}
				if p.Track > 0 && p.TrackTotal > 0 {
					tracks[i].tag += "/" + strconv.Itoa(p.TrackTotal)
				}
			}
			return tracks, true
		}
	}
	n := strconv.Itoa(len(paths))
	for i := range tracks {
		tracks[i] = fileTrack{num: i + 1, total: len(paths), tag: strconv.Itoa(i+1) + "/" + n}
	}
	return tracks, false
}

// missingParts reports whether a book's own numbers show that it lacks parts:
// they are distinct, most files have one, and a number or a stated total is
// larger than the number of files. trusted reports that every file has a number
// and no two share one, so the answer needs no second source.
//
// Discs are judged one by one, except where the numbers run on across them.
func missingParts(ps []metadata.TagPlacement) (missing, trusted bool) {
	type disc struct{ files, highest, total int }
	discs := map[int]*disc{}
	flat := disc{files: len(ps)}
	seenFlat, seen := map[int]bool{}, map[[2]int]bool{}
	numbered, discTotal, highestDisc := 0, 0, 0
	for _, p := range ps {
		d := discs[p.Disc]
		if d == nil {
			d = &disc{}
			discs[p.Disc] = d
		}
		d.files++
		if p.Track <= 0 {
			continue
		}
		if seen[[2]int{p.Disc, p.Track}] {
			return false, false
		}
		seen[[2]int{p.Disc, p.Track}], seenFlat[p.Track] = true, true
		numbered++
		for _, x := range []*disc{d, &flat} {
			x.highest, x.total = max(x.highest, p.Track), max(x.total, p.TrackTotal)
		}
		discTotal, highestDisc = max(discTotal, p.DiscTotal), max(highestDisc, p.Disc)
	}
	if numbered*2 < len(ps) {
		return false, false
	}
	trusted = numbered == len(ps)
	short := func(d disc) bool {
		if d.highest <= d.files && d.total <= d.files {
			return false
		}
		// Without a total to back it, a number far above the file count is not a
		// part number: 101 to 212 is a disc and a track in one.
		return d.total >= d.highest || d.highest <= 3*d.files
	}
	if len(seenFlat) == numbered { // one run of numbers, whatever the discs
		if !short(flat) {
			return false, trusted
		}
		if len(discs) == 1 {
			return true, trusted
		}
	}
	if len(discs) == 1 || discs[0] != nil { // some files have a disc and some have none
		return false, trusted
	}
	if discTotal > len(discs) || highestDisc > len(discs) {
		return true, trusted
	}
	for _, d := range discs {
		if short(*d) {
			return true, trusted
		}
	}
	return false, trusted
}

var (
	// nameRangeRe is a range ("Chapter 4-6", "4-6"): one file holding several chapters,
	// whose first number is not its place among the files.
	nameRangeRe = regexp.MustCompile(`(?i)(?:^|\b(?:chapters?|ch|parts?|tracks?)\s*)\d+\s*(?:-|–|—|to)\s*\d+(?:$|\D)`)
	// nameEdgeRe is a name that is a number, or ends in one ("Book - 04").
	nameEdgeRe = regexp.MustCompile(`(?:^|\s[-–—]\s)(\d{1,3})$`)
)

// placementFromName is the position a file's name states; zero when it is
// unclear.
func placementFromName(path string) metadata.TagPlacement {
	base := strings.TrimSpace(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	if nameRangeRe.MatchString(base) {
		return metadata.TagPlacement{}
	}
	var p metadata.TagPlacement
	info := metadata.ExtractTrackInfoFromFilename(path)
	for _, f := range []struct {
		from *int
		to   *int
	}{{info.TrackNumber, &p.Track}, {info.TotalTracks, &p.TrackTotal}, {info.DiskNumber, &p.Disc}, {info.TotalDisks, &p.DiscTotal}} {
		if f.from != nil {
			*f.to = *f.from
		}
	}
	if p.Track == 0 {
		if m := nameEdgeRe.FindStringSubmatch(base); m != nil {
			p.Track, _ = strconv.Atoi(m[1])
		}
	}
	return p
}
