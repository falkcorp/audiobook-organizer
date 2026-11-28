// file: internal/server/books_t7_start_reach_test.go
// version: 1.0.0
// guid: 0b6d2f84-3a91-4c57-8e1d-6f5a7c93b2e8
// last-edited: 2026-11-28

package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
)

// The scan co-requirement on books.itunes.import, books.openlibrary.download and
// books.openlibrary.import.
//
// HEAD's fresh start of each def was POST /operations/v2 (scan.trigger,
// wire_operations_routes.go:40) or the v3 start routes, and the def's own atom
// stood beside it: itunes.import needs integrations.manage (itunes_ops.go
// def Permissions), openlibrary.download and openlibrary.import need
// settings.manage (openlibrary_ops.go). A holder of only the def's atom was
// refused at HEAD (R0's recorded verdict for the key holding settings.manage
// alone is D for both openlibrary defs, internal/books/rbacreach/verdicts.json)
// and was admitted natively. None of the three is scheduled (no row for any of
// them in internal/scheduler), so no system actor starts them and none needs the
// scope.
//
// KNOWN REACH DIFFS PENDING THE COORDINATOR'S RULING, not accepted: HEAD also
// admitted a caller through a v1 route the native Start does not match.
// POST /api/v1/itunes/import is gated by library.edit_metadata alone
// (wire_media_routes.go:40), so an edit-only holder started an iTunes import at
// HEAD and is refused natively; POST /api/v1/openlibrary/{download,import} are
// gated by integrations.manage alone, so an integrations-only holder started an
// OpenLibrary import and is refused natively. A flat rbac.AnyOf cannot express
// either arm (it is a disjunction of single scopes, core/rbac/requirement.go),
// and the native run cannot tell which arm admitted it (tasks.Actor carries no
// scopes, core/tasks/rc.go).

var booksT7ScanCoreqKinds = []struct {
	id   string
	want []rbac.Permission // the native Start before the scan scope
}{
	{"itunes.import", []rbac.Permission{"core:integrations.manage", "books:integrations.manage"}},
	{"openlibrary.download", t7SettingsScopes()},
	{"openlibrary.import", t7SettingsScopes()},
}

func t7SettingsScopes() []rbac.Permission { return slices.Clone(t7AtomScopes[auth.PermSettingsManage]) }

type booksT7Recording struct {
	Principals []string `json:"principals"`
	Tasks      []struct {
		ID      string `json:"id"`
		Verdict string `json:"verdict"`
	} `json:"tasks"`
}

type booksT7PrincipalsDoc struct {
	Principals []struct {
		Name   string   `json:"name"`
		Kind   string   `json:"kind"`
		Role   string   `json:"role"`
		Scopes []string `json:"scopes"`
	} `json:"principals"`
}

func booksT7ReadJSON(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "books", "rbacreach", name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, v))
}

// booksT7Holds is whether a holder of atoms satisfies req: every scope of an
// AllOf is held, through the atom-to-scope table.
func booksT7Holds(req rbac.Requirement, atoms []string) bool {
	held := map[rbac.Permission]bool{}
	for _, a := range atoms {
		for _, s := range t7AtomScopes[auth.Permission(a)] {
			held[s] = true
		}
	}
	return req.Kind() == rbac.KindAllOf && !slices.ContainsFunc(req.Permissions(), func(p rbac.Permission) bool { return !held[p] })
}

func booksT7NativeStart(t *testing.T, id string) tasks.Common {
	t.Helper()
	d := mustKind(t, tasks.Kind("books."+id))
	return tasks.CommonOf(d)
}

// Cell: the Start of each kind is its HEAD def's scopes plus books:scan, no more
// and no fewer, and a cancel, resume or finish is gated as it was before the
// scope was added (Cancel and Approve are pinned to the old Start, since both
// default to Start).
// Mutants, each killed by the named FAIL: drop books:scan from the Start
// (TestBooksT7ScanCoreq_StartIsTheDefsScopesPlusScan/<kind>: "Start");
// forget to pin Cancel (".../<kind>: Cancel keeps the old gate"); pin Approve to
// the new Start (".../<kind>: Approve keeps the old gate").
func TestBooksT7ScanCoreq_StartIsTheDefsScopesPlusScan(t *testing.T) {
	for _, k := range booksT7ScanCoreqKinds {
		t.Run(k.id, func(t *testing.T) {
			c := booksT7NativeStart(t, k.id)
			require.Equal(t, rbac.KindAllOf, c.Perms.Start.Kind())
			require.ElementsMatch(t, append(slices.Clone(k.want), booksT7ScanScope), c.Perms.Start.Permissions(), "Start")
			require.Equal(t, rbac.AllOf(k.want...), c.Perms.Cancel, "Cancel keeps the old gate")
			require.Equal(t, rbac.AllOf(k.want...), c.Perms.Approve, "Approve keeps the old gate")
		})
	}
}

// Cell: against R0's recorded answers. For every key principal of the admin role
// that carries explicit atoms, and the all-atoms key, the native Start admits
// exactly the principals R0's start of the def admitted.
// Mutant: drop books:scan from one kind's Start (killed by FAIL
// TestBooksT7ScanCoreq_MatchesTheRecordedR0Answers/<kind>/key:admin:settings or
// .../key:admin:view: "widening: the Start admits what R0 refused").
func TestBooksT7ScanCoreq_MatchesTheRecordedR0Answers(t *testing.T) {
	var rec booksT7Recording
	var pd booksT7PrincipalsDoc
	booksT7ReadJSON(t, "verdicts.json", &rec)
	booksT7ReadJSON(t, "principals.json", &pd)
	for _, k := range booksT7ScanCoreqKinds {
		t.Run(k.id, func(t *testing.T) {
			req := booksT7NativeStart(t, k.id).Perms.Start
			var letters string
			for _, tk := range rec.Tasks {
				if tk.ID == k.id {
					letters = tk.Verdict
				}
			}
			require.NotEmpty(t, letters, "R0 recorded no start of %s", k.id)
			checked := 0
			for i, p := range pd.Principals {
				if i >= len(letters) || p.Kind != "key" || p.Role != "admin" || len(p.Scopes) == 0 {
					continue
				}
				t.Run(p.Name, func(t *testing.T) {
					admitted := booksT7Holds(req, p.Scopes)
					if letters[i] == 'A' {
						require.True(t, admitted, "narrowing: the Start refuses what R0 admitted")
					} else {
						require.False(t, admitted, "widening: the Start admits what R0 refused")
					}
				})
				checked++
			}
			require.GreaterOrEqual(t, checked, 5, "the recording's admin keys with explicit atoms")
		})
	}
}

// Cell: the single-atom holders HEAD's v2/v3 start refused (the def's atom
// alone, scan.trigger alone) are refused, and the holder of both, HEAD's v2/v3
// arm, is admitted.
// Mutant: drop books:scan from the Start (killed by FAIL
// TestBooksT7ScanCoreq_SingleAtomHoldersAreRefused/<kind>/def_atom_alone:
// "refused at HEAD, admitted natively").
func TestBooksT7ScanCoreq_SingleAtomHoldersAreRefused(t *testing.T) {
	defAtom := map[string]string{
		"itunes.import":        "integrations.manage",
		"openlibrary.download": "settings.manage",
		"openlibrary.import":   "settings.manage",
	}
	for _, k := range booksT7ScanCoreqKinds {
		t.Run(k.id, func(t *testing.T) {
			req := booksT7NativeStart(t, k.id).Perms.Start
			a := defAtom[k.id]
			require.False(t, booksT7Holds(req, []string{a}), "def atom alone: refused at HEAD, admitted natively")
			require.False(t, booksT7Holds(req, []string{"scan.trigger"}), "scan.trigger alone is refused")
			require.True(t, booksT7Holds(req, []string{a, "scan.trigger"}), "HEAD's v2/v3 arm is admitted")
		})
	}
}
