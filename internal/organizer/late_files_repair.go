// file: internal/organizer/late_files_repair.go
// guid: f16d812a-0f35-40e7-8db1-ad2fc2d45919

package organizer

import (
	"fmt"
	"path/filepath"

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
// missing files cannot be added. It measures files whose length is unknown and
// writes nothing.
func (orgSvc *Service) PlanLateFiles(sourceID string) (*LateFiles, error) {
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
	return out, checkNoGaps(&database.Book{}, p.late)
}

// AddLateFiles does what PlanLateFiles reads and returns how many files it
// added. The caller holds the original and its library copy.
func (orgSvc *Service) AddLateFiles(sourceID string, log logger.Logger) (int, error) {
	if p, err := orgSvc.PlanLateFiles(sourceID); err != nil || p == nil {
		return 0, err
	}
	return orgSvc.addLateFilesToCopy(sourceID, libroot.Dir(), true, log)
}
