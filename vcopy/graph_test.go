package vcopy

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"testing"
)

type (
	leafNode struct{ V int }
	onePtr   struct{ P *int }
	oneMap   struct{ M map[string]int }
	onePtrIn struct{ O onePtr }
	padded   struct {
		_ struct{}
		P *int
	}
	anyBox    struct{ A any }
	selfSlice []selfSlice
	selfMap   map[string]selfMap
	headed    struct {
		V int
		W [4]int
	}
	wide struct {
		B  bool
		S  string
		F  []float32
		N  [][]int
		M  map[string][]int
		MI map[int]*leafNode
		A  [3]any
		P  **leafNode
		I  any
		St fmt.Stringer
		R  json.RawMessage
		Nu json.Number
	}
	word string
)

func (w word) String() string { return string(w) }

func ptr[T any](v T) *T { return &v }

// spare returns a slice of s's elements with unused capacity.
func spare[T any](s []T) []T { return append(make([]T, 0, len(s)+7), s...) }

func copyCases() []any {
	return []any{
		nil, 1, "text", "", 1.5, true,
		[]string{"a", "", "c"}, []string{}, []string(nil), spare([]string{"a", "b"}),
		[]*int{ptr(1), nil, ptr(3)}, [][]int{{1, 2, 3}, {}, nil, {4}}, [][][]byte{{{1, 2}, nil}, {}},
		[2][]int{{1, 2}, nil}, [3]uint8{1, 2, 3}, [0]int{}, []odd12{{1, 2}, {3, 4}}, map[string]odd3{"a": {1, 2, 3}},
		map[string]any{"a": []any{1, "b", nil, []int{1, 2, 3}}, "e": map[string]any{}, "n": nil},
		map[string]int{}, map[string]int(nil), map[int][]string{1: {"x", "y"}, 2: nil, 3: {}},
		map[[2]int]*leafNode{{1, 2}: {3}},
		(*leafNode)(nil), ptr(leafNode{5}), ptr(ptr(leafNode{6})),
		onePtr{ptr(7)}, onePtr{}, oneMap{map[string]int{"a": 1}}, oneMap{}, onePtrIn{onePtr{ptr(8)}},
		padded{P: ptr(9)}, [1]*int{ptr(10)}, [1]*int{}, [1]onePtr{{ptr(11)}}, [1]map[string]int{{"b": 2}}, [2]*int{ptr(1), nil},
		anyBox{onePtr{ptr(12)}}, anyBox{anyBox{(*int)(nil)}}, fmt.Stringer(word("w")),
		selfSlice{{}, nil, {{}}}, selfMap{"a": {"b": nil}},
		json.RawMessage(`{"a":1}`), json.RawMessage{}, json.RawMessage(nil), json.Number("12"),
		wide{
			B: true, S: "s", F: []float32{1, 2, 3}, N: [][]int{{1, 2}, nil}, M: map[string][]int{"k": {4, 5, 6}},
			MI: map[int]*leafNode{1: {1}, 2: nil}, A: [3]any{1, []int{7, 8}, onePtr{ptr(1)}}, P: ptr(ptr(leafNode{1})),
			I: map[string]any{"z": [1]*leafNode{{3}}}, St: word("st"), R: json.RawMessage(`[1]`), Nu: "3",
		},
		wide{},
	}
}

// Every value copies to an equal value that shares no memory with the source,
// by itself and inside each kind of interface holder.
func TestDeepCopy_EqualAndIsolated(t *testing.T) {
	for i, v := range copyCases() {
		for _, held := range []any{v, []any{v, v}, map[string]any{"k": v}, anyBox{v}, &anyBox{v}, [1]any{v}} {
			t.Run(fmt.Sprintf("%d/%T/in/%T", i, v, held), func(t *testing.T) {
				got, err := DeepCopy(held)
				if err != nil {
					t.Fatal(err)
				}
				runtime.GC() // a word written as the wrong kind fails here
				checkCopy(t, held, got)
			})
		}
		if v == nil {
			continue
		}
		t.Run(fmt.Sprintf("%d/%T/typed", i, v), func(t *testing.T) {
			// CopyWith takes the value by its own type rather than boxed.
			src, dst := reflect.New(reflect.TypeOf(v)), reflect.New(reflect.TypeOf(v))
			src.Elem().Set(reflect.ValueOf(v))
			if err := CopyWith(nil, src.UnsafePointer(), dst.UnsafePointer(), src.Type().Elem()); err != nil {
				t.Fatal(err)
			}
			checkCopy(t, src.Interface(), dst.Interface())
		})
	}
}

func checkCopy(t *testing.T, src, got any) {
	t.Helper()
	if !reflect.DeepEqual(src, got) {
		t.Fatalf("got %#v, want %#v", got, src)
	}
	owned := map[uintptr]string{}
	walkMemory(reflect.ValueOf(src), "src", func(p uintptr, path string) { owned[p] = path })
	walkMemory(reflect.ValueOf(got), "copy", func(p uintptr, path string) {
		if from, ok := owned[p]; ok {
			t.Errorf("%s shares memory with %s", path, from)
		}
	})
}

// walkMemory visits the address of everything mutable or copied that v refers
// to. Zero-size memory is left out, since all of it may have one address.
func walkMemory(v reflect.Value, path string, visit func(uintptr, string)) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			if v.Type().Elem().Size() > 0 {
				visit(v.Pointer(), path)
			}
			walkMemory(v.Elem(), "*"+path, visit)
		}
	case reflect.Interface:
		if !v.IsNil() {
			walkMemory(v.Elem(), path, visit)
		}
	case reflect.Slice:
		if v.Len() > 0 && v.Type().Elem().Size() > 0 {
			visit(v.Pointer(), path)
		}
		fallthrough
	case reflect.Array:
		for i := range v.Len() {
			walkMemory(v.Index(i), fmt.Sprintf("%s[%d]", path, i), visit)
		}
	case reflect.Map:
		if !v.IsNil() {
			visit(v.Pointer(), path)
		}
		for it := v.MapRange(); it.Next(); {
			walkMemory(it.Value(), fmt.Sprintf("%s[%v]", path, it.Key()), visit)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			walkMemory(v.Field(i), path+"."+v.Type().Field(i).Name, visit)
		}
	}
}

func TestDeepCopy_UnsupportedKinds(t *testing.T) {
	for _, v := range []any{
		func() {}, make(chan int), struct{ F func() }{}, struct{ F func() }{func() {}}, struct{ C chan int }{make(chan int)},
		struct {
			_ struct{}
			F func()
		}{},
	} {
		for _, held := range []any{v, []any{v}, map[string]any{"a": v}} {
			if got, err := DeepCopy(held); err == nil {
				t.Errorf("%T holding %T: got %v and no error", held, v, got)
			}
		}
	}
}

// Within one copy a pointer keeps its identity, in interfaces as in fields; a
// slice or map is copied at every occurrence.
func TestDeepCopy_SharedInInterfaces(t *testing.T) {
	p, s, m := &leafNode{7}, []any{1}, map[string]any{"k": 1}
	src := []any{p, []any{p}, onePtrTo{p}, s, s, m, m}
	got, err := DeepCopy(src)
	if err != nil {
		t.Fatal(err)
	}
	checkCopy(t, src, got)

	q := got[0].(*leafNode)
	if got[1].([]any)[0] != any(q) || got[2].(onePtrTo).P != q {
		t.Error("a shared pointer was duplicated")
	}
	got[3].([]any)[0] = "changed"
	got[5].(map[string]any)["k"] = "changed"
	if got[4].([]any)[0] != 1 || got[6].(map[string]any)["k"] != 1 {
		t.Error("two occurrences of a slice or map share the copy")
	}
	q.V = 99
	if p.V != 7 || s[0] != 1 || m["k"] != 1 {
		t.Error("writing the copy changed the source")
	}
	p.V, s[0], m["k"] = 1, 2, 3
	if q.V != 99 || got[4].([]any)[0] != 1 || got[6].(map[string]any)["k"] != 1 {
		t.Error("writing the source changed the copy")
	}
}

type onePtrTo struct{ P *leafNode }

// A slice and a pointer to its holder used to be copied from a stale record of
// the interface slot they were first seen in.
func TestDeepCopy_SharedSliceOfPointers(t *testing.T) {
	s := []any{&leafNode{7}}
	got, err := DeepCopy([]any{s, s})
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if v := got[i].([]any)[0].(*leafNode).V; v != 7 {
			t.Errorf("occurrence %d: got %d, want 7", i, v)
		}
	}
}

// A struct and its first field have one address but are different pointees.
func TestDeepCopy_PointerToFirstField(t *testing.T) {
	type both struct {
		First *int
		Whole *headed
	}
	h := &headed{1, [4]int{1, 2, 3, 4}}
	got, err := DeepCopy(both{&h.V, h})
	if err != nil {
		t.Fatal(err)
	}
	if *got.First != 1 || !reflect.DeepEqual(got.Whole, h) {
		t.Fatalf("got %d, %+v", *got.First, *got.Whole)
	}
}

func TestDeepCopy_ContainerCycles(t *testing.T) {
	// The cycles close over more levels than are searched one by one, too.
	for _, levels := range []int{0, 1, maxOpenScan - 1, maxOpenScan, maxOpenScan + 1, 5000} {
		wrap := func(v any) any {
			for range levels {
				v = []any{v}
			}
			return v
		}
		unwrap := func(v any) any {
			for range levels {
				v = v.([]any)[0]
			}
			return v
		}

		s := make([]any, 2)
		s[0], s[1] = wrap(s), "s"
		gs, err := DeepCopy(s)
		if err != nil {
			t.Fatal(err)
		}
		if back := unwrap(gs[0]).([]any); &back[0] != &gs[0] || &gs[0] == &s[0] || gs[1] != "s" {
			t.Errorf("%d levels: slice cycle not preserved", levels)
		}

		m := map[string]any{"v": "m"}
		m["m"] = wrap(m)
		gm, err := DeepCopy(any(m))
		if err != nil {
			t.Fatal(err)
		}
		gm.(map[string]any)["new"] = true
		if unwrap(gm.(map[string]any)["m"]).(map[string]any)["new"] != true || m["new"] != nil {
			t.Errorf("%d levels: map cycle not preserved", levels)
		}
	}

	self := selfSlice{nil}
	self[0] = self
	if got, err := DeepCopy(self); err != nil || &got[0][0] != &got[0] || &got[0] == &self[0] {
		t.Errorf("typed slice cycle not preserved: %v", err)
	}
	var x any
	x = &x
	got, err := DeepCopy(x)
	if err != nil {
		t.Fatal(err)
	}
	if p := got.(*any); *p != any(p) || p == &x {
		t.Error("pointer to interface cycle not preserved")
	}
}
