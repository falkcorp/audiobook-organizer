// file: internal/plugins/maintenance/plugin.go
// guid: b2c3d4e5-f6a7-8901-bcde-123456789012

package maintenance

import (
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// Plugin is the UOS maintenance plugin. It holds a reference to a ServerDeps
// implementation (provided by *server.Server at startup) so that Run functions
// can call server methods without an import cycle.
type Plugin struct {
	deps ServerDeps
	// reflinkFile clones one file for the ops that clone outside the organize
	// service (itunes-clone-into-library's "mixed" kind). Nil means
	// fileops.Reflink, the only value production ever uses. It is a field so
	// tests can exercise the op's bookkeeping and rollback on a filesystem that
	// cannot clone (GitHub's runners) and can force a clone failure.
	reflinkFile func(src, dst string) error

	repairsOnce sync.Once
	repairsReg  *repairs.Registry
}

// Repairs returns the fixers this plugin offers in the Repairs lane of
// /review, built once. The repair task kinds and the
// /api/v1/repairs handlers read the same registry.
func (p *Plugin) Repairs() *repairs.Registry {
	p.repairsOnce.Do(func() {
		p.repairsReg = repairs.NewRegistry()
		for _, fx := range []repairs.Fixer{newVGPrimaryFixer(p), newFragmentFixer(p)} {
			if err := p.repairsReg.Register(fx); err != nil {
				logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
			}
		}
		if err := p.repairsReg.Register(newJunkTitleFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newReparseFolderNamesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newJunkAuthorFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newFolderBooksFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newDuplicateCopiesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newMergeCleanupFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newSwappedTitleAuthorFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newCombinedAuthorFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAuthorConflictFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newTagFranchiseFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAudibleReadStatusFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newOwnerRatingsFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newLostCandidatesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAutoFilledStatusFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newOutdatedNamesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAddedAtBackfillFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newConsolidationLeftoversFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newAuthorNamedSeriesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newScanTitleRevertFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newVersionTwinFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newRelinkPreFixFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newSeriesPruneFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newReconcileFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newRetiredVersionsFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newMasterListImportFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newImportStateFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newBookFolderSizeFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newBookPathFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newLateFilesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newFileHashFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newMissingSeriesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newStaleMergeMarksFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newHiddenCopiesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newLinkCopiesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
		if err := p.repairsReg.Register(newPartialCopiesFixer(p)); err != nil {
			logger.New("maintenance").Error("repairs: fixer not registered: %s", logger.SanitizeLogValue(err.Error()))
		}
	})
	return p.repairsReg
}

// New constructs a maintenance Plugin. deps must not be nil.
func New(deps ServerDeps) *Plugin {
	return &Plugin{deps: deps}
}

// ID implements sdk.Plugin.
func (p *Plugin) ID() string { return "maintenance" }

// Name implements sdk.Plugin.
func (p *Plugin) Name() string { return "Maintenance" }

// Version implements sdk.Plugin.
func (p *Plugin) Version() string { return "1.0.0" }
