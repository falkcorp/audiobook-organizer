// file: internal/server/catalog_coverage_op_head_test.go
// guid: 03f3e3b8-c6fb-4585-83e0-9ca3adc92651
//
// Registers catalog.coverage-report, the read-only measurement that precedes
// the local-catalog matching stage (02-filter-identification-pipeline.md
// section 4, PR 7a; owner decision D31): of the primary books nobody has
// identified, how many have a credited author with a harvested catalog block?
// It lives beside catalog.harvest-authors in internal/server because the
// catalog ops are registered here; a separate plugin package would also need
// to be listed in internal/opscatalog/catalog.go or the op would silently not
// exist in the binary.

package server

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// runCatalogCoverage is the op body with its dependencies injected. It writes
// nothing and makes no network call.
//
// Selection is the ident index's unasked and asked_empty members, kept only
// if the book is in the Library's default view: a primary version (a nil flag
// counts as primary), not in the trash, not quarantined. A book is covered if
// ANY of its live credits has a catalog block. Each book is independent and
// the aggregates are merged under one mutex, so the loop is a bounded worker
// pool; no book is written, so there is no exclusivity to protect.
func runCatalogCoverage(ctx context.Context, reporter opsregistry.Reporter, books catalogCoverageBooks,
	idents database.IdentIndexReader, cat catalogCoverageCatalog) error {
	_, err := catalogCoverageCore(ctx, t7HeadEnv(reporter, true),
		catalogCoverageParts{catalogCoverageBooks: books, catalogCoverageCatalog: cat, idents: idents})
	return err
}

// RegisterCatalogCoverageOp registers catalog.coverage-report. It writes
// nothing (no Writes resource), so it is not behind catalog.enabled: an empty
// catalog is reported as such rather than refused.
func (s *Server) RegisterCatalogCoverageOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.catalogCoverageDef())
}

// catalogCoverageDef is HEAD's definition; its rationale is on catalogCoverageNative.
func (s *Server) catalogCoverageDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:          catalogCoverageOpID,
		Liveness:    opsregistry.LivenessRunItems,
		Plugin:      "catalog",
		DisplayName: "Author Catalog Coverage Report",
		Description: "Read-only. Of the primary books that are unidentified (ident:unasked or ident:asked_empty), counts how many have at least one credited author with a harvested catalog block, and names the 50 unharvested credits that would cover the most books. Writes nothing; no network. The covered count is an upper bound: cat_author:name: keys also exist for co-authors of harvested titles, so a credit can have a block without ever having been harvested itself. Books whose rows cannot be read are counted as considered with unknown scope (books_unreadable); a catalog read error fails the run.",
		Cancellable: true,
		// A reader of the whole library: low priority so it yields to the ops
		// that change state.
		DefaultPriority: opsregistry.PriorityLow,
		Timeout:         6 * time.Hour,
		// Nothing to resume from: the report is cheap and idempotent, so a
		// restart simply runs it again.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: catalogCoverageOpID,
		// Do not start while the harvest is writing author blocks: the count
		// would move under the report. NotWhile is one-directional, so the
		// harvest names this op too (catalog_harvest_op.go); the write-set
		// gate does not consult Reads.
		DependsOn:    []string{catalogHarvestOpID},
		Reads:        []opsregistry.Resource{opsregistry.ResBooks, opsregistry.ResAuthors, opsregistry.ResCatalog},
		Permissions:  []auth.Permission{auth.PermSettingsManage},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run:          s.runCatalogCoverageOp,
	}
}

func (s *Server) runCatalogCoverageOp(ctx context.Context, _ json.RawMessage, reporter opsregistry.Reporter) error {
	_, err := catalogCoverageCore(ctx, t7HeadEnv(reporter, true), s.headCatalogCoverage())
	return err
}
