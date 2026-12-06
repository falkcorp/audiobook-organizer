// file: internal/server/op_id_aliases_test.go
// version: 1.20.0
// guid: 2a7c5e93-1d4b-4f60-8e2a-b9c3d7f15e48
// last-edited: 2026-12-06

// Guard tests for operation-ID renames.
//
// An op ID is persisted (operations_v2 rows, op_definitions_v2, activity-log
// attrs) and typed by hand (POST /operations/v2 {def_id}, scripts, bookmarks),
// so renaming a def's ID without recording the old one as a FormerID strands
// every one of those: resume drops the row as "unknown def at startup", an
// enqueue 404s, and a timeline filter silently matches nothing. That already
// happened once -- "maintenance.job" was retired on 2026-08-19 with no alias
// (maintenance_job_op.go says so) -- and nothing in the build noticed.
//
// The op-ID ledger guard (testdata/op_ids.golden, TestOpIDs_NoRenameWithoutAlias
// and opscatalog.Tombstones) was deleted at the F5-18 flip (step 4a): step 4
// deletes HEAD defs on purpose, and M4 maps every ledger ID to its native kind
// from the frozen copy in internal/books/cutover/kindrename/testdata. What
// stays here checks the aliases the live registry still declares.
package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	acoustidplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/acoustid"
	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	delugeplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/deluge"
	itunesplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/itunes"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/mock"
)

// staticPluginDefs is the five service-registry plugins' dependency-free
// OperationDefs lists (opscatalog.StaticPluginDefs until step 4a deleted it).
func staticPluginDefs() [][]opsregistry.OperationDef {
	return [][]opsregistry.OperationDef{
		(&acoustidplugin.Plugin{}).OperationDefs(),
		(&dedupplugin.Plugin{}).OperationDefs(),
		(&delugeplugin.Plugin{}).OperationDefs(),
		(&itunesplugin.Plugin{}).OperationDefs(),
		(&metafetchplugin.Plugin{}).OperationDefs(),
	}
}

// bootServerForOpIDs boots a server the way TestNewServer_RegistersOpsWithEmptyRootDir
// does: a mock store and no plugin dependencies, so the service-registry
// plugins' gated ops are not registered.
func bootServerForOpIDs(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	origCfg := config.Snapshot()
	config.SetForTest(func(c *config.Config) { c.RootDir = "" })
	t.Cleanup(func() { config.ReplaceForTest(origCfg) })

	store := mocks.NewMockStore(t)
	store.EXPECT().SetRootDir(mock.Anything).Return().Maybe()
	allowOpDefinitionUpserts(store)

	origStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	t.Cleanup(func() { database.SetGlobalStore(origStore) })

	srv := newTestServer(t, store)
	t.Cleanup(func() {
		if srv.fileIOPool != nil {
			srv.fileIOPool.Stop()
		}
	})
	return srv
}

// bootRegisteredOpIDs boots a server with bootServerForOpIDs, registers the
// plugins' static op lists, and returns its registry's canonical IDs and alias
// table.
func bootRegisteredOpIDs(t *testing.T) (*Server, map[string]bool, map[string]string) {
	t.Helper()
	srv := bootServerForOpIDs(t)

	// The sdk plugins register from serviceregistry PostInit and only when
	// their dependencies are wired (a dedup engine, a Deluge client, an enabled
	// iTunes service), none of which this boot has. Their OperationDefs() lists
	// are dependency-free, so register them here: that both enumerates their
	// IDs for the ledger and proves their FormerIDs do not collide with
	// anything the server registered.
	for _, defs := range staticPluginDefs() {
		for _, d := range defs {
			if got, ok := srv.opRegistry.Def(d.ID); ok && got.ID == d.ID {
				continue // ungated plugin (metafetch) already registered at boot
			}
			if err := srv.opRegistry.RegisterOp(d); err != nil {
				t.Fatalf("registering plugin op %s alongside the server's ops: %v", d.ID, err)
			}
		}
	}

	registered := map[string]bool{}
	for _, d := range srv.opRegistry.ActiveDefs() {
		registered[d.ID] = true
	}
	if len(registered) == 0 {
		t.Fatal("server registered zero operations")
	}
	return srv, registered, srv.opRegistry.Aliases()
}

// TestOpIDs_AliasesNeverShadowRegisteredIDs asserts on the fully booted set what
// RegisterOp enforces one registration at a time: an ID is either a def or an
// alias, never both.
func TestOpIDs_AliasesNeverShadowRegisteredIDs(t *testing.T) {
	_, registered, aliases := bootRegisteredOpIDs(t)
	if len(aliases) == 0 {
		t.Fatal("no aliases registered; the 2026-09-25 renames declare FormerIDs, so boot lost them")
	}
	for old, canon := range aliases {
		if registered[old] {
			t.Errorf("alias %q shadows a registered op of the same ID", old)
		}
		if !registered[canon] {
			t.Errorf("alias %q points at %q, which is not registered", old, canon)
		}
	}
}

// renamedOpIDs are the 2026-09-25 renames (naming audit class 8). Pinned here
// so the aliases cannot be dropped as "unused" without this test noticing.
var renamedOpIDs = map[string]string{
	"maintenance.itunes-regroup":            "itunes.regroup",
	"maintenance.itunes-playlist-import":    "itunes.playlist-import",
	"maintenance.itunes-heal":               "itunes.heal",
	"maintenance.itunes-clone-into-library": "itunes.clone-into-library",
	"library.optimize":                      "maintenance.library-optimize",
	"maintenance.dedup-llm-review":          "dedup.llm-review",
	"maintenance.series-prune":              "dedup.series-prune",
	"maintenance.series-normalize":          "dedup.series-normalize",
	"scheduler.temp-file-cleanup":           "maintenance.temp-file-cleanup",
	"scheduler.trash-cleanup":               "maintenance.trash-cleanup",
	"scheduler.tombstone-cleanup":           "maintenance.tombstone-cleanup",
	"scheduler.db-optimize":                 "maintenance.db-optimize",
	"scheduler.purge-deleted":               "maintenance.purge-deleted",
	"scheduler.metadata-refresh":            "maintenance.metadata-refresh",
	"scheduler.resolve-production-authors":  "maintenance.resolve-production-authors",
	"scheduler.author-split-scan":           "maintenance.author-split-scan",
	"scheduler.cleanup-old-backups":         "maintenance.cleanup-old-backups",
	"scheduler.dedup-llm-review":            "dedup.llm-review",
}

func TestOpIDs_EveryAliasResolves(t *testing.T) {
	srv, _, aliases := bootRegisteredOpIDs(t)
	for old, want := range renamedOpIDs {
		if got := aliases[old]; got != want {
			t.Errorf("alias %q -> %q, want %q", old, got, want)
		}
	}
	for old, canon := range aliases {
		def, ok := srv.opRegistry.Def(old)
		if !ok || def.ID != canon {
			t.Errorf("Def(%q) = (%q, %v), want %q", old, def.ID, ok, canon)
		}
	}
}

// TestOpIDs_CodeNeverNamesAnAlias: aliases exist for input that arrives from
// outside the build (stored rows, HTTP callers, scripts). Code in this repo must
// use the canonical ID, or the deprecation metric can never reach zero and the
// alias can never be removed. Test files are exempt (the alias tests name them
// on purpose), as are FormerIDs declarations and comments.
//
// One package is exempt as a whole, by path: internal/books/cutover/kindrename.
// Its generated map (map_gen.go) must name every stored alias, because rule 3 of
// 05-tasks 5T.8.2 maps each alias a HEAD store may still hold (an operation row,
// an activity entry, a scheduler clock) to the kind its canonical ID maps to. That
// is input from outside the build, which is exactly what this test allows
// aliases for. Emitting FormerIDs on each generated line instead would make that
// escape hatch mean something it does not.
func TestOpIDs_CodeNeverNamesAnAlias(t *testing.T) {
	_, _, aliases := bootRegisteredOpIDs(t)
	root := filepath.Join("..", "..")
	dirs := []string{"internal", "pkg", "cmd", filepath.Join("web", "src"), "scripts"}
	exts := map[string]bool{".go": true, ".ts": true, ".tsx": true, ".py": true, ".sh": true}

	for _, d := range dirs {
		base := filepath.Join(root, d)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.WalkDir(base, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() {
				if e.Name() == "node_modules" || e.Name() == "testdata" {
					return filepath.SkipDir
				}
				if strings.HasSuffix(filepath.ToSlash(path), "internal/books/cutover/kindrename") {
					return filepath.SkipDir // the kind-rename map names every alias on purpose (see above)
				}
				return nil
			}
			name := e.Name()
			if !exts[filepath.Ext(name)] || strings.HasSuffix(name, "_test.go") ||
				strings.Contains(name, ".test.") || strings.Contains(name, ".spec.") {
				return nil
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			for i, line := range strings.Split(string(data), "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") ||
					strings.HasPrefix(trimmed, "*") || strings.Contains(line, "FormerIDs") {
					continue
				}
				for old := range aliases {
					if strings.Contains(line, `"`+old+`"`) || strings.Contains(line, `'`+old+`'`) ||
						strings.Contains(line, "`"+old+"`") {
						t.Errorf("%s:%d names former op ID %q; use %q", path, i+1, old, aliases[old])
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", base, err)
		}
	}
}
