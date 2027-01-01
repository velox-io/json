package vcopy

import (
	"fmt"
	"reflect"
	"testing"
)

type odd3 struct{ A, B, C uint8 }

type odd12 struct {
	A int64
	B int32
}

type odd24 struct {
	A int16
	B [2]float64
}

// A pointer-free element type takes the bulk copy, which must move every
// element rather than the first.
func TestDeepCopy_PointerFreeSlices(t *testing.T) {
	testPointerFreeSlice(t, func(i int) bool { return i%3 == 0 })
	testPointerFreeSlice(t, func(i int) uint8 { return uint8(i + 1) })
	testPointerFreeSlice(t, func(i int) int16 { return int16(i + 1) })
	testPointerFreeSlice(t, func(i int) float32 { return float32(i + 1) })
	testPointerFreeSlice(t, func(i int) int { return i + 1 })
	testPointerFreeSlice(t, func(i int) float64 { return float64(i) + 0.5 })
	testPointerFreeSlice(t, func(i int) [2]uint64 { return [2]uint64{uint64(i), uint64(i + 1)} })
	testPointerFreeSlice(t, func(i int) odd3 { return odd3{uint8(i), uint8(i + 1), uint8(i + 2)} })
	testPointerFreeSlice(t, func(i int) odd12 { return odd12{int64(i + 1), int32(i + 2)} })
	testPointerFreeSlice(t, func(i int) odd24 { return odd24{int16(i + 1), [2]float64{float64(i), 2}} })
	testPointerFreeSlice(t, func(int) struct{} { return struct{}{} })
}

func testPointerFreeSlice[E comparable](t *testing.T, elem func(int) E) {
	t.Helper()
	for _, n := range []int{0, 1, 2, 3, 100} {
		for _, spare := range []int{0, 5} {
			t.Run(fmt.Sprintf("%T/len=%d/spare=%d", *new(E), n, spare), func(t *testing.T) {
				src := make([]E, n, n+spare)
				for i := range src {
					src[i] = elem(i)
				}
				want := append([]E{}, src...)

				got, err := DeepCopy(src)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("got %v, want %v", got, want)
				}
				if held, err := DeepCopy(any(src)); err != nil || !reflect.DeepEqual(held, any(want)) {
					t.Fatalf("in an interface: got %v, %v, want %v", held, err, want)
				}

				clear(got)
				if !reflect.DeepEqual(src, want) {
					t.Fatal("writing the copy changed the source")
				}
			})
		}
	}
}
