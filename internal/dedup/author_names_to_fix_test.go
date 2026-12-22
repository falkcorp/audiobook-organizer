// file: internal/dedup/author_names_to_fix_test.go
// guid: e0479e18-b721-4186-bf3e-78b1fb00c2e4

package dedup

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func dupNames(names ...string) []database.Author {
	out := make([]database.Author, len(names))
	for i, n := range names {
		out[i] = database.Author{ID: i + 1, Name: n}
	}
	return out
}

func tenBooks(int) int { return 10 }

// Accents and run-together initials do not keep one person apart (prod
// 2026-12-21: "JN Chaney" and "Éric Vall" were missing from their groups).
func TestFindDuplicateAuthors_FoldsAccentsAndInitials(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"JN Chaney", "J. N. Chaney", true},
		{"J.N. Chaney", "JN Chaney", true},
		{"Chaney, JN", "J. N. Chaney", true},
		{"JRR Tolkien", "J.R.R. Tolkien", true},
		{"George RR Martin", "George R. R. Martin", true},
		{"Éric Vall", "Eric Vall", true},
		{"Emma Törzs", "Emma Torzs", true},
		{"E\u0301ric Vall", "Éric Vall", true},
		// A short given name is not initials, and initials that differ differ.
		{"Bo Li", "B. O. Li", false},
		{"JN Chaney", "J. K. Chaney", false},
		{"ED McDonald", "Ed McDonald", true},
		// Prod 2026-12-22: different given names of one surname were grouped.
		{"Christopher Golden", "Christie Golden", false},
		{"Joe Hill", "Joey W. Hill", false},
		{"Joe Hill", "Joey Hill", false},
		{"Eric Stone", "Erica Stone", false},
		{"Paul Stone", "Paula Stone", false},
		{"Daniel Stone", "Danielle Stone", false},
		{"Mary Stone", "Mark Stone", false},
		// Spellings and typos of one given name.
		{"Steven Stone", "Stephen Stone", true},
		{"Jon Stone", "John Stone", true},
		{"Eric Stone", "Erik Stone", true},
		{"Sara Stone", "Sarah Stone", true},
		{"Brandon Stone", "Brendon Stone", true},
		{"Mary Ann Stone", "Maryann Stone", true},
		{"Jean-Paul Stone", "Jean Paul Stone", true},
		{"George Martin", "George R. R. Martin", true},
		{"J. N. Chaney", "J. Chaney", false},
		{"Kate Davies", "Kat Davis", false},
		{"Cassandra Clare", "Cassandra Rose Clarke", false},
		{"C. Clarke", "Cassandra Clare", false},
		{"Jael Richardson", "Joel Richards", false},
		{"R. P. James", "C. P. James", false},
		{"Noelle Stevenson", "Nell Stevens", false},
		{"Terry Pratchett", "Terry Pratchette", true},
	} {
		t.Run(tc.a+"|"+tc.b, func(t *testing.T) {
			require.Equal(t, tc.want, len(FindDuplicateAuthors(dupNames(tc.a, tc.b), 0.9, tenBooks)) == 1)
		})
	}
}

// A short form that fits two people joins one of them, not both.
func TestFindDuplicateAuthors_AShortFormDoesNotJoinTwoPeople(t *testing.T) {
	groups := FindDuplicateAuthors(dupNames("R. Scott", "Rick Scott", "Ruby Scott", "John Miller", "John E. Miller", "John J. Miller"), 0.9, tenBooks)
	require.Len(t, groups, 2)
	for _, g := range groups {
		require.Len(t, g.Variants, 1, "%q: %+v", g.Canonical.Name, g.Variants)
	}
}

// A list holding a one-word pen name is several people; "Last, First" is one.
func TestNameProblem_APenNameInAList(t *testing.T) {
	exists := knownAuthorNames(dupNames("Jae", "Radclyffe", "Roiphe", "Martin"))
	for name, want := range map[string]string{
		"Jae, Alison Grey": NameCombined, "Radclyffe, A. Zavarelli, Natasha Knight": NameCombined, "Hamuo, Mo, Taishi": NameCombined,
		"Roiphe, Anne": "", "Martin, George R. R.": "", "Nobody, Alison Grey": "",
	} {
		got, _ := nameProblem(name, exists)
		require.Equal(t, want, got, name)
	}
}

// Combined, role-tagged and junk names never join a group of people.
func TestFindDuplicateAuthors_CombinedAndRoleNamesStayOut(t *testing.T) {
	groups := FindDuplicateAuthors(dupNames(
		"Christopher Hopper, J. N. Chaney", "Christopher Hopper, JN Chaney", "J. N. Chaney",
		"Jane Doe (Translator)", "Jane Doe",
		"Madonna, Prince, Banksy", "Madonna", "Prince", "Banksy", // every piece is an author, though the splitter refuses it
	), 0.9, tenBooks)
	for _, g := range groups {
		require.Empty(t, g.Variants, "%q grouped with %+v", g.Canonical.Name, g.Variants)
		require.Greater(t, len(g.SplitNames), 1, "%q", g.Canonical.Name)
	}
	require.Len(t, groups, 3, "each combined name is offered as a split")
}

func TestNamesToFix(t *testing.T) {
	authors := dupNames("Christopher Hopper, J. N. Chaney", "Jane Doe (Translator)", "Brandon Sanderson (GraphicAudio)",
		"Foodstuffs LitRPG Box Set_ Books 1-3", "The Way of Kings", "Jane Doe", "Sanderson, Brandon", "Nobody, On Nothing (Translator)")
	counts := map[int]int{1: 4, 2: 1, 3: 9, 4: 2, 5: 3, 6: 5, 7: 5}
	got := map[string]string{}
	var order []string
	for _, n := range NamesToFix(authors, map[int]bool{5: true}, func(id int) int { return counts[id] }) {
		got[n.Author.Name] = n.Reason
		order = append(order, n.Author.Name)
		require.Equal(t, counts[n.Author.ID], n.BookCount)
	}
	require.Equal(t, map[string]string{
		"Christopher Hopper, J. N. Chaney":     NameCombined,
		"Jane Doe (Translator)":                NameRole,
		"Brandon Sanderson (GraphicAudio)":     NameNotAPerson,
		"Foodstuffs LitRPG Box Set_ Books 1-3": NameNotAPerson,
		"The Way of Kings":                     NameNotAPerson,
	}, got, "people, and records on no book, are not listed")
	require.Equal(t, "Brandon Sanderson (GraphicAudio)", order[0], "most books first")
}

func TestPickCanonicalAuthor_NeverADecoratedName(t *testing.T) {
	for _, bad := range []string{"+Brandon Sanderson", "zz Brandon Sanderson", "zzBrandon Sanderson", "-Brandon Sanderson",
		"Brandon Winn Fitzgerald Sanderson (GraphicAudio)"} {
		got := pickCanonicalAuthor(dupNames(bad, "B. SANDERSON"), func(id int) int { return 100 / id })
		require.Equal(t, 2, got.ID, "%q must lose to a plain name however poor", bad)
	}
	got := pickCanonicalAuthor(dupNames("ZZ Packer", "Z Packer"), tenBooks)
	require.Equal(t, "ZZ Packer", got.Name, "a real given name is not decoration")
}
