// file: internal/maintenance/jobs/revert_metadata_fetch.go
// guid: c8d4e2b3-5f6a-7b8c-9d0e-1f2a3b4c5d6e

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"

	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/mediacore/tasks"
)

func init() { maintenance.Register(&revertMetadataFetchJob{}) }

// bulkMetadataFetchDefIDs are the v2 OperationDef ids whose runs this job knows
// how to revert. Both write per-book OperationResult rows keyed by their own op
// id, which is what the revert reads:
//
//   - "library.bulk-metadata-fetch" — RegisterBulkMetadataFetchOp
//     (internal/server/metadata_ops.go:540), the route POST /operations/v2 uses.
//   - "maintenance.bulk-fetch-metadata" — the bulk-fetch-metadata maintenance
//     job, whose v2 def id is maintenanceOpID(jobID) = "maintenance." + ID().
//
// This is the v2 counterpart of the `op.Type != "bulk_metadata_fetch"` guard on
// the v1 arm below, and it is load-bearing for the same reason: it is what stops
// a revert being pointed at an unrelated operation, whose results would be read
// as metadata writes to roll back.
var bulkMetadataFetchDefIDs = map[string]bool{
	"library.bulk-metadata-fetch":     true,
	"maintenance.bulk-fetch-metadata": true,
}

// bulkMetadataFetchKinds are the same two on core. The maintenance job was gone
// before jobs moved there, so its stored runs came over as a retired kind.
var bulkMetadataFetchKinds = map[tasks.Kind]bool{
	"books.library.bulk-metadata-fetch":             true,
	"books.retired.maintenance.bulk-fetch-metadata": true,
}

// resolveFetchOpStart returns the time a bulk-metadata-fetch run began, which is
// the cutoff the revert rolls book changes back to.
//
// It looks the operation up in BOTH keyspaces, v2 first. Until 2026-09-07 it
// called GetOperationByID alone — the v1 `operation:` keyspace — and skipped the
// id on a nil result:
//
//	op, err := store.GetOperationByID(fetchOpID)
//	if err != nil || op == nil {
//	    continue
//	}
//
// The v1 id minter was retired on 2026-08-23, so every fetch a user could
// actually want to revert has a v2 id, and GetOperationByID answers (nil, nil)
// for one rather than erroring. Every id took the `continue`, bookIDSet stayed
// empty, and the job reported success having reverted nothing.
//
// That is the second time this file has been broken by a read outliving its
// writer — see Run's comment on the GetOperationParams path — and the lesson
// recorded there is why an unresolvable id is now a hard error rather than a
// skip. A revert is destructive and its scope is decided here: silently
// dropping an id the caller listed means reverting less than they asked for
// while reporting that it worked. There is no safe default for "I could not
// find one of the operations you named", so it fails loudly instead.
//
// A fetch that ran on core has no operation row, so core is asked first.
func resolveFetchOpStart(ctx context.Context, client tasks.Client, store maintenance.JobStore, fetchOpID string) (time.Time, error) {
	if client != nil {
		v, err := client.Get(ctx, tasks.RunID(fetchOpID))
		switch {
		case err == nil:
			if !bulkMetadataFetchKinds[v.Kind] {
				return time.Time{}, fmt.Errorf("run %s is not a bulk metadata fetch (got %q)", fetchOpID, v.Kind)
			}
			if v.Started.IsZero() {
				return v.Created, nil
			}
			return v.Started, nil
		case !errors.Is(err, tasks.ErrRunNotFound):
			return time.Time{}, fmt.Errorf("looking up run %s: %w", fetchOpID, err)
		}
	}
	row, err := store.GetOperationV2(fetchOpID)
	if err != nil {
		return time.Time{}, fmt.Errorf("looking up operation %s: %w", fetchOpID, err)
	}
	if row != nil {
		if !bulkMetadataFetchDefIDs[row.DefID] {
			return time.Time{}, fmt.Errorf("operation %s is not a bulk metadata fetch (got def %q)", fetchOpID, row.DefID)
		}
		if row.StartedAt != nil {
			return *row.StartedAt, nil
		}
		return row.QueuedAt, nil
	}

	op, err := store.GetOperationByID(fetchOpID)
	if err != nil {
		return time.Time{}, fmt.Errorf("looking up operation %s: %w", fetchOpID, err)
	}
	if op != nil {
		if op.Type != "bulk_metadata_fetch" {
			return time.Time{}, fmt.Errorf("operation %s is not a bulk_metadata_fetch (got %q)", fetchOpID, op.Type)
		}
		if op.StartedAt != nil {
			return *op.StartedAt, nil
		}
		return op.CreatedAt, nil
	}

	return time.Time{}, fmt.Errorf("operation %s not found among the runs or the old operations", fetchOpID)
}

type revertMetadataFetchJob struct{}

type rmf_params struct {
	OperationIDs []string `json:"fetch_op_ids"`
}

func (j *revertMetadataFetchJob) ID() string       { return "revert-metadata-fetch" }
func (j *revertMetadataFetchJob) Name() string     { return "Revert Metadata Fetch" }
func (j *revertMetadataFetchJob) Category() string { return "Metadata" }
func (j *revertMetadataFetchJob) Description() string {
	return "Rolls back DB changes made by one or more bulk-fetch-metadata operations"
}

// DefaultParams advertises dry_run:true: Run has a working preview (it counts
// "would revert" without calling ModifyBook), so an empty request must take it.
// Until 2026-09-25 no dry_run key was advertised, the dispatcher fell to false,
// and a request naming fetch_op_ids without dry_run reverted live.
func (j *revertMetadataFetchJob) DefaultParams() any {
	return &struct {
		OperationIDs []string `json:"fetch_op_ids"`
		DryRun       bool     `json:"dry_run"`
	}{OperationIDs: []string{}, DryRun: true}
}
func (j *revertMetadataFetchJob) CanResume() bool { return false }

func (j *revertMetadataFetchJob) Run(ctx context.Context, store maintenance.JobStore, reporter maintenance.ProgressReporter, dryRun bool) error {
	// fetch_op_ids arrives on the run's own params blob, via the context.
	//
	// This used to read store.GetOperationParams(OperationIDFromCtx(ctx)), which
	// loads the Pebble key opstate:<opID>:params. NOTHING on the maintenance path
	// writes that key — it has exactly one writer, operations.SaveParams, whose
	// only remaining callers are internal/organizer/service.go and
	// internal/itunes/service/importer.go. The maintenance dispatcher's call was
	// deleted with the v1 op minter (#2784), so the read survived its writer.
	//
	// For THIS job that was not a degradation, it was total: fetch_op_ids is
	// required, the read always returned nothing, so Run could only ever reach the
	// error below. The job was 100% non-functional and said so in a message that
	// read like operator error.
	//
	// No fallback to the old read. It has no writer on this path, so a fallback
	// could only ever yield nothing — and a fallback that silently yields nothing
	// is worse than none, because it looks like a safety net.
	var operationIDs []string
	if raw := maintenance.RawParamsFromCtx(ctx); len(raw) > 0 {
		var p rmf_params
		if jerr := json.Unmarshal(raw, &p); jerr == nil {
			operationIDs = p.OperationIDs
		}
	}

	if len(operationIDs) == 0 {
		return fmt.Errorf("fetch_op_ids required: pass a list of bulk_metadata_fetch operation IDs to revert")
	}

	// Collect the earliest start time across all operations.
	var revertAfter time.Time
	bookIDSet := map[string]bool{}

	client := runrecords.Client(ctx)
	for _, fetchOpID := range operationIDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ts, err := resolveFetchOpStart(ctx, client, store, fetchOpID)
		if err != nil {
			return err
		}
		if revertAfter.IsZero() || ts.Before(revertAfter) {
			revertAfter = ts
		}

		results, err := metabatch.ReviewedResults(ctx, client, store, fetchOpID)
		if err != nil {
			return fmt.Errorf("failed to load results for %s: %w", fetchOpID, err)
		}
		for _, r := range results {
			if r.Status == "updated" {
				bookIDSet[r.BookID] = true
			}
		}
	}

	slog.Info("revert-metadata-fetch reverting books, changes after", "bookIDSet_count", len(bookIDSet), "revertAfter", revertAfter.Format(time.RFC3339))
	reporter.SetTotal(len(bookIDSet))

	reverted, skipped, failed, lockedKept := 0, 0, 0, 0

	for bookID := range bookIDSet {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reporter.Increment()

		if lockErr := booklock.Do(ctx, []string{bookID}, func() error {
			// Existence guard only: the row read here is NOT the write target.
			// The reverts below are applied to a fresh copy inside ModifyBook,
			// so a column another writer commits while the history and locks
			// are being read is not reverted (audit A1#15).
			if book, err := store.GetBookByID(bookID); err != nil || book == nil {
				if err != nil {
					failed++
				} else {
					skipped++
				}
				return nil
			}

			// The whole history: the store orders it by field, then time, and
			// applies a limit after that, so a window (it was 50) cut whole
			// fields out of the revert depending only on their names.
			history, err := store.GetBookChangeHistory(bookID, 1<<30)
			if err != nil {
				failed++
				return nil
			}

			type revertEntry struct {
				field string
				prev  string
			}
			byField := map[string]revertEntry{}
			for _, h := range history {
				if h.ChangeType != "fetched" {
					continue
				}
				if h.ChangedAt.Before(revertAfter) {
					continue
				}
				prev := ""
				if h.PreviousValue != nil {
					if jerr := json.Unmarshal([]byte(*h.PreviousValue), &prev); jerr != nil {
						prev = *h.PreviousValue
					}
				}
				byField[h.Field] = revertEntry{field: h.Field, prev: prev}
			}

			if len(byField) == 0 {
				skipped++
				return nil
			}

			// A revert writes the value the field held BEFORE the fetch. If the
			// user has edited and locked the field since, that pre-fetch value is
			// older than the user's own, and restoring it would be exactly the
			// overwrite the lock promises to prevent. The field names in byField
			// are the database.FieldKey vocabulary (they came from the same
			// RecordChangeHistory writes), so the lock set answers them directly.
			// Locked entries are dropped BEFORE the switch below so that the
			// author_name branch's GetAuthorByName is never reached for them.
			locks, lerr := database.LoadFieldLocks(store, bookID)
			if lerr != nil {
				slog.Warn("revert-metadata-fetch: field locks unreadable; leaving book alone", "bookID", bookID, "err", lerr)
				failed++
				return nil
			}
			for field := range byField {
				if locks.Locked(field) {
					delete(byField, field)
					lockedKept++
				}
			}
			if len(byField) == 0 {
				skipped++
				return nil
			}

			// Each revert is a closure over the previous value; the store lookup
			// for author_name stays out here, outside the row lock.
			var reverts []func(*database.Book)
			for _, e := range byField {
				switch e.field {
				case "title":
					reverts = append(reverts, func(b *database.Book) { b.Title = e.prev })
				case "author_name":
					if e.prev == "" {
						reverts = append(reverts, func(b *database.Book) { b.AuthorID = nil })
					} else {
						if author, aerr := store.GetAuthorByName(e.prev); aerr == nil && author != nil {
							aid := author.ID
							reverts = append(reverts, func(b *database.Book) { b.AuthorID = &aid })
						}
					}
				case "publisher":
					if e.prev == "" {
						reverts = append(reverts, func(b *database.Book) { b.Publisher = nil })
					} else {
						reverts = append(reverts, func(b *database.Book) { b.Publisher = &e.prev })
					}
				case "language":
					if e.prev == "" {
						reverts = append(reverts, func(b *database.Book) { b.Language = nil })
					} else {
						reverts = append(reverts, func(b *database.Book) { b.Language = &e.prev })
					}
				case "audiobook_release_year":
					if e.prev == "" {
						reverts = append(reverts, func(b *database.Book) { b.AudiobookReleaseYear = nil })
					} else if yr, yerr := strconv.Atoi(e.prev); yerr == nil {
						reverts = append(reverts, func(b *database.Book) { b.AudiobookReleaseYear = &yr })
					} else {
						// Unparseable year: the old code counted the field as
						// changed while writing nothing for it. Keep that.
						reverts = append(reverts, func(*database.Book) {})
					}
				case "isbn10":
					if e.prev == "" {
						reverts = append(reverts, func(b *database.Book) { b.ISBN10 = nil })
					} else {
						reverts = append(reverts, func(b *database.Book) { b.ISBN10 = &e.prev })
					}
				case "isbn13":
					if e.prev == "" {
						reverts = append(reverts, func(b *database.Book) { b.ISBN13 = nil })
					} else {
						reverts = append(reverts, func(b *database.Book) { b.ISBN13 = &e.prev })
					}
				}
			}

			if len(reverts) > 0 {
				if !dryRun {
					written, retired, uerr := database.ModifyLiveBook(store, bookID, func(b *database.Book) error {
						for _, apply := range reverts {
							apply(b)
						}
						return nil
					})
					if uerr == nil && (written == nil || retired) {
						skipped++
						return nil
					}
					if uerr != nil {
						slog.Warn("revert-metadata-fetch ModifyBook", "bookID", bookID, "uerr", uerr)
						failed++
					} else {
						reverted++
					}
				} else {
					reverted++ // dry-run: count as "would revert"
				}
			} else {
				skipped++
			}
			return nil
		}); lockErr != nil {
			return lockErr
		}

	}

	slog.Info("revert-metadata-fetch done — reverted skipped errors", "reverted", reverted, "skipped", skipped, "errors", failed, "fields_kept_locked", lockedKept)
	summary := fmt.Sprintf("Reverted %d books (skipped: %d, errors: %d, user-locked fields left alone: %d)", reverted, skipped, failed, lockedKept)
	slog.Info(summary)
	return nil
}

// Policy declares the bridge's existing behaviour verbatim: see DefaultPolicy.
func (j *revertMetadataFetchJob) Policy() maintenance.ExecutionPolicy {
	return maintenance.DefaultPolicy()
}
