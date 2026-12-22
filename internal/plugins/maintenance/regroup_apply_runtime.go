// file: internal/plugins/maintenance/regroup_apply_runtime.go
// guid: d363f377-2041-4da9-8075-3f0deea5516d

package maintenance

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/regroup"
)

// A hold can be days older than its approval, and the lengths it was judged on
// may have been missing or wrong. Both merging applies measure the books again
// before they write anything (#5651).

// recheckRuntimes refuses when more members are long enough to be whole books
// than the hold said, and returns the ones that are. A member the hold already
// counted as book-length was in front of the person who approved it. A hold
// from before the counts were recorded reads as "none". An unknown runtime is
// not evidence and does not refuse; files that cannot be read do.
func recheckRuntimes(store multidiscApplier, p regroupPayload, members []string) ([]string, error) {
	planned := make(map[string]bool, len(p.Files))
	for _, f := range p.Files {
		planned[f] = true
	}
	var long []string
	for _, id := range members {
		files, err := store.GetBookFiles(id)
		if err != nil {
			return nil, fmt.Errorf("read the files of book %s to check its length: %w", id, err)
		}
		if regroup.IsBookLength(memberRuntimeSec(files, planned)) {
			long = append(long, id)
		}
	}
	if seen := p.RecommendationEvidence.BookLengthMembers; len(long) > seen {
		return nil, fmt.Errorf("the books in folder %q changed since this was suggested: %d of them now run long enough to be "+
			"whole books (%v), and the suggestion counted %d. Nothing was merged. Run the regroup scan again, then review the new suggestion",
			p.Folder, len(long), long, seen)
	}
	return long, nil
}

// memberRuntimeSec is a member's runtime. Files the hold names are each one
// piece and count alone: a combine that stopped halfway leaves one member
// holding several, and approving it again must still work. Any other files are
// summed, as the scan does.
func memberRuntimeSec(files []database.BookFile, planned map[string]bool) int {
	longest, rest := 0, 0
	for i := range files {
		sec := regroupFileSec(&files[i])
		if planned[files[i].FilePath] {
			longest = max(longest, sec)
		} else {
			rest += sec
		}
	}
	return max(longest, rest)
}

// sameRecordingAs refuses when a book-length member's runtime is that of a
// different recording from target. Shorter members are not compared: a piece is
// rightly shorter than the book it came from.
func sameRecordingAs(store multidiscApplier, long []string, target *database.Book) error {
	if len(long) == 0 {
		return nil
	}
	targetFiles, err := store.GetBookFiles(target.ID)
	if err != nil {
		return fmt.Errorf("read the files of book %s to check its length: %w", target.ID, err)
	}
	for _, id := range long {
		b, err := store.GetBookByID(id)
		if err != nil {
			return fmt.Errorf("lookup %s: %w", id, err)
		}
		if b == nil {
			return fmt.Errorf("book %s is gone", id)
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return fmt.Errorf("read the files of book %s to check its length: %w", id, err)
		}
		if why := dedup.DifferentRecordings(b, files, target, targetFiles); why != "" {
			return fmt.Errorf("book %s is not a copy of %s: %s. Nothing was merged", id, target.ID, why)
		}
	}
	return nil
}
