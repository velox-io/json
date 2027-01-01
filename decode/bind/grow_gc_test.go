package bind

import (
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"testing"
	_ "unsafe" // go:linkname
)

//go:linkname gcWriteBarrier runtime.writeBarrier
var gcWriteBarrier struct {
	enabled bool
	pad     [3]byte
	alignme uint64
}

type growLeaf struct {
	Magic uint64
	Pad   [6]uint64
	Self  *int
}

const growMagic = 0x1122334455667788

// growNode is recursive, so its slices take RecBatch backings.
type growNode struct {
	P    *growLeaf  `json:"p"`
	Kids []growNode `json:"kids"`
	Twin []growNode `json:"twin"`
}

// growFlat is not, so its slices take bump backings.
type growElem struct {
	P *growLeaf `json:"p"`
}
type growFlat struct {
	Kids []growElem `json:"kids"`
	Twin []growElem `json:"twin"`
}

// growDuringMark parses doc into prepared destinations while a mark phase
// runs, then checks that every element a growth moved kept its pointee.
func growDuringMark[T any](t *testing.T, doc string, build func(*growLeaf) *T, leaf func(*T) *growLeaf) {
	const n, wantParsed = 40000, 2000
	p, err := NewParser[T]()
	if err != nil {
		t.Fatal(err)
	}
	in := []byte(doc)
	parsed := 0
	for round := 0; round < 20 && parsed < wantParsed; round++ {
		docs := make([]*T, n)
		for i := range docs {
			docs[i] = build(&growLeaf{Magic: growMagic})
		}
		runtime.GC()
		done := make(chan struct{})
		go func() { runtime.GC(); close(done) }()
		for !gcWriteBarrier.enabled {
			select {
			case <-done:
			default:
				runtime.Gosched()
				continue
			}
			break
		}
		i := n - 1
		for ; i >= 0 && gcWriteBarrier.enabled; i-- {
			if err := p.Unmarshal(in, docs[i]); err != nil {
				t.Fatal(err)
			}
			parsed++
		}
		<-done
		lost := 0
		for _, d := range docs[i+1:] {
			if l := leaf(d); l == nil || l.Magic != growMagic {
				lost++
			}
		}
		if lost > 0 {
			t.Fatalf("round %d: %d of %d results lost a live pointee", round, lost, n-1-i)
		}
	}
	if parsed < wantParsed {
		t.Skipf("only %d parses fell into a mark phase", parsed)
	}
}

func TestSliceGrowthKeepsMovedPointeesDuringMark(t *testing.T) {
	const grow = `{"kids":[{},{}]}`
	// Kids and Twin share a backing: once Kids moves off it, the null drops the
	// pointer from the old one before the collector has read it there.
	const twin = `{"kids":[{},{}],"twin":[{"p":null}]}`

	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"recursive", func(t *testing.T) {
			growDuringMark(t, grow, func(l *growLeaf) *growNode {
				return &growNode{Kids: []growNode{{P: l}}}
			}, func(v *growNode) *growLeaf { return v.Kids[0].P })
		}},
		{"recursive shared", func(t *testing.T) {
			growDuringMark(t, twin, func(l *growLeaf) *growNode {
				s := []growNode{{P: l}}
				return &growNode{Kids: s, Twin: s}
			}, func(v *growNode) *growLeaf { return v.Kids[0].P })
		}},
		{"flat", func(t *testing.T) {
			growDuringMark(t, grow, func(l *growLeaf) *growFlat {
				return &growFlat{Kids: []growElem{{P: l}}}
			}, func(v *growFlat) *growLeaf { return v.Kids[0].P })
		}},
		{"flat shared", func(t *testing.T) {
			growDuringMark(t, twin, func(l *growLeaf) *growFlat {
				s := []growElem{{P: l}}
				return &growFlat{Kids: s, Twin: s}
			}, func(v *growFlat) *growLeaf { return v.Kids[0].P })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A lost pointee can throw in the collector, and clobberfree makes
			// a read of one deterministic.
			if os.Getenv("VJ_CRASH_PROBE") == t.Name() {
				tc.run(t)
				return
			}
			cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.timeout=60s")
			cmd.Env = append(os.Environ(), "VJ_CRASH_PROBE="+t.Name(),
				"GODEBUG=clobberfree=1,"+os.Getenv("GODEBUG"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("child process: %v\n%.900s", err, out)
			}
		})
	}
}

// A slice taken from an earlier result keeps its elements when a later parse
// grows the same destination past that backing, as with encoding/json.
func TestSliceGrowthLeavesEarlierBackingAlone(t *testing.T) {
	p, err := NewParser[recSliceNode]()
	if err != nil {
		t.Fatal(err)
	}
	parse := func(doc string, v *recSliceNode) {
		t.Helper()
		if err := p.Unmarshal([]byte(doc), v); err != nil {
			t.Fatal(err)
		}
	}
	// Leaves a free capacity-4 slot behind for the growth below.
	parse(`{"c":[{"v":1},{"v":2},{"v":3}]}`, new(recSliceNode))

	var v recSliceNode
	parse(`{"c":[{"v":1},{"v":2}]}`, &v)
	saved := v.C
	parse(`{"c":[{"v":7},{"v":8},{"v":9}]}`, &v)
	want := []recSliceNode{{V: 7}, {V: 8}}
	if !reflect.DeepEqual(saved, want) {
		t.Errorf("after the growth: %+v, want %+v", saved, want)
	}
	for range 40 {
		parse(`{"c":[{"v":100},{"v":200}]}`, new(recSliceNode))
	}
	if !reflect.DeepEqual(saved, want) {
		t.Errorf("an unrelated result overwrote it: %+v, want %+v", saved, want)
	}
}
