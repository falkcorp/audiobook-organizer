// file: internal/books/store/pebble_store_publishers.go
// guid: b09ca198-f0b0-4d96-a899-5ba4fb592054

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

var publisherLog = logger.New("database.publishers")

// Publisher records: one shared entry per publisher, so spellings are merged
// once and stay merged (owner ask 2026-12-21: "author, narrator, maybe
// publishing company should all be some sort of list format so that each entry
// is a separate thing").
//
//	publisher:<id>          Publisher JSON
//	publisher_fold:<fold>   <id>   (fold = util.FoldKey of a spelling)
//
// HOW A BOOK LINKS TO ONE. A book links by the spelling it carries:
// Book.Publisher folds to one publisher_fold: key, which names the record. There
// is no publisher id on the book row. An id beside the text would be a second
// copy of the same fact that every one of the dozen writers of Book.Publisher
// could leave stale (the narrator column and book_narrators drift exactly that
// way), and filling it in would rewrite every book row, each write leaving a
// full book_ver: snapshot. The record is what is shared; the fold is the link.
//
// WHAT A RECORD DOES. Its Name is how the publisher is written. When a book
// write sets or changes Book.Publisher, the store writes the record's Name in
// place of any spelling the record owns (spellPublisher), so an import that
// says "Tantor Media, Inc." lands as "Tantor Audio" once the two are merged. A
// write that leaves the publisher alone never respells it: existing books
// change only through a merge, which is journaled (internal/publishermerge).
//
// WRITERS. EnsurePublisher (a new spelling), ReconcilePublishers (boot),
// ApplyPublisherMerge and RestorePublishers. All hold publishers.mu across the
// read, the commit and the update of the in-memory copy, which is what every
// reader answers from. Lock order: any book stripe -> publishers.mu ->
// counterMu; nothing under publishers.mu takes a book stripe.
const (
	publisherPrefix     = "publisher:"
	publisherFoldPrefix = "publisher_fold:"
	publisherCounter    = "publisher"
)

// Publisher is one publisher.
type Publisher struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	// Spellings are the other spellings that mean this publisher, one per
	// fold, sorted: the names of records merged into it and its own earlier
	// names. A spelling that differs from Name only in case, punctuation or
	// spacing has Name's fold and is not listed.
	Spellings []string  `json:"spellings,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Folds are the fold keys the record owns, Name's first.
func (p Publisher) Folds() []string {
	var out []string
	for _, s := range append([]string{p.Name}, p.Spellings...) {
		if f := util.FoldKey(s); f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func (p Publisher) clone() Publisher {
	p.Spellings = slices.Clone(p.Spellings)
	return p
}

// SamePublisher reports whether two images of a record are the same record
// state (id, name and spellings).
func SamePublisher(a, b Publisher) bool {
	return a.ID == b.ID && a.Name == b.Name && slices.Equal(a.Spellings, b.Spellings)
}

// publisherPlaceholders are publisher values that mean "not known", folded. No
// record is made for them.
var publisherPlaceholders = map[string]bool{
	"unknown": true, "unknownpublisher": true, "publisherunknown": true, "na": true,
	"none": true, "null": true, "undefined": true, "publisher": true, "various": true,
	"unnamed": true, "notspecified": true, "notprovided": true, "notexplicitlystated": true,
	"publishernotspecified": true, "publishernotprovided": true, "publishernamenotspecified": true,
	"publishernamenotprovided": true, "unabletoparsepublisher": true, "audiobook": true,
}

// IsPublisherPlaceholder reports whether a publisher value names no publisher.
func IsPublisherPlaceholder(name string) bool {
	f := util.FoldKey(name)
	return f == "" || publisherPlaceholders[f]
}

// ErrPublisherChanged: a publisher record is no longer what the caller planned
// against (another merge, rename or undo changed it). Nothing was written.
var ErrPublisherChanged = errors.New("publisher record changed since it was read")

// ErrPublisherNotFound: no record has the id.
var ErrPublisherNotFound = errors.New("publisher does not exist")

// publisherDir is the in-memory copy of the records, loaded on first use.
type publisherDir struct {
	mu     sync.RWMutex
	loaded bool
	// complete is set once ReconcilePublishers has given every publisher on a
	// book its record in this process. Until then a book write makes no new
	// record: the reconcile names each record after its most used spelling,
	// which one book's write cannot know.
	complete bool
	byID     map[int]Publisher
	byFold   map[string]int
}

// PublisherReader reads the records and the books' publisher text.
type PublisherReader interface {
	ListPublishers() ([]Publisher, error)
	GetPublisherByID(id int) (*Publisher, error)
	FindPublisher(name string) (*Publisher, error)
	BookPublisherRefs() ([]BookPublisherRef, error)
}

// PublisherMerger merges records and undoes a merge.
type PublisherMerger interface {
	PlanPublisherMerge(keepID int, mergeIDs []int, name string) (PublisherMergePlan, error)
	ApplyPublisherMerge(plan PublisherMergePlan) error
	RestorePublishers(plan PublisherMergePlan) error
	ModifyBookPublisherAsWritten(id string, fn func(*Book) error) (*Book, error)
}

// PublisherReconciler is the boot pass.
type PublisherReconciler interface {
	ReconcilePublishers(ctx context.Context) (PublisherReconcileReport, error)
}

// PublisherStore is the whole surface, resolved with AsCapability.
type PublisherStore interface {
	PublisherReader
	PublisherMerger
	PublisherReconciler
}

var _ PublisherStore = (*PebbleStore)(nil)

func publisherKey(id int) []byte          { return fmt.Appendf(nil, "%s%d", publisherPrefix, id) }
func publisherFoldKey(fold string) []byte { return []byte(publisherFoldPrefix + fold) }

// loadPublishersLocked fills the in-memory copy. The caller holds mu for
// writing.
func (p *PebbleStore) loadPublishersLocked() error {
	d := &p.publishers
	if d.loaded {
		return nil
	}
	byID, byFold := map[int]Publisher{}, map[string]int{}
	lower := []byte(publisherPrefix)
	if err := forEachKeyInRange(p.db, lower, prefixEnd(lower), func(k, v []byte) error {
		var pub Publisher
		if err := json.Unmarshal(v, &pub); err != nil {
			return fmt.Errorf("decode %s: %w", k, err)
		}
		byID[pub.ID] = pub
		return nil
	}); err != nil {
		return fmt.Errorf("load publishers: %w", err)
	}
	// The records say which folds they own; publisher_fold: is written in the
	// same batch and is not read back.
	for id, pub := range byID {
		for _, f := range pub.Folds() {
			if prev, taken := byFold[f]; !taken || id < prev {
				byFold[f] = id
			}
		}
	}
	d.byID, d.byFold, d.loaded = byID, byFold, true
	return nil
}

// withPublishers runs fn with the records loaded and mu held for reading.
func (p *PebbleStore) withPublishers(fn func(d *publisherDir)) error {
	d := &p.publishers
	d.mu.RLock()
	if d.loaded {
		defer d.mu.RUnlock()
		fn(d)
		return nil
	}
	d.mu.RUnlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := p.loadPublishersLocked(); err != nil {
		return err
	}
	fn(d)
	return nil
}

// ListPublishers returns every record, by name.
func (p *PebbleStore) ListPublishers() ([]Publisher, error) {
	var out []Publisher
	err := p.withPublishers(func(d *publisherDir) {
		out = make([]Publisher, 0, len(d.byID))
		for _, pub := range d.byID {
			out = append(out, pub.clone())
		}
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, err
}

// GetPublisherByID returns the record, or nil when there is none.
func (p *PebbleStore) GetPublisherByID(id int) (*Publisher, error) {
	var out *Publisher
	err := p.withPublishers(func(d *publisherDir) {
		if pub, ok := d.byID[id]; ok {
			out = new(pub.clone())
		}
	})
	return out, err
}

// FindPublisher returns the record that owns a spelling, or nil.
func (p *PebbleStore) FindPublisher(name string) (*Publisher, error) {
	fold := util.FoldKey(name)
	if fold == "" {
		return nil, nil
	}
	var out *Publisher
	err := p.withPublishers(func(d *publisherDir) {
		if id, ok := d.byFold[fold]; ok {
			out = new(d.byID[id].clone())
		}
	})
	return out, err
}

// spellPublisher is the book write path's half: when book sets or changes its
// publisher, the record's Name replaces the spelling given, and a publisher
// with no record gets one. old is nil on create. A failure here never fails the
// book write: the text is kept as given and the next boot's reconcile makes the
// record.
func (p *PebbleStore) spellPublisher(book, old *Book) {
	if book.Publisher == nil || (old != nil && !differentTag(old.Publisher, book.Publisher)) || IsPublisherPlaceholder(*book.Publisher) {
		return
	}
	pub, err := p.FindPublisher(*book.Publisher)
	if err == nil && pub == nil {
		pub, err = p.ensurePublisher(*book.Publisher)
	}
	if err != nil {
		publisherLog.Warn("publisher record for book %s not resolved: %v", logger.SanitizeLogValue(book.ID), err)
		return
	}
	if pub != nil && pub.Name != *book.Publisher {
		book.Publisher = new(pub.Name)
	}
}

// ensurePublisher returns the record owning name's fold, making one when there
// is none. It makes none before this process's reconcile has finished.
func (p *PebbleStore) ensurePublisher(name string) (*Publisher, error) {
	name = strings.TrimSpace(name)
	fold := util.FoldKey(name)
	d := &p.publishers
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := p.loadPublishersLocked(); err != nil {
		return nil, err
	}
	if id, ok := d.byFold[fold]; ok {
		return new(d.byID[id].clone()), nil
	}
	if !d.complete {
		return nil, nil
	}
	id, err := p.nextID(publisherCounter)
	if err != nil {
		return nil, err
	}
	pub := Publisher{ID: id, Name: name, CreatedAt: time.Now().UTC()}
	if err := p.commitPublishersLocked(nil, []Publisher{pub}); err != nil {
		return nil, err
	}
	return new(pub.clone()), nil
}

// commitPublishersLocked replaces the records in drop with those in put, in one
// batch with their fold keys, then updates the in-memory copy. The caller holds
// mu for writing.
func (p *PebbleStore) commitPublishersLocked(drop, put []Publisher) error {
	batch := p.db.NewBatch()
	fail := func(err error) error {
		batch.Close()
		return err
	}
	for _, pub := range drop {
		if err := batch.Delete(publisherKey(pub.ID), nil); err != nil {
			return fail(err)
		}
		for _, f := range pub.Folds() {
			if err := batch.Delete(publisherFoldKey(f), nil); err != nil {
				return fail(err)
			}
		}
	}
	for _, pub := range put {
		data, err := json.Marshal(pub)
		if err != nil {
			return fail(err)
		}
		if err := batch.Set(publisherKey(pub.ID), data, nil); err != nil {
			return fail(err)
		}
		for _, f := range pub.Folds() {
			if err := batch.Set(publisherFoldKey(f), fmt.Appendf(nil, "%d", pub.ID), nil); err != nil {
				return fail(err)
			}
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	d := &p.publishers
	for _, pub := range drop {
		delete(d.byID, pub.ID)
		for _, f := range pub.Folds() {
			delete(d.byFold, f)
		}
	}
	for _, pub := range put {
		d.byID[pub.ID] = pub.clone()
		for _, f := range pub.Folds() {
			d.byFold[f] = pub.ID
		}
	}
	return nil
}

// PublisherMergePlan is one merge of publisher records: the records as read
// (the kept one first) and the kept record as the merge leaves it. It is what
// the merge journals, so the undo can put Before back.
type PublisherMergePlan struct {
	Before []Publisher `json:"before"`
	After  Publisher   `json:"after"`
}

// Changes reports whether the plan writes anything.
func (m PublisherMergePlan) Changes() bool {
	return len(m.Before) != 1 || !SamePublisher(m.Before[0], m.After)
}

// PlanPublisherMerge works out folding mergeIDs into keepID, and naming the
// result name when it is not empty. It writes nothing. A merge id with no record
// is left out: a run started again after a restart finds it already merged. A
// name another record owns is refused, unless that record is being merged.
func (p *PebbleStore) PlanPublisherMerge(keepID int, mergeIDs []int, name string) (PublisherMergePlan, error) {
	var plan PublisherMergePlan
	var perr error
	err := p.withPublishers(func(d *publisherDir) {
		keep, ok := d.byID[keepID]
		if !ok {
			perr = fmt.Errorf("publisher %d: %w", keepID, ErrPublisherNotFound)
			return
		}
		plan.Before = []Publisher{keep.clone()}
		after := keep.clone()
		all := append([]string{keep.Name}, keep.Spellings...)
		taken := map[int]bool{keepID: true}
		for _, id := range mergeIDs {
			m, ok := d.byID[id]
			if !ok || taken[id] {
				continue
			}
			taken[id] = true
			plan.Before = append(plan.Before, m.clone())
			all = append(append(all, m.Name), m.Spellings...)
		}
		if name = strings.TrimSpace(name); name != "" {
			if IsPublisherPlaceholder(name) {
				perr = fmt.Errorf("%q is not a publisher name", name)
				return
			}
			if owner, ok := d.byFold[util.FoldKey(name)]; ok && !taken[owner] {
				perr = fmt.Errorf("%q is publisher %d (%s); merge that one too", name, owner, d.byID[owner].Name)
				return
			}
			after.Name = name
		}
		folds := map[string]bool{util.FoldKey(after.Name): true}
		after.Spellings = nil
		for _, s := range all {
			if f := util.FoldKey(s); f != "" && !folds[f] {
				folds[f] = true
				after.Spellings = append(after.Spellings, s)
			}
		}
		sort.Strings(after.Spellings)
		plan.After = after
	})
	if err != nil {
		return PublisherMergePlan{}, err
	}
	if perr != nil {
		return PublisherMergePlan{}, perr
	}
	return plan, nil
}

// ApplyPublisherMerge commits a plan. Every record in Before must still be as
// planned, or nothing is written and the error is ErrPublisherChanged.
func (p *PebbleStore) ApplyPublisherMerge(plan PublisherMergePlan) error {
	return p.swapPublishers(plan.Before, []Publisher{plan.After})
}

// RestorePublishers undoes a plan: the kept record must still be what the merge
// left, or nothing is written and the error is ErrPublisherChanged. Records
// already as they were before are a no-op.
func (p *PebbleStore) RestorePublishers(plan PublisherMergePlan) error {
	restored := len(plan.Before) > 0
	if err := p.withPublishers(func(d *publisherDir) {
		for _, b := range plan.Before {
			if cur, ok := d.byID[b.ID]; !ok || !SamePublisher(cur, b) {
				restored = false
			}
		}
	}); err != nil {
		return err
	}
	if restored {
		return nil
	}
	return p.swapPublishers([]Publisher{plan.After}, plan.Before)
}

// swapPublishers replaces from (which must be stored exactly as given) with to.
// A fold in to that a record outside from owns now is refused.
func (p *PebbleStore) swapPublishers(from, to []Publisher) error {
	d := &p.publishers
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := p.loadPublishersLocked(); err != nil {
		return err
	}
	leaving := map[int]bool{}
	for _, f := range from {
		cur, ok := d.byID[f.ID]
		if !ok || !SamePublisher(cur, f) {
			return fmt.Errorf("publisher %d (%s): %w", f.ID, f.Name, ErrPublisherChanged)
		}
		leaving[f.ID] = true
	}
	for _, t := range to {
		if _, ok := d.byID[t.ID]; ok && !leaving[t.ID] {
			return fmt.Errorf("publisher id %d is in use: %w", t.ID, ErrPublisherChanged)
		}
		for _, f := range t.Folds() {
			if owner, ok := d.byFold[f]; ok && !leaving[owner] {
				return fmt.Errorf("%q now belongs to publisher %d: %w", t.Name, owner, ErrPublisherChanged)
			}
		}
	}
	return p.commitPublishersLocked(from, to)
}

// BookPublisherRef is one book's publisher text.
type BookPublisherRef struct {
	BookID    string
	Publisher string
	// Trashed is true for a book marked for deletion.
	Trashed bool
}

func newBookPublisherRef(id string, publisher *string, trashed *bool) (BookPublisherRef, bool) {
	if publisher == nil || strings.TrimSpace(*publisher) == "" {
		return BookPublisherRef{}, false
	}
	return BookPublisherRef{BookID: id, Publisher: *publisher, Trashed: trashed != nil && *trashed}, true
}

// BookPublisherRefs returns every book row (any state) that carries a
// publisher. It reads the memdb when that holds every book: the scan reads each
// whole row from disk, which took 10 s and more on a copy of the prod library
// (rehearsal 2026-12-22), once per duplicates list and once per merge.
func (p *PebbleStore) BookPublisherRefs() ([]BookPublisherRef, error) {
	if mem := p.memOrFallback("BookPublisherRefs"); mem != nil {
		if refs, err := mem.BookPublisherRefs(); err == nil {
			return refs, nil
		}
	}
	return p.scanBookPublisherRefs()
}

// scanBookPublisherRefs is BookPublisherRefs from the rows themselves. The boot
// reconcile uses it: it runs before the memdb is ready.
func (p *PebbleStore) scanBookPublisherRefs() ([]BookPublisherRef, error) {
	snap := p.db.NewSnapshot()
	defer func() { _ = snap.Close() }()
	var out []BookPublisherRef
	err := forEachBookRow(snap, func(id string, value []byte) error {
		var b struct {
			Publisher         *string `json:"publisher"`
			MarkedForDeletion *bool   `json:"marked_for_deletion"`
		}
		if err := json.Unmarshal(value, &b); err != nil {
			return fmt.Errorf("publisher scan: undecodable book row %q: %w", id, err)
		}
		if ref, ok := newBookPublisherRef(id, b.Publisher, b.MarkedForDeletion); ok {
			out = append(out, ref)
		}
		return nil
	})
	return out, err
}

// PublisherReconcileReport summarises one ReconcilePublishers run.
type PublisherReconcileReport struct {
	Books    int           `json:"books"`
	Existing int           `json:"existing"`
	Created  int           `json:"created"`
	Duration time.Duration `json:"duration"`
}

// ReconcilePublishers gives every publisher on a book its record. It runs on
// every boot: the first one builds the list, naming each record after the
// spelling most books use; later ones add what a build without publisher
// records, or a crash between a book write and its record, left out. It changes
// no book and no existing record.
func (p *PebbleStore) ReconcilePublishers(ctx context.Context) (PublisherReconcileReport, error) {
	start := time.Now()
	var rep PublisherReconcileReport
	refs, err := p.scanBookPublisherRefs()
	if err != nil {
		return rep, err
	}
	rep.Books = len(refs)
	if err := ctx.Err(); err != nil {
		return rep, err
	}
	counts := map[string]map[string]int{}
	for _, r := range refs {
		if IsPublisherPlaceholder(r.Publisher) {
			continue
		}
		f, s := util.FoldKey(r.Publisher), strings.TrimSpace(r.Publisher)
		if counts[f] == nil {
			counts[f] = map[string]int{}
		}
		counts[f][s]++
	}
	folds := make([]string, 0, len(counts))
	for f := range counts {
		folds = append(folds, f)
	}
	sort.Strings(folds)

	d := &p.publishers
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := p.loadPublishersLocked(); err != nil {
		return rep, err
	}
	rep.Existing = len(d.byID)
	var add []Publisher
	for _, f := range folds {
		if _, ok := d.byFold[f]; ok {
			continue
		}
		best := ""
		for s, n := range counts[f] {
			if best == "" || n > counts[f][best] || (n == counts[f][best] && s < best) {
				best = s
			}
		}
		id, err := p.nextID(publisherCounter)
		if err != nil {
			return rep, err
		}
		add = append(add, Publisher{ID: id, Name: best, CreatedAt: time.Now().UTC()})
	}
	if len(add) > 0 {
		if err := p.commitPublishersLocked(nil, add); err != nil {
			return rep, fmt.Errorf("reconcile publishers: %w", err)
		}
	}
	d.complete = true
	rep.Created = len(add)
	rep.Duration = time.Since(start)
	publisherLog.Info("reconciled: books=%d existing=%d created=%d duration=%s", rep.Books, rep.Existing, rep.Created, rep.Duration.Round(time.Millisecond))
	return rep, nil
}

// ModifyBookPublisherAsWritten is ModifyBook that stores the publisher exactly
// as fn leaves it. Only the undo of a publisher merge uses it: it puts the old
// spellings back while the merged record still owns them, and spellPublisher
// would turn each one straight back into the merged name.
func (p *PebbleStore) ModifyBookPublisherAsWritten(id string, fn func(*Book) error) (*Book, error) {
	updated, before, err := p.modifyBookLockedMode(id, fn, bookWriteOpts{publisherAsWritten: true})
	if err == nil && updated != nil {
		p.syncNarratorJunctionAfterWrite(id, before, updated)
	}
	return updated, err
}
