package bind

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/vbind"
	"github.com/velox-io/json/vopt"
)

// Native stops at a yield and asks again after Go served it. A service that
// changes nothing native tests would repeat forever, so these run in a child
// process that a deadline ends.

func inSubprocessDeadline(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	const env = "VELOX_YIELD_CHILD"
	if os.Getenv(env) == t.Name() {
		f(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+t.Name())
	timer := time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v (killed after a minute means an endless loop)\n%.2000s", err, out)
	}
}

type mapChainIface interface{ mapChain() }

// mapChainHost recurses through a map that only a variant case reaches. The
// interface is not empty, as the any type sizes the buffer for any depth.
type mapChainHost struct {
	T string        `json:"t"`
	V mapChainIface `json:"v" vjson:"variant=t"`
}
type mapChainCase struct {
	N int                    `json:"n"`
	M map[string]mapChainBig `json:"m"`
}
type mapChainBig struct {
	A [200]string  `json:"a"`
	H mapChainHost `json:"h"`
}

func (mapChainCase) mapChain() {}

func init() {
	vbind.DefineVariantCases[mapChainHost, struct {
		_ mapChainCase `case:"a"`
	}]()
}

func mapChainDoc(n int) string {
	return strings.Repeat(`{"t":"a","v":{"m":{"k":{"h":`, n) + `{"t":"end"}` + strings.Repeat(`}}}}`, n)
}

func TestMapBufferCoversVariantCases(t *testing.T) {
	inSubprocessDeadline(t, func(t *testing.T) {
		for _, n := range []int{1, 8, 9, 10, 11, 16, 60} {
			var h mapChainHost
			if err := Unmarshal([]byte(mapChainDoc(n)), &h); err != nil {
				t.Fatalf("%d levels: %v", n, err)
			}
			got := 0
			for at := h; at.V != nil; got++ {
				at = at.V.(mapChainCase).M["k"].H
			}
			if got != n {
				t.Errorf("%d levels bound, want %d", got, n)
			}
		}
	})
}

type mapStaleBig struct {
	A [5000]string `json:"a"`
}
type mapStaleHost struct {
	A map[string]mapStaleBig `json:"a"`
	S struct {
		B map[string]mapStaleBig `json:"b"`
	} `json:"s"`
}

// A parse that fails inside a map leaves its frame behind. The next parse must
// not take that frame for a live map: the buffer holds one such region only.
func TestMapFlushIgnoresStaleFrame(t *testing.T) {
	inSubprocessDeadline(t, func(t *testing.T) {
		p, err := NewParser[mapStaleHost]()
		if err != nil {
			t.Fatal(err)
		}
		var h mapStaleHost
		if err = p.Unmarshal([]byte(`{"s":{"b":{"k":?`), &h); err == nil {
			t.Fatal("no error")
		}
		h = mapStaleHost{}
		if err = p.Unmarshal([]byte(`{"a":{"k":{}},"s":{"b":{"k":{}}}}`), &h); err != nil {
			t.Fatal(err)
		}
		if len(h.A) != 1 || len(h.S.B) != 1 {
			t.Errorf("maps hold %d and %d entries", len(h.A), len(h.S.B))
		}
	})
}

type mapNest struct {
	M map[string]mapNest `json:"m"`
}

// Native never asks twice for a flush that helped. Whatever undersizes the
// buffer, a flush that cannot make room has to end the parse.
func TestMapFlushWithoutProgressFails(t *testing.T) {
	needNativeBinder(t)
	inSubprocessDeadline(t, func(t *testing.T) {
		p, err := NewParser[mapChainHost]()
		if err != nil {
			t.Fatal(err)
		}
		m := machineOf(p)
		full := m.Alloc.MapBufCap
		var region uint32
		for i := range p.tt.Types {
			if p.tt.Types[i].Kind == vbind.KindMap {
				region = max(region, vbind.RegionHeaderSize+vbind.RegionSlotsPerMap*p.tt.TypeMeta[i].MapMeta().Stride)
			}
		}
		m.Alloc.MapBufCap = 2 * region
		for n, ok := range map[int]bool{1: true, 2: true, 3: false, 9: false} {
			var h mapChainHost
			err = p.Unmarshal([]byte(mapChainDoc(n)), &h)
			if (err == nil) != ok || !ok && !strings.Contains(err.Error(), "map buffer") {
				t.Errorf("%d levels in a buffer for 2: %v", n, err)
			}
		}
		// Flushes that do help: full regions, and closed siblings to reclaim.
		entry := `"k%d":{"h":{"t":"a","v":{"m":{"x":{}}}}}`
		var b strings.Builder
		b.WriteString(`{"t":"a","v":{"m":{`)
		for i := range 300 {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, entry, i)
		}
		b.WriteString("}}}")
		var h mapChainHost
		if err = p.Unmarshal([]byte(b.String()), &h); err != nil || len(h.V.(mapChainCase).M) != 300 {
			t.Errorf("flushes with progress: %v", err)
		}
		m.Alloc.MapBufCap = full
		h = mapChainHost{}
		if err = p.Unmarshal([]byte(mapChainDoc(9)), &h); err != nil {
			t.Errorf("after the failures: %v", err)
		}

		// The tape walk opens maps at a phase of its own.
		q, err := NewParser[mapNest]()
		if err != nil {
			t.Fatal(err)
		}
		machineOf(q).Alloc.MapBufCap = 2 * q.tt.MapBufMinBytes / 255
		for n, ok := range map[int]bool{1: true, 2: true, 3: false, 9: false} {
			v, err := dom.Parse([]byte(strings.Repeat(`{"m":{"k":`, n) + `{}` + strings.Repeat("}}", n)))
			if err != nil {
				t.Fatal(err)
			}
			var nest mapNest
			if err = q.UnmarshalValue(v, &nest); (err == nil) != ok || !ok && !strings.Contains(err.Error(), "map buffer") {
				t.Errorf("%d tape levels in a buffer for 2: %v", n, err)
			}
		}
	})
}

type growRec struct {
	C []growRec `json:"c"`
	N []int     `json:"n"`
	S []string  `json:"s"`
}

// Every ceiling the option accepts has to leave room for one element.
func TestSmallSlotBatchMaxTerminates(t *testing.T) {
	inSubprocessDeadline(t, func(t *testing.T) {
		doc := `{"c":[{"n":[1,2,3,4,5]},{},{"s":["a","b","c"]}],"n":[],"s":["x"]}`
		for n := 1; n <= 9; n++ {
			for range 5 {
				var v growRec
				if err := Unmarshal([]byte(doc), &v, vopt.SlotBatchMax(n)); err != nil {
					t.Fatal(n, err)
				}
				if len(v.C) != 3 || len(v.C[0].N) != 5 || len(v.C[2].S) != 3 || len(v.S) != 1 {
					t.Fatalf("batch %d: %+v", n, v)
				}
			}
		}
	})
}
