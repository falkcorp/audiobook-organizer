// file: internal/books/store/contributors_by_book.go
// guid: b115f741-b70c-45c6-a791-b58dbba0707e

package store

import (
	"context"
	"fmt"
	"runtime"

	"golang.org/x/sync/errgroup"
)

// contributorChunk is how many point reads one worker takes at a time.
const contributorChunk = 128

// contributorsByBookIDs resolves each book's credit rows to the people they
// name. Callers pass the whole library (the Audiobookshelf author and narrator
// lists), so the reads run in a bounded pool and each person is read once, not
// once per credit: 31,000 books name about 7,800 authors.
//
// Every requested book has an entry; one with no credits maps to nil. A credit
// naming a person who no longer exists is skipped.
func contributorsByBookIDs[J, C any](
	ctx context.Context,
	bookIDs []string,
	credits func(bookID string) ([]J, error),
	personID func(J) int,
	person func(id int) (*C, error),
) (map[string][]C, error) {
	rows := make([][]J, len(bookIDs))
	if err := inChunks(ctx, len(bookIDs), func(i int) error {
		var err error
		if rows[i], err = credits(bookIDs[i]); err != nil {
			return fmt.Errorf("credits of book %s: %w", bookIDs[i], err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	var ids []int
	at := map[int]int{}
	for _, row := range rows {
		for _, credit := range row {
			id := personID(credit)
			if _, seen := at[id]; !seen {
				at[id] = len(ids)
				ids = append(ids, id)
			}
		}
	}
	people := make([]*C, len(ids))
	if err := inChunks(ctx, len(ids), func(i int) error {
		var err error
		if people[i], err = person(ids[i]); err != nil {
			return fmt.Errorf("contributor %d: %w", ids[i], err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	result := make(map[string][]C, len(bookIDs))
	for i, bookID := range bookIDs {
		var named []C
		for _, credit := range rows[i] {
			if c := people[at[personID(credit)]]; c != nil {
				named = append(named, *c)
			}
		}
		result[bookID] = named
	}
	return result, nil
}

// inChunks runs do(0..n-1), a chunk per worker, stopping at the first error or
// when ctx ends. A single chunk runs on the caller's goroutine.
func inChunks(ctx context.Context, n int, do func(i int) error) error {
	run := func(ctx context.Context, start int) error {
		for i := start; i < min(start+contributorChunk, n); i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := do(i); err != nil {
				return err
			}
		}
		return nil
	}
	if n <= contributorChunk {
		return run(ctx, 0)
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for start := 0; start < n; start += contributorChunk {
		g.Go(func() error { return run(gctx, start) })
	}
	return g.Wait()
}
