// file: internal/plugins/maintenance/version_group_primary_broken.go
// guid: 6a735ea7-0f7d-4f11-87bd-e060b0ae1cbf

package maintenance

import (
	"context"
	"os"
	"runtime"
	"slices"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// vgFindBrokenMains marks the groups that look right, with one primary, but
// whose primary lost its files while another member has all of its own: the
// library lists a book that cannot be played and hides the one that can.
//
// It runs over every group of two or more, so it reads the primary first and the
// rest only where that lost files, and never probes a file. Each worker owns one
// group's counts. A group it cannot read becomes a candidate: planning it reports
// the error.
func vgFindBrokenMains(ctx context.Context, store vgApplierStore, loader versionprimary.Loader, counts map[string]*vgCandidateCounts, only []string) error {
	loader.Probe = nil
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(runtime.NumCPU())
	for gid, c := range counts {
		if c.candidate() || c.live < 2 || len(only) > 0 && !slices.Contains(only, gid) {
			continue
		}
		eg.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			broken, err := vgMainBroken(ctx, store, loader, gid, c.mainID)
			c.brokenMain = broken || err != nil
			return nil
		})
	}
	return eg.Wait()
}

func vgMainBroken(ctx context.Context, store vgApplierStore, loader versionprimary.Loader, gid, mainID string) (bool, error) {
	main, err := store.GetBookByID(mainID)
	if err != nil || main == nil {
		return false, err
	}
	s, err := loader.Load(ctx, main, true)
	if err != nil || s.ActiveFiles > 0 && s.FilesMissingOnDisk == 0 && s.FilesLost == 0 {
		return false, err
	}
	files, err := store.GetBookFiles(mainID)
	if err != nil {
		return false, err
	}
	switch {
	case len(files) == 0:
		// No file record at all: the book's own path may still hold it.
		if _, serr := os.Stat(main.FilePath); main.FilePath != "" && serr == nil {
			return false, nil
		}
	case !slices.ContainsFunc(files, func(f database.BookFile) bool { return !vgOnDisk(&f) }):
		return false, nil // only the missing marks are wrong
	}
	members, err := store.GetBooksByVersionGroup(gid)
	if err != nil {
		return false, err
	}
	ms, err := loader.LoadMembers(ctx, members, vgStoreAlive(store))
	if err != nil {
		return false, err
	}
	m := versionprimary.Member{Book: main, Signals: s}
	return slices.ContainsFunc(ms, func(o versionprimary.Member) bool { return versionprimary.Broken(m, o) }), nil
}

// vgBrokenReason names the present primaries that the winner replaces because
// their files are gone.
func vgBrokenReason(ms []versionprimary.Member, winner, named string) string {
	i := slices.IndexFunc(ms, func(m versionprimary.Member) bool { return m.Book.ID == winner })
	if i < 0 {
		return ""
	}
	out := ""
	for _, m := range ms {
		p := m.Book.IsPrimaryVersion
		if m.Signals.Live && p != nil && *p && m.Book.ID != named && versionprimary.Broken(m, ms[i]) {
			out += "; files of the present main copy " + m.Book.ID + " are gone"
		}
	}
	return out
}
