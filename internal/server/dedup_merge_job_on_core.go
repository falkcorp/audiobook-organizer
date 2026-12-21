// file: internal/server/dedup_merge_job_on_core.go
// guid: 8a2f61c4-5d3e-4b97-a0c8-17e9f42b6d50

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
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
		// the batch holds (HANDOFF row 26f).
		Effects: t7Writes(ops.ResBooks, ops.ResBookFiles, ops.ResExternalIDs, ops.ResUserState, ops.ResOperations, ops.ResEmbeddings).
			PerItem(t7Res(ops.ResBooks)...),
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
			point.End(err != nil)
			return result, err
		},
	})
}

// dedupMergeJobStarter starts the kind as the request's person.
func (s *Server) dedupMergeJobStarter() deduphandler.MergeJobStarter {
	if s.tasksOnCore == nil || s.taskClient == nil {
		return nil
	}
	client := s.taskClient
	return func(ctx context.Context, params json.RawMessage) (string, error) {
		return startLiveOnCore(ctx, client, dedupMergeJobKind, params)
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

// lockBooksForMerge is the dedup handler's merge lock: every book the merge
// may write (the given books and their version groups, applyBookLockSet) is
// locked first as a core ref (books#id, only inside a run: the kind declares
// PerItem(books)) and then with its scan lock (internal/scanlock), the order
// the bulk apply uses. The scanner never waits on a core ref while it holds a
// scan lock, so the order cannot cycle. Each merge takes its locks in one call
// and releases them before the next, so a run never holds two sets at once.
func (s *Server) lockBooksForMerge(ctx context.Context, ids []string) (func(), error) {
	var set []string
	for _, id := range ids {
		if id != "" {
			set = append(set, s.applyBookLockSet(id)...)
		}
	}
	slices.Sort(set)
	set = slices.Compact(set)
	refs := make([]entity.Ref, len(set))
	for i, id := range set {
		refs[i] = tasks.ResID("books", string(ops.ResBooks), id)
	}
	relCore, err := tasks.LockRefs(ctx, refs...)
	switch {
	case errors.Is(err, tasks.ErrNoRunContext):
		relCore = func() {}
	case err != nil:
		return nil, err
	}
	hold, err := scanlock.Books.LockSet(ctx, set)
	if err != nil {
		relCore()
		return nil, err
	}
	return func() {
		hold.Release()
		relCore()
	}, nil
}
