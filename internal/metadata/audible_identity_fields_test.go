// file: internal/metadata/audible_identity_fields_test.go
// guid: 19e87f7a-9be9-4603-91af-edb4973b4ea1

package metadata

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProductToIdentity_DetailsAFillWrites(t *testing.T) {
	id := productToIdentity(&audibleProduct{
		ASIN: "C1", Title: "T", PublisherName: " Harbor Audio ", Language: "english", ReleaseDate: "2019-05-01",
		Narrators: []audiblePerson{{Name: " Ann Reader "}, {Name: ""}, {Name: "Bob Voice"}},
	})
	require.Equal(t, "Harbor Audio", id.Publisher)
	require.Equal(t, "english", id.Language)
	require.Equal(t, 2019, id.ReleaseYear)
	require.Equal(t, []string{"Ann Reader", "Bob Voice"}, id.Narrators)

	both := productToIdentity(&audibleProduct{IssueDate: "2018-01-01", ReleaseDate: "2019-05-01"})
	require.Equal(t, 2018, both.ReleaseYear, "the year a metadata apply would write")
	require.Zero(t, productToIdentity(&audibleProduct{}).ReleaseYear)
}
