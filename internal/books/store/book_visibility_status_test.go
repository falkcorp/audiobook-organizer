// file: internal/books/store/book_visibility_status_test.go
// guid: 7c1e5b02-3a96-4d18-b0f4-2e6a9d5c8b71

package store

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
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

// Every production caller of the two status predicates, by file. MetadataApplied
// is the strict "identity is verified" test; MetadataAppliedOrFilled (and
// audiobooks.BookMetadataApplied, which wraps it) is the "stop asking" test that
// also counts a plain fetch's auto_filled. A new caller must be added here with
// a deliberate choice: an ungated fetch fill must never be read as a verified
// match, and a book already filled must not be asked again.
//
// strict (MetadataApplied), the verified-identity consumers:
//   - batch_apply_claims.go: an ASIN claim against other books.
//   - batch_apply_one.go: the cached bulk apply's own checks.
//   - author_named_series_fixer.go, version_twin_metadata_fixer.go: what counts
//     as "the owner's" or as a copy source.
//   - details_confirmed.go: whether files may be named after a book's details.
//
// wide (MetadataAppliedOrFilled / BookMetadataApplied), the "already done" ones:
// the identification index and its per-book pipeline, the metadata:applied
// filter, the unfetched selector, lost-candidates and the candidate fallback.
var statusPredicateCallers = map[string]string{
	"internal/audiobooks/filter_compiled.go":                      "wide=1",
	"internal/audiobooks/filter_duration.go":                      "wide=1",
	"internal/audiobooks/service_filtering.go":                    "wide=1",
	"internal/books/store/book_visibility.go":                     "strict=1",
	"internal/books/store/details_confirmed.go":                   "strict=1",
	"internal/books/store/ident_state.go":                         "wide=1",
	"internal/identification/item.go":                             "wide=1",
	"internal/plugins/maintenance/author_named_series_fixer.go":   "strict=1",
	"internal/plugins/maintenance/lost_candidates_fixer.go":       "wide=2",
	"internal/plugins/maintenance/version_twin_metadata_fixer.go": "strict=7",
	"internal/server/batch_apply_claims.go":                       "strict=1",
	"internal/server/batch_apply_one.go":                          "strict=2",
	"internal/server/candidate_fallback.go":                       "wide=1",
	"internal/server/metadata_candidate_unfetched.go":             "wide=1",
}

var statusPredicateCall = regexp.MustCompile(`\b(MetadataAppliedOrFilled|BookMetadataApplied|MetadataApplied)\([^)]`)

func TestStatusPredicateCallers_EachOneChoseStrictOrWide(t *testing.T) {
	root, err := os.Getwd()
	require.NoError(t, err)
	for !fileExists(filepath.Join(root, "go.mod")) {
		parent := filepath.Dir(root)
		require.NotEqual(t, root, parent, "go.mod not found above the test directory")
		root = parent
	}
	counts := map[string][2]int{} // file -> {strict, wide}
	for _, dir := range []string{"internal", "cmd"} {
		base := filepath.Join(root, dir)
		if !fileExists(base) {
			continue
		}
		require.NoError(t, filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, line := range strings.Split(string(data), "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "func ") {
					continue
				}
				for _, m := range statusPredicateCall.FindAllStringSubmatch(line, -1) {
					c := counts[rel]
					if m[1] == "MetadataApplied" {
						c[0]++
					} else {
						c[1]++
					}
					counts[rel] = c
				}
			}
			return nil
		}))
	}
	got := map[string]string{}
	for file, c := range counts {
		switch {
		case c[0] > 0 && c[1] > 0:
			got[file] = fmt.Sprintf("strict=%d wide=%d", c[0], c[1])
		case c[0] > 0:
			got[file] = fmt.Sprintf("strict=%d", c[0])
		default:
			got[file] = fmt.Sprintf("wide=%d", c[1])
		}
	}
	var drift []string
	for file, want := range statusPredicateCallers {
		if got[file] != want {
			drift = append(drift, fmt.Sprintf("%s: want %q, found %q", file, want, got[file]))
		}
	}
	for file, have := range got {
		if _, listed := statusPredicateCallers[file]; !listed {
			drift = append(drift, fmt.Sprintf("%s: new caller %q is not classified", file, have))
		}
	}
	sort.Strings(drift)
	require.Empty(t, drift, "a caller of MetadataApplied / MetadataAppliedOrFilled / BookMetadataApplied changed: "+
		"decide strict (verified identity) or wide (already done, stop asking) and update statusPredicateCallers")
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
