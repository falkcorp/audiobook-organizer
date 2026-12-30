// file: internal/books/store/changed_paths.go
// guid: 4bc8de1b-c7d1-42bc-9167-8ed74c80e039

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/falkcorp/mediacore/storage"
	"golang.org/x/sync/errgroup"
)

// ChangedPath is one record whose path differs between an earlier copy of the
// store and the live one.
type ChangedPath struct {
	BookID string
	FileID string // "" for a book that had no file records in the earlier copy
	Old    string // the path in the earlier copy
	New    string // the live path, "" when the record is gone
	// OldSize and OldMissing are the earlier record's size and missing mark.
	OldSize    int64
	OldMissing bool
	// NewHeld: another record was at New in the earlier copy and still is, so
	// the file at New is that record's.
	NewHeld bool
}

// pathRow is the part of a book_file: or book: row the comparison reads.
type pathRow struct {
	FilePath string `json:"file_path"`
	FileSize int64  `json:"file_size"`
	Missing  bool   `json:"missing"`
}

// PathsChangedSince compares every file record in old, an earlier copy of this
// store, with the live one and returns those whose path differs, in key order.
// A record moved to another book is followed by its id. A book without file
// records is compared by its own path.
//
// The rows are compared as bytes and only the ones that differ are decoded:
// the two stores hold every file record of the library, and a run changes few.
// The key range is split by book id across the CPUs.
func (p *PebbleStore) PathsChangedSince(ctx context.Context, old storage.LegacyRange) ([]ChangedPath, error) {
	bounds, err := p.bookFileShards(ctx, runtime.NumCPU())
	if err != nil {
		return nil, err
	}
	// Each worker owns one slot of shards; moved is shared, under mu.
	shards := make([][]ChangedPath, len(bounds)-1)
	moved := map[string]string{} // file id -> live path, for records with a new key
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i := range shards {
		g.Go(func() error {
			added := func(key, value []byte) error {
				var row pathRow
				if err := json.Unmarshal(value, &row); err != nil {
					return fmt.Errorf("decode %s: %w", key, err)
				}
				_, id, _ := splitBookFileKey(key)
				mu.Lock()
				moved[id] = row.FilePath
				mu.Unlock()
				return nil
			}
			changed := func(key, before, after []byte) error {
				c, err := changedPath(before, after)
				if err != nil {
					return fmt.Errorf("decode %s: %w", key, err)
				}
				if c.Old != "" && c.Old != c.New {
					c.BookID, c.FileID, _ = splitBookFileKey(key)
					shards[i] = append(shards[i], c)
				}
				return nil
			}
			return p.diffRange(gctx, old, bounds[i], bounds[i+1], changed, added)
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var out []ChangedPath
	for _, c := range slices.Concat(shards...) {
		if c.New == "" {
			c.New = moved[c.FileID]
		}
		if c.Old != c.New {
			out = append(out, c)
		}
	}
	books, err := p.bookPathsChangedSince(ctx, old)
	if err != nil {
		return nil, err
	}
	out = append(out, books...)
	for i := range out {
		if out[i].NewHeld, err = p.heldSince(ctx, old, out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// bookPathsChangedSince is the comparison for books that had no file records.
func (p *PebbleStore) bookPathsChangedSince(ctx context.Context, old storage.LegacyRange) ([]ChangedPath, error) {
	var out []ChangedPath
	changed := func(key, before, after []byte) error {
		id := string(key[len(bookRowPrefix):])
		if strings.Contains(id, ":") {
			return nil // an index entry
		}
		c, err := changedPath(before, after)
		if err != nil {
			return fmt.Errorf("decode %s: %w", key, err)
		}
		if c.Old == "" || c.Old == c.New {
			return nil
		}
		files := []byte(bookFileRowPrefix + id + ":")
		for _, err := range old.Scan(ctx, storage.ScanOptions{Start: files, End: prefixEnd(files), KeysOnly: true, Limit: 1}) {
			return err // it had file records: they carry the paths
		}
		c.BookID = id
		out = append(out, c)
		return nil
	}
	lower := []byte(bookRowPrefix)
	err := p.diffRange(ctx, old, lower, prefixEnd(lower), changed, nil)
	return out, err
}

const bookFileRowPrefix = "book_file:"

func changedPath(before, after []byte) (ChangedPath, error) {
	var b, a pathRow
	if err := json.Unmarshal(before, &b); err != nil {
		return ChangedPath{}, err
	}
	if after != nil {
		if err := json.Unmarshal(after, &a); err != nil {
			return ChangedPath{}, err
		}
	}
	return ChangedPath{Old: b.FilePath, New: a.FilePath, OldSize: b.FileSize, OldMissing: b.Missing}, nil
}

func splitBookFileKey(key []byte) (book, file string, ok bool) {
	return strings.Cut(string(key[len(bookFileRowPrefix):]), ":")
}

// bookFileShards cuts the book_file: range into at most n parts of about as
// many books each. It returns the n+1 bounds.
func (p *PebbleStore) bookFileShards(ctx context.Context, n int) ([][]byte, error) {
	var ids []string
	err := forEachBookRow(p.db, func(id string, _ []byte) error {
		ids = append(ids, id)
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	lower := []byte(bookFileRowPrefix)
	bounds := [][]byte{lower}
	for i := 1; i < n && len(ids) >= n; i++ {
		bounds = append(bounds, []byte(bookFileRowPrefix+ids[i*len(ids)/n]))
	}
	return append(bounds, prefixEnd(lower)), nil
}

// diffRange walks [lower, upper) of old and of the live store side by side.
// changed gets every row of old whose live value differs, after nil when it is
// gone; added gets every row only the live store has. Neither may keep the
// slices it is given.
func (p *PebbleStore) diffRange(ctx context.Context, old storage.LegacyRange, lower, upper []byte,
	changed func(key, before, after []byte) error, added func(key, value []byte) error,
) (err error) {
	was, err := old.NewIterator(ctx, storage.ScanOptions{Start: lower, End: upper})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, was.Close()) }()
	is, err := p.db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, is.Close()) }()
	a, b := was.First(), is.First()
	for a || b {
		if err := ctx.Err(); err != nil {
			return err
		}
		order := 1
		switch {
		case a && b:
			order = bytes.Compare(was.Key(), is.Key())
		case a:
			order = -1
		}
		switch {
		case order < 0:
			if err := changed(was.Key(), was.Value(), nil); err != nil {
				return err
			}
			a = was.Next()
		case order > 0:
			if added != nil {
				if err := added(is.Key(), is.Value()); err != nil {
					return err
				}
			}
			b = is.Next()
		default:
			if before, after := was.Value(), is.Value(); !bytes.Equal(before, after) {
				if err := changed(was.Key(), before, after); err != nil {
					return err
				}
			}
			a, b = was.Next(), is.Next()
		}
	}
	return errors.Join(was.Err(), is.Error())
}

// heldSince reports that another file record was at c.New in old and is there
// now. The path index names one record per path, which is enough: any record
// that kept the path means the file there is not c's to move.
func (p *PebbleStore) heldSince(ctx context.Context, old storage.LegacyRange, c ChangedPath) (bool, error) {
	if c.New == "" {
		return false, nil
	}
	ref, err := old.Get(ctx, []byte("book_file_path:"+bookFilePathCRC(c.New)))
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	key := append([]byte(bookFileRowPrefix), ref...)
	at := func(v []byte, err error) (bool, error) {
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, pebble.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var row pathRow
		if err := json.Unmarshal(v, &row); err != nil {
			return false, fmt.Errorf("decode %s: %w", key, err)
		}
		return row.FilePath == c.New, nil
	}
	if held, err := at(old.Get(ctx, key)); err != nil || !held {
		return false, err
	}
	v, closer, err := p.db.Get(key)
	if err != nil {
		return at(nil, err)
	}
	defer closer.Close()
	return at(v, nil)
}
