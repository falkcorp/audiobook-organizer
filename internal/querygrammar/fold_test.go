// file: internal/querygrammar/fold_test.go
// guid: ceb6d8f2-b1d5-4ba8-9209-9abb29d3df81

package querygrammar

import "testing"

func TestPlainTextIgnoresTheKindOfQuote(t *testing.T) {
	for _, tc := range [][2]string{{"can’t", "Can't Hurt Me"}, {"don't", "Don’t Panic"}, {"dune: messiah", "Dune: Messiah"}} {
		for _, quoted := range []bool{false, true} {
			m, err := CompileText(tc[0], quoted)
			if err != nil {
				t.Fatal(err)
			}
			if !m.Match(tc[1]) {
				t.Errorf("%q (quoted %v) does not match %q", tc[0], quoted, tc[1])
			}
		}
	}
}
