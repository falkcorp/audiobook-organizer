// file: internal/books/google_books_rows_retired_test.go
// guid: 2ebcb7b0-51da-4e29-a3ad-bda09427c1de

package books

import (
	"context"
	"encoding/json"
	"iter"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/storage"
)

// rowsOverrideStore is a DB layer holding fixed rows; Attach only reads it.
type rowsOverrideStore []config.Override

func (r rowsOverrideStore) Load(context.Context) iter.Seq2[config.Override, error] {
	return func(yield func(config.Override, error) bool) {
		for _, o := range r {
			if !yield(o, nil) {
				return
			}
		}
	}
}

func (rowsOverrideStore) Stage(context.Context, *storage.Batch, []config.Override, []config.Path) error {
	return nil
}

type noCommit struct{}

func (noCommit) Commit(context.Context, config.Commit) error { return nil }

// F7-09-GB-ROWS retired modules.books.metadata.google_books_daily_limit and
// google_books_background_daily_limit. An install upgraded through R2 may
// still store a row for either: boot keeps and ignores it (AttachReport.Unknown,
// which the kernel logs as a warning), never refuses, and the rest of the
// metadata section still takes its stored values.
func TestRetiredGoogleBooksLimitRows_BootWarnsAndKeepsGoing(t *testing.T) {
	b := newBooksStore(t)
	const (
		daily      = config.Path("modules.books.metadata.google_books_daily_limit")
		background = config.Path("modules.books.metadata.google_books_background_daily_limit")
		fallback   = config.Path("modules.books.metadata.google_books_fallback_daily_limit")
	)
	for _, p := range []config.Path{daily, background} {
		if _, ok := b.keys[p]; ok {
			t.Fatalf("%s is still a registered key", p)
		}
	}
	if _, ok := b.keys[fallback]; !ok {
		t.Fatalf("%s is not registered: the test's live sibling is gone", fallback)
	}
	rows := rowsOverrideStore{
		{Path: daily, Value: json.RawMessage("1000")},
		{Path: background, Value: json.RawMessage("800")},
		{Path: fallback, Value: json.RawMessage("-1")},
	}
	rep, err := b.st.Attach(context.Background(), rows, noCommit{})
	if err != nil {
		t.Fatalf("Attach refused a store holding the retired rows: %v", err)
	}
	if want := []config.Path{background, daily}; !slices.Equal(rep.Unknown, want) {
		t.Errorf("Unknown = %v, want %v", rep.Unknown, want)
	}
	if len(rep.Quarantined) != 0 {
		t.Errorf("Quarantined = %v: a retired row took its section down", rep.Quarantined)
	}
	for p, ks := range b.st.Keys() {
		if p == fallback && string(ks.Effective) != "-1" {
			t.Errorf("%s = %s, want the stored -1", fallback, ks.Effective)
		}
	}
}
