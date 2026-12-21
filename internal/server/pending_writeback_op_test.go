// file: internal/server/pending_writeback_op_test.go
// guid: 64d260e0-2f8a-4ec0-9c23-f40796947a70

package server

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

type pendingProbe struct {
	books  []database.BookCore
	writes []string
}

func (p *pendingProbe) PendingBooks() ([]database.BookCore, error) { return p.books, nil }
func (p *pendingProbe) WritePending(_ context.Context, id string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	p.writes = append(p.writes, id)
	if id == "blocked" {
		return errors.New("protected path")
	}
	for i := range p.books {
		if p.books[i].ID == id {
			p.books[i].LastWrittenAt = p.books[i].MetadataUpdatedAt
		}
	}
	return nil
}

// lock is the probe's itemBookLocker: the listed row, no lock taken.
func (p *pendingProbe) lock(_ context.Context, id string) (*database.Book, func(), error) {
	for i := range p.books {
		if p.books[i].ID == id {
			b := p.books[i]
			return &database.Book{ID: b.ID, MetadataUpdatedAt: b.MetadataUpdatedAt, LastWrittenAt: b.LastWrittenAt,
				MarkedForDeletion: b.MarkedForDeletion, MergedIntoBookID: b.MergedIntoBookID}, func() {}, nil
		}
	}
	return nil, nil, nil
}

func TestPendingWriteBackResume(t *testing.T) {
	now := time.Now()
	before := now.Add(-time.Hour)
	deleted := true
	p := &pendingProbe{books: []database.BookCore{
		{ID: "a", MetadataUpdatedAt: &now, LastWrittenAt: &before},
		{ID: "blocked", MetadataUpdatedAt: &now},
		{ID: "clean", MetadataUpdatedAt: &now, LastWrittenAt: &now},
		{ID: "untouched"},
		{ID: "deleted", MetadataUpdatedAt: &now, MarkedForDeletion: &deleted},
	}}
	var ck pendingCheckpoint
	var warnings int
	held := false
	stand := func(context.Context, string) (t7Hold, error) {
		held = true
		return t7Hold{Check: func(context.Context) error { require.True(t, held); return nil }, Finish: func(err error) error { held = false; return err }}, nil
	}
	stop := true
	env := t7Env{Progress: func(int, int, string) {}, Log: func(level slog.Level, _ string, _ ...slog.Attr) {
		if level == slog.LevelWarn {
			warnings++
		}
	},
		Checkpoint: func(v any) error { ck = v.(pendingCheckpoint); return nil },
		Items: func(ctx context.Context, n int, o t7ItemsOptions, f func(context.Context, int) error) error {
			require.Equal(t, writeBackWorkers(), o.Concurrency)
			for i := range n {
				if err := f(ctx, i); err != nil {
					return err
				}
				if stop {
					return context.Canceled
				}
			}
			return nil
		}}
	run := func() error { return pendingCore(context.Background(), ck, env, stand, p, p.lock, 2) }
	require.NoError(t, run())
	require.Empty(t, p.writes)
	require.False(t, ck.Selected)
	env.Live = true
	require.ErrorIs(t, run(), context.Canceled)
	require.False(t, held)
	require.Equal(t, []string{"blocked"}, ck.Remaining)
	require.Equal(t, &now, p.books[0].LastWrittenAt)
	stop = false
	require.NoError(t, run())
	require.NoError(t, run())
	require.Equal(t, []string{"a", "blocked"}, p.writes)
	require.Equal(t, 1, warnings)
	require.Equal(t, []string{"blocked"}, pendingIDs(p.books, pendingCheckpoint{}, 2, 0))
}
func TestPendingWriteBackCap(t *testing.T) {
	now := time.Now()
	books := []database.BookCore{{ID: "a", MetadataUpdatedAt: &now}, {ID: "b", MetadataUpdatedAt: &now}, {ID: "c", MetadataUpdatedAt: &now}}
	require.Equal(t, []string{"a", "b"}, pendingIDs(books, pendingCheckpoint{}, 2, 0))
	require.Equal(t, []string{"c", "a"}, pendingIDs(books, pendingCheckpoint{}, 2, 1))
}
