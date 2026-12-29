// file: internal/books/store/fill_text.go
// guid: 4dba24dd-b4c7-495e-ae5d-6237a5845411

package store

import "strings"

// FillText gives an empty text field the value a merged copy has, and reports
// whether it did. A column can hold "" as well as nil (an undo of an apply left
// "" in every text field it emptied until 2026-12-25, and still leaves it in a
// description), and both mean no value. An empty src never replaces anything.
func FillText(dst **string, src *string) bool {
	if !blankText(*dst) || blankText(src) {
		return false
	}
	*dst = src
	return true
}

func blankText(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }
