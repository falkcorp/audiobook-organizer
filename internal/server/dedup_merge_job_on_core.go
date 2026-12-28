// file: internal/server/dedup_merge_job_on_core.go
// guid: 8a2f61c4-5d3e-4b97-a0c8-17e9f42b6d50

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// dedupMergeJobKind is the review queue's merge as a run (owner, 2026-12-20:
// a dedup merge left no operation, so he got no feedback). The four merge
// buttons of the Duplicates lane start it through their routes; its body is
// the dedup handler's RunMergeJob, which merges, drops the caches and reads
// every merged-away book back to prove it is gone.
const dedupMergeJobKind tasks.Kind = deduphandler.MergeJobKind

// dedupMergeJobOwnerRoute keeps the generic start route from starting one:
// the merge routes check the pair, the keep side and a bulk filter's confirmed
// count before the run exists, and a definition cannot state those.
const dedupMergeJobOwnerRoute = "started only by the dedup candidate merge routes (link, bulk-link, link-cluster), which check the pairs and the confirmed count before the run exists"

// dedupMergeJobNative is the books.dedup.candidate-merge definition. It shares
// dedup.book-merge's concurrency key, so it never runs beside a merge or a
// combine. A run cut by a restart starts again from zero (owner rule
// 2026-12-07, every job survives a restart), which is safe because the body
// skips what it already did: a pair no longer pending is counted and left
// alone, and a cluster's books already in the trash are left out.
func (s *Server) dedupMergeJobNative() tasks.Definition {
	c := tasks.Common{
		Title: "Merge duplicate books",
		Help: "Merges the duplicate pairs the review queue sent (one pair, a selection, a confirmed filter or a cluster), " +
			"then clears the library caches and reads every merged-away book back to confirm it is gone.",
		// PerItem(books): every book write happens under that book's ref lock
		// (lockBooksForMerge, one pair or cluster at a time), so a merge run
		// dispatches beside a scan-process batch and waits only on the books
		// the batch holds (HANDOFF row 26f). The book-keyed rows the merge
		// writes go with them (t7BookMergeEffects).
		Effects: t7BookMergeEffects(),
		Perms: tasks.Permissions{
			Start:          t7StartRequirement([]auth.Permission{auth.PermLibraryEditMetadata}),
			Manage:         taskmanage.Requirement(),
			OwnerRouteOnly: dedupMergeJobOwnerRoute,
		},
		ConcurrencyKey: tasks.Key(t7KindPrefix + dedupBookMergeOpID),
		Resume:         tasks.ResumeFromZero,
		Timeout:        2 * time.Hour,
	}
	return tasks.Task(dedupMergeJobKind, tasks.TaskSpec[json.RawMessage, deduphandler.MergeJobResult]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (deduphandler.MergeJobResult, error) {
			if rc.Mode() != tasks.ModeLive {
				return deduphandler.MergeJobResult{}, fmt.Errorf("%s: a merge runs live only", dedupMergeJobKind)
			}
			var p deduphandler.MergeJobParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return deduphandler.MergeJobResult{}, fmt.Errorf("%s: decode params: %w", dedupMergeJobKind, err)
			}
			h := s.dedupHandler
			if h == nil {
				return deduphandler.MergeJobResult{}, errors.New("the dedup handler is not wired")
			}
			pr := rc.Progress()
			point := taskkit.RunPoint(rc, s.restorePoints, nil)
			result, err := h.RunMergeJob(rc.Context(), p, func(done, total int, msg string) {
				pr.Update(int64(done), tasks.Known(int64(total)), msg)
			})
			result.RestorePoint = point.Name
			result.RestoreOffer = s.finishPoint(rc, point, taskkit.Outcome{Attempted: result.Merged + result.AlreadyMerged + result.Refused + result.Failed, Failed: result.Failed, Written: result.Merged, Err: err})
			return result, err
		},
	})
}

// dedupMergeJobStarter starts the kind as the request's person.
func (s *Server) dedupMergeJobStarter() deduphandler.MergeJobStarter {
	if s.tasksOnCore == nil || s.taskClient == nil {
		return nil
	}
	start := taskstart.New(s.taskClient)
	return func(ctx context.Context, params json.RawMessage) (string, error) {
		return start.Start(ctx, taskstart.Request{Kind: dedupMergeJobKind, Params: params})
	}
}

// afterDedupMerge drops every cache that can still list a merged-away book: the
// library list and its facets, the author and series lists, and the dedup tabs.
func (s *Server) afterDedupMerge(_ []string) {
	if s.dedupCache != nil {
		s.dedupCache.InvalidateAll()
	}
	if s.listCache != nil {
		s.listCache.InvalidateAll()
	}
	if s.facetsCache != nil {
		s.facetsCache.InvalidateAll()
	}
	if s.authorsCache != nil {
		s.authorsCache.InvalidateAll()
	}
	if s.seriesCache != nil {
		s.seriesCache.InvalidateAll()
	}
}

// t7BookMergeEffects is the write set of every dedup merge kind (the candidate
// merge job, dedup.book-merge and dedup.book-combine), which all run
// merge.Service.MergeBooksWithOptions under lockBooksForMerge: the book rows,
// their file rows, the reassigned external IDs and listening state, the undo
// journal and the dedup candidates it cleans up, and the rows keyed by the
// merged books. The store's merge writes the books through the book write,
// which stamps a book's candidate row stale when its search identity changes
// (metadata_cache) and stages its ident: rows (indexes); after the merge the
// service marks the survivor and the group's primary dirty for identification
// (MarkIdentDirtyBestEffort, ident:dirty:, indexes). Every one of those is a
// book the merge holds: the given books and their version groups, held from
// before the merge until it returns, the marks included. A book's lock covers
// its rows of both, so all three are per item.
//
// The merge also follows the losers' sync ids onto the survivor
// (RecordSyncMerge: it mints the survivor's sync id and points each loser's
// sync_item: row at it), which is sync_identity. Those rows are keyed by sync
// id, not by a book, and RecordSyncMerge can also rewrite the item the
// survivor's own sync id redirected to, which may be another book's, so no
// held book's lock covers them: kind-wide, as the dedup plugin's merge kinds
// declare it (mergeWrites).
func t7BookMergeEffects() tasks.Effects {
	return t7HeldBookWrites(bookres.BookFiles, bookres.ExternalIDs, bookres.UserState, bookres.SyncIdentity, bookres.Operations, bookres.Embeddings)
}

// lockBooksForMerge is the merge lock of every dedup merge kind (the candidate
// merge job through the dedup handler, dedup.book-merge and dedup.book-combine):
// every book the merge may write, the given books and their version groups
// (booklock.WithVersionGroups), is held with booklock.HoldStable, which takes
// the core ref books#id (only inside a run: the kinds declare PerItem(books))
// and then the book's scan lock, and re-reads the groups under the lock so a
// book regrouped while the merge waited is held too. Each merge takes its locks
// in one call and releases them before the next, so a run never holds two sets
// at once. A read error fails the merge: a set built without the version group
// would let the merge write members it never locked.
func (s *Server) lockBooksForMerge(ctx context.Context, ids []string) (func(), error) {
	var groups booklock.GroupReader
	if st := s.storeForWiring(); st != nil {
		groups = st
	}
	release, _, err := booklock.HoldStable(ctx, func() ([]string, error) {
		return booklock.WithVersionGroups(groups, ids...)
	})
	return release, err
}
