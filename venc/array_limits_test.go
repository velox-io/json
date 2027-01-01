package venc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime/debug"
	"testing"
)

type (
	limNamedByte byte
	limText      struct{ V int }
	// limHook writes what its kind would: encoding/json calls the method only
	// for an addressable value, Velox for a copy of any other too.
	limHook int
	limHost struct {
		A int
		V any `json:",embed" vjson:"variant=type"`
	}
)

func (v limText) MarshalText() ([]byte, error)  { return fmt.Append(nil, "t", v.V), nil }
func (v *limHook) MarshalJSON() ([]byte, error) { return fmt.Append(nil, int(*v)), nil }

// limitArray returns an array of n elements with the first, the last and the
// one after a 16-bit wrap set apart, or all zero.
func limitArray(elem any, n int, zero bool) reflect.Value {
	ev := reflect.ValueOf(elem)
	a := reflect.New(reflect.ArrayOf(n, ev.Type())).Elem()
	if !zero {
		for _, i := range []int{0, 1, n % (1 << 16), n / 2, n - 1} {
			if 0 <= i && i < n {
				a.Index(i).Set(ev)
			}
		}
	}
	return a
}

// limitPositions puts a in every place a plan can meet an array.
func limitPositions(a reflect.Value) map[string]any {
	field := func(name, tag string) reflect.StructField {
		return reflect.StructField{Name: name, Type: a.Type(), Tag: reflect.StructTag(tag)}
	}
	intField := func(name string) reflect.StructField {
		return reflect.StructField{Name: name, Type: reflect.TypeFor[int]()}
	}
	omitEmpty := `json:",omitempty"`
	if a.Len() == 0 {
		omitEmpty = "" // encoding/json omits the field, Velox writes []
	}
	strct := reflect.New(reflect.StructOf([]reflect.StructField{
		field("A", ""), intField("B"), field("C", omitEmpty), field("D", `json:",omitzero"`), intField("Z"),
	})).Elem()
	for _, i := range []int{0, 2, 3} {
		strct.Field(i).Set(a)
	}
	slice := reflect.MakeSlice(reflect.SliceOf(a.Type()), 2, 2)
	slice.Index(1).Set(a)
	m := reflect.MakeMap(reflect.MapOf(reflect.TypeFor[string](), a.Type()))
	m.SetMapIndex(reflect.ValueOf("k"), a)
	outer := reflect.New(reflect.ArrayOf(2, a.Type())).Elem()
	outer.Index(0).Set(a)
	return map[string]any{
		"root":   a.Addr().Interface(),
		"boxed":  a.Interface(),
		"field":  strct.Addr().Interface(),
		"any":    &struct{ A, B, C any }{1, a.Interface(), a.Addr().Interface()},
		"slice":  slice.Interface(),
		"map":    m.Interface(),
		"arrays": outer.Addr().Interface(),
	}
}

// An array encodes in full whatever its length and element size are.
func TestMarshal_ArrayLimits(t *testing.T) {
	one := 7
	elems := []any{
		7, int64(-7), 1.5, "s", uint8(9), limNamedByte(9), true, uint16(300),
		struct{}{}, [0]int{}, [2]int{1, 2}, struct{ X, Y int }{1, 2}, &one, []int{1}, map[string]int{"k": 1},
		limText{3}, limHook(4), json.RawMessage(`1`), json.Number("12"),
	}
	check := func(what string, v any, indent bool) {
		t.Helper()
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Marshal(v)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %v, %d bytes, want %d: %.80s", what, err, len(got), len(want), got)
		}
		if !indent {
			return
		}
		want, _ = json.MarshalIndent(v, ">", " ")
		got, err = MarshalIndent(v, ">", " ")
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s, indented: %v, %d bytes, want %d: %.80s", what, err, len(got), len(want), got)
		}
	}
	// The native VM breaks the line inside an empty struct, so struct{} is
	// compared in compact form alone.
	for i, elem := range elems {
		for _, n := range []int{0, 1, 255, 256, 257, math.MaxUint16, math.MaxUint16 + 1, math.MaxUint16 + 2} {
			for _, zero := range []bool{false, true} {
				if zero && n > 1 && n != math.MaxUint16+1 {
					continue
				}
				if gcStressBuild && n > 3 && i > 0 {
					continue // some kinds enter the VM, and so collect, once an element
				}
				a := limitArray(elem, n, zero)
				for pos, v := range limitPositions(a) {
					if (n > 1000 && i > 1 || gcStressBuild) && pos != "field" {
						continue // one position tells the element kinds apart
					}
					check(fmt.Sprintf("%s of %v, zero %v", pos, a.Type(), zero), v, n < 1000 && reflect.TypeOf(elem).Size() > 0)
				}
			}
		}
	}
	check("indented", limitArray(7, math.MaxUint16+1, false).Addr().Interface(), true)
	check("two wraps", limitArray(7, 2<<16+1, false).Addr().Interface(), false)
	// Elements of more than 65535 bytes, below and above the array limit.
	check("wide elements", &[3][math.MaxUint16 + 2]bool{{true}, {}, {2: true}}, true)
	check("wide structs", &[2]struct {
		X int
		A [70000]uint8
		Y int
	}{{X: 1, Y: 2}, {X: 3, Y: 4}}, true)
}

func TestMarshal_ArrayLimitsVariant(t *testing.T) {
	type body struct {
		L [math.MaxUint16 + 1]int
		Z int
	}
	var b body
	b.L[math.MaxUint16], b.Z = 5, 6
	want, err := json.Marshal(struct {
		A int
		body
	}{1, b})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{b, &b} {
		got, err := Marshal(&limHost{1, v})
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%T: %v, %d bytes, want %d: %.80s", v, err, len(got), len(want), got)
		}
	}
}

// limStack is an element without bytes whose method records its caller.
type limStack struct{}

var limCaller []byte

func (limStack) MarshalJSON() ([]byte, error) {
	limCaller = debug.Stack()
	return nil, errors.New("stop")
}

// A frame counts elements in an int32, so the Go loop takes a longer slice.
// Writing one takes minutes; the first element shows which loop runs.
func TestMarshal_LongSlice(t *testing.T) {
	const goLoop = "encodeElems"
	for _, c := range []struct {
		n    int
		want bool
	}{{math.MaxInt32, false}, {math.MaxInt32 + 1, true}, {1<<32 + 1, true}} {
		s := make([]limStack, c.n)
		for _, v := range []any{&s, &struct {
			A int
			S []limStack
		}{1, s}, []any{s}} {
			limCaller = nil
			if err := NewEncoder(io.Discard).Encode(v); err == nil || len(limCaller) == 0 {
				t.Fatalf("%T of %d elements: %v", v, c.n, err)
			}
			if got := bytes.Contains(limCaller, []byte(goLoop)); got != c.want {
				t.Errorf("%T of %d elements: Go loop %v, want %v", v, c.n, got, c.want)
			}
		}
	}
}
