// file: internal/plugins/maintenance/author_asin_backfill.go
// guid: 8aab3cb6-2729-4b2b-a24a-c3b5670e91b7

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
	"github.com/falkcorp/mediacore/tasks"
)

const authorASINBackfillKind tasks.Kind = "books.maintenance.author-asin-backfill"
const authorASINSampleCap = 2000

type authorASINParams struct {
	SampleCap int `json:"sample_cap,omitempty"`
}

func (p *authorASINParams) UnmarshalJSON(b []byte) error {
	if err := t6g1RefuseModeKeys(b); err != nil {
		return err
	}
	type plain authorASINParams
	return json.Unmarshal(b, (*plain)(p))
}

type asinClaim struct {
	ID     int    `json:"author_id"`
	Name   string `json:"name"`
	Source string `json:"source,omitempty"`
}
type asinAddition struct {
	asinClaim
	ASIN string `json:"asin"`
}
type sharedASIN struct {
	ASIN    string      `json:"asin"`
	Authors []asinClaim `json:"authors"`
}
type authorASINScan struct {
	Scanned         int `json:"scanned"`
	SkippedConflict int `json:"skipped_conflict"`
	SkippedJunk     int `json:"skipped_junk"`
	SkippedRetired  int `json:"skipped_retired"`
}
type authorASINResult struct {
	authorASINScan
	DryRun             bool           `json:"dry_run"`
	RetiredDuringWrite int            `json:"retired_during_write"`
	AlreadyCurrent     int            `json:"already_current"`
	WouldAddTotal      int            `json:"would_add_total"`
	WouldAdd           []asinAddition `json:"would_add,omitempty"`
	SharedTotal        int            `json:"shared_total"`
	Shared             []sharedASIN   `json:"shared,omitempty"`
	Added              int            `json:"added"`
	// Keep the live audit independent of the two capped review samples.
	Written []asinAddition `json:"written,omitempty"`
}
type authorASINCursor struct {
	AfterASIN string           `json:"after_asin"`
	Result    authorASINResult `json:"result"`
}

type authorASINReads interface {
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(int) (*database.Author, error)
	GetAuthorAliases(int) ([]database.AuthorAlias, error)
}
type authorASINIndex interface {
	FindAuthorByASIN(string) (*database.Author, error)
}
type authorASINWriter interface {
	AddAuthorASIN(int, string) (bool, error)
}
type gatedAuthorASINWriter struct {
	gate  booksGate
	store authorASINWriter
}

func (w gatedAuthorASINWriter) AddAuthorASIN(id int, asin string) (bool, error) {
	return gatedValue(w.gate, "AddAuthorASIN", tasks.ResID(writer.Module, string(bookres.Authors), strconv.Itoa(id)), func() (bool, error) {
		return w.store.AddAuthorASIN(id, asin)
	})
}

func authorASINBackfillNative(src OpsStore, invalidate func(), sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g1Common(authorASINBackfillKind, sched)
	c.Title = "Attach Audible author ids to authors"
	c.Help = "Preview first to see ids from cached Audible credits for author names and aliases. Conflicted names are skipped. Review shared ids for possible merges. Live mode only adds ids and records each addition. There is no automatic undo. sample_cap limits each review list (default and maximum 2000)."
	c.Effects = tasks.Writes(kindRef(bookres.Authors)).AlsoReads(kindRef(bookres.Authors), kindRef(bookres.Catalog))
	c.Resume = tasks.ResumeContinue
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key(authorASINBackfillKind)
	c.Timeout = 30 * time.Minute
	c.NotWhile = []tasks.Kind{
		"books.catalog.harvest-authors", "books.entities.author-merge",
		"books.ai.author-merge-apply", "books.ai.author-scan-apply",
		authorDuplicateMergeKind, authorStripMergeKind, authorIDRepairKind, authorConjunctionRepairKind,
	}
	return tasks.Task(authorASINBackfillKind, tasks.TaskSpec[authorASINParams, authorASINResult]{
		Common: c,
		Run: func(rc *tasks.RC, p authorASINParams) (authorASINResult, error) {
			var cursor authorASINCursor
			if _, err := rc.Restore(&cursor); err != nil {
				return authorASINResult{}, err
			}
			cat := database.NewCatalogStoreFromStore(src)
			if cat == nil {
				return authorASINResult{}, errors.New("author ASIN backfill requires the catalog store")
			}
			idx, err := srcCap[authorASINIndex](src, "author ASIN lookup")
			if err != nil {
				return authorASINResult{}, err
			}
			var w authorASINWriter
			if rc.Mode() == tasks.ModeLive {
				store, err := srcCap[authorASINWriter](src, "AddAuthorASIN")
				if err != nil {
					return authorASINResult{}, err
				}
				w = gatedAuthorASINWriter{newBooksGate(rc.Writer(), writer.SharedRows()), store}
				if invalidate != nil {
					defer invalidate()
				}
			}
			return runAuthorASINBackfill(rc.Context(), src, cat, idx, w, p, cursor, rc.Checkpoint)
		},
	})
}

func junkASINName(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "Unknown Author") || authorcredit.JunkCredits([]string{name}, authorcredit.JunkContext{})[0]
}

// Point reads only for roughly 10k authors. A sequential pass keeps each
// author's claims together. Even on resume, group the entire library first.
func collectASINClaims(ctx context.Context, s authorASINReads, cat *database.CatalogStore, r *authorASINResult) (map[string][]asinClaim, error) {
	authors, err := s.GetAllAuthors()
	if err != nil {
		return nil, err
	}
	groups := map[string][]asinClaim{}
	for _, row := range authors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.Scanned++
		a, err := s.GetAuthorByID(row.ID)
		if err != nil {
			return nil, err
		}
		if a == nil || a.ID != row.ID {
			r.SkippedRetired++
			continue
		}
		if junkASINName(a.Name) {
			r.SkippedJunk++
			continue
		}
		aliases, err := s.GetAuthorAliases(a.ID)
		if err != nil {
			return nil, err
		}
		names := []string{a.Name}
		for _, alias := range aliases {
			if !junkASINName(alias.AliasName) {
				names = append(names, alias.AliasName)
			}
		}
		keys, seen := map[string]bool{}, map[string]bool{}
		for _, name := range names {
			key := catalog.HarvestKey(name)
			if key == "" || keys[key] {
				continue
			}
			keys[key] = true
			state, err := cat.GetAuthorState(key)
			if err != nil {
				return nil, err
			}
			if state == nil {
				continue
			}
			if state.Conflict || len(state.AuthorASINs) > 1 {
				r.SkippedConflict++
				continue
			}
			if len(state.AuthorASINs) == 0 {
				continue
			}
			asin := database.NormalizeAuthorASIN(state.AuthorASINs[0])
			if asin == "" || seen[asin] {
				continue
			}
			seen[asin] = true
			groups[asin] = append(groups[asin], asinClaim{a.ID, a.Name, name})
		}
	}
	return groups, nil
}

func runAuthorASINBackfill(ctx context.Context, s authorASINReads, cat *database.CatalogStore, idx authorASINIndex, w authorASINWriter, p authorASINParams, cursor authorASINCursor, checkpoint func(any) error) (authorASINResult, error) {
	r := cursor.Result
	r.DryRun = w == nil
	r.authorASINScan = authorASINScan{}
	groups, err := collectASINClaims(ctx, s, cat, &r)
	if err != nil {
		return r, err
	}
	limit := p.SampleCap
	if limit <= 0 || limit > authorASINSampleCap {
		limit = authorASINSampleCap
	}
	for i, asin := range slices.Sorted(maps.Keys(groups)) {
		if asin <= cursor.AfterASIN {
			continue
		}
		if err := ctx.Err(); err != nil {
			return r, err
		}
		before := r.Added
		if err := r.resolve(idx, w, asin, groups[asin], limit); err != nil {
			return r, fmt.Errorf("author ASIN %s: %w", asin, err)
		}
		// Save each addition before moving on. Replaying it would only
		// report an existing ASIN and lose the audit entry.
		if checkpoint != nil && (r.Added != before || (i+1)%250 == 0) {
			if err := checkpoint(authorASINCursor{asin, r}); err != nil {
				return r, err
			}
		}
	}
	return r, nil
}

func (r *authorASINResult) resolve(idx authorASINIndex, w authorASINWriter, asin string, claims []asinClaim, limit int) error {
	holder, err := idx.FindAuthorByASIN(asin)
	if err != nil {
		return err
	}
	if len(claims) > 1 || holder != nil && holder.ID != claims[0].ID {
		r.shared(asin, claims, holder, limit)
		return nil
	}
	if holder != nil && slices.Contains(holder.ASINs, asin) {
		r.AlreadyCurrent++
		return nil
	}
	change := asinAddition{claims[0], asin}
	if w == nil {
		r.WouldAddTotal++
		if len(r.WouldAdd) < limit {
			r.WouldAdd = append(r.WouldAdd, change)
		}
		return nil
	}
	added, err := w.AddAuthorASIN(change.ID, asin)
	switch {
	case errors.Is(err, database.ErrAuthorNotLive):
		r.RetiredDuringWrite++
	case errors.Is(err, database.ErrAuthorASINTaken):
		holder, err = idx.FindAuthorByASIN(asin)
		if err != nil {
			return err
		}
		r.shared(asin, claims, holder, limit)
	case err != nil:
		return err
	case added:
		r.Added++
		r.Written = append(r.Written, change)
	default:
		r.AlreadyCurrent++
	}
	return nil
}

func (r *authorASINResult) shared(asin string, claims []asinClaim, holder *database.Author, limit int) {
	r.SharedTotal++
	if len(r.Shared) >= limit {
		return
	}
	if holder != nil && !slices.ContainsFunc(claims, func(c asinClaim) bool { return c.ID == holder.ID }) {
		claims = append(claims, asinClaim{ID: holder.ID, Name: holder.Name})
	}
	r.Shared = append(r.Shared, sharedASIN{asin, claims})
}
