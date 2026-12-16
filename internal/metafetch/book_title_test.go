// file: internal/metafetch/book_title_test.go
// guid: 61919275-ede2-45eb-b3f5-1f50f192527f

package metafetch

import "testing"

func TestParseBookTitle(t *testing.T) {
	cases := []struct {
		raw, author, narrator string
		want                  BookTitleParts
	}{
		{"Abyssal Arcanist - Shami Stovall - read by narrator", "Shami Stovall", "", BookTitleParts{Title: "Abyssal Arcanist"}},
		{"Dune - Frank Herbert", "Frank Herbert", "", BookTitleParts{Title: "Dune"}},
		{"Jack Reacher 17: A Wanted Man (Jeff Harding)", "Lee Child", "Jeff Harding", BookTitleParts{Title: "A Wanted Man", Series: "Jack Reacher", Position: "17"}},
		{"The Witcher - 4 - The Tower of the Swallow", "Andrzej Sapkowski", "", BookTitleParts{Title: "The Tower of the Swallow", Series: "The Witcher", Position: "4"}},
		// Only a series slot: no name of its own, the stored title stays.
		{"Saving Supervillains, Book 5", "Bruce Sentar", "", BookTitleParts{Title: "Saving Supervillains, Book 5"}},
		{"Red Rising", "Pierce Brown", "", BookTitleParts{Title: "Red Rising"}},
		{"  ", "Pierce Brown", "", BookTitleParts{Title: ""}},
	}
	for _, c := range cases {
		if got := ParseBookTitle(c.raw, c.author, c.narrator); got != c.want {
			t.Errorf("ParseBookTitle(%q) = %+v, want %+v", c.raw, got, c.want)
		}
	}
}
