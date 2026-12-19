// file: internal/books/configkeys/head_config_test.go
// guid: 8e6da0f2-704f-4b05-94cc-d806ec66ea26

package configkeys

import (
	"reflect"
	"testing"
)

func TestHeadConfigShape(t *testing.T) {
	typ := reflect.TypeFor[HeadConfig]()
	if typ.NumField() < 150 {
		t.Fatalf("HeadConfig has %d fields, want at least 150", typ.NumField())
	}
	// 177 with the pending write-back cap, 175 since the two Google Books
	// daily limits left for headRemovedKeys (F7-09-GB-ROWS).
	if typ.NumField() != 175 {
		t.Fatalf("HeadConfig has %d fields, want 175", typ.NumField())
	}
	dash := 0
	for f := range typ.Fields() {
		js, ok := f.Tag.Lookup("json")
		if !ok {
			t.Errorf("field %s has no json tag", f.Name)
			continue
		}
		if js == "-" {
			dash++
			if ms, ok := f.Tag.Lookup("mapstructure"); !ok || ms == "" {
				t.Errorf("json:\"-\" field %s has no mapstructure tag", f.Name)
			}
		}
	}
	if dash != 19 {
		t.Fatalf("%d json:\"-\" fields, HEAD has 19", dash)
	}
}

func TestHeadConfigJSONTagsUnique(t *testing.T) {
	typ := reflect.TypeFor[HeadConfig]()
	seen := map[string]string{}
	for f := range typ.Fields() {
		js := f.Tag.Get("json")
		if js == "-" {
			continue
		}
		name := js
		for j := 0; j < len(js); j++ {
			if js[j] == ',' {
				name = js[:j]
				break
			}
		}
		if prev, dup := seen[name]; dup {
			t.Errorf("json name %q on both %s and %s", name, prev, f.Name)
		}
		seen[name] = f.Name
	}
}
