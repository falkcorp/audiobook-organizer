// file: internal/server/books_t7_catalog_params.go
// version: 1.0.0
// guid: 7e2c91d4-35b8-4a60-9f1d-c4a85b3e0762
// last-edited: 2026-11-28

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
)

// ErrT7ParamsOutsideRoute is what group B's direct-route kinds refuse a start
// with when its params are not what the route that admits books:edit sent at
// HEAD (ruling ii, 2026-11-28: keep today's behaviour). HEAD gave a caller with
// library.edit_metadata alone only those routes, each with params it fixed or
// validated itself (series prune: POST /series/prune sends
// {"detail":"series-prune"}; author scan: POST /authors/duplicates/refresh sends
// {}; candidate fetch: POST /metadata/batch-fetch-candidates sends a validated
// book list). Past those, HEAD needed edit AND scan through the raw v2/v3 routes
// (the settings.manage task-route arm is dropped by owner ruling 20/24,
// 2026-11-28: /tasks/:name/run refuses every name under the flip). A native Start
// of books:edit alone cannot tell which arm admitted a caller, so the kind holds
// every start to the direct route's set. OPEN for the routestart build: the three
// direct edit arms (POST /authors/duplicates/refresh, /series/prune,
// /metadata/batch-fetch-candidates).
var ErrT7ParamsOutsideRoute = errors.New("params are outside what the route for this permission accepted")

func t7RouteParamsError(kind tasks.Kind, format string, args ...any) error {
	return fmt.Errorf("%s: %w: %s", kind, ErrT7ParamsOutsideRoute, fmt.Sprintf(format, args...))
}

// t7ParamKeys is the keys of a params object; empty or null params have none.
func t7ParamKeys(kind tasks.Kind, raw json.RawMessage) (map[string]json.RawMessage, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil, nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(t, &keys); err != nil {
		return nil, fmt.Errorf("%s: decode params: %w", kind, err)
	}
	return keys, nil
}

// booksT7CheckNoParams admits only empty params: the route sends none.
func booksT7CheckNoParams(kind tasks.Kind, raw json.RawMessage) error {
	keys, err := t7ParamKeys(kind, raw)
	if err != nil {
		return err
	}
	for k := range keys {
		return t7RouteParamsError(kind, "this kind takes no params, got %q", k)
	}
	return nil
}

// seriesPruneRouteDetail is the label POST /series/prune sends
// (handlers/duplicates/handler.go:618-619); the scheduler sends it empty.
const seriesPruneRouteDetail = "series-prune"

// booksT7CheckSeriesPruneParams admits {} and {"detail": ""|"series-prune"}.
func booksT7CheckSeriesPruneParams(kind tasks.Kind, raw json.RawMessage) error {
	keys, err := t7ParamKeys(kind, raw)
	if err != nil {
		return err
	}
	for k, v := range keys {
		if k != "detail" {
			return t7RouteParamsError(kind, "unknown param %q", k)
		}
		var detail string
		if err := json.Unmarshal(v, &detail); err != nil {
			return t7RouteParamsError(kind, "detail must be a string")
		}
		if detail != "" && detail != seriesPruneRouteDetail {
			return t7RouteParamsError(kind, "detail must be empty or %q", seriesPruneRouteDetail)
		}
	}
	return nil
}

// booksT7CheckCandidateFetchParams holds a start to what POST
// /metadata/batch-fetch-candidates enqueues (metadata_batch_candidates.go:256-275):
// a non-empty book list, its length as the total (or none), Force and Interactive,
// and no Unfetched selection, no safety-net marking and no capped list. A start
// that is not manual (the scheduler's, a resume, a parent's) also takes the
// scheduled task's shape (scheduler/tasks.go:101-105): Unfetched with no book list
// and no other flag, MarkDirtyOnly riding along. A manual start never takes it: a
// caller with books:edit alone reached only the route above.
func booksT7CheckCandidateFetchParams(kind tasks.Kind, trigger tasks.Trigger, p metabatch.FetchOpParams) error {
	routeErr := booksT7CandidateRouteShape(kind, p)
	if routeErr == nil {
		return nil
	}
	scheduled := p.Unfetched && len(p.BookIDs) == 0 && len(p.GoogleCappedBookIDs) == 0 &&
		p.TotalBooks == 0 && !p.Force && !p.Interactive
	if trigger != tasks.TriggerManual && scheduled {
		return nil
	}
	return routeErr
}

// booksT7CandidateRouteShape is the params of the direct route.
func booksT7CandidateRouteShape(kind tasks.Kind, p metabatch.FetchOpParams) error {
	switch {
	case p.Unfetched:
		return t7RouteParamsError(kind, "unfetched selection is the scheduled task's, not a manual start's")
	case p.MarkDirtyOnly:
		return t7RouteParamsError(kind, "mark_dirty_only is the scheduled task's")
	case len(p.GoogleCappedBookIDs) > 0:
		return t7RouteParamsError(kind, "google_capped_book_ids is set by the selection, not by a start")
	case len(p.BookIDs) == 0:
		return t7RouteParamsError(kind, "book_ids is empty: the route starts nothing without books")
	case p.TotalBooks != 0 && p.TotalBooks != len(p.BookIDs):
		return t7RouteParamsError(kind, "total_books %d is not the %d book_ids", p.TotalBooks, len(p.BookIDs))
	}
	return nil
}

// seriesDedupRouteDetail is the label POST /series/deduplicate sends
// (handlers/duplicates/handler.go:590-596); its dry_run is the run's mode here.
const seriesDedupRouteDetail = "series-deduplicate"

// booksT7CheckSeriesDedupParams admits {} and {"detail": ""|"series-deduplicate"}:
// the route builds exactly Detail and DryRun, and dry_run never reaches the kind
// (t7DecodeNative refuses a mode key before this runs).
func booksT7CheckSeriesDedupParams(kind tasks.Kind, raw json.RawMessage) error {
	keys, err := t7ParamKeys(kind, raw)
	if err != nil {
		return err
	}
	for k, v := range keys {
		if k != "detail" {
			return t7RouteParamsError(kind, "unknown param %q", k)
		}
		var detail string
		if err := json.Unmarshal(v, &detail); err != nil {
			return t7RouteParamsError(kind, "detail must be a string")
		}
		if detail != "" && detail != seriesDedupRouteDetail {
			return t7RouteParamsError(kind, "detail must be empty or %q", seriesDedupRouteDetail)
		}
	}
	return nil
}

// booksT7SeriesMergeRouteDetail is the label POST /series/merge sends
// (handlers/duplicates/handler.go:648-651).
func booksT7SeriesMergeRouteDetail(p dedup.SeriesMergeParams) string {
	return fmt.Sprintf("merge-series:keep=%d,merge=%v", p.KeepID, p.MergeIDs)
}

// booksT7CheckSeriesMergeParams holds a start to what POST /series/merge enqueues
// (handlers/duplicates/handler.go:625-651): a keep_id and a non-empty merge_ids
// (its binding and its explicit check), custom_name and honor_locks as given, and
// the detail it builds from the two ids. Any other key is not one the route builds.
func booksT7CheckSeriesMergeParams(kind tasks.Kind, raw json.RawMessage, p dedup.SeriesMergeParams) error {
	keys, err := t7ParamKeys(kind, raw)
	if err != nil {
		return err
	}
	for k := range keys {
		switch k {
		case "keep_id", "merge_ids", "custom_name", "honor_locks", "detail":
		default:
			return t7RouteParamsError(kind, "unknown param %q", k)
		}
	}
	switch {
	case p.KeepID == 0:
		return t7RouteParamsError(kind, "keep_id is required")
	case len(p.MergeIDs) == 0:
		return t7RouteParamsError(kind, "merge_ids must not be empty")
	case p.Detail != "" && p.Detail != booksT7SeriesMergeRouteDetail(p):
		return t7RouteParamsError(kind, "detail must be empty or %q", booksT7SeriesMergeRouteDetail(p))
	}
	return nil
}
