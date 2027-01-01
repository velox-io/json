package bind

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vbind"
)

// Map values that lead back to their own map. The builder once left them
// without a slot class, see vbind's TestMapValueSlotClassOfRecursiveTypes.

type mvsNode struct {
	B []byte
	N int
	M map[string]mvsNode
}

type mvsVal struct {
	M map[string]mvsVal
	V value.Value
}

var mvsJunk [][]byte

// mvsGC collects while records behind it wait to drain, and reuses what the
// collection freed.
type mvsGC struct{ n int }

func (h *mvsGC) UnmarshalJSON(b []byte) error {
	runtime.GC()
	mvsJunk = nil
	for range 1000 {
		mvsJunk = append(mvsJunk, bytes.Repeat([]byte("#"), 48))
	}
	h.n = len(b)
	return nil
}

type mvsInner struct{ X mvsOuter }
type mvsOuter struct {
	M map[string]mvsInner
	B []byte
	H mvsGC
}

func mvsDecode[T any](t *testing.T, in string, check func(leg string, v *T)) {
	t.Helper()
	p, err := NewParser[T]()
	if err != nil {
		t.Fatal(err)
	}
	for leg, run := range map[string]func(v *T) error{
		"Unmarshal": func(v *T) error { return p.Unmarshal([]byte(in), v) },
		"padded":    func(v *T) error { return p.UnmarshalPadded(Pad([]byte(in)), v) },
		"feed":      func(v *T) error { return p.UnmarshalFeed(strings.NewReader(in), v) },
		"feed/7":    func(v *T) error { return p.UnmarshalFeed(&chunkReader{data: []byte(in), chunk: 7}, v) },
		"Decoder":   func(v *T) error { return NewDecoder(strings.NewReader(in)).Decode(v) },
		"Value": func(v *T) error {
			if p.tt.TapeBindUnsupported != nil {
				return json.Unmarshal([]byte(in), v)
			}
			dv, err := dom.Parse([]byte(strings.ReplaceAll(in, `"aGk="`, `[104,105]`)))
			if err != nil {
				return err
			}
			return p.UnmarshalValue(dv, v)
		},
	} {
		for range 3 {
			v := new(T)
			if err := run(v); err != nil {
				t.Errorf("%T %s: %v", *v, leg, err)
				break
			}
			runtime.GC()
			check(leg, v)
		}
	}
}

func TestMapValueSlotRecursiveDecode(t *testing.T) {
	var b strings.Builder
	for i := range 100 { // more than one region and several slot blocks
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":{"B":"aGk=","N":%d,"M":{"q":{"B":"aGk=","N":7},"z":null,"e":{}}}`, i, i)
	}
	mvsDecode(t, `{"M":{`+b.String()+`}}`, func(leg string, v *mvsNode) {
		if len(v.M) != 100 {
			t.Fatalf("%s: %d entries", leg, len(v.M))
		}
		for i := range 100 {
			e := v.M[fmt.Sprint("k", i)]
			if string(e.B) != "hi" || e.N != i || len(e.M) != 3 || string(e.M["q"].B) != "hi" || e.M["q"].N != 7 ||
				e.M["e"].B != nil || e.M["z"].N != 0 {
				t.Fatalf("%s: k%d = %+v", leg, i, e)
			}
		}
	})
	mvsDecode(t, `{"M":{"a":{"V":[1,{"x":"y"}],"M":{"b":{"V":"s"}}},"n":{}},"V":2}`, func(leg string, v *mvsVal) {
		if s := v.M["a"].V.String() + v.M["a"].M["b"].V.String() + v.V.String(); s != `[1,{"x":"y"}]"s"2` || len(v.M) != 2 {
			t.Errorf("%s: %s, %d entries", leg, s, len(v.M))
		}
	})
}

// The base64 target written after H collected must still be the one the map
// gets, and memory the collection freed must not be written.
func TestMapValueSlotTargetsSurviveGC(t *testing.T) {
	want := strings.Repeat("A", 48)
	b64 := strings.Repeat("QUFB", 16)
	in := fmt.Sprintf(`{"M":{"a":{"X":{"B":%q,"H":1}},"b":{"X":{"H":1,"B":%q}}}}`, b64, b64)
	mvsDecode(t, in, func(leg string, v *mvsOuter) {
		for _, k := range []string{"a", "b"} {
			if got := string(v.M[k].X.B); got != want || v.M[k].X.H.n != 1 {
				t.Errorf("%s: %s.B = %.60q, H = %d", leg, k, got, v.M[k].X.H.n)
			}
		}
	})
}

// A slot class of -1 names the bytes ahead of the slot table. This plants a
// plausible class there and requires the decode to leave it alone.
func TestMapValueSlotStaysInTable(t *testing.T) {
	if !ndec.Available {
		t.Skip("the Go engine checks the slot index")
	}
	p, err := NewParser[mvsNode]()
	if err != nil {
		t.Fatal(err)
	}
	victim := new([16]uint64)
	for i := range victim {
		victim[i] = 0x4141414141414141
	}
	table := make([]vbind.SlotClass, len(p.alloc.Slots)+1)
	copy(table[1:], p.alloc.Slots)
	fake := &table[0]
	fake.Block, fake.ElemSize, fake.Limit = unsafe.Pointer(victim), uint32(unsafe.Sizeof(mvsNode{})), 128
	p.alloc.Slots = table[1:]
	machineOf(p).Alloc.SlotClasses = &table[1]

	var v mvsNode
	if err := p.Unmarshal([]byte(`{"M":{"a":{}}}`), &v); err != nil || len(v.M) != 1 {
		t.Errorf("%v, %d entries", err, len(v.M))
	}
	if fake.Offset != 0 || victim[0] != 0x4141414141414141 {
		t.Errorf("the decode carved from slot_classes[-1]: offset %d, elem_size %d, block word 0 = %#x", fake.Offset, fake.ElemSize, victim[0])
	}
	runtime.KeepAlive(victim)
}
