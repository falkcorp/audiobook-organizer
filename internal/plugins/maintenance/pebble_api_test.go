// file: internal/plugins/maintenance/pebble_api_test.go
// version: 1.0.0
// guid: ee03510c-c5ed-4c3c-935b-fb83303e177e
// last-edited: 2026-12-07

package maintenance

import (
	"reflect"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A fault-injection fake that wraps a real store embeds pebbleAPI
// (pebble_api_gen_test.go), never *database.PebbleStore.
//
// Embedding the concrete *PebbleStore makes the struct inherit all 1,283 of
// its methods, exported and unexported, and the compiler builds a
// promoted-method wrapper for each one, per type. 99 fakes did that here and
// compiling this test package went past 13 GB RSS, which killed the 16 GB CI
// runners in go vet. pebbleAPI carries the 811 exported methods only, behind
// an interface, which is about 4 GB cheaper across those fakes.
//
// Do not narrow it to database.Store: capability interfaces are found at run
// time by type assertion (database.AsCapability), so a fake missing one makes
// the code under test take its "store cannot do that" path without any
// compile error. TestPebbleAPIHasEveryExportedMethod keeps it complete.
//
//go:generate go run ../../../tools/cmd/pebbleapi -pkg maintenance -name pebbleAPI -o pebble_api_gen_test.go -header-path internal/plugins/maintenance/pebble_api_gen_test.go -guid 8a515851-c4ea-47a3-a181-51765ba0552b

// TestPebbleAPIHasEveryExportedMethod fails when *database.PebbleStore gains an
// exported method that pebbleAPI lacks, so a fake keeps every capability the
// concrete store has. Fix: go generate ./internal/plugins/maintenance/
func TestPebbleAPIHasEveryExportedMethod(t *testing.T) {
	api := reflect.TypeFor[pebbleAPI]()
	concrete := reflect.TypeFor[*database.PebbleStore]()
	for i := range concrete.NumMethod() {
		name := concrete.Method(i).Name
		if _, ok := api.MethodByName(name); !ok {
			t.Errorf("pebbleAPI lacks (*database.PebbleStore).%s; run: go generate ./internal/plugins/maintenance/", name)
		}
	}
}
