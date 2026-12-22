// file: internal/books/store/explicit_spread_test.go
// guid: 44c39cd4-b5ef-4495-8657-177cdc001a6b

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExplicitSpreadTargets(t *testing.T) {
	yes, no := true, false
	g, other := "g1", "g2"
	asin := func(s string) *string { return &s }
	a1, a2 := 1, 2
	src := &Book{ID: "src", Title: "Night Work", ASIN: asin("B1"), AuthorID: &a1, VersionGroupID: &g, Explicit: &yes}
	members := []Book{
		*src,
		{ID: "copy", Title: " night work ", VersionGroupID: &g},
		{ID: "sameasin", Title: "Night Work (Unabridged)", ASIN: asin("b1"), VersionGroupID: &g, Explicit: &no},
		{ID: "otherasin", Title: "Night Work", ASIN: asin("B2"), VersionGroupID: &g},
		{ID: "othertitle", Title: "Day Work", VersionGroupID: &g},
		{ID: "otherauthor", Title: "Night Work", AuthorID: &a2, VersionGroupID: &g},
		{ID: "owner", Title: "Night Work", VersionGroupID: &g, Explicit: &no, ExplicitSetBy: ExplicitSetByOwner},
		{ID: "trashed", Title: "Night Work", VersionGroupID: &g, MarkedForDeletion: &yes},
		{ID: "already", Title: "Night Work", VersionGroupID: &g, Explicit: &yes},
		{ID: "elsewhere", Title: "Night Work", VersionGroupID: &other},
	}
	require.Equal(t, []string{"copy", "sameasin"}, ExplicitSpreadTargets(src, members))

	ownerSrc := *src
	ownerSrc.ExplicitSetBy = ExplicitSetByOwner
	require.Empty(t, ExplicitSpreadTargets(&ownerSrc, members), "an owner's mark stays on the row the owner picked")

	clean := *src
	clean.Explicit = &no
	require.Empty(t, ExplicitSpreadTargets(&clean, members), "false never spreads")
}

// List responses are built from summaries, so the audience fields must ride
// along or the owner's list never shows which books are hidden or explicit.
func TestBookToSummary_CarriesAudienceFields(t *testing.T) {
	yes := true
	s := bookToSummary(&Book{ID: "b", Explicit: &yes, ExplicitSetBy: ExplicitSetByOwner, HiddenFromOthers: true, SharedWith: []string{"u1"}})
	require.True(t, *s.Explicit)
	require.Equal(t, ExplicitSetByOwner, s.ExplicitSetBy)
	require.True(t, s.HiddenFromOthers)
	require.Equal(t, []string{"u1"}, s.SharedWith)
}
