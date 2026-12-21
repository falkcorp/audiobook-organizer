// file: internal/books/store/pebble_store_narrator_restore.go
// guid: 501877ee-167c-4d0a-aaa6-cb50493392fb

package store

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// ErrNarratorNameTaken: RestoreNarrator was asked to bring back a narrator whose
// name entry another live narrator holds now. Restoring it would leave two rows
// answering one name, so it is refused and nothing is written.
var ErrNarratorNameTaken = errors.New("another narrator holds this name now")

// ErrNarratorIDTaken: a live narrator row already sits at the id with another name.
var ErrNarratorIDTaken = errors.New("another narrator holds this id now")

// NarratorRestorer brings a deleted narrator back under its old id, so the
// book_narrators rows an undo puts back resolve again. It is the narrator twin
// of AuthorRestorer, for the narrator merge's undo (undo.ChangeTypeNarratorMergeDelete).
type NarratorRestorer interface {
	RestoreNarrator(n Narrator) error
}

var _ NarratorRestorer = (*PebbleStore)(nil)

// RestoreNarrator recreates narrator:<id> with exactly n's id, name and
// creation time, its narrator_name: entry and its narrator_fold: key, in one
// batch. A row already at the id with the same name is a no-op (restored
// before); a different name there is ErrNarratorIDTaken. A name entry held by
// another live narrator is ErrNarratorNameTaken; an entry left naming a deleted
// id is free and is taken over. The narrator counter is not touched: the id was
// minted from it, so it is already past n.ID.
func (p *PebbleStore) RestoreNarrator(n Narrator) error {
	if n.ID <= 0 || n.Name == "" {
		return fmt.Errorf("restore narrator: id and name are required (got %d %q)", n.ID, n.Name)
	}
	p.nameIdx.narrator.Lock()
	defer p.nameIdx.narrator.Unlock()

	cur, err := p.GetNarratorByID(n.ID)
	if err != nil {
		return err
	}
	if cur != nil {
		if cur.Name == n.Name {
			return nil
		}
		return fmt.Errorf("restore narrator %d %q: %w (%q)", n.ID, n.Name, ErrNarratorIDTaken, cur.Name)
	}
	holder, err := p.GetNarratorByName(n.Name)
	if err != nil {
		return err
	}
	if holder != nil && holder.ID != n.ID {
		return fmt.Errorf("restore narrator %d %q: %w (narrator %d)", n.ID, n.Name, ErrNarratorNameTaken, holder.ID)
	}

	row := n
	data, err := json.Marshal(&row)
	if err != nil {
		return err
	}
	idData, err := json.Marshal(n.ID)
	if err != nil {
		return err
	}
	batch := p.db.NewBatch()
	if err := batch.Set([]byte(fmt.Sprintf("narrator:%d", n.ID)), data, nil); err != nil {
		batch.Close()
		return err
	}
	if err := batch.Set([]byte(narratorNameIndexKey(util.NormalizeAuthor(n.Name))), idData, nil); err != nil {
		batch.Close()
		return fmt.Errorf("pebble Set narrator name index: %w", err)
	}
	if err := stageNarratorFoldSet(batch, &row); err != nil {
		batch.Close()
		return fmt.Errorf("pebble Set narrator fold index: %w", err)
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	p.UpsertNarratorToMemDB(&row)
	return nil
}
