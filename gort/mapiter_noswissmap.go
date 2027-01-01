//go:build !goexperiment.swissmap && !go1.26

package gort

import (
	"reflect"
	"unsafe"
)

var SwissMapLayoutOK = false

var SwissMapStrIntLayoutOK = false

var SwissMapStrInt64LayoutOK = false

var SwissMapLargeLayoutOK = false

var SwissMapSplitGroup = false

func init() {
	s := make([]byte, 1, 2)
	sh := (*SliceHeader)(unsafe.Pointer(&s))
	if sh.Len != 1 || sh.Cap != 2 || sh.Data == nil {
		panic("gort: unexpected slice memory layout — sliceHeader assumption violated")
	}

	// Verify MapsIter buffer fits runtime.hiter (104 bytes on 64-bit).
	m := map[string]string{"__gort_init_check__": "ok"}
	mt := TypePtr(reflect.TypeFor[map[string]string]())
	mp := *(*unsafe.Pointer)(unsafe.Pointer(&m))
	var it MapsIter
	MapsIterInit(mt, mp, &it)
	if MapsIterKey(&it) == nil {
		panic("gort: MapsIter (noswissmap) init check failed — hiter layout may have changed")
	}
}

// MapsIter is a stack-allocatable buffer matching runtime.hiter (noswissmap).
// runtime asserts: sizeof(hiter) == 8 + 12*PtrSize = 104 on 64-bit.
// hiter.key at offset 0, hiter.elem at offset 8.
//
// The pointer fields must be typed as pointers: once the caller's last use of
// the map is behind it, the iterator alone keeps the map and its buckets
// reachable.
type MapsIter struct {
	key  unsafe.Pointer
	elem unsafe.Pointer
	ptrs [6]unsafe.Pointer // t, h, buckets, bptr, overflow, oldoverflow
	rest [6]uintptr        // 112 bytes in all >= 104
}

func MapsIterKey(it *MapsIter) unsafe.Pointer {
	return it.key
}

func MapsIterElem(it *MapsIter) unsafe.Pointer {
	return it.elem
}

// MapsIterInit initializes the iterator and advances to the first entry.
// noswissmap's mapiterinit calls mapiternext internally, so the iterator
// is already at the first entry on return.
func MapsIterInit(t unsafe.Pointer, m unsafe.Pointer, it *MapsIter) {
	noswissMapiterinit(t, m, unsafe.Pointer(it))
}

func MapsIterNext(it *MapsIter) {
	noswissMapiternext(unsafe.Pointer(it))
}

//go:linkname noswissMapiterinit runtime.mapiterinit
func noswissMapiterinit(t unsafe.Pointer, m unsafe.Pointer, it unsafe.Pointer) //nolint:revive

//go:linkname noswissMapiternext runtime.mapiternext
func noswissMapiternext(it unsafe.Pointer) //nolint:revive

func ProbeSwissMapSlotSize(_ reflect.Type, _ uintptr) (slotSize uintptr, indirect bool, ok bool) {
	return 0, false, false
}

// SwissMapLayout and ReadMapLayout are build-tag stubs for non-swissmap builds.
// mapalloc.go (untagged) references them for type-checking; they never execute
// here because compositeMapType returns false, so PlanMapSlots returns the lazy
// plan (MapAllocUnit only) and InitMapSlots writes dirPtr=nil. The struct shape
// mirrors the swissmap definition so layout.GroupType / GroupSize field accesses
// compile.
type SwissMapLayout struct {
	GroupType  unsafe.Pointer
	KeysOff    uintptr
	KeyStride  uintptr
	ElemsOff   uintptr
	ElemStride uintptr
	GroupSize  uintptr
}

func ReadMapLayout(_ unsafe.Pointer) SwissMapLayout {
	return SwissMapLayout{}
}
