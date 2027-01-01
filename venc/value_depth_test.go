package venc

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vopt"
)

// valueDepthDocs nests n pairs of an object and an array in the ways that
// tell a wrong container kind apart: members and elements on both sides of
// the deep part, several containers at the deepest level, and empty ones.
func valueDepthDocs(n int) map[string]string {
	wrap := func(open, core, end string) string {
		return strings.Repeat(open, n) + core + strings.Repeat(end, n)
	}
	return map[string]string{
		"pairs":    wrap(`{"a":1,"k":[`, `{"a":1,"b":2}`, `],"b":2}`),
		"siblings": wrap(`{"k":[0,`, `{"a":[1,2]},[{"b":3},4],{},[],"s"`, `,{"c":[5]},6],"b":{"d":7}}`),
		"objects":  wrap(`{"a":"x","k":`, `{}`, `,"b":null}`),
		"first":    wrap(`{"k":[`, `[]`, `,1.5],"b":true}`),
		"arrays":   `{"k":` + wrap(`[1,`, `{"a":1,"b":[2,3]}`, `,2]`) + `}`,
	}
}

// The compact walk of a value.Value stays correct past the 16 containers its
// kindstack holds, in every position and wherever a full window stops it.
func TestMarshal_ValueDepth(t *testing.T) {
	step := 7
	if gcStressBuild {
		step = 97
	}
	for n := 1; n <= 40; n++ {
		if gcStressBuild && n != 8 && n != 9 {
			continue
		}
		for name, src := range valueDepthDocs(n) {
			v := parseValue(t, src)
			members := src[1 : len(src)-1]
			cases := []struct {
				pos   string
				value any
				want  string
			}{
				{"root", &v, src},
				{"field", &struct {
					A int
					V value.Value
					Z int
				}{1, v, 2}, `{"A":1,"V":` + src + `,"Z":2}`},
				{"any", &struct{ A, V, Z any }{1, v, 2}, `{"A":1,"V":` + src + `,"Z":2}`},
				{"slice", &[]value.Value{v, v}, `[` + src + `,` + src + `]`},
				{"map", &map[string]value.Value{"m": v}, `{"m":` + src + `}`},
				{"spreadFirst", &struct {
					V value.Value `json:",embed"`
					Z int
				}{v, 2}, `{` + members + `,"Z":2}`},
				{"spreadLast", &struct {
					A int
					V value.Value `json:",embed"`
				}{1, v}, `{"A":1,` + members + `}`},
			}
			for _, c := range cases {
				check := func(what string, got []byte, err error) {
					t.Helper()
					if err != nil || string(got) != c.want {
						t.Fatalf("%s, %d levels, %s, %s: %v\n got %s\nwant %s", name, n, c.pos, what, err, got, c.want)
					}
				}
				got, err := Marshal(c.value)
				check("Marshal", got, err)
				got, err = Marshal(c.value, vopt.EscapeHTML(true))
				check("compact VM", got, err)
				var out bytes.Buffer
				err = NewEncoder(&out).Encode(c.value)
				check("Encoder", bytes.TrimSuffix(out.Bytes(), []byte("\n")), err)
				if n%8 != 0 {
					continue
				}
				for size := 1; size <= len(c.want)+vjWindowSlack; size += step {
					got, err := Marshal(c.value, vopt.BufSize(size))
					check(fmt.Sprintf("buffer of %d", size), got, err)
				}
			}
		}
	}
}
