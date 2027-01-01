//go:build !vj_nondec && !vj_ndeclink

package ndec

import (
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/internal/fpcheck"
	"github.com/velox-io/json/vbind"
)

// A Go function keeps the R29 it was entered with in the word right below its
// SP. C code entered on that SP would put its own frame there.

// fpEntries calls each trampoline directly between two readings of the frame
// pointer state.
var fpEntries = []struct {
	name  string
	entry *uintptr
	call  func(ctx unsafe.Pointer) (before, after fpcheck.State)
}{
	{"vjNdecDOMParseCounted", &cDomParseCounted, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecDOMParseCounted(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjNdecDOMBuild", &cDomBuild, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecDOMBuild(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjNdecBindParse", &cBindParse, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecBindParse(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjNdecBindParseStream", &cBindParseStream, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecBindParseStream(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjNdecWindowScan", &cWindowScan, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecWindowScan(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjNdecFmtParse", &cFmtParse, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecFmtParse(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjNdecValid", &cValid, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjNdecValid(ctx)
		return before, fpcheck.Caller()
	}},
}

// TestTrampolinesKeepStackBelowCaller points every trampoline at a callee that
// fills the bytes below its SP, so the result does not depend on the frame
// layout of the shipped blob.
func TestTrampolinesKeepStackBelowCaller(t *testing.T) {
	for _, e := range fpEntries {
		// A subtest per entry: damage from one must not reach the next.
		t.Run(e.name, func(t *testing.T) {
			blob := *e.entry
			*e.entry = fpcheck.ScribblePC()
			before, after := e.call(nil)
			*e.entry = blob
			if before != after {
				t.Errorf("frame pointer state %#x after the call, was %#x", after, before)
			}
		})
	}
}

var fpCallers struct {
	pcs [32]uintptr
	n   int
}

//go:noinline
func fpRecordCallers() { fpCallers.n = runtime.Callers(1, fpCallers.pcs[:]) }

// TestTracebackThroughTrampoline unwinds by return address, as crash dumps and
// CPU profiles do, from a Go function entered in place of the C code.
func TestTracebackThroughTrampoline(t *testing.T) {
	blob := cValid
	cValid = reflect.ValueOf(fpRecordCallers).Pointer()
	vjNdecValid(nil)
	cValid = blob

	var names []string
	frames := runtime.CallersFrames(fpCallers.pcs[:fpCallers.n])
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		names = append(names, f.Function[strings.LastIndexByte(f.Function, '.')+1:])
	}
	want := []string{"fpRecordCallers", "vjNdecValid", "TestTracebackThroughTrampoline", "tRunner", "goexit"}
	if !slices.Equal(names, want) {
		t.Errorf("unwound %v, want %v", names, want)
	}
}

// fpDoc and fpDst are the document and destination of the entry runs below.
const fpDoc = `{"A":"x\ny","B":1.5}`

type fpDst struct {
	A string
	B float64
}

// fpBindMachine returns a machine ready to bind fpDoc into dst, and a function
// that keeps its backings alive.
func fpBindMachine(t *testing.T, src []byte, structural []uint32, dst *fpDst) (*BindMachine, func()) {
	t.Helper()
	tt, err := vbind.TypeTreeFor[fpDst]()
	if err != nil {
		t.Fatal(err)
	}
	alloc := vbind.NewAllocator(tt)
	atof := make([]byte, AtofStateSize)
	keyMemo := make([]byte, tt.KeyMemoLen)
	str := make([]byte, len(fpDoc)+ScanPadding)
	machine := make([]byte, BindMachineSize)

	m := (*BindMachine)(unsafe.Pointer(unsafe.SliceData(machine)))
	m.Ctx = BindContext{
		Types: unsafe.SliceData(tt.Types), TypeMeta: unsafe.SliceData(tt.TypeMeta),
		Polys: unsafe.SliceData(tt.Polys), RootType: tt.Root, AnyTypeIdx: tt.AnyTypeIdx,
		Src: unsafe.SliceData(src), SrcLen: uint64(len(fpDoc)), RootDst: unsafe.Pointer(dst),
	}
	m.Alloc.SlotClasses = unsafe.SliceData(alloc.Slots)
	m.Alloc.StrArena, m.Alloc.StrArenaCap = unsafe.SliceData(str), uint64(len(str))
	m.Alloc.Structural, m.Alloc.StructuralCap = unsafe.SliceData(structural), uint32(len(structural))
	m.Alloc.DeferredDrain = unsafe.SliceData(alloc.DeferredDrain)
	m.Alloc.DeferredDrainCap = uint32(len(alloc.DeferredDrain))
	m.Alloc.MapBuf, m.Alloc.MapBufCap = unsafe.SliceData(alloc.MapBuf), uint32(len(alloc.MapBuf))
	m.Core.Atof = uintptr(unsafe.Pointer(unsafe.SliceData(atof)))
	*m.KeyMemo() = unsafe.SliceData(keyMemo)
	return m, func() {
		for _, p := range []any{tt, alloc, atof, keyMemo, str, machine, src, structural, dst} {
			runtime.KeepAlive(p)
		}
	}
}

// TestNativeEntriesPreserveFramePointer runs every entry of the shipped blob.
func TestNativeEntriesPreserveFramePointer(t *testing.T) {
	src := make([]byte, len(fpDoc)+ScanPadding)
	for i := copy(src, fpDoc); i < len(src); i++ {
		src[i] = 0x20
	}
	structural := make([]uint32, len(fpDoc)+64)
	ran := 0
	call := func(name string, ctx unsafe.Pointer) {
		t.Helper()
		for _, e := range fpEntries {
			if e.name != name {
				continue
			}
			ran++
			t.Run(name, func(t *testing.T) {
				if before, after := e.call(ctx); before != after {
					t.Errorf("frame pointer state %#x after the call, was %#x", after, before)
				}
			})
		}
	}

	tape, str := make([]uint64, 128), make([]byte, 128)
	dom := DOMContext{
		Src: unsafe.SliceData(src), SrcLen: uintptr(len(fpDoc)),
		Tape: unsafe.SliceData(tape), TapeCap: uintptr(len(tape)),
		StrArena: unsafe.SliceData(str), StrArenaCap: uintptr(len(str)),
		Structural: unsafe.SliceData(structural), StructuralCap: uint32(len(structural)),
		DOMState:  unsafe.Pointer(unsafe.SliceData(make([]byte, DOMStateSize))),
		AtofState: unsafe.Pointer(unsafe.SliceData(make([]byte, AtofStateSize))),
	}
	call("vjNdecDOMParseCounted", unsafe.Pointer(&dom))
	if dom.Err != 0 {
		t.Errorf("vjNdecDOMParseCounted: error %d", dom.Err)
	}
	call("vjNdecDOMBuild", unsafe.Pointer(&dom))
	if dom.Err != 0 {
		t.Errorf("vjNdecDOMBuild: error %d", dom.Err)
	}

	valid := ValidContext{Src: unsafe.SliceData(src), SrcLen: uintptr(len(fpDoc)),
		Structural: unsafe.SliceData(structural), StructuralCap: uint32(len(structural))}
	call("vjNdecValid", unsafe.Pointer(&valid))
	if valid.Err != 0 {
		t.Errorf("vjNdecValid: error %d", valid.Err)
	}

	out := make([]byte, 128)
	format := FmtContext{Src: unsafe.SliceData(src), SrcLen: uintptr(len(fpDoc)),
		Dst: unsafe.SliceData(out), DstCap: uintptr(len(out)), Compact: 1,
		State: unsafe.Pointer(unsafe.SliceData(make([]byte, FmtStateSize)))}
	call("vjNdecFmtParse", unsafe.Pointer(&format))
	if format.Err != 0 || string(out[:format.DstLen]) != fpDoc {
		t.Errorf("vjNdecFmtParse: error %d, output %q", format.Err, out[:format.DstLen])
	}

	want := fpDst{A: "x\ny", B: 1.5}
	dst := new(fpDst)
	m, keep := fpBindMachine(t, src, structural, dst)
	call("vjNdecBindParse", unsafe.Pointer(m))
	if m.Yield.PendingAction != BindYieldNone || *dst != want {
		t.Errorf("vjNdecBindParse: action %d, bound %+v", m.Yield.PendingAction, *dst)
	}
	keep()

	window := BindWindowScanCtx{Src: unsafe.SliceData(src), Len: uintptr(len(fpDoc)),
		OutIndexes: unsafe.SliceData(structural), Capacity: uint32(len(structural)), IsFinal: 1}
	call("vjNdecWindowScan", unsafe.Pointer(&window))
	if window.Result.Status != WindowIncomplete {
		t.Fatalf("vjNdecWindowScan: status %d", window.Result.Status)
	}

	// The stream engine continues from the window scan above.
	dst = new(fpDst)
	m, keep = fpBindMachine(t, src, structural, dst)
	base := unsafe.Pointer(m)
	*(*uint8)(unsafe.Add(base, BindMachineWindowFinalOffset)) = 1
	*(*uint32)(unsafe.Add(base, BindMachineWindowStableEndOffset)) = window.Result.StableEnd
	cursor := m.CursorPair()
	cursor[0] = unsafe.Pointer(unsafe.SliceData(structural))
	cursor[1] = unsafe.Pointer(unsafe.SliceData(structural[window.Result.NIdx:]))
	call("vjNdecBindParseStream", unsafe.Pointer(m))
	if m.Yield.PendingAction != BindYieldNone || *dst != want {
		t.Errorf("vjNdecBindParseStream: action %d, bound %+v", m.Yield.PendingAction, *dst)
	}
	keep()

	if ran != len(fpEntries) {
		t.Errorf("ran %d of %d entries", ran, len(fpEntries))
	}
}
