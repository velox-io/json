package execblob

import (
	"runtime"
	"runtime/debug"
	"testing"
	"unsafe"

	"github.com/velox-io/json/internal/fpcheck"
)

// TestWriteExecPreservesFramePointer covers the write-protect toggle, which
// calls into libSystem, and checks that it took effect in both directions.
func TestWriteExecPreservesFramePointer(t *testing.T) {
	// The toggle is per thread. Package initialization, where writeExec
	// normally runs, is locked to its thread already.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	code := make([]byte, 64)
	code[0] = 0xa5
	before := fpcheck.Caller()
	base, err := writeExec(code, []wordAt{{off: 8, val: 0x1122334455667788}})
	if after := fpcheck.Caller(); after != before {
		t.Errorf("writeExec: frame pointer state %#x after the call, was %#x", after, before)
	}
	if err != nil {
		t.Fatal(err)
	}
	mapped := *(**[64]byte)(unsafe.Pointer(&base))
	if word := *(*uint64)(unsafe.Pointer(&mapped[8])); mapped[0] != 0xa5 || word != 0x1122334455667788 {
		t.Errorf("mapped image starts with %#x, patched word is %#x", mapped[0], word)
	}
	if !storeFaults(&mapped[0]) {
		t.Error("the mapping is still writable after writeExec")
	}

	for _, enabled := range []int32{0, 1} {
		before := fpcheck.Caller()
		pthreadJitWriteProtect(enabled)
		if after := fpcheck.Caller(); after != before {
			t.Errorf("pthreadJitWriteProtect(%d): frame pointer state %#x after the call, was %#x", enabled, after, before)
		}
		if faults := storeFaults(&mapped[0]); faults != (enabled == 1) {
			t.Errorf("after pthreadJitWriteProtect(%d): store faults is %v", enabled, faults)
		}
	}
}

func storeFaults(p *byte) (faulted bool) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() { faulted = recover() != nil }()
	*p = 0x5a
	return false
}
