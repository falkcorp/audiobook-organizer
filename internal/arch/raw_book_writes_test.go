// file: internal/arch/raw_book_writes_test.go
// guid: d1dcba36-6209-4557-bfa6-f09de2ca3c8b

package arch

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// rawBookWrites are the store calls that change a book's row or its credits
// whether or not the book is retired (in the trash, or merged into another book:
// database.Book.IsRetired).
var rawBookWrites = map[string]bool{
	"ModifyBook":                       true,
	"ModifyBookPreservingUpdatedAt":    true,
	"ModifyBookPublisherAsWritten":     true,
	"ModifyBookRespectingLocks":        true,
	"ModifyBookCreditsRespectingLocks": true,
	"UpdateBook":                       true,
	"ModifyBookCredits":                true,
	"ModifyBookAuthors":                true,
	"ModifyBookNarrators":              true,
	"SetBookAuthors":                   true,
	"SetBookNarrators":                 true,
}

// repairsRawWrites are the same calls on repairs.Writer, looked at only in files
// that import internal/repairs ("Modify" is too common a name elsewhere).
var repairsRawWrites = map[string]bool{
	"Modify":               true,
	"ModifyBookAndCredits": true,
	"ModifyCredits":        true,
	"SetPrimaryAuthor":     true,
	"SetPrimaryAuthorFrom": true,
}

// retiredChecks are the calls that count as the write's own retired check when
// made inside the closure handed to it.
var retiredChecks = map[string]bool{
	"IsRetired":             true,
	"CheckLive":             true,
	"isPutAway":             true,
	"ExplicitSpreadApplies": true, // refuses a retired target
}

// rawBookWriteClasses are the reasons a write may reach a retired book.
var rawBookWriteClasses = map[string]string{
	"reference": "moves or clears a pointer to a record or file that moved or is about to go; a retired row left behind would dangle, and could not be restored",
	"lifecycle": "trashes, merges, restores, imports, organizes or groups the book: retired rows are its subject",
	"undo":      "puts back a recorded value, for a retired row too",
	"person":    "a person's own action on books they named",
	"guarded":   "the retired check is made by the caller's closure or right before, where this scan cannot see it",
	"store":     "the store's own derived columns (sizes, durations, scan marks) or plumbing",
}

const rawBookWritesAllowFile = "raw_book_writes_allow.txt"

// scanRawBookWrites returns, per "<package dir> <function> <method>", how many
// raw writes with no retired check of their own the function makes. The key
// leaves the file out so moving code inside a package is not a change.
//
// Forwarders (a function named like the write it makes) are skipped: they decide
// nothing, and their callers are scanned. So are mocks and test kits.
func scanRawBookWrites(t *testing.T) map[string]int {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(wd, "..", "..")
	found := map[string]int{}
	files := 0
	for _, top := range []string{"internal", "cmd", "pkg"} {
		if _, err := os.Stat(filepath.Join(root, top)); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				switch d.Name() {
				case "mocks", "testdata", "testutil", "opstest", "vptest":
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, "mock_store.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files++
			if !spellsAny(src, rawBookWrites) && !(spells(src, "/internal/repairs\"") && spellsAny(src, repairsRawWrites)) {
				return nil
			}
			f, perr := parser.ParseFile(token.NewFileSet(), p, src, 0)
			if perr != nil {
				t.Errorf("parse %s: %v", rel, perr)
				return nil
			}
			fixer := false
			for _, imp := range f.Imports {
				fixer = fixer || strings.HasSuffix(imp.Path.Value, "/internal/repairs\"")
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				name := fn.Name.Name
				if fn.Recv != nil && len(fn.Recv.List) == 1 {
					name = receiverName(fn.Recv.List[0].Type) + "." + name
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					m := sel.Sel.Name
					if !rawBookWrites[m] && !(fixer && repairsRawWrites[m]) {
						return true
					}
					if m != fn.Name.Name && !checksRetired(call) {
						found[path.Dir(rel)+" "+name+" "+m]++
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A scan that read nothing would pass vacuously.
	if files < 500 {
		t.Fatalf("scanned only %d Go files; the walk is broken", files)
	}
	return found
}

// checksRetired reports whether call hands its write a closure that checks for a
// retired book, or writes through a database.LiveBooks (named live).
func checksRetired(call *ast.CallExpr) bool {
	hit := false
	for _, arg := range call.Args {
		if id, ok := arg.(*ast.Ident); ok && id.Name == "live" {
			return true
		}
		lit, ok := arg.(*ast.FuncLit)
		if !ok {
			continue
		}
		ast.Inspect(lit.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := c.Fun.(type) {
			case *ast.SelectorExpr:
				hit = hit || retiredChecks[fun.Sel.Name]
			case *ast.Ident:
				hit = hit || retiredChecks[fun.Name]
			}
			return true
		})
	}
	return hit
}

type rawBookWriteAllowed struct {
	count int
	class string
}

// loadRawBookWriteAllow reads the list: "<dir> <function> <method> <count>
// <class>" per line, # comments.
func loadRawBookWriteAllow(t *testing.T) map[string]rawBookWriteAllowed {
	t.Helper()
	data, err := os.ReadFile(rawBookWritesAllowFile)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]rawBookWriteAllowed{}
	for i, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		where := fmt.Sprintf("%s:%d", rawBookWritesAllowFile, i+1)
		if len(f) != 5 {
			t.Errorf("%s: want 5 fields, got %d", where, len(f))
			continue
		}
		n, err := strconv.Atoi(f[3])
		if err != nil || n < 1 {
			t.Errorf("%s: bad count %q", where, f[3])
		}
		if _, ok := rawBookWriteClasses[f[4]]; !ok {
			t.Errorf("%s: unknown class %q", where, f[4])
		}
		key := strings.Join(f[:3], " ")
		if _, dup := out[key]; dup {
			t.Errorf("%s: %s is listed twice", where, key)
		}
		out[key] = rawBookWriteAllowed{count: n, class: f[4]}
	}
	return out
}

// TestRawBookWrites_AreAllReviewed makes "a background job leaves retired books
// alone" the default. A write to a book that does not check for a retired row
// under the lock has to be listed with the reason it may reach one; everything
// else goes through database.ModifyLiveBook, database.ModifyLiveBookAuthors or
// repairs.Writer.ModifyLive.
func TestRawBookWrites_AreAllReviewed(t *testing.T) {
	found, allowed := scanRawBookWrites(t), loadRawBookWriteAllow(t)
	var bad []string
	for k, n := range found {
		if a, ok := allowed[k]; !ok || n > a.count {
			bad = append(bad, fmt.Sprintf("%s: %d write(s) that can change a retired book, %d reviewed.\n\t"+
				"Use database.ModifyLiveBook, database.ModifyLiveBookAuthors or repairs.Writer.ModifyLive. If the write must reach a book in the trash or merged away, list it in internal/arch/%s with its class (rawBookWriteClasses).",
				k, n, a.count, rawBookWritesAllowFile))
		}
	}
	for k, a := range allowed {
		if n := found[k]; n < a.count {
			bad = append(bad, fmt.Sprintf("%s: %s allows %d write(s), the code has %d; lower or delete the entry", k, rawBookWritesAllowFile, a.count, n))
		}
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Error(b)
	}
}
