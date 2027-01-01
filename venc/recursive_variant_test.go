package venc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

type (
	rvHost struct {
		A int
		V any `json:",embed" vjson:"variant=type"`
		Z int
	}
	rvInner struct {
		V any `json:",embed" vjson:"variant=type"`
	}
	rvBase struct {
		B    int
		Peer *rvNode
	}
	// rvNode reaches itself in every way a plan can call a struct.
	rvNode struct {
		X int
		rvBase
		Next   *rvNode
		Skip   *rvNode `json:",omitempty"`
		Twice  **rvNode
		Kids   []rvNode
		Ptrs   []*rvNode
		Pair   *[2]rvNode
		Map    map[string]rvNode
		ByID   map[int]*rvNode
		Any    any
		Other  rvOther
		Inline struct{ Back *rvNode }
		End    int
	}
	rvOther struct {
		Node *rvNode
		Self []rvOther
	}
	// rvFirst has the recursive field first and nothing else.
	rvFirst struct{ F *rvFirst }
)

func rvTree(n int) rvNode {
	v := rvNode{X: n, End: -n}
	if n == 0 {
		return v
	}
	c, d := rvTree(n-1), rvTree(0)
	p := &d
	v.Peer, v.Next, v.Skip, v.Twice = &d, &c, &d, &p
	v.Kids, v.Ptrs, v.Pair = []rvNode{d, c}, []*rvNode{nil, &d}, &[2]rvNode{d, d}
	v.Map, v.ByID, v.Any = map[string]rvNode{"k": c}, map[int]*rvNode{1: &d}, &d
	v.Other = rvOther{&d, []rvOther{{&d, nil}, {}}}
	v.Inline.Back = &d
	return v
}

// A recursive struct in an inline variant field writes its fields into the
// host object, and every value of the same type below it as an object.
func TestMarshal_RecursiveVariant(t *testing.T) {
	first := rvFirst{&rvFirst{&rvFirst{}}}
	levels := 4
	if gcStressBuild {
		levels = 3
	}
	for n := range levels {
		node := rvTree(n)
		for name, c := range map[string]any{"value": node, "pointer": &node, "other": node.Other, "first": first} {
			body, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			want := `{"A":1,` + string(body[1:len(body)-1]) + `,"Z":2}`
			for pos, h := range map[string]any{
				"host":    &rvHost{1, c, 2},
				"nested":  &rvHost{1, &rvInner{c}, 2},
				"any":     &[]any{rvHost{1, c, 2}},
				"map":     &map[string]rvHost{"k": {1, c, 2}},
				"goMap":   &map[int]rvHost{1: {1, c, 2}},
				"hostTwo": &[]rvHost{{1, c, 2}, {1, c, 2}},
			} {
				want := want
				switch pos {
				case "any":
					want = "[" + want + "]"
				case "map":
					want = `{"k":` + want + `}`
				case "goMap":
					want = `{"1":` + want + `}`
				case "hostTwo":
					want = "[" + want + "," + want + "]"
				}
				what := fmt.Sprintf("%s, %d levels, %s", name, n, pos)
				got, err := Marshal(h)
				if err != nil || string(got) != want {
					t.Errorf("%s: %v\n got %.300s\nwant %.300s", what, err, got, want)
				}
				var indented bytes.Buffer
				_ = json.Indent(&indented, []byte(want), ">", " ")
				got, err = MarshalIndent(h, ">", " ")
				if err != nil || !bytes.Equal(got, indented.Bytes()) {
					t.Errorf("%s, indented: %v\n got %.300q\nwant %.300q", what, err, got, indented.Bytes())
				}
			}
		}
	}
}
