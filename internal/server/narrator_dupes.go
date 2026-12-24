// file: internal/server/narrator_dupes.go
// guid: ebef7980-5d37-404e-8b02-a933774dc2bf

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/narratormerge"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// The Narrators view of Review → Authors (owner, 2026-12-21: "Where's my page
// to start dealing with author and narrator dupes?"). Narrators had no duplicate
// finder and no merge; prod held 31 groups like "R.C. Bray" (168 books) /
// "R. C. Bray" (7).
//
// GET /api/v1/narrators/duplicates computes the groups in the request (3,588
// narrators on prod: one junction pass and a bucketed name match, well under a
// second) and caches them under narratorDupesCacheKey until a narrator merge or
// ?refresh=1. POST /api/v1/narrators/merge starts a books.dedup.narrator-merge
// run, which shows in Activity and can be undone from there.

const narratorMergeKind tasks.Kind = "books.dedup.narrator-merge"

const narratorDupesCacheKey = "narrator-duplicates"

// narratorMergeParams are the run's params.
type narratorMergeParams struct {
	KeepID   int   `json:"keep_id"`
	MergeIDs []int `json:"merge_ids"`
}

func (p narratorMergeParams) check() error {
	if p.KeepID <= 0 {
		return errors.New("keep_id is required")
	}
	n := 0
	for _, id := range p.MergeIDs {
		if id <= 0 {
			return fmt.Errorf("merge_ids holds an invalid id %d", id)
		}
		if id != p.KeepID {
			n++
		}
	}
	if n == 0 {
		return errors.New("merge_ids must name at least one narrator other than keep_id")
	}
	return nil
}

func (s *Server) narratorMergeStore() (narratormerge.Store, error) {
	st := s.storeForWiring()
	if st == nil {
		return nil, errors.New("the library store is not open")
	}
	ns, ok := database.AsCapability[narratormerge.Store](st)
	if !ok {
		return nil, errors.New("this store cannot merge narrators")
	}
	return ns, nil
}

// narratorMergeNative is the books.dedup.narrator-merge definition. Each book is
// rewritten under its own book lock (booklock.HoldStable on that one id), so the
// run dispatches beside a scan batch and waits only on the books it holds.
// A restart re-runs it from zero, which is safe: a narrator already merged is
// counted as already gone and its books no longer credit it.
func (s *Server) narratorMergeNative() tasks.Definition {
	c := tasks.Common{
		Title: "Merge duplicate narrators",
		Help: "Credits the kept narrator on every book that credits one of the merged narrators, " +
			"then deletes the merged narrators. Undo from Activity puts every book and narrator back.",
		Effects: t7HeldBookWrites(ops.ResAuthors, ops.ResOperations),
		Perms: tasks.Permissions{
			Start:          t7StartRequirement([]auth.Permission{auth.PermLibraryEditMetadata}),
			Manage:         taskmanage.Requirement(),
			OwnerRouteOnly: "started only by POST /api/v1/narrators/merge, which checks the ids before the run exists",
		},
		ConcurrencyKey: tasks.Key(string(narratorMergeKind)),
		Resume:         tasks.ResumeFromZero,
		Timeout:        time.Hour,
	}
	return tasks.Task(narratorMergeKind, tasks.TaskSpec[json.RawMessage, narratormerge.Result]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (narratormerge.Result, error) {
			if rc.Mode() != tasks.ModeLive {
				return narratormerge.Result{}, fmt.Errorf("%s: a merge runs live only", narratorMergeKind)
			}
			var p narratorMergeParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return narratormerge.Result{}, fmt.Errorf("%s: decode params: %w", narratorMergeKind, err)
			}
			if err := p.check(); err != nil {
				return narratormerge.Result{}, fmt.Errorf("%s: %w", narratorMergeKind, err)
			}
			st, err := s.narratorMergeStore()
			if err != nil {
				return narratormerge.Result{}, err
			}
			pr := rc.Progress()
			res, err := narratormerge.Merge(rc.Context(), st, string(rc.RunID()), p.KeepID, p.MergeIDs, narratormerge.Options{
				LockBook: func(ctx context.Context, bookID string) (func(), error) {
					release, _, lerr := booklock.HoldStable(ctx, func() ([]string, error) { return []string{bookID}, nil })
					return release, lerr
				},
				Progress: func(done, total int, msg string) {
					pr.Update(int64(done), tasks.Known(int64(total)), msg)
				},
			})
			s.afterNarratorMerge()
			if err != nil {
				return res, err
			}
			if len(res.Failures) > 0 {
				return res, fmt.Errorf("merged %d of %d narrator(s) into %s; %d problem(s): %s",
					res.Merged, res.Requested, res.KeepName, len(res.Failures), res.Failures[0])
			}
			return res, nil
		},
	})
}

// afterNarratorMerge drops the caches a merged-away narrator can still show in.
func (s *Server) afterNarratorMerge() {
	if s.dedupCache != nil {
		s.dedupCache.Invalidate(narratorDupesCacheKey)
	}
	if s.listCache != nil {
		s.listCache.InvalidateAll()
	}
	if s.facetsCache != nil {
		s.facetsCache.InvalidateAll()
	}
}

// listNarratorDuplicates handles GET /api/v1/narrators/duplicates.
func (s *Server) listNarratorDuplicates(c *gin.Context) {
	if s.dedupCache != nil && c.Query("refresh") == "" {
		if cached, ok := s.dedupCache.Get(narratorDupesCacheKey); ok {
			s.respondNarratorDuplicates(c, cached)
			return
		}
	}
	st, err := s.narratorMergeStore()
	if err != nil {
		httputil.RespondWithInternalError(c, err.Error())
		return
	}
	groups, total, err := narratormerge.FindDuplicates(st)
	if err != nil {
		httputil.InternalError(c, "failed to find duplicate narrators", err)
		return
	}
	if groups == nil {
		groups = []narratormerge.Group{}
	}
	out := gin.H{"groups": groups, "count": len(groups), "total_narrators": total, "computed_at": time.Now().UTC()}
	if s.dedupCache != nil {
		s.dedupCache.Set(narratorDupesCacheKey, out)
	}
	s.respondNarratorDuplicates(c, out)
}

// respondNarratorDuplicates answers found, the whole library's groups, without
// the narrators only hidden books credit.
func (s *Server) respondNarratorDuplicates(c *gin.Context, found gin.H) {
	hidden, err := audiobooks.HiddenCreditsFrom(c.Request.Context(), s.storeForWiring())
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return
	}
	if hidden == nil {
		httputil.RespondWithOK(c, found)
		return
	}
	groups, _ := found["groups"].([]narratormerge.Group)
	out := make([]narratormerge.Group, 0, len(groups))
	for _, g := range groups {
		g.Variants = slices.DeleteFunc(slices.Clone(g.Variants), func(n narratormerge.Narrator) bool { return hidden.HidesNarrator(n.ID) })
		if len(g.Variants) > 0 && !hidden.HidesNarrator(g.Canonical.ID) {
			out = append(out, g)
		}
	}
	shown := maps.Clone(found)
	shown["groups"], shown["count"] = out, len(out)
	httputil.RespondWithOK(c, shown)
}

// mergeNarrators handles POST /api/v1/narrators/merge: {keep_id, merge_ids}.
func (s *Server) mergeNarrators(c *gin.Context) {
	var p narratorMergeParams
	if err := c.ShouldBindJSON(&p); err != nil {
		httputil.RespondWithBadRequest(c, "keep_id and merge_ids are required")
		return
	}
	if err := p.check(); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	st, err := s.narratorMergeStore()
	if err != nil {
		httputil.RespondWithInternalError(c, err.Error())
		return
	}
	keep, err := st.GetNarratorByID(p.KeepID)
	if err != nil {
		httputil.InternalError(c, "failed to read the narrator to keep", err)
		return
	}
	if keep == nil {
		httputil.RespondWithError(c, http.StatusNotFound, fmt.Sprintf("narrator %d does not exist", p.KeepID), "not_found")
		return
	}
	if s.tasksOnCore == nil || s.taskClient == nil {
		httputil.RespondWithError(c, http.StatusServiceUnavailable, "the task runner is not available", "unavailable")
		return
	}
	raw, err := json.Marshal(p)
	if err != nil {
		httputil.InternalError(c, "failed to encode the merge", err)
		return
	}
	id, err := startLiveOnCore(c.Request.Context(), s.taskClient, narratorMergeKind, raw)
	if err != nil {
		httputil.InternalError(c, "failed to start the narrator merge", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"operation_id": id,
		"id":           id,
		"type":         string(narratorMergeKind),
		"status":       "queued",
	})
}
