// file: internal/books/store/book_visibility_status_test.go
// version: 1.0.0
// guid: 7c1e5b02-3a96-4d18-b0f4-2e6a9d5c8b71
// last-edited: 2026-11-29

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func statusPtr(s string) *string { return &s }

// MetadataApplied stays strict (verified identity); MetadataAppliedOrFilled
// adds the automatic fetch's "auto_filled" for the "stop asking" consumers.
func TestMetadataAppliedStrictVsFilled(t *testing.T) {
	cases := []struct {
		name          string
		status        *string
		applied       bool
		appliedOrFill bool
		ruledNothing  bool
		identState    IdentState
	}{
		{"nil", nil, false, false, true, IdentUnasked},
		{"empty", statusPtr(""), false, false, true, IdentUnasked},
		{"pending", statusPtr("pending"), false, false, true, IdentUnasked},
		{"matched", statusPtr("matched"), true, true, false, IdentApplied},
		{"audio_confirmed", statusPtr("audio_confirmed"), true, true, false, IdentApplied},
		{"auto_filled", statusPtr(MetadataReviewAutoFilled), false, true, false, IdentApplied},
		{"no_match", statusPtr("no_match"), false, false, false, IdentHeld},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.applied, MetadataApplied(c.status), "MetadataApplied")
			require.Equal(t, c.appliedOrFill, MetadataAppliedOrFilled(c.status), "MetadataAppliedOrFilled")
			require.Equal(t, c.ruledNothing, MetadataRuledNothing(c.status), "MetadataRuledNothing")
			got, _ := deriveIdent(c.status, false, 0, false)
			require.Equal(t, c.identState, got, "deriveIdent")
		})
	}
}

// An auto_filled book is applied for the identification index whatever its
// cache row says, like matched and audio_confirmed.
func TestDeriveIdent_AutoFilledIsAppliedWhateverTheRowSays(t *testing.T) {
	st := statusPtr(MetadataReviewAutoFilled)
	for _, c := range []struct {
		hasRow     bool
		candidates int
		stale      bool
	}{{false, 0, false}, {true, 0, false}, {true, 3, false}, {true, 3, true}} {
		got, reason := deriveIdent(st, c.hasRow, c.candidates, c.stale)
		require.Equal(t, IdentApplied, got)
		require.Empty(t, reason)
	}
}
