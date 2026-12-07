// file: internal/plugins/maintenance/author_conjunction_repair_head_test.go
// version: 1.0.0
// guid: 2eb83f16-5504-4641-ad81-313b9fed947c
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// authorConjunctionRepairParams controls the repair.
type authorConjunctionRepairParams struct {
	// DryRun reports what WOULD be written without writing it. Defaults to
	// TRUE. The population is small enough (46 rows on 2026-08-14) that the
	// full per-row plan is readable, and merges delete author rows — a
	// destructive step that deserves to be read before it runs.
	// dryRun (camelCase) is accepted as an alias; sending both with different
	// values is refused by opmode.ResolveDryRun, never guessed at.
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`

	// SkipAuthorIDs excludes specific author rows from the run, reported as
	// their own outcome bucket rather than silently dropped.
	//
	// This exists because a merge DELETES an author row, and the op can only
	// relink the books it can see. On 2026-08-14 two dry runs of this same op
	// disagreed: the first ran four seconds after a restart and fell through to
	// the Pebble junction scan, reporting books_relinked=86; the second ran
	// against a warm memdb and reported 84. The whole difference was author
	// 46627 ("& Nicholas Courtney"), where Pebble holds two book links memdb
	// does not — and memdb had been freshly loaded, so its loader drops them
	// rather than merely lagging.
	//
	// Merging such a row via the memdb path would relink zero books and then
	// delete the author, leaving those Pebble junction rows pointing at an
	// author id that no longer exists. That is the same orphaning hazard H8
	// documents on the author split scan. Until the divergence is understood,
	// the affected row is excluded by id rather than by a clever heuristic, so
	// the exclusion is visible in the op's params and in its summary.
	SkipAuthorIDs []int `json:"skip_author_ids,omitempty"`
}

func (p *Plugin) authorConjunctionRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-conjunction-repair",
		Preview:     sdk.PreviewSpec{Params: authorConjunctionRepairParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Repair author names with a stranded ampersand",
		Description: authorConjunctionRepairHelp,
		// RESUME AUDIT 2026-09-11 (c): kept, with no checkpoint, because a
		// from-zero restart is idempotent and cheap by construction. The work
		// list is selected from CURRENT author names (authorConjunctionRe on
		// GetAllAuthors), and every write removes its row from that selection:
		// a rename changes the name so it no longer matches, and a merge deletes
		// the row. A resumed run therefore recomputes the set, finds only what
		// the first attempt did not reach, and re-does nothing. The whole set is
		// tens of rows and runs in seconds, and dry_run and skip_author_ids
		// travel in params untouched.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-conjunction-repair",
		Writes:          []sdk.Resource{sdk.ResBooks},
		Reads:           []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorConjunctionRepair,
	}
}

func (p *Plugin) runAuthorConjunctionRepair(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params authorConjunctionRepairParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.author-conjunction-repair: decode params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.author-conjunction-repair", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	env := authorConjunctionRepairEnv{
		t6g1Env:                t6g1HeadEnv(reporter, !dryRun),
		Store:                  t6g1HeadStore{store},
		Writer:                 t6g1HeadWriter{store},
		InvalidateAuthorsCache: p.deps.InvalidateAuthorsCache,
		InvalidateDedupCache:   p.deps.InvalidateDedupCache,
	}
	return authorConjunctionRepairCore(ctx, params.SkipAuthorIDs, env)
}
