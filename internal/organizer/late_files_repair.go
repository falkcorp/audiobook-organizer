// file: internal/organizer/late_files_repair.go
// guid: f16d812a-0f35-40e7-8db1-ad2fc2d45919

package organizer

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// LateFiles says what bringing a book's late files into its library copy would
// do, for the reviewed repair of copies that stayed partial. The post-scan pass
// only takes files recorded within lateFileWindow; here their age is no limit,
// because somebody looks at each book first.
type LateFiles struct {
	CopyID string
	// Copy are the files the library copy has and Added the paths of the new
	// ones, in play order.
	Copy, Added []string
	// Renamed are the copy's own files that get another name, from and to.
	Renamed [][2]string
	// InFront says a late file plays before one of the copy's own, so that
	// listening positions, bookmarks and chapters move along.
	InFront bool
	// Seconds is the length of the added files.
	Seconds int
}

// PlanLateFiles reads what AddLateFiles would do with the hidden original
// sourceID. nil means its library copy lacks nothing; an error says why the
// missing files cannot be added. It measures files whose length is unknown,
// reads the audio of every file of a book it would complete, and writes nothing.
func (orgSvc *Service) PlanLateFiles(ctx context.Context, sourceID string) (*LateFiles, error) {
	p, err := orgSvc.planLateFiles(sourceID, libroot.Dir(), true)
	if err != nil || p == nil {
		return nil, err
	}
	out := &LateFiles{CopyID: p.copy.ID, Added: p.paths, InFront: p.timeline.Moved()}
	for _, r := range p.have {
		out.Copy = append(out.Copy, r.FilePath)
	}
	for _, m := range p.moves {
		out.Renamed = append(out.Renamed, [2]string{m.From, m.To})
	}
	for _, r := range p.late {
		sec, known := r.DurationSec()
		if !known {
			return nil, fmt.Errorf("the length of %s could not be measured, so it may not be playable audio", filepath.Base(r.FilePath))
		}
		out.Seconds += sec
	}
	if err := checkNoGaps(&database.Book{}, p.late); err != nil {
		return nil, err
	}
	if err := checkLateAudioIsNew(ctx, p.have, p.late); err != nil {
		return nil, err
	}
	return out, nil
}

// lateAudioHash is audioutil.AudioHash; tests replace it.
var lateAudioHash = audioutil.AudioHash

// SetLateAudioHashForTesting replaces how the repair hashes audio and returns
// the function that puts it back.
func SetLateAudioHashForTesting(hash func(context.Context, string) (string, error)) func() {
	before := lateAudioHash
	lateAudioHash = hash
	return func() { lateAudioHash = before }
}

// checkLateAudioIsNew returns an error when a late file is no missing part but
// audio the book has already: that of a file of the copy or of another late
// file, or a second version of the whole book. Added, it would play twice.
//
// The stored hashes cannot tell. A row may have none, and a hash of the whole
// file changes with its tags (issue 6118). So the audio itself is compared, and
// a file whose audio cannot be read is an error too.
func checkLateAudioIsNew(ctx context.Context, have, late []database.BookFile) error {
	whole, known := 0, true
	seen := make(map[string]string, len(have)+len(late))
	for _, r := range have {
		sec, ok := r.DurationSec()
		whole, known = whole+sec, known && ok
		sum, err := lateAudioHash(ctx, r.FilePath)
		if err != nil {
			return fmt.Errorf("the audio of %s in the copy cannot be compared: %w", filepath.Base(r.FilePath), err)
		}
		seen[sum] = "the copy's " + filepath.Base(r.FilePath)
	}
	for _, r := range late {
		sum, err := lateAudioHash(ctx, r.FilePath)
		if err != nil {
			return fmt.Errorf("the audio of %s cannot be compared: %w", filepath.Base(r.FilePath), err)
		}
		if other := seen[sum]; other != "" {
			return fmt.Errorf("%s is no missing part: it is the same recording as %s", filepath.Base(r.FilePath), other)
		}
		seen[sum] = filepath.Base(r.FilePath)
		// Another encoding of the whole book has other audio data, but its length.
		if sec, ok := r.DurationSec(); ok && known && max(sec-whole, whole-sec) <= sameLengthSlack {
			return fmt.Errorf("%s is as long as the whole copy, so it may be another version of the same recording", filepath.Base(r.FilePath))
		}
	}
	return nil
}

// sameLengthSlack is how many seconds two encodings of one recording may differ.
const sameLengthSlack = 2

// AddLateFiles does what PlanLateFiles reads and returns how many files it
// added. The caller holds the original and its library copy.
func (orgSvc *Service) AddLateFiles(ctx context.Context, sourceID string, log logger.Logger) (int, error) {
	if p, err := orgSvc.PlanLateFiles(ctx, sourceID); err != nil || p == nil {
		return 0, err
	}
	return orgSvc.addLateFilesToCopy(ctx, sourceID, libroot.Dir(), true, log)
}
