// file: internal/dedup/book_dedup_primary_handoff_test.go
// guid: 9a2c7e41-5b3d-4f86-8e10-c4d7b2a95f63

package dedup

import (
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// A split-book src that was its group's primary hands the flag on when it is
// soft-deleted into the keep.
func TestMergeSplitBookCluster_RetiredPrimaryHandsOn(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })

	keep := f.Book(t, vptest.Spec{ID: "keep", Primary: "true"})
	src := f.Book(t, vptest.Spec{ID: "src", Group: "g-src", Primary: "true"})
	sibling := f.Book(t, vptest.Spec{ID: "sib", Group: "g-src", Primary: "nil"})

	res, err := mergeSplitBookCluster(f.S, keep, []string{src}, "")
	require.NoError(t, err)
	require.Equal(t, 1, res.MergedSrcCount)
	f.RequireSinglePrimary(t, "g-src", sibling)
}
