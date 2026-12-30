// file: internal/personname/no_answer_test.go
// guid: 3dfc38c2-8494-42e2-8ead-f0d398d5ed27

package personname

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsNoAnswer(t *testing.T) {
	for _, s := range []string{"not specified", "Not specified", "NOT  SPECIFIED.", "(not specified)", "N/A", "n/a", "Unspecified",
		"not available", "Not found in filename", "Not mentioned in the file name", "Unknown narrator", "Publisher unknown", "no publisher",
		"Publisher name not found", "narrator not provided", "Author name not found in filename"} {
		require.True(t, IsNoAnswerPhrase(s), s)
		require.True(t, IsNoAnswer(s), s)
	}
	for _, s := range []string{"Unknown", "none", "null", "TBD"} {
		require.False(t, IsNoAnswerPhrase(s), s)
		require.True(t, IsNoAnswer(s), s)
	}
	for _, s := range []string{"", "Tobin Marsh", "Penguin Audio", "The Unknown", "Not Without Laughter", "Nona", "Unknown Worlds", "Various"} {
		require.False(t, IsNoAnswer(s), s)
	}
}
