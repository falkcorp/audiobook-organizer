// file: internal/narratormerge/match_test.go
// guid: 84b35354-273d-4e48-9e33-04c09454dc14

package narratormerge

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSamePerson(t *testing.T) {
	same := [][2]string{
		{"R.C. Bray", "R. C. Bray"},
		{"R.C. Bray", "RC Bray"},
		{"Bray, R.C.", "R.C. Bray"},
		{"Ram\u00f3n de Ocampo", "Ramon De Ocampo"},
		{"Bryce O'Connor", "Bryce OConnor"},
		{"Scott Aiello (Narrator)", "Scott Aiello"},
		{"Read by Scott Aiello", "Scott Aiello"},
		{"Kevin T. Collins", "Kevin Collins"},
		{"James Samuel A. Corey", "James S. A. Corey"},
		{"Johnathan McClain", "Jonathan McClain"},
		{"Marguerite Gavin", "Margeurite Gavin"},
		{"Travis Baldree", "Travis Baldrea"},
	}
	for _, c := range same {
		require.True(t, samePerson(nameParts(c[0]), nameParts(c[1])), "%q / %q", c[0], c[1])
		require.True(t, samePerson(nameParts(c[1]), nameParts(c[0])), "%q / %q", c[1], c[0])
	}
	different := [][2]string{
		{"Anthony Heald", "Anthony Stewart Head"},
		{"Christine Williams", "Christopher Williams"},
		{"Christine Williams", "Christina Williams"},
		{"Robert Williams", "Roberta Williams"},
		{"Michael Hall", "Michael Stewart Hall"},
		{"Kevin A. Collins", "Kevin T. Collins"},
		{"Bray", "R.C. Bray"},
		{"R. Bray", "Robert Bray"},
		{"J. Smith", "J. A. Smith"},
		{"John Lee", "John Leo"},
		{"Jon Lindstrom", "Ron Lindstrom"},
		{"Kate Reading", "Kate Rudd"},
	}
	for _, c := range different {
		require.False(t, samePerson(nameParts(c[0]), nameParts(c[1])), "%q / %q", c[0], c[1])
		require.False(t, samePerson(nameParts(c[1]), nameParts(c[0])), "%q / %q", c[1], c[0])
	}
}

func TestClusterSimilar_NoChainThroughAThirdName(t *testing.T) {
	got := clusterSimilar([]string{"John A. Smith", "John Smith", "John B. Smith", "???"})
	require.Equal(t, [][]int{{0, 1}, {2}}, got)
}
