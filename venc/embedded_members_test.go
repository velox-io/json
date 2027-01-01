package venc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
)

type (
	emIface interface{ emCase() }
	emBody  struct{ X, Y int }
	EmValue struct {
		V value.Value `json:",embed"`
	}
	EmAny struct {
		V any `json:",embed" vjson:"variant=type"`
	}
	EmIface struct {
		V emIface `json:",embed" vjson:"variant=type"`
	}
	EmDeep struct{ *EmValue }
	emPad  struct {
		Pad [70000]byte `json:"-"`
	}
)

func (emBody) emCase() {}

// checkMembers compares v, compact and indented, alone and written by a run nested in Go, with want.
func checkMembers(t *testing.T, name string, v any, want string) {
	t.Helper()
	if !json.Valid([]byte(want)) {
		t.Fatalf("%s: bad want %s", name, want)
	}
	inMap := reflect.MakeMap(reflect.MapOf(reflect.TypeFor[int](), reflect.TypeOf(v)))
	inMap.SetMapIndex(reflect.ValueOf(1), reflect.ValueOf(v))
	for _, c := range []struct {
		pos, want string
		value     any
	}{
		{"root", want, v},
		{"any", `[` + want + `]`, []any{v}},
		{"map", `{"1":` + want + `}`, inMap.Interface()},
	} {
		got, err := Marshal(c.value)
		if err != nil || string(got) != c.want {
			t.Errorf("%s, %s: %v\n got %.300s\nwant %.300s", name, c.pos, err, got, c.want)
		}
		var indented bytes.Buffer
		_ = json.Indent(&indented, []byte(c.want), ">", " ")
		got, err = MarshalIndent(c.value, ">", " ")
		if err != nil || !bytes.Equal(got, indented.Bytes()) {
			t.Errorf("%s, %s, indented: %v\n got %.300q\nwant %.300q", name, c.pos, err, got, indented.Bytes())
		}
	}
}

// The members of a value.Value or variant that the plan cannot address, behind
// an embedded pointer or past offset 65535, join the object around them.
func TestMarshal_EmbeddedMembersOutOfPlan(t *testing.T) {
	vals := []struct {
		src, members string
	}{{`{"a":1,"b":[2,{}]}`, `"a":1,"b":[2,{}]`}, {`{}`, ``}, {``, ``}}
	bodies := []struct {
		v       emIface
		members string
	}{{emBody{1, 2}, `"X":1,"Y":2`}, {&emBody{3, 4}, `"X":3,"Y":4`}, {(*emBody)(nil), ``}, {nil, ``}}

	join := func(parts ...string) string {
		out := ""
		for _, p := range parts {
			if p != "" && out != "" {
				out += ","
			}
			out += p
		}
		return "{" + out + "}"
	}
	each := func(kind string, field any, members string) {
		t.Helper()
		// field is promoted or placed first, in the middle, last and alone.
		pad := emPad{}
		name := func(s string) string { return fmt.Sprintf("%s %q %s", kind, members, s) }
		switch f := field.(type) {
		case value.Value:
			p := &EmValue{f}
			checkMembers(t, name("first"), struct {
				*EmValue
				Z int
			}{p, 9}, join(members, `"Z":9`))
			checkMembers(t, name("middle"), struct {
				A int
				*EmValue
				Z int
			}{8, p, 9}, join(`"A":8`, members, `"Z":9`))
			checkMembers(t, name("last"), struct {
				A int
				*EmValue
			}{8, p}, join(`"A":8`, members))
			if members != "" {
				checkMembers(t, name("alone"), struct{ *EmValue }{p}, join(members))
			}
			checkMembers(t, name("two hops"), struct {
				*EmDeep
				Z int
			}{&EmDeep{p}, 9}, join(members, `"Z":9`))
			checkMembers(t, name("nested"), struct {
				A int
				N struct {
					B int
					*EmValue
				}
			}{8, struct {
				B int
				*EmValue
			}{7, p}}, `{"A":8,"N":`+join(`"B":7`, members)+`}`)
			checkMembers(t, name("far"), struct {
				A int
				N struct {
					Pad emPad       `json:"-"`
					V   value.Value `json:",embed"`
					Z   int
				}
			}{8, struct {
				Pad emPad       `json:"-"`
				V   value.Value `json:",embed"`
				Z   int
			}{pad, f, 9}}, `{"A":8,"N":`+join(members, `"Z":9`)+`}`)
		case emIface:
			anyField := any(f)
			checkMembers(t, name("first"), struct {
				*EmAny
				Z int
			}{&EmAny{anyField}, 9}, join(members, `"Z":9`))
			checkMembers(t, name("interface"), struct {
				A int
				*EmIface
				Z int
			}{8, &EmIface{f}, 9}, join(`"A":8`, members, `"Z":9`))
			checkMembers(t, name("last"), struct {
				A int
				*EmAny
			}{8, &EmAny{anyField}}, join(`"A":8`, members))
			checkMembers(t, name("far"), struct {
				A int
				N struct {
					Pad emPad   `json:"-"`
					V   emIface `json:",embed" vjson:"variant=type"`
					Z   int
				}
			}{8, struct {
				Pad emPad   `json:"-"`
				V   emIface `json:",embed" vjson:"variant=type"`
				Z   int
			}{pad, f, 9}}, `{"A":8,"N":`+join(members, `"Z":9`)+`}`)
		}
	}
	for _, c := range vals {
		var v value.Value
		if c.src != "" {
			v = parseValue(t, c.src)
		}
		each("value", v, c.members)
	}
	for _, c := range bodies {
		if c.v == nil {
			checkMembers(t, "nil variant", struct {
				*EmAny
				Z int
			}{&EmAny{}, 9}, `{"Z":9}`)
			continue
		}
		each("variant", c.v, c.members)
	}
	checkMembers(t, "nil pointer", struct {
		A int
		*EmValue
		Z int
	}{A: 8, Z: 9}, `{"A":8,"Z":9}`)
}

type (
	emHook   struct{ N int }
	emStream struct {
		H emHook
		S stream.Stream[int]
		O stream.Stream[int] `json:",omitempty"`
		U stream.Stream[int] `json:",omitempty"`
		Z int
	}
	emCopied struct {
		H emHook
		V value.Value `json:",embed"`
		Z int
	}
	emCopiedFirst struct {
		V value.Value `json:",embed"`
		H emHook
	}
	emCopiedVariant struct {
		H emHook
		V any `json:",embed" vjson:"variant=type"`
		Z int
	}
	emCopiedPtr struct {
		H emHook
		*EmValue
		*EmAny2
		N struct {
			B int
			*EmBody2
		}
	}
	EmAny2 struct {
		W any `json:",embed" vjson:"variant=type"`
	}
	EmBody2  struct{ C int }
	emNested struct {
		V any `json:",embed" vjson:"variant=type"`
	}
)

func (h *emHook) MarshalJSON() ([]byte, error) { return fmt.Append(nil, h.N), nil }

// A variant case with a pointer-receiver method is copied and written in Go.
// Its own embedded values, variants and streams come out as in the plan.
func TestMarshal_CopiedCaseMembers(t *testing.T) {
	v := parseValue(t, `{"a":1,"b":[2]}`)
	st := emStream{H: emHook{5}, Z: 6}
	st.S.OnWrite(func(sink stream.Sink[int]) error {
		for i := range 2 {
			if err := sink.Encode(&i); err != nil {
				return err
			}
		}
		return nil
	})
	st.O.OnWrite(func(stream.Sink[int]) error { return nil })
	ptrs := emCopiedPtr{H: emHook{5}, EmValue: &EmValue{v}, EmAny2: &EmAny2{emBody{1, 2}}}
	ptrs.N.B, ptrs.N.EmBody2 = 3, &EmBody2{4}
	for _, c := range []struct {
		name  string
		value any
		want  string
	}{
		{"value", emCopied{emHook{5}, v, 6}, `"H":5,"a":1,"b":[2],"Z":6`},
		{"zero value", emCopied{H: emHook{5}, Z: 6}, `"H":5,"Z":6`},
		{"value first", emCopiedFirst{v, emHook{5}}, `"a":1,"b":[2],"H":5`},
		{"variant", emCopiedVariant{emHook{5}, emBody{1, 2}, 6}, `"H":5,"X":1,"Y":2,"Z":6`},
		{"nil variant", emCopiedVariant{H: emHook{5}, Z: 6}, `"H":5,"Z":6`},
		{"copied in copied", emCopiedVariant{emHook{5}, emCopied{emHook{7}, v, 8}, 6}, `"H":5,"H":7,"a":1,"b":[2],"Z":8,"Z":6`},
		{"copied in plan", emNested{emCopied{emHook{5}, v, 6}}, `"H":5,"a":1,"b":[2],"Z":6`},
		{"pointers", ptrs, `"H":5,"a":1,"b":[2],"X":1,"Y":2,"N":{"B":3,"C":4}`},
		{"stream", st, `"H":5,"S":[0,1],"Z":6`},
	} {
		checkMembers(t, c.name+", first", struct {
			V any `json:",embed" vjson:"variant=type"`
			E int
		}{c.value, 9}, `{`+c.want+`,"E":9}`)
		checkMembers(t, c.name+", last", struct {
			A int
			V any `json:",embed" vjson:"variant=type"`
		}{8, c.value}, `{"A":8,`+c.want+`}`)
	}
}

// Variant cases that lead back to themselves end in an error.
func TestMarshal_CopiedCaseCycle(t *testing.T) {
	loop := &EmAny2{}
	loop.W = emCopiedVariant{V: loop}
	alone := emCopiedVariant{}
	box := &EmAny{}
	box.V = struct {
		H emHook
		*EmAny
	}{EmAny: box}
	alone.V = box
	for _, v := range []any{loop, box, &alone} {
		if got, err := Marshal(v); err == nil {
			t.Errorf("%T: no error, %d bytes", v, len(got))
		}
	}
}

// Values too deep for the native walk are written in Go, which must not repeat
// the line break the VM wrote with the opening brace.
func TestMarshal_DeepEmbeddedValue(t *testing.T) {
	for _, n := range []int{1, 7, 8, 9, 40} {
		src := valueDepthDocs(n)["pairs"]
		v, members := parseValue(t, src), src[1:len(src)-1]
		checkMembers(t, fmt.Sprint("first, ", n), struct {
			V value.Value `json:",embed"`
			Z int
		}{v, 9}, `{`+members+`,"Z":9}`)
		checkMembers(t, fmt.Sprint("alone, ", n), struct {
			V value.Value `json:",embed"`
		}{v}, `{`+members+`}`)
		checkMembers(t, fmt.Sprint("last, ", n), struct {
			A int
			V value.Value `json:",embed"`
		}{8, v}, `{"A":8,`+members+`}`)
		checkMembers(t, fmt.Sprint("in a case, ", n), struct {
			V any `json:",embed" vjson:"variant=type"`
			Z int
		}{EmValue{v}, 9}, `{`+members+`,"Z":9}`)
	}
}
