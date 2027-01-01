//go:build !vj_noencvm && !vj_encvmlink

package encvm

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/velox-io/json/internal/fpcheck"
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
	{"vjVMExecFull", &cVMExecFull, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjVMExecFull(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjVMExecFast", &cVMExecFast, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjVMExecFast(ctx)
		return before, fpcheck.Caller()
	}},
	{"vjVMExecCompact", &cVMExecCompact, func(ctx unsafe.Pointer) (before, after fpcheck.State) {
		before = fpcheck.Caller()
		vjVMExecCompact(ctx)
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

// TestNativeEntriesPreserveFramePointer runs every entry of the shipped blob.
func TestNativeEntriesPreserveFramePointer(t *testing.T) {
	if !Available {
		t.Skip("native encvm blob not mapped")
	}
	// The program is one integer op and a return, written against the exec
	// context offsets that venc.VjExecCtx pins.
	const (
		ctxSize   = 2184
		offBufCur = 0
		offBufEnd = 8
		offOps    = 16
		offBase   = 32
		offState  = 40
		firstBit  = 1 << 16
		slack     = 16
		opInt     = 2
		opRet     = 31
	)
	ops := []uint64{opInt, opRet}
	value := 42
	for _, e := range fpEntries {
		out := make([]byte, 256)
		words := make([]unsafe.Pointer, ctxSize/8)
		ctx := unsafe.Pointer(unsafe.SliceData(words))
		start := uintptr(unsafe.Pointer(unsafe.SliceData(out)))
		*(*uintptr)(unsafe.Add(ctx, offBufCur)) = start
		*(*uintptr)(unsafe.Add(ctx, offBufEnd)) = start + uintptr(len(out)) - slack
		*(*unsafe.Pointer)(unsafe.Add(ctx, offOps)) = unsafe.Pointer(unsafe.SliceData(ops))
		*(*unsafe.Pointer)(unsafe.Add(ctx, offBase)) = unsafe.Pointer(&value)
		*(*uint64)(unsafe.Add(ctx, offState)) = firstBit

		t.Run(e.name, func(t *testing.T) {
			if before, after := e.call(ctx); before != after {
				t.Errorf("frame pointer state %#x after the call, was %#x", after, before)
			}
		})
		if n := *(*uintptr)(unsafe.Add(ctx, offBufCur)) - start; n != 2 || string(out[:2]) != "42" {
			t.Errorf("%s: wrote %d bytes: %q", e.name, n, out)
		}
		runtime.KeepAlive(words)
	}
}
