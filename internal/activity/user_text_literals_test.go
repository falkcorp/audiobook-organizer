// file: internal/activity/user_text_literals_test.go
// version: 1.0.0
// guid: a1a779af-21f8-49a7-add9-6682be747d6a
// last-edited: 2026-11-30

package activity

import (
	"strings"
	"testing"
)

// userTextCases are lines for the mayNameUser differential: each literal of
// userTextLiterals in a line the pattern withholds and in one it passes, mixed
// case, the two non-ASCII letters the pattern's (?i) folds onto ASCII, and
// lines with none of the literals. Users and places are Batman ones.
var userTextCases = []string{
	"",
	"scan finished: 12 books in /library/Gotham",
	"organize: moved The Killing Joke into Batman/The Killing Joke",
	"user=01M72KQJST31AAZEP9E25SE8MN listened to Hush",
	"USER_ID: 01M72KQJST31AAZEP9E25SE8MN",
	"user interface refreshed",
	"user should retry",
	"merge: user bruce-wayne progress on Year One",
	"store cannot restore user listening state for Year One",
	"access_email=oracle@gotham.example",
	"E-Mail: nightwing@bludhaven.example",
	"mail queue drained",
	"contact alfred@wayne.example for the cave",
	"@ the batcave",
	"first admin 01M731PB29NMM8BSJ4YWEP5Y6S",
	"adminUser=01M731PB29NMM8BSJ4YWEP5Y6S",
	"admin panel opened",
	"uid=01M731PB29NMM8BSJ4YWEP5Y6S",
	"owner_uids [01M731PB29NMM8BSJ4YWEP5Y6S]",
	"guid 01M731PB29NMM8BSJ4YWEP5Y6S rotated",
	"account(s) [01M731PB29NMM8BSJ4YWEP5Y6S 01M731PB6K05668MX7XJZ7Z3RV]",
	"account settings saved",
	"actor=01M731PB29NMM8BSJ4YWEP5Y6S",
	`owner "01M731PB29NMM8BSJ4YWEP5Y6S"`,
	"listener 01M731PB29NMM8BSJ4YWEP5Y6S",
	"login 01M731PB29NMM8BSJ4YWEP5Y6S",
	"survivor_id=01M731PB29NMM8BSJ4YWEP5Y6S absorbed_id=01M731PB6K05668MX7XJZ7Z3RV",
	`{"target_user_id":"01M731PB29NMM8BSJ4YWEP5Y6S"}`,
	// U+017F long s folds onto s and U+212A Kelvin sign onto k under (?i):
	// the pattern matches these, a lower-cased substring test would not.
	"uſer=01M72KQJST31AAZEP9E25SE8MN",
	"UſER 01M72KQJST31AAZEP9E25SE8MN progress",
	"ſurvivor_id=01M731PB29NMM8BSJ4YWEP5Y6S",
	"K: user=selina",
	"Arkham: café crew left at dusk",
}

// TestMayNameUser_AgreesWithThePattern: NamesUserText answers exactly what
// userTextPattern answers, and mayNameUser is false only for a line the pattern
// does not match. A literal missing from userTextLiterals fails here on the
// line that needs it.
func TestMayNameUser_AgreesWithThePattern(t *testing.T) {
	matched, skipped := 0, 0
	for _, s := range userTextCases {
		want := s != "" && userTextPattern.MatchString(s)
		if got := NamesUserText(s); got != want {
			t.Errorf("NamesUserText(%q) = %v, the pattern says %v", s, got, want)
		}
		if want && !mayNameUser(s) {
			t.Errorf("mayNameUser(%q) = false, but the pattern matches it", s)
		}
		if want {
			matched++
		}
		if !mayNameUser(s) {
			skipped++
		}
	}
	// The table must exercise both sides, or it proves nothing about either.
	if matched == 0 || skipped == 0 {
		t.Fatalf("the table has %d pattern matches and %d lines the literals skip; it needs both", matched, skipped)
	}
}

// TestMayNameUser_EveryLiteralIsNeeded: each literal, alone in an otherwise
// skippable line, makes mayNameUser hand the line to the pattern. A literal
// that never mattered would be dead weight, and one this test could not see
// would be a literal the differential never exercised.
func TestMayNameUser_EveryLiteralIsNeeded(t *testing.T) {
	const base = "scan finished in Gotham "
	if mayNameUser(base) {
		t.Fatalf("mayNameUser(%q) = true; the base line must hold no literal", base)
	}
	for _, lit := range userTextLiterals {
		for _, s := range []string{base + lit, base + strings.ToUpper(lit)} {
			if !mayNameUser(s) {
				t.Errorf("mayNameUser(%q) = false, but it holds the literal %q", s, lit)
			}
		}
	}
}

// FuzzMayNameUser is the differential above over arbitrary input.
func FuzzMayNameUser(f *testing.F) {
	for _, s := range userTextCases {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		want := s != "" && userTextPattern.MatchString(s)
		if got := NamesUserText(s); got != want {
			t.Fatalf("NamesUserText(%q) = %v, the pattern says %v", s, got, want)
		}
	})
}
