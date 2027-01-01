package vcopy

import (
	"runtime"
	"sync/atomic"
	"testing"
)

// The runtime's typed slice copy is for elements with pointers. With write
// barriers on it ends the process for a slice whose size is not a multiple of
// the word size, so these copies run while the collector marks.
func TestDeepCopy_PointerFreeSlicesDuringGC(t *testing.T) {
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			runtime.GC()
		}
	}()
	type src struct {
		B []byte
		T [][3]byte
		I []int32
		F []bool
	}
	keep := make([]*int, 1<<18) // lengthens the mark phase
	for i := range keep {
		keep[i] = new(int)
	}
	in := src{B: []byte("12345"), T: [][3]byte{{1, 2, 3}}, I: []int32{1, 2, 3}, F: []bool{true}}
	for range 200000 {
		got, err := DeepCopy(in)
		if err != nil || string(got.B) != "12345" || got.T[0] != in.T[0] || got.I[2] != 3 || !got.F[0] {
			t.Errorf("%+v %v", got, err)
			break
		}
	}
	stop.Store(true)
	<-done
	runtime.KeepAlive(keep)
}
