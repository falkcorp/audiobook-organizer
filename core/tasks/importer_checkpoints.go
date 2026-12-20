// file: core/tasks/importer_checkpoints.go
// guid: 3f0d6a51-8b2e-4c7d-9e14-a6b5c2d8f901

package tasks

import (
	"context"
	"errors"
	"iter"
	"strings"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// NamedCheckpoint is one stored checkpoint of a run: its name and the
// application bytes it holds.
type NamedCheckpoint struct {
	Name string
	Data []byte
}

// CheckpointRowImporter is an optional Importer capability for an app's
// data step that retires records it once kept beside core's (books' side
// records, docs/plans/2026-12-side-records-to-core.md, TASK-08i): it finds
// and reads the checkpoints an earlier import wrote under a name prefix,
// turns them into rows of the same run through RunData, and deletes them in
// the same batch; then it rebuilds the rows-by-subject index once every row
// is in place. The native importer implements it; an app finds it by type
// assertion, as it finds ImportedRunReader. Importer is not widened.
//
// Reads that take no batch see the committed store. The writes stage into
// the caller's batch, which must be indexed, like every Importer write.
type CheckpointRowImporter interface {
	// CheckpointRuns returns, in run ID order, every run that holds at least
	// one checkpoint whose name starts with prefix.
	CheckpointRuns(ctx context.Context, prefix string) ([]RunID, error)
	// ImportedCheckpoints yields run id's checkpoints whose name starts with
	// prefix, in name order.
	ImportedCheckpoints(ctx context.Context, id RunID, prefix string) iter.Seq2[NamedCheckpoint, error]
	// ImportedCheckpoint reads one checkpoint of run id as b sees it.
	ImportedCheckpoint(ctx context.Context, b *storage.Batch, id RunID, name string) ([]byte, bool, error)
	// DeleteCheckpoint stages into b the deletion of one checkpoint of run id.
	DeleteCheckpoint(ctx context.Context, b *storage.Batch, id RunID, name string) error
	// ImportedRow reports whether b sees row rowID of run id.
	ImportedRow(ctx context.Context, b *storage.Batch, id RunID, rowID string) (bool, error)
	// RebuildSubjectIndex is SubjectIndex.RebuildSubjectIndex over the
	// importer's store, committing its own batches. The same rule holds:
	// only a step that also raises the store level may call it, after the
	// last row it moves is committed.
	RebuildSubjectIndex(ctx context.Context) error
}

var _ CheckpointRowImporter = (*nativeImporter)(nil)

// CheckpointRuns implements CheckpointRowImporter. It visits each run's
// checkpoint family with one seek for the first key and one for the prefix,
// so it costs two seeks per run that holds checkpoints, not a read of every
// checkpoint.
func (im *nativeImporter) CheckpointRuns(ctx context.Context, prefix string) ([]RunID, error) {
	if prefix == "" {
		return nil, errors.New("tasks: CheckpointRuns needs a name prefix")
	}
	fam := taskstore.CheckpointFamilyPrefix()
	var out []RunID
	var after []byte
	for {
		var id string
		found := false
		for kv, err := range im.st.Scan(ctx, fam, after, 1) {
			if err != nil {
				return nil, err
			}
			rid, _, err := taskstore.ParseCheckpointKey(kv.Key)
			if err != nil {
				return nil, err
			}
			id, found = rid, true
		}
		if !found {
			return out, nil
		}
		for kv, err := range im.st.Scan(ctx, taskstore.CheckpointNamePrefix(id, prefix), nil, 1) {
			if err != nil {
				return nil, err
			}
			if _, name, err := taskstore.ParseCheckpointKey(kv.Key); err == nil && strings.HasPrefix(name, prefix) {
				out = append(out, RunID(id))
			}
		}
		// The next scan starts above the run's family. PrefixEnd of a
		// prefix that ends in a segment terminator (0x00 0x01) ends in 0x00
		// 0x02, which no encoded key equals, so skipping it skips nothing.
		after = keys.PrefixEnd(taskstore.CheckpointPrefix(id))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// ImportedCheckpoints implements CheckpointRowImporter.
func (im *nativeImporter) ImportedCheckpoints(ctx context.Context, id RunID, prefix string) iter.Seq2[NamedCheckpoint, error] {
	return func(yield func(NamedCheckpoint, error) bool) {
		for kv, err := range im.st.Scan(ctx, taskstore.CheckpointNamePrefix(string(id), prefix), nil, 0) {
			if err != nil {
				yield(NamedCheckpoint{}, err)
				return
			}
			_, name, err := taskstore.ParseCheckpointKey(kv.Key)
			if err != nil {
				yield(NamedCheckpoint{}, err)
				return
			}
			v, err := decodeValue[checkpointValue](kv.Value)
			if err != nil {
				yield(NamedCheckpoint{}, err)
				return
			}
			if !yield(NamedCheckpoint{Name: name, Data: v.Data}, nil) {
				return
			}
		}
	}
}

// ImportedCheckpoint implements CheckpointRowImporter.
func (im *nativeImporter) ImportedCheckpoint(ctx context.Context, b *storage.Batch, id RunID, name string) ([]byte, bool, error) {
	raw, found, err := im.st.ReadThrough(ctx, b, taskstore.CheckpointKey(string(id), name))
	if err != nil || !found {
		return nil, false, err
	}
	v, err := decodeValue[checkpointValue](raw)
	if err != nil {
		return nil, false, err
	}
	return v.Data, true, nil
}

// DeleteCheckpoint implements CheckpointRowImporter.
func (im *nativeImporter) DeleteCheckpoint(_ context.Context, b *storage.Batch, id RunID, name string) error {
	if name == "" {
		return errors.New("tasks: DeleteCheckpoint without a name")
	}
	return im.st.Delete(b, taskstore.CheckpointKey(string(id), name))
}

// ImportedRow implements CheckpointRowImporter.
func (im *nativeImporter) ImportedRow(ctx context.Context, b *storage.Batch, id RunID, rowID string) (bool, error) {
	_, found, err := im.st.ReadThrough(ctx, b, taskstore.RowKey(string(id), rowID))
	return found, err
}

// RebuildSubjectIndex implements CheckpointRowImporter.
func (im *nativeImporter) RebuildSubjectIndex(ctx context.Context) error {
	return (&nativeRuns{st: im.st}).RebuildSubjectIndex(ctx)
}
