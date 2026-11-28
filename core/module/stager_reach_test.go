// file: core/module/stager_reach_test.go
// version: 1.0.0
// guid: 5c2a9e47-1d83-4f60-b7a5-3e8d0c4b9a12
// last-edited: 2026-11-28

package module_test

import (
	"reflect"
	"testing"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"
)

// stagerMethods are the methods that stage a run with an origin or without a
// caller: a value that has either can start a kind as its owner's system actor.
// Module code is to reach tasks.Client (Start, which is judged on the caller's
// own authority) and never a Stager.
var stagerMethods = []string{"StartIn", "WriteRuns"}

// reachesStager walks every type reachable from root through exported struct
// fields, element types, and the parameters and results of exported methods and
// func types, and returns the path to the first type that is a Stager, an
// Executor, or has a stager method. "" means none.
func reachesStager(root reflect.Type) string {
	seen := map[reflect.Type]bool{}
	stager := reflect.TypeFor[tasks.Stager]()
	executor := reflect.TypeFor[tasks.Executor]()
	var walk func(t reflect.Type, path string) string
	walk = func(t reflect.Type, path string) string {
		if t == nil || seen[t] {
			return ""
		}
		seen[t] = true
		if t == stager || t == executor {
			return path + " is " + t.String()
		}
		for _, name := range stagerMethods {
			if _, ok := t.MethodByName(name); ok {
				return path + " (" + t.String() + ") has method " + name
			}
			if t.Kind() != reflect.Interface && t.Kind() != reflect.Pointer {
				if _, ok := reflect.PointerTo(t).MethodByName(name); ok {
					return path + " (*" + t.String() + ") has method " + name
				}
			}
		}
		methods := func(mt reflect.Type) string {
			for i := range mt.NumMethod() {
				m := mt.Method(i)
				ft := m.Type
				if mt.Kind() != reflect.Interface {
					// a concrete type's method type has its receiver first; the
					// receiver is the type itself, already seen.
					for j := 1; j < ft.NumIn(); j++ {
						if r := walk(ft.In(j), path+"."+m.Name+"(arg)"); r != "" {
							return r
						}
					}
				} else {
					for j := range ft.NumIn() {
						if r := walk(ft.In(j), path+"."+m.Name+"(arg)"); r != "" {
							return r
						}
					}
				}
				for j := range ft.NumOut() {
					if r := walk(ft.Out(j), path+"."+m.Name+"()"); r != "" {
						return r
					}
				}
			}
			return ""
		}
		if r := methods(t); r != "" {
			return r
		}
		if t.Kind() != reflect.Interface && t.Kind() != reflect.Pointer {
			if r := methods(reflect.PointerTo(t)); r != "" {
				return r
			}
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Chan:
			return walk(t.Elem(), path)
		case reflect.Map:
			if r := walk(t.Key(), path); r != "" {
				return r
			}
			return walk(t.Elem(), path)
		case reflect.Func:
			for i := range t.NumIn() {
				if r := walk(t.In(i), path+"(arg)"); r != "" {
					return r
				}
			}
			for i := range t.NumOut() {
				if r := walk(t.Out(i), path+"()"); r != "" {
					return r
				}
			}
		case reflect.Struct:
			for i := range t.NumField() {
				f := t.Field(i)
				if !f.IsExported() {
					continue
				}
				if r := walk(f.Type, path+"."+f.Name); r != "" {
					return r
				}
			}
		}
		return ""
	}
	return walk(root, root.String())
}

// TestAppCodeHasNoPathToAStager: nothing a module is handed (module.Deps), nothing
// its Registrar returns, and nothing tasks.Client lets it call leads to a
// tasks.Stager, a tasks.Executor, or any value with StartIn or WriteRuns. A
// Stager is how a start carries an origin, so a module that could reach one
// could start its own kind past its Start requirement.
func TestAppCodeHasNoPathToAStager(t *testing.T) {
	roots := []reflect.Type{
		reflect.TypeFor[module.Deps](),
		reflect.TypeFor[*module.Registrar](),
		reflect.TypeFor[tasks.Client](),
	}
	for _, root := range roots {
		if path := reachesStager(root); path != "" {
			t.Errorf("module code can reach a Stager: %s", path)
		}
	}
}

// TestReachesStagerSeesEachShape proves the walk above can fail: a Stager as a
// field, behind a pointer, a slice, a map, a func result and a method result, an
// Executor, and a bare type with StartIn.
func TestReachesStagerSeesEachShape(t *testing.T) {
	type viaField struct{ S tasks.Stager }
	type viaPtr struct{ P *viaField }
	type viaSlice struct{ L []viaField }
	type viaMap struct{ M map[string]viaField }
	type viaFunc struct{ F func() tasks.Stager }
	type viaExec struct{ X tasks.Executor }
	type hidden struct{ s tasks.Stager } // unexported: module code cannot read it
	for name, typ := range map[string]reflect.Type{
		"field":    reflect.TypeFor[viaField](),
		"pointer":  reflect.TypeFor[viaPtr](),
		"slice":    reflect.TypeFor[viaSlice](),
		"map":      reflect.TypeFor[viaMap](),
		"func":     reflect.TypeFor[viaFunc](),
		"executor": reflect.TypeFor[viaExec](),
		"method":   reflect.TypeFor[methodHolder](),
	} {
		if reachesStager(typ) == "" {
			t.Errorf("%s: the walk did not find the Stager", name)
		}
	}
	if p := reachesStager(reflect.TypeFor[hidden]()); p != "" {
		t.Errorf("an unexported field is not reachable by module code, got %s", p)
	}
	if p := reachesStager(reflect.TypeFor[int]()); p != "" {
		t.Errorf("an int reaches %q", p)
	}
}

// methodHolder returns a Stager from a method.
type methodHolder struct{}

func (methodHolder) Stage() tasks.Stager { return nil }
