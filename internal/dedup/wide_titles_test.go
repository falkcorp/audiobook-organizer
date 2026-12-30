// file: internal/dedup/wide_titles_test.go
// guid: 7d95ab60-a728-4613-935d-df34707807d2

package dedup

import "testing"

// Which pairs the two title rules let through: the same-author rule allows two
// edits, the same-runtime rule six.
func TestTitleRulesOnWideScripts(t *testing.T) {
	for _, tc := range []struct {
		a, b           string
		exact, runtime bool
	}{
		// Alphabets: as before.
		{"Dune", "Rune", true, true},
		{"The Corvall Meeting", "The Corval Meeting", true, true},
		{"Преступление и наказание", "Преступленье и наказание", true, true},
		// One character is another word.
		{"銀河鉄道の夜", "銀河鉄道の父", false, false},
		{"吾輩は猫である", "吾輩は猫でない", false, false},
		{"소년이 온다", "소녀이 온다", false, false},
		{"銀河鉄道の夜", "銀河鉄道の夜", true, true},
		{"銀河鉄道の夜!", "「銀河鉄道の夜」", true, true},
		// A variant spelling in a long title still pairs on an equal runtime.
		{"世界の終りとハードボイルドワンダーランド", "世界の終わりとハードボイルドワンダーランド", false, true},
		// Volumes.
		{"海辺のカフカ 上", "海辺のカフカ 下", false, false},
		{"海辺のカフカ上巻", "海辺のカフカ下巻", false, false},
		{"海辺のカフカ", "海辺のカフカ 上", false, false},
		{"三体 第一部", "三体 第二部", false, false},
		{"転生したら剣でした 三", "転生したら剣でした 四", false, false},
		{"転生したら剣でした ３", "転生したら剣でした ４", false, false},
		{"나 혼자만 레벨업 1권", "나 혼자만 레벨업 2권", false, false},
		{"海辺のカフカ 上", "海辺のカフカ 上", true, true},
	} {
		a, b := normalizeTitle(tc.a), normalizeTitle(tc.b)
		edits := minLevenshteinBetweenForms([]string{a}, []string{b})
		volumes := titlesDifferOnlyInDigits(a, b) || titleNumbersConflict(a, b)
		if got := edits < 3 && !volumes; got != tc.exact {
			t.Errorf("%q / %q: same-author rule pairs = %v (%d edits, volumes %v)", tc.a, tc.b, got, edits, volumes)
		}
		if got := edits <= durationLevenshteinMax && !volumes && !titlesDifferByWordSubstitution(a, b); got != tc.runtime {
			t.Errorf("%q / %q: same-runtime rule pairs = %v (%d edits, volumes %v)", tc.a, tc.b, got, edits, volumes)
		}
	}
}
