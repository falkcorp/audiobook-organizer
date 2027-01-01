// file: internal/plugins/maintenance/owner_lists.go
// guid: 03bd6628-492e-4780-8ed1-69f122258ac8

package maintenance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// ownerApprovedAuthorLists and ownerApprovedDetailLists are the checksums
// (ownerListSum) of the author and details lists the owner read and approved for
// Doctor Who / Big Finish / Torchwood books, as ownerApprovedTitleLists are for
// titles. Only a plan of exactly such a list gets past the hold on those books
// (repairs.OwnerListed); every other run, automatic or bulk, still skips them.
// An entry is added only after the owner approved that very list.
var (
	ownerApprovedAuthorLists = map[string]string{
		"37c85fca12dd4e33e5916b104b53875cfdb3ca77760427692c95d6deb65af7bd": "2027-01-01: authors of 194 books whose author and narrator were swapped",
		"5de432a67bf5f2bf1030d2d37ddcf0ebe2dcb9edf46850c6c18a83a9e7625eb8": "2027-01-01: authors of 3 more such books, run after the first list",
	}
	ownerApprovedDetailLists = map[string]string{
		"a2444b596189f10e340cf4cbda86bd477701a11994ce8511cac1c3938472f897": "2027-01-01: narrators of the same 194 books",
		"05cc6b963537901a9f6bc56286fba3a88077c59407d34c9193462f9a279d126e": "2027-01-01: narrators of the same 3 books",
		"04f3ab2785607541a1997b435cd6408b8b8c0cf049098770cf123ed66d131c4d": "2027-01-01: running story numbers of 60 books, in the series they have",
		"720db8234f557aa8eb3a101d8c94f14a3c6c0ef27c8afd27fe1a062c33140b61": "2027-01-01: season x 100 + story for 58 books, in the series they have",
	}
)

// ownerListSum identifies a list by its whole content: the sha256 of its kind and
// its entries as JSON, one a line, in any order. The kind keeps a sum approved for
// one fixer's list from matching another's.
func ownerListSum[T any](kind string, list []T) (string, error) {
	lines := make([]string, len(list))
	for i, e := range list {
		b, err := json.Marshal(e)
		if err != nil {
			return "", fmt.Errorf("checksum of the %s list: %w", kind, err)
		}
		lines[i] = string(b)
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(kind + "\n" + strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

func authorListSum(given []givenAuthor) (string, error)  { return ownerListSum("authors", given) }
func detailListSum(given []givenDetails) (string, error) { return ownerListSum("details", given) }

// markOwnerListed stores sum with r when approved holds it.
func markOwnerListed(r *repairs.Row, approved map[string]string, sum string) error {
	if _, ok := approved[sum]; !ok {
		return nil
	}
	state, err := json.Marshal(givenState{OwnerList: sum})
	if err != nil {
		return err
	}
	r.State = state
	return nil
}

// rowOwnerListed reports whether r was planned from a list one of approved holds.
// The state comes from the stored plan, which no caller can write.
func rowOwnerListed(r repairs.Row, approved ...map[string]string) bool {
	var st givenState
	if len(r.State) == 0 || json.Unmarshal(r.State, &st) != nil {
		return false
	}
	return slices.ContainsFunc(approved, func(m map[string]string) bool { _, ok := m[st.OwnerList]; return ok })
}
