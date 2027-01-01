// file: internal/util/same_title_text_test.go
// guid: 4cdd73e1-b677-46cd-8b37-321752c9128d

package util

import "testing"

func TestSameTitleText(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Marvel's Black Widow: Bad Blood", "Marvel’s Black Widow - Bad Blood", true},
		{"Kate & Jay", "kate and jay", true},
		{"Noël", "Noel", true},
		{"Hush, Part 1", "Hush: Part 1", true},
		{"Hush: Part 1", "Hush: Part 2", false},
		{"Forge of Destiny", "Forge of Destiny: Volume 3", false},
		{"Spellmonger 1.5", "Spellmonger 15", false},
		{"Spellmonger 1.5", "Spellmonger 1-5", false},
		{"Annihilation", "Annihilation (Unabridged)", false},
		{"???", "!!!", false},
		{"", "...", false},
		{"  The End ", "the end", true},
	} {
		if got := SameTitleText(tc.a, tc.b); got != tc.want {
			t.Errorf("SameTitleText(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := SameTitleText(tc.b, tc.a); got != tc.want {
			t.Errorf("SameTitleText(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}
