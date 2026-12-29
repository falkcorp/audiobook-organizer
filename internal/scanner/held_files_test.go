// file: internal/scanner/held_files_test.go
// guid: 45fd9608-e183-429c-ae2d-65ae9e924eae

package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

func (f *leftAloneFixture) heldIn(t *testing.T, folder string) *database.HeldImport {
	t.Helper()
	all, err := f.store.ListHeldImports(t.Context())
	require.NoError(t, err)
	if h, ok := all[database.HeldImport{Folder: folder}.ID()]; ok {
		return &h
	}
	return nil
}

func TestHeldFiles_AnUnfinishedDownloadIsListedUntilItIsRead(t *testing.T) {
	f := newLeftAloneFixture(t)
	file := f.audio(t, "in/Robin/Robin.mp3", "Robin", "another book")
	folder := filepath.Dir(file)
	unfinished := []string{folder}
	SetUnfinishedDownloadsSource(func(context.Context, logger.Logger) ([]string, error) { return unfinished, nil })
	t.Cleanup(func() { SetUnfinishedDownloadsSource(nil) })

	f.scan(t, t.Context())
	held := f.heldIn(t, folder)
	require.NotNil(t, held, "the download is not listed")
	require.True(t, held.Waits())
	require.Equal(t, database.HeldDownloading, held.Notes[0].Kind)

	f.scan(t, t.Context())
	again := f.heldIn(t, folder)
	require.True(t, again.Since.Equal(held.Since), "the first time is not kept")
	require.True(t, again.LastTried.After(held.LastTried))

	unfinished = nil
	f.scan(t, t.Context())
	require.Nil(t, f.heldIn(t, folder), "a book that came in is still listed")
}

func TestHeldFiles_OnlyWhatAPersonMayMissIsListed(t *testing.T) {
	f := newLeftAloneFixture(t)
	f.scan(t, t.Context())
	require.Nil(t, f.heldIn(t, filepath.Dir(f.copied)), "a plain copy of a listed book is listed")

	f.change(t, f.owner, func(b *database.Book) { b.IsPrimaryVersion = new(false) })
	f.scan(t, t.Context())
	held := f.heldIn(t, filepath.Dir(f.copied))
	require.NotNil(t, held, "a copy of a book nobody sees is not listed")
	require.False(t, held.Waits())
	require.Equal(t, database.HeldMaybeNew, held.Notes[0].Kind)
	require.Equal(t, []string{"Hush.mp3"}, held.Notes[0].Files)
	require.Equal(t, 1, held.Notes[0].FileCount)
	require.Equal(t, []string{f.owner}, held.Notes[0].Books)
	require.NotEmpty(t, held.Notes[0].Reason)

	// The next scan passes the folder by; the record stays.
	require.Equal(t, 1, f.scan(t, t.Context()).LeftAloneFolders)
	require.NotNil(t, f.heldIn(t, filepath.Dir(f.copied)))

	require.NoError(t, os.RemoveAll(filepath.Dir(f.copied)))
	f.audio(t, "in/Other/Other.mp3", "Other", "keeps the root from being empty")
	f.scan(t, t.Context())
	require.Nil(t, f.heldIn(t, filepath.Dir(f.copied)), "a removed folder is still listed")
}

func TestHeldFiles_TheTorrentListOutlivesARestart(t *testing.T) {
	f := newLeftAloneFixture(t)
	file := f.audio(t, "in/Robin/Robin.mp3", "Robin", "another book")
	answer := func(context.Context, logger.Logger) ([]string, error) { return []string{filepath.Dir(file)}, nil }
	SetUnfinishedDownloadsSource(answer)
	t.Cleanup(func() { SetUnfinishedDownloadsSource(nil) })
	f.scan(t, t.Context())

	// A start: nothing in memory, the first source is installed, Deluge is down.
	unfinishedMu.Lock()
	unfinishedSource = nil
	unfinishedMu.Unlock()
	forgetLastKnownUnfinished(false)
	SetUnfinishedDownloadsSource(func(context.Context, logger.Logger) ([]string, error) { return nil, errors.New("down") })
	f.scan(t, t.Context())
	row, err := f.store.GetBookByFilePath(file)
	require.NoError(t, err)
	require.Nil(t, row, "the unfinished download was read")

	// Another client: the old list says nothing about it.
	SetUnfinishedDownloadsSource(func(context.Context, logger.Logger) ([]string, error) { return nil, errors.New("down") })
	_, _, ok := recallUnfinished(t.Context())
	require.False(t, ok)

	// Clearing the lookup and installing one counts as another client too.
	SetUnfinishedDownloadsSource(nil)
	SetUnfinishedDownloadsSource(answer)
	_, _, ok = recallUnfinished(t.Context())
	require.False(t, ok)
}

// The server installs the lookup while it is being built, which commits no write
// (TestBooksConstructorWritesNothing), also when another server ran in this
// process before.
func TestSetUnfinishedDownloadsSource_WritesNothing(t *testing.T) {
	f := newLeftAloneFixture(t)
	answer := func(context.Context, logger.Logger) ([]string, error) { return nil, nil }
	SetUnfinishedDownloadsSource(answer)
	t.Cleanup(func() { SetUnfinishedDownloadsSource(nil) })
	before := f.store.CommittedWrites()
	SetUnfinishedDownloadsSource(answer)
	SetUnfinishedDownloadsSource(nil)
	require.Equal(t, before, f.store.CommittedWrites())
}
