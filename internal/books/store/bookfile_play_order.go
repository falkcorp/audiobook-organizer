// file: internal/books/store/bookfile_play_order.go
// guid: 09b45129-f395-43ae-9de2-3beddb6658ad

package store

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// SortBookFilesForPlay puts one book's files in the order they play: disc, then
// track, then path as people read it (2 before 10). When the numbers contradict
// themselves and the file names do not, it is the path alone; see
// FileNamesDecidePlayOrder.
//
// Every reader and writer of a book's timeline uses this one order. The track
// list, its start offsets, the synthesized chapters, a merge's position
// mapping and the numbers write-back stamps all have to agree.
func SortBookFilesForPlay(files []BookFile) { sortForPlay(files, bookFilePlayKey) }

// sortBookFileCoresForPlay is SortBookFilesForPlay for the narrow rows.
func sortBookFileCoresForPlay(files []BookFileCore) { sortForPlay(files, (*BookFileCore).playKey) }

// SortRowsForPlay is SortBookFilesForPlay for a caller that keeps its own row
// type; key reads the three facts the order is decided from.
func SortRowsForPlay[T any](rows []T, key func(*T) (disc, track int, path string)) {
	sortForPlay(rows, func(r *T) playKey {
		d, t, p := key(r)
		return playKey{disc: d, track: t, path: p}
	})
}

func (f *BookFileCore) playKey() playKey {
	return playKey{disc: f.DiscNumber, track: f.TrackNumber, path: f.FilePath}
}

// playKey is what a file's place in its book is decided from.
type playKey struct {
	disc, track int
	path        string
}

func bookFilePlayKey(f *BookFile) playKey {
	return playKey{disc: f.DiscNumber, track: f.TrackNumber, path: f.FilePath}
}

func playKeys[T any](files []T, key func(*T) playKey) []playKey {
	keys := make([]playKey, len(files))
	for i := range files {
		keys[i] = key(&files[i])
	}
	return keys
}

func sortForPlay[T any](files []T, key func(*T) playKey) {
	byPath := namesDecidePlayOrder(playKeys(files, key))
	sort.SliceStable(files, func(i, j int) bool {
		a, b := key(&files[i]), key(&files[j])
		if !byPath {
			if a.disc != b.disc {
				return a.disc < b.disc
			}
			if a.track != b.track {
				return a.track < b.track
			}
		}
		return util.NaturalLess(a.path, b.path)
	})
}

// FileNamesDecidePlayOrder reports whether a book's files must be ordered by
// path because their stored numbers cannot be right.
//
// Two files claiming the same disc and track prove the numbers wrong: a book
// whose files 010 to 019 are all tagged track 1 played 001, 010, 011, 012, and
// one named 101 to 822 with no disc stored played the first track of every disc
// first. The names are trusted instead only when they are a numbered sequence:
// either every path is the same text around different numbers ("CD 2/07.mp3"),
// or the files share a folder and each name starts with its own number
// ("07 - The Siege.mp3"). Names that are not such a sequence ("Epilogue.mp3")
// say nothing about order, and the stored numbers stay.
func FileNamesDecidePlayOrder(files []BookFile) bool {
	return namesDecidePlayOrder(playKeys(files, bookFilePlayKey))
}

// FileNamesAreNumbered reports whether the paths of two or more files are a
// numbered sequence, the names FileNamesDecidePlayOrder trusts.
func FileNamesAreNumbered(files []BookFile) bool {
	keys := playKeys(files, bookFilePlayKey)
	return len(keys) > 1 && (sameTextDifferentNumbers(keys) || leadingNumbersDiffer(keys))
}

func namesDecidePlayOrder(files []playKey) bool {
	if len(files) < 2 {
		return false
	}
	type position struct{ disc, track int }
	seen := make(map[position]struct{}, len(files))
	repeated := false
	for i := range files {
		if files[i].track <= 0 {
			continue
		}
		at := position{files[i].disc, files[i].track}
		if _, dup := seen[at]; dup {
			repeated = true
			break
		}
		seen[at] = struct{}{}
	}
	return repeated && (sameTextDifferentNumbers(files) || leadingNumbersDiffer(files))
}

// sameTextDifferentNumbers reports whether the paths differ only in their
// digits, and no two carry the same numbers.
func sameTextDifferentNumbers(files []playKey) bool {
	text := ""
	numbers := make(map[string]struct{}, len(files))
	for i := range files {
		t, n := splitDigits(strings.ToLower(files[i].path))
		if i == 0 {
			text = t
		} else if t != text {
			return false
		}
		if _, dup := numbers[n]; dup {
			return false
		}
		numbers[n] = struct{}{}
	}
	return true
}

// leadingNumbersDiffer reports whether the files share one folder and each name
// starts with a number no other name starts with.
func leadingNumbersDiffer(files []playKey) bool {
	dir := filepath.Dir(files[0].path)
	numbers := make(map[string]struct{}, len(files))
	for i := range files {
		if filepath.Dir(files[i].path) != dir {
			return false
		}
		name := filepath.Base(files[i].path)
		digits := name[:len(name)-len(strings.TrimLeft(name, "0123456789"))]
		if digits == "" {
			return false
		}
		n := strings.TrimLeft(digits, "0")
		if _, dup := numbers[n]; dup {
			return false
		}
		numbers[n] = struct{}{}
	}
	return true
}

// splitDigits separates s into its text, with each digit run replaced by one
// marker, and its numbers without leading zeros.
func splitDigits(s string) (text, numbers string) {
	var t, n strings.Builder
	for i := 0; i < len(s); {
		if s[i] < '0' || s[i] > '9' {
			t.WriteByte(s[i])
			i++
			continue
		}
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		t.WriteByte(0)
		n.WriteString(strings.TrimLeft(s[start:i], "0"))
		n.WriteByte('/')
	}
	return t.String(), n.String()
}
