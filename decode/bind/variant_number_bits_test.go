package bind

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vbind"
)

type numBitsLeaf struct {
	I []int64     `json:"i"`
	U uint64      `json:"u"`
	F float64     `json:"f"`
	V value.Value `json:"v"`
}

type numBitsHost struct {
	Type string `json:"type"`
	Data any    `json:",embed" vjson:"variant=type"`
}

type numBitsNest struct {
	Host numBitsHost `json:"host"`
}

func init() {
	vbind.DefineVariantCases[numBitsHost, struct {
		_ numBitsLeaf `case:"a"`
		_ numBitsNest `case:"n"`
	}]()
}

// A host inside a case copies its entries from the tape of the host above it,
// and the copy moves the indexes of container words. The word of a number can
// carry the high byte of a container tag and must not be moved.
func TestNestedInlineVariantKeepsNumberBits(t *testing.T) {
	p, err := NewParser[numBitsHost]()
	if err != nil {
		t.Fatal(err)
	}
	for hi := range uint64(256) {
		bits := hi<<56 | 0x0df90bd10d1036
		i, u := int64(bits), bits|1
		f := math.Float64frombits(bits)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			f = 1.5
		}
		num, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		members := fmt.Sprintf(`"i":[%d,%d],"u":%d,"f":%s,"v":[%d,{"k":%d},%s]`, i, i, u, num, i, u, num)
		for _, doc := range []string{
			`{"type":"n","host":{` + members + `,"type":"a"}}`,
			`{"host":{"type":"a",` + members + `},"type":"n"}`,
			`{"host":{"host":{` + members + `,"type":"a"},"type":"n"},"type":"n"}`,
		} {
			var h numBitsHost
			if err := p.Unmarshal([]byte(doc), &h); err != nil {
				t.Fatalf("%s: %v", doc, err)
			}
			for {
				n, ok := h.Data.(numBitsNest)
				if !ok {
					break
				}
				h = n.Host
			}
			got := h.Data.(numBitsLeaf)
			first, second, third := got.V.Index(0), got.V.Index(1), got.V.Index(2)
			a, _ := first.Int()
			member := second.Get("k")
			b, _ := member.Uint()
			c, _ := third.Float()
			if len(got.I) != 2 || got.I[0] != i || got.I[1] != i || got.U != u || got.F != f || a != i || b != u || c != f {
				t.Fatalf("high byte %#x: %s\n got %v %v %v, value %d %d %v", hi, doc, got.I, got.U, got.F, a, b, c)
			}
		}
	}
}
