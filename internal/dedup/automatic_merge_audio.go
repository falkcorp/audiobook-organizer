// file: internal/dedup/automatic_merge_audio.go
// guid: 4cfd9472-4a9a-405b-9db3-0b0973e4a30d

package dedup

import (
	"fmt"
	"maps"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// audioAgainstMerge says why the audio of a and b argues against merging them
// with nobody looking, or "" when it does not. The scores, identifiers and
// verdicts an unattended merge fires on describe what the books say they are;
// this asks what they hold:
//
//   - a book's audio is on disk with no file record naming it
//     (audioguard.CheckRecorded), so everything read from its records is about
//     some other file;
//   - a file its records name is gone or has another size
//     (audioguard.NotOnDisk). Both books are asked, since which one is kept is
//     decided later;
//   - both runtimes are known and are those of different recordings (runtimeGap);
//   - one is a single file far shorter than the other's many (partVsWholeRuntime).
//
// An unknown runtime does not refuse here. File rows that cannot be read do.
func (de *Engine) audioAgainstMerge(a, b *database.Book) string {
	pa, why := de.pairAudioOf(a)
	if why != "" {
		return why
	}
	pb, why := de.pairAudioOf(b)
	if why != "" {
		return why
	}
	return pa.against(pb)
}

// sharedFileIsWholeBook is the stricter question for a pair matched on one
// shared file: is that file the book, or one of many? "" means the pair's audio
// is the same as far as the records go: the same set of content hashes, or two
// known runtimes within exactRuntimeGapMax. Not knowing is a refusal, since one
// chapter in common is exactly what a stray chapter and its book share.
func (de *Engine) sharedFileIsWholeBook(a, b *database.Book) string {
	pa, why := de.pairAudioOf(a)
	if why != "" {
		return why
	}
	pb, why := de.pairAudioOf(b)
	if why != "" {
		return why
	}
	if len(pa.hashes) > 0 && maps.Equal(pa.hashes, pb.hashes) {
		return ""
	}
	if why := pa.against(pb); why != "" {
		return why
	}
	sa, okA := pa.rt.KnownSeconds()
	sb, okB := pb.rt.KnownSeconds()
	if !okA || !okB || sa <= 0 || sb <= 0 {
		return "one file is shared, and without both runtimes it cannot be told whether it is the whole of both books"
	}
	if durationPct(float64(sa), float64(sb)) > exactRuntimeGapMax {
		return fmt.Sprintf("one file is shared, but the runtimes are %s and %s", formatRuntime(sa), formatRuntime(sb))
	}
	return ""
}

type pairAudio struct {
	rt     database.BookRuntime
	rows   int
	hashes map[string]struct{}
}

func (de *Engine) pairAudioOf(b *database.Book) (pairAudio, string) {
	files, err := de.bookStore.GetBookFiles(b.ID)
	if err != nil {
		return pairAudio{}, fmt.Sprintf("could not read the files of book %s: %v", b.ID, err)
	}
	if err := audioguard.CheckRecorded(de.bookStore, b, files); err != nil {
		return pairAudio{}, err.Error()
	}
	if why := de.notOnDisk(b, files); why != "" {
		return pairAudio{}, why
	}
	hashes := map[string]struct{}{}
	for i := range files {
		h := files[i].FileHash
		if h == "" {
			h = files[i].OriginalFileHash
		}
		if h == "" {
			hashes = nil // a file with no hash: the set says nothing about the whole book
			break
		}
		hashes[h] = struct{}{}
	}
	rt, rows, _ := runtimeFromFiles(b, files, nil)
	return pairAudio{rt: rt, rows: rows, hashes: hashes}, ""
}

func (p pairAudio) against(o pairAudio) string {
	if partVsWholeRuntime(p.rt, p.rows, o.rt, o.rows) {
		return "one book is a single file much shorter than the other's files together: a part of it, not a copy"
	}
	// A gap that is a whole multiple is kept for review with a note; most such
	// pairs were not duplicates, so it is not merged unattended either.
	if refuse, note := runtimeGap(p.rt, o.rt); refuse || note != "" {
		sa, _ := p.rt.KnownSeconds()
		sb, _ := o.rt.KnownSeconds()
		return fmt.Sprintf("the runtimes are %s and %s: not shown to be one recording", formatRuntime(sa), formatRuntime(sb))
	}
	return ""
}

// DifferentRecordings says why two books, given their file rows, are not one
// recording by runtime, or "" when their runtimes do not show it. It is
// runtimeGap for a merge a person has approved: an unknown runtime, or one a
// whole multiple of the other (audio counted twice), does not refuse.
func DifferentRecordings(a *database.Book, aFiles []database.BookFile, b *database.Book, bFiles []database.BookFile) string {
	rtA, _, _ := runtimeFromFiles(a, aFiles, nil)
	rtB, _, _ := runtimeFromFiles(b, bFiles, nil)
	if refuse, _ := runtimeGap(rtA, rtB); !refuse {
		return ""
	}
	sa, _ := rtA.KnownSeconds()
	sb, _ := rtB.KnownSeconds()
	return fmt.Sprintf("they run %s and %s", formatRuntime(sa), formatRuntime(sb))
}
