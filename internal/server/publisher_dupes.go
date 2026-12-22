// file: internal/server/publisher_dupes.go
// guid: f71809c8-8744-4b51-90f9-1430be366f1e

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/publishermerge"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// The Publishers view of Review → Authors. A publisher is text on each book;
// the store keeps one record per publisher that owns every spelling of it
// (books/store/pebble_store_publishers.go), and a merge folds records together.
//
// GET /api/v1/publishers/duplicates computes the groups in the request and
// caches them until a publisher merge or ?refresh=1. POST
// /api/v1/publishers/merge starts a books.dedup.publisher-merge run, which
// shows in Activity and can be undone from there.

const publisherMergeKind tasks.Kind = "books.dedup.publisher-merge"

const publisherDupesCacheKey = "publisher-duplicates"

// publisherMergeParams are the run's params. MergeIDs may be empty: the run then
// only writes the record's name on the books that spell it another way.
type publisherMergeParams struct {
	KeepID   int   `json:"keep_id"`
	MergeIDs []int `json:"merge_ids"`
	// Name is the name to keep; empty keeps the kept record's own.
	Name string `json:"name"`
}

func (p publisherMergeParams) check() error {
	if p.KeepID <= 0 {
		return errors.New("keep_id is required")
	}
	for _, id := range p.MergeIDs {
		if id <= 0 {
			return fmt.Errorf("merge_ids holds an invalid id %d", id)
		}
	}
	if name := strings.TrimSpace(p.Name); name != "" && database.IsPublisherPlaceholder(name) {
		return fmt.Errorf("%q is not a publisher name", name)
	}
	return nil
}

func (s *Server) publisherMergeStore() (publishermerge.Store, error) {
	st := s.storeForWiring()
	if st == nil {
		return nil, errors.New("the library store is not open")
	}
	ps, ok := database.AsCapability[publishermerge.Store](st)
	if !ok {
		return nil, errors.New("this store cannot merge publishers")
	}
	return ps, nil
}

// publisherMergeNative is the books.dedup.publisher-merge definition. Each book
// is rewritten under its own book lock, so the run dispatches beside a scan
// batch. A restart re-runs it from zero, which finishes the books left: see
// publishermerge.Merge.
func (s *Server) publisherMergeNative() tasks.Definition {
	c := tasks.Common{
		Title: "Merge publisher names",
		Help: "Folds the merged publishers into the kept one and writes its name on every book of theirs. " +
			"Later imports that use an old spelling get the kept name. Undo from Activity puts every book and publisher back.",
		Effects: t7Writes(ops.ResBooks, ops.ResOperations).PerItem(t7Res(ops.ResBooks)...),
		Perms: tasks.Permissions{
			Start:          t7StartRequirement([]auth.Permission{auth.PermLibraryEditMetadata}),
			Manage:         taskmanage.Requirement(),
			OwnerRouteOnly: "started only by POST /api/v1/publishers/merge, which checks the ids before the run exists",
		},
		ConcurrencyKey: tasks.Key(string(publisherMergeKind)),
		Resume:         tasks.ResumeFromZero,
		Timeout:        2 * time.Hour,
	}
	return tasks.Task(publisherMergeKind, tasks.TaskSpec[json.RawMessage, publishermerge.Result]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (publishermerge.Result, error) {
			if rc.Mode() != tasks.ModeLive {
				return publishermerge.Result{}, fmt.Errorf("%s: a merge runs live only", publisherMergeKind)
			}
			var p publisherMergeParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return publishermerge.Result{}, fmt.Errorf("%s: decode params: %w", publisherMergeKind, err)
			}
			if err := p.check(); err != nil {
				return publishermerge.Result{}, fmt.Errorf("%s: %w", publisherMergeKind, err)
			}
			st, err := s.publisherMergeStore()
			if err != nil {
				return publishermerge.Result{}, err
			}
			pr := rc.Progress()
			res, err := publishermerge.Merge(rc.Context(), st, string(rc.RunID()), p.KeepID, p.MergeIDs, p.Name, publishermerge.Options{
				LockBook: func(ctx context.Context, bookID string) (func(), error) {
					release, _, lerr := booklock.HoldStable(ctx, func() ([]string, error) { return []string{bookID}, nil })
					return release, lerr
				},
				Progress: func(done, total int, msg string) {
					pr.Update(int64(done), tasks.Known(int64(total)), msg)
				},
			})
			s.afterPublisherMerge()
			if err != nil {
				return res, err
			}
			if len(res.Failures) > 0 {
				return res, fmt.Errorf("wrote %s on %d of %d book(s); %d problem(s): %s",
					res.Name, res.BooksUpdated, res.Books, len(res.Failures), res.Failures[0])
			}
			return res, nil
		},
	})
}

// afterPublisherMerge drops the caches an old spelling can still show in.
func (s *Server) afterPublisherMerge() {
	if s.dedupCache != nil {
		s.dedupCache.Invalidate(publisherDupesCacheKey)
	}
	if s.listCache != nil {
		s.listCache.InvalidateAll()
	}
	if s.facetsCache != nil {
		s.facetsCache.InvalidateAll()
	}
}

// listPublisherDuplicates handles GET /api/v1/publishers/duplicates.
func (s *Server) listPublisherDuplicates(c *gin.Context) {
	if s.dedupCache != nil && c.Query("refresh") == "" {
		if cached, ok := s.dedupCache.Get(publisherDupesCacheKey); ok {
			httputil.RespondWithOK(c, cached)
			return
		}
	}
	st, err := s.publisherMergeStore()
	if err != nil {
		httputil.RespondWithInternalError(c, err.Error())
		return
	}
	groups, total, err := publishermerge.FindDuplicates(st)
	if err != nil {
		httputil.InternalError(c, "failed to find publisher variants", err)
		return
	}
	out := gin.H{"groups": groups, "count": len(groups), "total_publishers": total, "computed_at": time.Now().UTC()}
	// No records yet means this boot's reconcile has not finished: do not keep
	// that answer.
	if s.dedupCache != nil && total > 0 {
		s.dedupCache.Set(publisherDupesCacheKey, out)
	}
	httputil.RespondWithOK(c, out)
}

// mergePublishers handles POST /api/v1/publishers/merge: {keep_id, merge_ids, name}.
func (s *Server) mergePublishers(c *gin.Context) {
	var p publisherMergeParams
	if err := c.ShouldBindJSON(&p); err != nil {
		httputil.RespondWithBadRequest(c, "keep_id is required")
		return
	}
	if err := p.check(); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	st, err := s.publisherMergeStore()
	if err != nil {
		httputil.RespondWithInternalError(c, err.Error())
		return
	}
	// The plan is made again inside the run; this one is only so a bad request
	// is refused here and not as a failed run in Activity.
	if _, err := st.PlanPublisherMerge(p.KeepID, p.MergeIDs, p.Name); err != nil {
		if errors.Is(err, database.ErrPublisherNotFound) {
			httputil.RespondWithError(c, http.StatusNotFound, err.Error(), "not_found")
			return
		}
		httputil.RespondWithBadRequest(c, err.Error())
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
	id, err := startLiveOnCore(c.Request.Context(), s.taskClient, publisherMergeKind, raw)
	if err != nil {
		httputil.InternalError(c, "failed to start the publisher merge", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"operation_id": id,
		"id":           id,
		"type":         string(publisherMergeKind),
		"status":       "queued",
	})
}
