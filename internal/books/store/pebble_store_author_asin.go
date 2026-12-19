// file: internal/books/store/pebble_store_author_asin.go
// guid: 31139edf-4725-4a1e-a911-d185055bc431

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble/v2"
)

// Audible author ids (contributor ASINs) on author rows.
//
// The index author_asin:<ASIN> holds the id of the ONE author an ASIN belongs
// to. One ASIN never names two authors: AddAuthorASIN refuses an ASIN another
// live author holds (ErrAuthorASINTaken), so two library rows for the same
// Audible person surface as a merge to make, not as a silent second owner.
// One author may hold several ASINs (Audible's duplicate author pages, a pen
// name merged into its author).
//
// A merge does not rewrite the index. The merged-away id keeps its tombstone,
// GetAuthorByID follows it, so FindAuthorByASIN answers with the survivor; and
// the merge's undo (RestoreAuthor under the old id) makes the same entry
// answer with the restored row again, with nothing to move back. A plain
// delete removes the entries the row owns. An entry whose id resolves to no
// live row (an author deleted after a merge into it) is stale: lookups read it
// as a miss and AddAuthorASIN takes it over.

// ErrAuthorASINTaken: the ASIN already belongs to another live author.
var ErrAuthorASINTaken = errors.New("audible author asin already belongs to another author")

// ErrInvalidAuthorASIN: not an Audible ASIN (ten letters or digits).
var ErrInvalidAuthorASIN = errors.New("not an audible author asin")

var authorASINRe = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// NormalizeAuthorASIN upper-cases and trims asin; "" when it is not ten
// letters or digits.
func NormalizeAuthorASIN(asin string) string {
	a := strings.ToUpper(strings.TrimSpace(asin))
	if !authorASINRe.MatchString(a) {
		return ""
	}
	return a
}

func authorASINKey(asin string) []byte { return []byte("author_asin:" + asin) }

// authorASINHolder reads the index entry for asin (already normalized): the
// id stored and the live author it resolves to (nil when stale or absent).
func (p *PebbleStore) authorASINHolder(asin string) (storedID int, holder *Author, err error) {
	v, err := p.getValueCopy(authorASINKey(asin))
	if err != nil || v == nil {
		return 0, nil, err
	}
	storedID, err = strconv.Atoi(string(v))
	if err != nil {
		return 0, nil, fmt.Errorf("author_asin:%s holds %q: %w", asin, v, err)
	}
	holder, err = p.GetAuthorByID(storedID)
	return storedID, holder, err
}

// FindAuthorByASIN returns the live author an Audible author ASIN belongs to,
// following a merge tombstone to the survivor; nil when no author holds it.
func (p *PebbleStore) FindAuthorByASIN(asin string) (*Author, error) {
	a := NormalizeAuthorASIN(asin)
	if a == "" {
		return nil, nil
	}
	_, holder, err := p.authorASINHolder(a)
	return holder, err
}

// AddAuthorASIN attaches an Audible author ASIN to the live author id. It
// reports whether anything was written: false when the author already holds
// it (directly, or through an author merged into it). It refuses an ASIN
// another live author holds with ErrAuthorASINTaken, and an id that is not a
// live row of that id (merged away or deleted) with ErrAuthorNotLive.
func (p *PebbleStore) AddAuthorASIN(id int, asin string) (bool, error) {
	a := NormalizeAuthorASIN(asin)
	if a == "" {
		return false, fmt.Errorf("%w: %q", ErrInvalidAuthorASIN, asin)
	}
	// nameIdx.author serializes every author row writer (create, rename,
	// delete, merge), so the row read here cannot go stale before the commit,
	// and two adds of one ASIN cannot both see it free.
	p.nameIdx.author.Lock()
	defer p.nameIdx.author.Unlock()

	author, err := p.GetAuthorByID(id)
	if err != nil {
		return false, err
	}
	if author == nil || author.ID != id {
		return false, fmt.Errorf("add asin %s to author %d: %w", a, id, ErrAuthorNotLive)
	}
	_, holder, err := p.authorASINHolder(a)
	if err != nil {
		return false, err
	}
	if holder != nil && holder.ID != id {
		return false, fmt.Errorf("%w: %s is author %d's (%q)", ErrAuthorASINTaken, a, holder.ID, holder.Name)
	}
	onRow := slices.Contains(author.ASINs, a)
	// The index is written only when no live author holds the ASIN (absent
	// or stale). When it already resolves to id, also through a tombstone, it
	// is left alone: rewriting it would strand the merge undo's restored row.
	writeIndex := holder == nil
	if onRow && !writeIndex {
		return false, nil
	}
	next := *author
	next.ASINs = slices.Clone(author.ASINs)
	if !onRow {
		next.ASINs = append(next.ASINs, a)
		slices.Sort(next.ASINs)
	}
	data, err := json.Marshal(&next)
	if err != nil {
		return false, err
	}
	batch := p.db.NewBatch()
	if err := batch.Set([]byte(fmt.Sprintf("author:%d", id)), data, nil); err != nil {
		batch.Close()
		return false, err
	}
	if writeIndex {
		if err := batch.Set(authorASINKey(a), []byte(strconv.Itoa(id)), nil); err != nil {
			batch.Close()
			return false, err
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return false, err
	}
	p.UpsertAuthorToMemDB(&next)
	return true, nil
}

// deleteAuthorASINs stages, on batch, the removal of every index entry the
// author row owns (one whose stored id is the row's own). The caller holds
// nameIdx.author.
func (p *PebbleStore) deleteAuthorASINs(batch *GatedBatch, author *Author) error {
	for _, a := range author.ASINs {
		v, err := p.getValueCopy(authorASINKey(a))
		if err != nil {
			return err
		}
		if string(v) != strconv.Itoa(author.ID) {
			continue
		}
		if err := batch.Delete(authorASINKey(a), nil); err != nil {
			return fmt.Errorf("pebble Delete author_asin:%s: %w", a, err)
		}
	}
	return nil
}
