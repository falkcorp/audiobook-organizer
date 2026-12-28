// file: internal/plugins/maintenance/series_denumber_op_head_test.go
// guid: d804b600-d1a4-4e27-99f0-647046b88b0e

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func (p *Plugin) seriesDenumberDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.series-denumber",
		Preview: previewtest.PreviewSpec{Params: SeriesDenumberParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runSeriesDenumber,
	}
}

// seriesDenumberHead is HEAD's store for both sides: the plugin's OpsStore, with
// the capability methods resolved through the decorator chain
// (database.AsCapability) as HEAD always resolved them.
type seriesDenumberHead struct{ OpsStore }

func (s seriesDenumberHead) GetAllSeriesBookRefCounts() (map[int]int, error) {
	return database.SeriesRefCounts(s.OpsStore)
}

func (s seriesDenumberHead) GetSeriesBookRefCount(seriesID int) (int, error) {
	c, ok := database.AsCapability[database.SeriesBookRefCounter](s.OpsStore)
	if !ok {
		return 0, fmt.Errorf("store %T cannot count one series' references", s.OpsStore)
	}
	return c.GetSeriesBookRefCount(seriesID)
}

// MembershipReady is nil when the store can load bulk series membership. HEAD's
// database.SeriesMembershipAllVersions checks it before it looks at the ids, so a
// store that could never answer fails closed even when nothing is requested;
// seriesDenumberMembership asks for it first, ahead of its empty-ids shortcut.
func (s seriesDenumberHead) MembershipReady() error {
	if database.AsSeriesMembershipStore(s.OpsStore) == nil {
		return fmt.Errorf("store cannot load bulk series membership (got %T); refusing to run a series merge without it", s.OpsStore)
	}
	return nil
}

func (s seriesDenumberHead) GetBooksBySeriesIDsAllVersions(ids []int) (map[int][]database.BookCore, error) {
	if err := s.MembershipReady(); err != nil {
		return nil, err
	}
	return database.AsSeriesMembershipStore(s.OpsStore).GetBooksBySeriesIDsAllVersions(ids)
}

func (s seriesDenumberHead) SeriesApplyReady() error {
	return seriesDenumberStoreReady(s.OpsStore)
}

func (s seriesDenumberHead) DeleteSeriesIfUnreferenced(id int, expectName string, expectAuthorID *int) (bool, error) {
	d, ok := database.AsCapability[database.SeriesUnreferencedDeleter](s.OpsStore)
	if !ok {
		return false, fmt.Errorf("store %T cannot delete a series only if nothing references it", s.OpsStore)
	}
	return d.DeleteSeriesIfUnreferenced(id, expectName, expectAuthorID)
}

// runSeriesDenumber is HEAD's shell over seriesDenumberCore.
func (p *Plugin) runSeriesDenumber(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	resume, raw, err := headRunCap(raw, reporter)
	if err != nil {
		return err
	}
	var params SeriesDenumberParams
	if err := decodeStrictParams(raw, &params); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	if err := params.validate(); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	head := seriesDenumberHead{store}
	env := seriesDenumberEnv{
		t6g7Env: t6g7HeadEnv(reporter, params.Apply),
		Reads:   head,
		ResolveReport: func(explicit string) (string, error) {
			return p.resolveReportPath(explicit, opReportFileName(reporter, "series-denumber"))
		},
		InvalidateSeriesCache: p.deps.InvalidateSeriesCache,
		Resume:                resume,
	}
	if params.Apply {
		env.Writer = head
		env.StandDown = func(ctx context.Context, _ string) (t6g7Hold, error) {
			return standDownForApply(ctx, p.scans(), reporter)
		}
	}
	_, err = seriesDenumberCore(ctx, params, env)
	return err
}

// standDownForApply stands the scanner down for an apply and returns the gate the
// apply renews. It fails closed: a nil scan controller, or one that cannot take
// the gate, refuses the apply. The shared helper (acquireScanStandDownForApply)
// answers held=false with no error for a nil controller so that ops with no
// interlock run on; this one writes series rows library-wide and does not.
func standDownForApply(ctx context.Context, scan ScanController, reporter taskkit.Reporter) (t6g7Hold, error) {
	holderID, held, release, err := acquireScanStandDownForApply(ctx, scan, reporter, "series-denumber apply")
	if err != nil {
		return t6g7Hold{}, fmt.Errorf("series-denumber: refusing to apply: acquire scan stand-down: %w", err)
	}
	if !held {
		release()
		return t6g7Hold{}, errors.New("series-denumber: refusing to apply: the scanner could not be stood down (no scan controller), so a running scan could rewrite the books underneath the writes")
	}
	return t6g7Hold{
		Lost:    func() bool { return scanStandDownLostForApply(scan, holderID, held) },
		Release: release,
	}, nil
}
