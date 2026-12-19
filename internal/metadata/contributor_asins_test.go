// file: internal/metadata/contributor_asins_test.go
// guid: 9827f386-e45a-4e57-8c4b-30042fa68794

package metadata

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthorASINsByName(t *testing.T) {
	got := AuthorASINsByName([]Contributor{
		{Name: "Adrian Tchaikovsky", ASIN: "b002xlhs8q"},
		{Name: "Andreas Decker - translator", ASIN: "B0000AAAAA"},
		{Name: "Courtney Schafer"},
		{Name: "Same Name", ASIN: "B0000BBBBB"},
		{Name: "Same Name", ASIN: "B0000CCCCC"},
	})
	require.Equal(t, map[string]string{"Adrian Tchaikovsky": "B002XLHS8Q"}, got,
		"translators, credits without an id and a name given two ids are left out")
	require.Nil(t, AuthorASINsByName([]Contributor{{Name: "No Id"}}))
}

func TestAudibleProductToMetadata_KeepsAuthorASINs(t *testing.T) {
	c := &AudibleClient{}
	meta := c.productToMetadata(&audibleProduct{
		ASIN:  "B00XYZ1234",
		Title: "Children of Time",
		Authors: []audiblePerson{
			{ASIN: "B002XLHS8Q", Name: "Adrian Tchaikovsky"},
			{Name: "Andreas Decker - translator"},
		},
	})
	require.Equal(t, []string{"Adrian Tchaikovsky"}, meta.Authors)
	require.Equal(t, map[string]string{"Adrian Tchaikovsky": "B002XLHS8Q"}, meta.AuthorASINs)
}
