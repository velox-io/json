package typ

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/velox-io/json/gort"
)

type (
	diPtr   struct{ P *int }
	diMap   struct{ M map[string]int }
	diFirst struct {
		_ struct{}
		P *int
	}
	diLast struct {
		P *int
		_ struct{}
	}
	diBoth struct {
		_ [0]int
		P *int
		_ struct{}
	}
	diNest struct {
		_ struct{}
		S struct {
			_ [0]*int
			A [1]diFirst
		}
	}
	diHidden struct {
		_ struct{}
		U uintptr
	}
	diPad struct {
		P *int
		_ byte
	}
)

// IsDirectIface restates a compiler rule that has changed before. Every type
// here is checked against the runtime's own flag and against what boxing does.
func TestIsDirectIfaceMatchesRuntime(t *testing.T) {
	leaves := []reflect.Type{
		reflect.TypeFor[int](), reflect.TypeFor[uintptr](), reflect.TypeFor[string](), reflect.TypeFor[[]int](),
		reflect.TypeFor[float32](), reflect.TypeFor[struct{}](), reflect.TypeFor[[0]*int](), reflect.TypeFor[any](),
		reflect.TypeFor[*int](), reflect.TypeFor[map[string]int](), reflect.TypeFor[chan int](), reflect.TypeFor[func()](),
		reflect.TypeFor[unsafe.Pointer](), reflect.TypeFor[diPtr](), reflect.TypeFor[diMap](), reflect.TypeFor[diFirst](),
		reflect.TypeFor[diLast](), reflect.TypeFor[diBoth](), reflect.TypeFor[diNest](), reflect.TypeFor[diHidden](),
		reflect.TypeFor[diPad](), reflect.TypeFor[[1]*int](), reflect.TypeFor[[1][1]diFirst](), reflect.TypeFor[[2]*int](),
	}
	types := append([]reflect.Type{}, leaves...)
	// Every one, two, and three field struct over the leaves, and its array.
	field := func(name string, t reflect.Type) reflect.StructField { return reflect.StructField{Name: name, Type: t} }
	for _, a := range leaves {
		s := reflect.StructOf([]reflect.StructField{field("A", a)})
		types = append(types, reflect.ArrayOf(1, a), reflect.ArrayOf(0, a), s, reflect.ArrayOf(1, s))
		for _, b := range leaves {
			s := reflect.StructOf([]reflect.StructField{field("A", a), field("B", b)})
			types = append(types, s, reflect.ArrayOf(1, s))
			types = append(types, reflect.StructOf([]reflect.StructField{field("A", a), field("B", b), field("C", a)}))
		}
	}
	direct := 0
	for _, rt := range types {
		if rt.Kind() == reflect.Interface {
			continue // an interface never holds an interface
		}
		got := IsDirectIface(rt)
		flag := *(*uint8)(unsafe.Add(gort.TypePtr(rt), directIfaceFlagOff))&(1<<5) != 0
		boxed := reflect.New(rt).Elem().Interface()
		word := (*gort.GoIface)(unsafe.Pointer(&boxed)).Data
		if got != flag || got != (word == nil) {
			t.Errorf("%v: IsDirectIface=%v, runtime flag=%v, zero value boxed directly=%v", rt, got, flag, word == nil)
		}
		if got {
			direct++
		}
	}
	if direct < 20 || direct == len(types) {
		t.Errorf("%d of %d types are direct", direct, len(types))
	}
}
