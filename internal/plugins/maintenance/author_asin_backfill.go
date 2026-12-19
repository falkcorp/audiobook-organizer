// file: internal/plugins/maintenance/author_asin_backfill.go
// guid: 62f7f149-dbbe-4962-898c-8fda3f89f0b9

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
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/catalog"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

const authorASINKind tasks.Kind = "books.maintenance.author-asin-backfill"
const authorASINSampleCap = 2000

type authorASINClaim struct {
	ID     int    `json:"author_id"`
	Name   string `json:"name"`
	ASIN   string `json:"asin"`
	Source string `json:"source"`
}
type authorASINResult struct {
	WouldAdd        []authorASINClaim   `json:"would_add"`
	Written         []authorASINClaim   `json:"written"`
	Shared          [][]authorASINClaim `json:"shared"`
	TotalWouldAdd   int                 `json:"total_would_add"`
	TotalWritten    int                 `json:"total_written"`
	TotalShared     int                 `json:"total_shared"`
	SkippedConflict int                 `json:"skipped_conflict"`
	SkippedRetired  int                 `json:"skipped_retired"`
}
type authorASINReader interface {
	GetAllAuthors() ([]database.Author, error)
	GetAuthorByID(int) (*database.Author, error)
	GetAuthorAliases(int) ([]database.AuthorAlias, error)
	FindAuthorByASIN(string) (*database.Author, error)
}
type authorASINAdder interface {
	AddAuthorASIN(int, string) (bool, error)
}
type authorASINWriter struct {
	gate  booksGate
	store authorASINAdder
}

func (w authorASINWriter) AddAuthorASIN(id int, asin string) (bool, error) {
	var added bool
	err := w.gate.do(runless(), "AddAuthorASIN", tasks.ResID(writer.Module, string(ops.ResAuthors), strconv.Itoa(id)), func(context.Context) error {
		var err error
		added, err = w.store.AddAuthorASIN(id, asin)
		return err
	})
	return added, err
}

type authorASINCursor struct {
	Last   string
	Result authorASINResult
}

func authorASINBackfillKind(store OpsStore, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g3Common(sdk.OperationDef{DisplayName: "Attach Audible author ids to authors", Description: "Preview matches author names and aliases against cached Audible records. Live mode adds unambiguous IDs only. Shared IDs are listed for manual review. Samples show up to 2000 entries per list. No automatic undo is available.", ResumePolicy: sdk.ResumeRestart, DefaultPriority: sdk.PriorityLow, ConcurrencyKey: "maintenance.author-asin-backfill", Timeout: 24 * time.Hour}, authorASINKind, tasks.Writes(t6g3Res(ops.ResAuthors)), sched)
	c.NotWhile = []tasks.Kind{"books.catalog.harvest-authors", "books.entities.author-merge", "books.ai.author-merge-apply", "books.maintenance.author-duplicate-merge", "books.maintenance.author-strip-merge"}
	return tasks.Task(authorASINKind, tasks.TaskSpec[json.RawMessage, authorASINResult]{Common: c, Run: func(rc *tasks.RC, raw json.RawMessage) (authorASINResult, error) {
		var cp authorASINCursor
		if err := t6g3DecodeParams(authorASINKind, raw, &struct{}{}, t6g3ModeKeys...); err != nil {
			return cp.Result, err
		}
		if _, err := rc.Restore(&cp); err != nil {
			return cp.Result, err
		}
		rd, err := srcCap[authorASINReader](store, "author ASIN reads")
		if err != nil {
			return cp.Result, err
		}
		cat := database.NewCatalogStoreFromStore(store)
		if cat == nil {
			return cp.Result, fmt.Errorf("author ASIN backfill requires the cached catalog")
		}
		var w authorASINAdder
		if rc.Mode() == tasks.ModeLive {
			adder, err := srcCap[authorASINAdder](store, "AddAuthorASIN")
			if err != nil {
				return cp.Result, err
			}
			w = authorASINWriter{newBooksGate(rc.Writer(), writer.AuthorASINRows()), adder}
		}
		err = cp.run(rc.Context(), rd, cat, w, func(done, total int) error {
			rc.Progress().Update(int64(done), tasks.Known(int64(total)), "Checking Audible author ids")
			return rc.Checkpoint(cp)
		})
		return cp.Result, err
	}})
}

func skipASINName(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "Unknown Author") || authorcredit.JunkCredits([]string{name}, authorcredit.JunkContext{})[0]
}

func (cp *authorASINCursor) run(ctx context.Context, rd authorASINReader, cat *database.CatalogStore, w authorASINAdder, checkpoint func(int, int) error) error {
	authors, err := rd.GetAllAuthors()
	if err != nil {
		return err
	}
	// About 10k authors, only local point reads per author. Always regroup
	// the entire library on resume so earlier claimants still prevent a write.
	groups := map[string]map[int]authorASINClaim{}
	r := &cp.Result
	r.SkippedConflict = 0
	for _, a := range authors {
		if err := ctx.Err(); err != nil {
			return err
		}
		live, err := rd.GetAuthorByID(a.ID)
		if err != nil {
			return err
		}
		if live == nil || live.ID != a.ID || skipASINName(live.Name) {
			continue
		}
		aliases, err := rd.GetAuthorAliases(a.ID)
		if err != nil {
			return err
		}
		names := []string{live.Name}
		for _, alias := range aliases {
			names = append(names, alias.AliasName)
		}
		slices.Sort(names[1:])
		for _, name := range names {
			if skipASINName(name) {
				continue
			}
			state, err := cat.GetAuthorState(catalog.HarvestKey(name))
			if err != nil {
				return err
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
			if asin == "" {
				continue
			}
			if groups[asin] == nil {
				groups[asin] = map[int]authorASINClaim{}
			}
			if _, seen := groups[asin][a.ID]; !seen {
				groups[asin][a.ID] = authorASINClaim{a.ID, live.Name, asin, name}
			}
		}
	}
	for i, asin := range slices.Sorted(maps.Keys(groups)) {
		if asin <= cp.Last {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.resolve(rd, w, asin, groups[asin]); err != nil {
			return err
		}
		cp.Last = asin
		if (i+1)%100 == 0 || i+1 == len(groups) {
			if err := checkpoint(i+1, len(groups)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *authorASINResult) resolve(rd authorASINReader, w authorASINAdder, asin string, claims map[int]authorASINClaim) error {
	holder, err := rd.FindAuthorByASIN(asin)
	if err != nil {
		return err
	}
	if holder != nil {
		if _, ok := claims[holder.ID]; !ok {
			claims[holder.ID] = authorASINClaim{holder.ID, holder.Name, asin, "existing"}
		}
	}
	if len(claims) == 1 {
		if holder != nil {
			return nil
		}
		for _, claim := range claims {
			if w == nil {
				r.TotalWouldAdd++
				if len(r.WouldAdd) < authorASINSampleCap {
					r.WouldAdd = append(r.WouldAdd, claim)
				}
				return nil
			}
			added, err := w.AddAuthorASIN(claim.ID, asin)
			switch {
			case errors.Is(err, database.ErrAuthorNotLive):
				r.SkippedRetired++
				return nil
			case errors.Is(err, database.ErrAuthorASINTaken):
				other, e := rd.FindAuthorByASIN(asin)
				if e != nil {
					return e
				}
				if other == nil || other.ID == claim.ID {
					return err
				}
				claims[other.ID] = authorASINClaim{other.ID, other.Name, asin, "existing"}
			case err != nil:
				return err
			default:
				if added {
					r.TotalWritten++
					if len(r.Written) < authorASINSampleCap {
						r.Written = append(r.Written, claim)
					}
				}
				return nil
			}
			break
		}
	}
	r.TotalShared++
	if len(r.Shared) < authorASINSampleCap {
		var group []authorASINClaim
		for _, id := range slices.Sorted(maps.Keys(claims)) {
			group = append(group, claims[id])
		}
		r.Shared = append(r.Shared, group)
	}
	return nil
}
