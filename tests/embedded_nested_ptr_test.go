package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	vjson "github.com/velox-io/json"
)

// Embedded pointers inside named structs. The encoder inlines a named struct
// into the plan of the struct around it, so the pointers of a promoted field
// must be found at the inner struct, not at the start of the outer one.
type (
	NpLeaf struct {
		C int
		S string `json:",omitempty"`
		O int    `json:",omitzero"`
		Q int    `json:",string"`
		L []int
	}
	NpMid struct {
		M int
		*NpLeaf
	}
	NpTop struct {
		T int
		*NpMid
	}
	npPlain struct {
		B int
		NpTop
	}
	npInner struct {
		B int
		*NpLeaf
	}
	npDeep struct {
		B int
		I struct {
			D int
			*NpTop
		}
	}
	npFar struct {
		Pad [70000]byte `json:"-"`
		B   int
		*NpLeaf
	}
	npRec struct {
		A    int
		N    npInner
		Next *npRec
		Kids []npRec
	}
	npOuter struct {
		A int
		N npInner
		D npDeep
		P npPlain
		Z int
	}
)

// npShapes returns values whose integers are all set, so that a pointer read
// from the wrong place is an integer. Bit i of nils drops the i-th pointer.
func npShapes(nils int) []any {
	n := 100
	next := func() int { n++; return n }
	leaf := func(bit int) *NpLeaf {
		if nils>>bit&1 != 0 {
			return nil
		}
		return &NpLeaf{C: next(), S: "s", O: next(), Q: next(), L: []int{next()}}
	}
	mid := func(bit int) *NpMid {
		if nils>>bit&1 != 0 {
			return nil
		}
		return &NpMid{next(), leaf(bit + 1)}
	}
	top := func(bit int) *NpTop {
		if nils>>bit&1 != 0 {
			return nil
		}
		return &NpTop{next(), mid(bit + 1)}
	}
	inner := func() npInner { return npInner{next(), leaf(0)} }
	deep := func() npDeep {
		d := npDeep{B: next()}
		d.I.D, d.I.NpTop = next(), top(0)
		return d
	}
	plain := func() npPlain { return npPlain{next(), NpTop{next(), mid(0)}} }
	outer := func() npOuter { return npOuter{next(), inner(), deep(), plain(), next()} }
	rec := func(next *npRec, kids ...npRec) npRec { return npRec{n, inner(), next, kids} }
	r := rec(nil)
	o := outer()
	return []any{
		&o,
		&[]npOuter{outer(), outer()},
		&[2]npOuter{outer(), outer()},
		&map[string]npOuter{"k": outer()},
		&map[int]npOuter{1: outer()},
		&struct {
			A int
			P *npOuter
			I any
			J any
		}{next(), &o, outer(), &o},
		&struct {
			A int
			E struct {
				B int
				S [2]npDeep
			}
			npDeep
		}{A: next(), npDeep: deep()},
		&npRec{next(), inner(), &r, []npRec{rec(&r), rec(nil, r)}},
		&struct {
			A int
			F npFar
		}{next(), npFar{B: next(), NpLeaf: leaf(0)}},
	}
}

func TestEmbeddedPointerInNamedStruct(t *testing.T) {
	for nils := range 8 {
		for i, v := range npShapes(nils) {
			name := fmt.Sprintf("shape %d, nils %03b", i, nils)
			want, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			got, err := vjson.Marshal(v)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: %v\n got %.400s\nwant %.400s", name, err, got, want)
			}
			wantIndent, _ := json.MarshalIndent(v, ">", "  ")
			got, err = vjson.MarshalIndent(v, ">", "  ")
			if err != nil || !bytes.Equal(got, wantIndent) {
				t.Errorf("%s: indented: %v\n got %.400s\nwant %.400s", name, err, got, wantIndent)
			}
			decodeParity(t, name, string(want), func() any { return reflect.New(reflect.TypeOf(v).Elem()).Interface() })

			cp, err := vjson.DeepCopy(v)
			if err != nil || !reflect.DeepEqual(cp, v) {
				t.Errorf("%s: DeepCopy differs: %v", name, err)
			}
		}
	}
}

type (
	npHost struct {
		A int
		V any `json:",embed" vjson:"variant=type"`
	}
)

// The plan of a variant case takes the same base as the fields above.
func TestEmbeddedPointerInVariantCase(t *testing.T) {
	check := func(name string, v any, want string) {
		t.Helper()
		got, err := vjson.Marshal(v)
		if err != nil || string(got) != want {
			t.Errorf("%s: %v\n got %.400s\nwant %.400s", name, err, got, want)
		}
	}
	for nils := range 8 {
		o := *npShapes(nils)[0].(*npOuter)
		body, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		// The case's own A is a second member of that name.
		unfolded := `{"A":1,` + string(body[1:])
		check("value case", &npHost{1, o}, unfolded)
		check("pointer case", &npHost{1, &o}, unfolded)
	}
}
