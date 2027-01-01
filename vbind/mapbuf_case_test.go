package vbind

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// A syntax tree: every node holds a map and an interface that any node fills.
type mapNode interface{ mapNode() }

type mapNodeOf[K any] struct {
	T string         `json:"t"`
	M map[string]int `json:"m"`
	V mapNode        `json:"v" vjson:"variant=t"`
}

func (mapNodeOf[K]) mapNode() {}

type (
	mk0  struct{ _ [0]int }
	mk1  struct{ _ [1]int }
	mk2  struct{ _ [2]int }
	mk3  struct{ _ [3]int }
	mk4  struct{ _ [4]int }
	mk5  struct{ _ [5]int }
	mk6  struct{ _ [6]int }
	mk7  struct{ _ [7]int }
	mk8  struct{ _ [8]int }
	mk9  struct{ _ [9]int }
	mk10 struct{ _ [10]int }
	mk11 struct{ _ [11]int }
)

type mapNodeCases struct {
	_ mapNodeOf[mk0]  `case:"0"`
	_ mapNodeOf[mk1]  `case:"1"`
	_ mapNodeOf[mk2]  `case:"2"`
	_ mapNodeOf[mk3]  `case:"3"`
	_ mapNodeOf[mk4]  `case:"4"`
	_ mapNodeOf[mk5]  `case:"5"`
	_ mapNodeOf[mk6]  `case:"6"`
	_ mapNodeOf[mk7]  `case:"7"`
	_ mapNodeOf[mk8]  `case:"8"`
	_ mapNodeOf[mk9]  `case:"9"`
	_ mapNodeOf[mk10] `case:"10"`
	_ mapNodeOf[mk11] `case:"11"`
}

func init() {
	DefineVariantCases[mapNodeOf[mk0], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk1], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk2], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk3], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk4], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk5], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk6], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk7], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk8], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk9], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk10], mapNodeCases]()
	DefineVariantCases[mapNodeOf[mk11], mapNodeCases]()
}

// Every case reaches every other, so the map sizing must not walk each path.
func TestMapBufMinBytesCaseCycle(t *testing.T) {
	done := make(chan uint32, 1)
	go func() {
		tt, err := TypeTreeOf(reflect.TypeFor[mapNodeOf[mk0]]())
		if err != nil {
			t.Error(err)
			done <- 0
			return
		}
		done <- tt.MapBufMinBytes
	}()
	select {
	case got := <-done:
		// map[string]int stages 24 byte entries; recursion takes the depth cap.
		if want := uint32(maxMapChainDepth * (RegionHeaderSize + RegionSlotsPerMap*24)); got != want {
			t.Errorf("MapBufMinBytes = %d, want %d", got, want)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("type tree not built after 20s")
	}
}

type mapLeafCase struct {
	N int             `json:"n"`
	M map[string]int8 `json:"m"`
}

func (mapLeafCase) mapNode() {}

type mapCaseHost struct {
	T string             `json:"t"`
	M map[string]mapElem `json:"m"`
}
type mapElem struct {
	T string  `json:"t"`
	V mapNode `json:"v" vjson:"variant=t"`
}

func init() {
	DefineVariantCases[mapElem, struct {
		_ mapLeafCase `case:"a"`
	}]()
}

// Without recursion a case costs its own regions and nothing more.
func TestMapBufMinBytesCaseChain(t *testing.T) {
	tt, err := TypeTreeOf(reflect.TypeFor[mapCaseHost]())
	if err != nil {
		t.Fatal(err)
	}
	outer := uint32(RegionHeaderSize + RegionSlotsPerMap*(MapValOff+32))
	inner := uint32(RegionHeaderSize + RegionSlotsPerMap*(MapValOff+8))
	if tt.MapBufMinBytes != outer+inner {
		t.Errorf("MapBufMinBytes = %d, want %d", tt.MapBufMinBytes, outer+inner)
	}
}

// Native computes region sizes in 32 bits. A wrapped size let it stage entries
// past the buffer.
func TestMapBufMinBytesLargeValues(t *testing.T) {
	mapOf := func(n int) reflect.Type {
		return reflect.MapOf(reflect.TypeFor[string](), reflect.ArrayOf(n, reflect.TypeFor[byte]()))
	}
	const largest = (maxMapBufBytes-RegionHeaderSize)/RegionSlotsPerMap - MapValOff - 7
	for _, n := range []int{1000, 5_000_000, largest} {
		tt, err := TypeTreeOf(mapOf(n))
		if err != nil {
			t.Fatal(n, err)
		}
		if need := RegionHeaderSize + RegionSlotsPerMap*uint64((n+7)&^7+MapValOff); uint64(tt.MapBufMinBytes) != need {
			t.Errorf("value of %d bytes: MapBufMinBytes = %d, want %d", n, tt.MapBufMinBytes, need)
		}
	}
	for _, n := range []int{largest + 1, 134_217_728, 140_000_000, 1 << 32, 1<<32 + 8} {
		if _, err := TypeTreeOf(mapOf(n)); err == nil || !strings.Contains(err.Error(), "use a pointer value") {
			t.Errorf("value of %d bytes: %v", n, err)
		}
	}

	type node struct {
		B [600_000]byte
		M map[string]node
	}
	tt, err := TypeTreeOf(reflect.TypeFor[node]())
	if err != nil || tt.MapBufMinBytes != maxMapBufBytes {
		t.Errorf("recursive type: %v, %d bytes", err, tt.MapBufMinBytes)
	}
}
