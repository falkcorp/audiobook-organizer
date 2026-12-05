// file: internal/metafetch/rename_decision_test.go
// version: 1.0.0
// guid: 0b7e3c91-5d24-4a68-9f10-c4e8a2d76b35
// last-edited: 2026-12-04

package metafetch

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// RenameFor is the one answer the file work follows: the library wants the
// rename (auto_rename_on_apply) AND the entry did not withhold it. A context
// with no decision is a system run and follows the setting alone.
func TestRenameFor_PolicyAndEntryDecision(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name    string
		policy  bool
		allowed *bool
		want    bool
	}{
		{"policy on, no decision (system run)", true, nil, true},
		{"policy off, no decision (system run)", false, nil, false},
		{"policy on, entry allowed", true, &yes, true},
		{"policy on, entry withheld", true, &no, false},
		{"policy off, entry allowed", false, &yes, false},
		{"policy off, entry withheld", false, &no, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := config.Snapshot()
			t.Cleanup(func() { config.ReplaceForTest(orig) })
			config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = tc.policy })
			ctx := context.Background()
			if tc.allowed != nil {
				ctx = WithRename(ctx, *tc.allowed)
			}
			assert.Equal(t, tc.want, RenameFor(ctx))
		})
	}
}

// valuesOnly (every file-work entry point) keeps the decision: it strips
// cancellation, not values, so a decision made by the request reaches a pool job
// that outlives it.
func TestRenameDecision_SurvivesValuesOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(WithRename(context.Background(), false))
	cancel()
	allowed, decided := RenameDecision(valuesOnly(ctx))
	assert.True(t, decided)
	assert.False(t, allowed)
}

// The pipeline renames only when it is handed the flag: with the policy on,
// rename=false leaves the files where they are. It does not read the setting.
func TestRunApplyPipeline_RenameFlagIsTheOnlyInput(t *testing.T) {
	fx, svc := newRenameFixture(t)
	orig := fx.files[0].FilePath
	book := fx.stored

	_, err := svc.runApplyPipeline(context.Background(), "b1", &book, "b1", Unattended, false, false, nil)
	require.NoError(t, err)
	_, statErr := os.Stat(orig)
	require.NoError(t, statErr, "rename=false must leave the file alone though auto_rename_on_apply is on")

	_, err = svc.runApplyPipeline(context.Background(), "b1", &book, "b1", Unattended, false, true, nil)
	require.NoError(t, err)
	_, statErr = os.Stat(orig)
	assert.True(t, os.IsNotExist(statErr), "rename=true renames: the fixture's rename is visible on disk")
}

// The file-work entry reads the entry's decision from its context, once, and
// hands it to the pipeline: a decision to withhold the rename holds with the
// policy on, a decision to allow it (or none, a system run) follows the policy.
func TestApplyMetadataFileIO_FollowsTheEntrysDecision(t *testing.T) {
	cases := []struct {
		name        string
		decide      func(context.Context) context.Context
		wantRenamed bool
	}{
		{"withheld by the entry", func(ctx context.Context) context.Context { return WithRename(ctx, false) }, false},
		{"allowed by the entry", func(ctx context.Context) context.Context { return WithRename(ctx, true) }, true},
		{"no decision, a system run", func(ctx context.Context) context.Context { return ctx }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx, svc := newRenameFixture(t)
			orig := fx.files[0].FilePath
			_, err := svc.applyMetadataFileIO(tc.decide(context.Background()), "b1", "b1", Unattended, false, nil)
			require.NoError(t, err)
			_, statErr := os.Stat(orig)
			assert.Equal(t, tc.wantRenamed, os.IsNotExist(statErr), "renamed = %v", os.IsNotExist(statErr))
		})
	}
}
