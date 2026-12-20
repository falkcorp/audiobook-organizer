// file: core/tasks/native_subjects.go
// guid: 5f3d0b8e-6a1c-4e57-9f2b-8d4c71a0e9b3

package tasks

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/startprogress"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// rebuildChunkRows bounds one RebuildSubjectIndex batch.
const rebuildChunkRows = 1000

var _ SubjectIndex = (*nativeRuns)(nil)

// subjectRun is what RowsBySubject remembers of a run it has read.
type subjectRun struct {
	rec RunRecord
	ok  bool // readable, of a wanted kind and accepted
}

// RowsBySubject implements SubjectIndex.RowsBySubject.
func (r *nativeRuns) RowsBySubject(ctx context.Context, q SubjectRowQuery, accept func(RunRecord) (bool, error)) iter.Seq2[RunRow, error] {
	return func(yield func(RunRow, error) bool) {
		if q.Subject.Module == "" || q.Subject.Kind == "" {
			yield(RunRow{}, fmt.Errorf("tasks: RowsBySubject needs a subject module and kind, got %+v", q.Subject))
			return
		}
		if _, done, err := r.st.Get(ctx, taskstore.SubjDoneKey()); err != nil {
			yield(RunRow{}, err)
			return
		} else if !done {
			yield(RunRow{}, ErrSubjectIndexIncomplete)
			return
		}
		want := taskstore.Subject{Module: q.Subject.Module, Kind: q.Subject.Kind, ID: q.Subject.ID}
		prefix := taskstore.SubjPrefix(want)
		end := keys.PrefixEnd(prefix)
		runs := map[string]subjectRun{}
		run := func(id string) (subjectRun, error) {
			if c, seen := runs[id]; seen {
				return c, nil
			}
			c := subjectRun{}
			rec, err := r.Get(ctx, RunID(id))
			switch {
			case errors.Is(err, ErrRunNotFound), errors.Is(err, ErrRunMalformed):
				// A deleted or unreadable run serves no rows.
			case err != nil:
				return c, err
			case len(q.Kinds) > 0 && !slices.Contains(q.Kinds, rec.Kind):
			default:
				c.rec, c.ok = rec, true
				if accept != nil {
					if c.ok, err = accept(rec); err != nil {
						return c, err
					}
				}
			}
			runs[id] = c
			return c, nil
		}
		for {
			// With Latest, once a subject has yielded, the scan restarts below
			// that subject's keys, so its older entries are never read.
			restart := false
			for kv, err := range r.st.Keyspace().Scan(ctx, storage.ScanOptions{Start: prefix, End: end, Reverse: true, KeysOnly: true}) {
				if err != nil {
					yield(RunRow{}, err)
					return
				}
				subj, created, runID, rowID, err := taskstore.ParseSubjKey(kv.Key)
				if err != nil {
					continue // not an entry this build wrote; a rebuild removes it
				}
				c, err := run(runID)
				if err != nil {
					yield(RunRow{}, err)
					return
				}
				if !c.ok {
					continue
				}
				row, found, err := r.Row(ctx, RunID(runID), rowID)
				if err != nil {
					yield(RunRow{}, err)
					return
				}
				if !found || !slices.Contains(rowSubjects(row), subj) {
					continue // a stale entry (see taskstore.DropRowSubjects)
				}
				if !yield(RunRow{Run: RunID(runID), Kind: c.rec.Kind, Created: created, Row: row}, nil) {
					return
				}
				if q.Latest {
					end = taskstore.SubjPrefix(subj)
					restart = true
					break
				}
			}
			if !restart {
				return
			}
		}
	}
}

// RebuildSubjectIndex implements SubjectIndex.RebuildSubjectIndex. A crash
// part way leaves the index without its complete mark, so readers fall back
// and a second call starts again.
func (r *nativeRuns) RebuildSubjectIndex(ctx context.Context) error {
	commit := func(stage func(b *storage.Batch) error) (err error) {
		b := r.st.NewBatch()
		defer func() { err = errors.Join(err, b.Close()) }()
		if err := stage(b); err != nil {
			return err
		}
		return b.Commit(ctx, storage.Sync)
	}
	if err := commit(func(b *storage.Batch) error {
		if err := r.st.Delete(b, taskstore.SubjDoneKey()); err != nil {
			return err
		}
		if err := r.st.DeletePrefix(b, taskstore.SubjFamilyPrefix()); err != nil {
			return err
		}
		return r.st.DeletePrefix(b, taskstore.SubjRowFamilyPrefix())
	}); err != nil {
		return err
	}
	var (
		pending []func(b *storage.Batch) error
		curID   string
		cur     RunRecord
		curOK   bool
	)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		err := commit(func(b *storage.Batch) error {
			for _, stage := range pending {
				if err := stage(b); err != nil {
					return err
				}
			}
			return nil
		})
		pending = pending[:0]
		startprogress.Report(ctx)
		return err
	}
	scanned := 0
	for kv, err := range r.st.Scan(ctx, taskstore.RowFamilyPrefix(), nil, 0) {
		if err != nil {
			return err
		}
		// A boot runs this inside a data step's Finish: report per chunk of
		// keys read too, so a long stretch of rows that file nothing (rows of
		// unreadable runs, rows without subjects) still keeps the start alive.
		if scanned++; scanned%rebuildChunkRows == 0 {
			startprogress.Report(ctx)
		}
		id, keyRowID, err := taskstore.ParseRowKey(kv.Key)
		if err != nil {
			continue
		}
		if id != curID {
			curID = id
			cur, err = r.Get(ctx, RunID(id))
			curOK = err == nil
			if err != nil && !errors.Is(err, ErrRunNotFound) && !errors.Is(err, ErrRunMalformed) {
				return err
			}
		}
		if !curOK {
			continue // rows of a run that does not read are served by no reader
		}
		row, err := decodeValue[Row](kv.Value)
		if err != nil {
			continue
		}
		subjects := rowSubjects(row)
		if len(subjects) == 0 {
			continue
		}
		runID, rowID, created := curID, keyRowID, cur.Created
		pending = append(pending, func(b *storage.Batch) error {
			return r.st.FileRowSubjects(b, runID, rowID, created, subjects)
		})
		if len(pending) >= rebuildChunkRows {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return commit(func(b *storage.Batch) error { return r.st.Set(b, taskstore.SubjDoneKey(), nil) })
}
