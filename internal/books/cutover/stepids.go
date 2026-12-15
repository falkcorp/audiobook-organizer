// file: internal/books/cutover/stepids.go
// guid: 3b28581a-8203-4d88-bf29-f20a2f11586e

package cutover

import (
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/mediacore/storage"
)

// The step IDs and levels live in internal/books/flipshape, which outlives this
// package: the level steps, the retired claims and the M8 rewrite stay declared
// after R3 deletes the data steps. These names keep this package's code as it
// was until then.
const (
	BooksOwner                   = flipshape.BooksOwner
	BooksCutoverLevel            = flipshape.BooksCutoverLevel
	BooksIdentityLevel           = flipshape.BooksIdentityLevel
	BooksTasksLevel              = flipshape.BooksTasksLevel
	BooksIntegrationsLevel       = flipshape.BooksIntegrationsLevel
	BooksCutoverLevelStepID      = flipshape.BooksCutoverLevelStepID
	BooksIdentityLevelStepID     = flipshape.BooksIdentityLevelStepID
	BooksTasksLevelStepID        = flipshape.BooksTasksLevelStepID
	BooksIntegrationsLevelStepID = flipshape.BooksIntegrationsLevelStepID
	ConfigCutoverID              = flipshape.ConfigCutoverID
	IdentityCutoverID            = flipshape.IdentityCutoverID
	TasksCutoverID               = flipshape.TasksCutoverID
	TasksActivityRewriteID       = flipshape.TasksActivityRewriteID
	LogCutoverID                 = flipshape.LogCutoverID
	IntegrationsCutoverID        = flipshape.IntegrationsCutoverID
	RewriteID                    = flipshape.RewriteID
)

// BooksLevelStepRef is flipshape.BooksLevelStepRef.
func BooksLevelStepRef(version int) storage.StepRef { return flipshape.BooksLevelStepRef(version) }

// ShippedLevels is, per level owner, every level a release has shipped and
// the cutover data steps it shipped with it: CutoverList.Shipped. It is a
// manual pin, because what shipped is outside the code: the release that
// ships a flip appends its level's row here, in the same change that turns
// the flip on for a release, and never edits an earlier row. A store at a
// shipped level reads a hook step at that level as in progress
// (storage.CutoverStepStates), so ValidateCutoverList refuses a data step
// that would join a shipped level instead of raising a new one.
// TestShippedLevels_NameRegisteredStepsAtTheirLevel holds each row to a
// registered step at its own RaisesLevel.
//
// Shipped: F3's flip (books level 1, M2), in prod since the F3 release; and
// F4-08's identity flip (books level 2, M3), applied in prod on 2026-12-02.
var ShippedLevels = map[storage.Owner]map[int][]string{
	BooksOwner: {
		BooksCutoverLevel:  {ConfigCutoverID},
		BooksIdentityLevel: {IdentityCutoverID},
	},
}

// StepIDs is every ID this file reserves, in 03 §3.8's order: M7's books
// level step for F3's level, M2, M7's books level step for the identity
// flip's level, M3, M7's books level step for the tasks flip's level, M4 with
// its activity rewrite, M5, M7's books level step for the integrations flip's
// level, M6 and M8.
func StepIDs() []string {
	return []string{
		BooksCutoverLevelStepID,
		ConfigCutoverID,
		BooksIdentityLevelStepID,
		IdentityCutoverID,
		BooksTasksLevelStepID,
		TasksCutoverID,
		TasksActivityRewriteID,
		LogCutoverID,
		BooksIntegrationsLevelStepID,
		IntegrationsCutoverID,
		RewriteID,
	}
}
