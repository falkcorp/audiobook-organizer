// file: internal/books/aitypes/no_answers_test.go
// guid: 627786f1-b66c-487b-bbe9-5c33d2a9b27d

package aitypes

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Words for "nothing found" are no narrator and no publisher (issue #6019).
func TestDecodeParsedMetadata_DropsWordsForNothing(t *testing.T) {
	m, err := DecodeParsedMetadata("Night Falls.m4b", `{"title":"Night Falls","author":"unknown","narrator":"Not specified","publisher":"not specified","series":null,"confidence":"low"}`)
	require.NoError(t, err)
	require.Equal(t, "Night Falls", m.Title)
	require.Empty(t, m.Author+m.Narrator+m.Publisher+m.Series)
}
