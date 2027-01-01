package venc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/velox-io/json/stream"
)

type (
	selfSlice  []selfSlice
	selfMap    map[string]selfMap
	selfIntMap map[int]selfIntMap
	selfPtr    *selfPtr
	selfPtrs   []*selfPtrs
	selfArray  [1]*selfArray
	mutualA    []mutualB
	mutualB    []mutualA
	mixedA     map[string]mixedB
	mixedB     []*mixedA
	selfHook   []selfHook
	selfText   map[string]selfText

	selfFields struct {
		Name string
		S    selfSlice `json:",omitempty"`
		M    selfMap   `json:",omitempty"`
		P    selfPtr   `json:",omitempty"`
		R    selfArray
		Q    []selfPtrs
		D    map[string]selfSlice
		Tail int
	}
	selfQuoted struct {
		P selfPtr   `json:",string"` //nolint:staticcheck // the option must be ignored
		S selfSlice `json:",string"` //nolint:staticcheck // the option must be ignored
	}
)

func (h selfHook) MarshalJSON() ([]byte, error) { return []byte(fmt.Sprint(len(h))), nil }
func (h selfText) MarshalText() ([]byte, error) { return fmt.Append(nil, len(h)), nil }

func nestSelf(n int) selfSlice {
	var s selfSlice
	for range n {
		s = selfSlice{s}
	}
	return s
}

func nestSelfMap(n int) selfMap {
	var m selfMap
	for range n {
		m = selfMap{"k": m}
	}
	return m
}

func nestSelfPtr(n int) selfPtr {
	var p selfPtr
	for range n {
		q := p
		p = &q
	}
	return p
}

func TestMarshal_SelfNestedCycle(t *testing.T) {
	testCycles(t, map[string]cycleShape{
		"selfSlice":  {make: func() any { s := selfSlice{nil}; s[0] = s; return s }},
		"selfMap":    {make: func() any { m := selfMap{}; m["m"] = m; return m }},
		"selfIntMap": {make: func() any { m := selfIntMap{}; m[1] = m; return m }},
		"selfPtr":    {make: func() any { var p selfPtr; p = &p; return p }, stdOverflows: true},
		"selfQuoted": {make: func() any { var p selfPtr; p = &p; return &selfQuoted{P: p} }, stdOverflows: true},
		"selfPtrs":   {make: func() any { s := selfPtrs{nil}; s[0] = &s; return s }},
		"selfArray":  {make: func() any { a := &selfArray{}; a[0] = a; return a }},
		"mutual":     {make: func() any { b := mutualB{nil}; b[0] = mutualA{b}; return b }},
		"mixed":      {make: func() any { a := mixedA{}; a["a"] = mixedB{&a}; return a }},
		"selfField":  {make: func() any { s := selfSlice{nil}; s[0] = s; return &selfFields{S: s} }},
	})
	self := selfSlice{nil}
	self[0] = self
	var cycle *UnsupportedValueError
	if _, err := Marshal(self); !errors.As(err, &cycle) {
		t.Errorf("got error %v, want a cycle", err)
	}
}

func TestMarshal_SelfNestedDeep(t *testing.T) {
	testDeepAcyclic(t, map[string]func(int) any{
		"selfSlice": func(n int) any { return nestSelf(n) },
		"selfMap":   func(n int) any { return nestSelfMap(n) },
		"selfPtr":   func(n int) any { return nestSelfPtr(n) },
	}, true)
}

// Stream elements of such a type run its plan directly.
func TestMarshal_StreamOfSelfNested(t *testing.T) {
	elems := []selfSlice{{}, nil, {{}, {nil}}}
	st := new(stream.Stream[selfSlice])
	st.OnWrite(func(sink stream.Sink[selfSlice]) error {
		for i := range elems {
			if err := sink.Encode(&elems[i]); err != nil {
				return err
			}
		}
		return nil
	})
	for _, step := range []string{"\t", " \t"} {
		want, _ := json.MarshalIndent(elems, "", step)
		if got, err := MarshalIndent(st, "", step); err != nil || !bytes.Equal(got, want) {
			t.Errorf("indent %q: got %s, %v, want %s", step, got, err, want)
		}
	}
}

// Types nested in themselves without a struct have no finite plan; compiling
// one used to overflow the stack for any value of the type.
func TestMarshal_SelfNestedTypes(t *testing.T) {
	var np selfPtr
	inner := selfPtrs{}
	arr := &selfArray{}
	text := map[string]selfText{"a": {"x": nil}}
	values := []any{
		selfSlice(nil), selfSlice{}, selfSlice{{}, nil, {{}, {}}},
		selfMap(nil), selfMap{}, selfMap{"a": {"b": nil}},
		selfIntMap{1: {}}, selfIntMap{1: {2: nil}},
		np, selfPtr(&np), nestSelfPtr(3),
		selfPtrs{}, selfPtrs{nil, &inner, {nil}},
		selfArray{}, &selfArray{arr}, [2]selfArray{{arr}},
		mutualA{{}, nil, {{}}}, mutualB{{{}}},
		mixedA{"a": {nil, {"b": nil}}},
		selfHook{{}, {}}, []selfHook{{}, {nil}}, map[string]selfHook{"a": nil},
		text, selfText{"a": {}},
		[][]selfSlice{{{}}, {{nil}}},
		map[string][]selfMap{"a": {{"b": {}}}},
		selfQuoted{}, selfQuoted{P: nestSelfPtr(3), S: selfSlice{{}}},
		selfFields{}, &selfFields{Name: "n", S: selfSlice{{}}, M: selfMap{"a": {}}, P: &np, R: selfArray{arr}, Q: []selfPtrs{{nil}}, D: map[string]selfSlice{"d": {nil}}, Tail: 7},
		[]selfFields{{S: selfSlice{}}, {M: selfMap{"x": nil}}},
	}
	for _, v := range values {
		// Each holder reaches the type by another path into its plan.
		p := reflect.New(reflect.TypeOf(v))
		p.Elem().Set(reflect.ValueOf(v))
		slice := reflect.MakeSlice(reflect.SliceOf(p.Elem().Type()), 2, 2)
		slice.Index(1).Set(p.Elem())
		field := reflect.New(reflect.StructOf([]reflect.StructField{
			{Name: "A", Type: reflect.TypeFor[int]()},
			{Name: "V", Type: p.Elem().Type()},
			{Name: "Z", Type: p.Elem().Type(), Tag: `json:"z,omitempty"`},
		}))
		field.Elem().Field(1).Set(p.Elem())
		field.Elem().Field(2).Set(p.Elem())
		for _, holder := range []any{v, p.Interface(), slice.Interface(), field.Interface(), nestBox{v}, []any{v}} {
			want, err := json.Marshal(holder)
			if err != nil {
				t.Fatalf("%T: encoding/json: %v", holder, err)
			}
			got, err := Marshal(holder)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%T: got %s, %v, want %s", holder, got, err, want)
			}
			// A tab is indented natively, a two-character mix by the Go engine.
			for _, step := range []string{"\t", " \t"} {
				want, _ := json.MarshalIndent(holder, "", step)
				if got, err := MarshalIndent(holder, "", step); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%T: indent %q: got %s, %v, want %s", holder, step, got, err, want)
				}
			}
		}
	}
}
