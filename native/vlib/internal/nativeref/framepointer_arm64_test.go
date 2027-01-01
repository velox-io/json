//go:build !vj_nolookup

package nativeref

import (
	"testing"

	"github.com/velox-io/json/internal/fpcheck"
)

// TestTrampolinesKeepStackBelowCaller points every trampoline at a callee that
// fills the bytes below its SP. A Go function keeps the R29 it was entered with
// in the word right below its SP, and so does the trampoline itself.
func TestTrampolinesKeepStackBelowCaller(t *testing.T) {
	for _, e := range []struct {
		name  string
		entry *uintptr
		call  func() (before, after fpcheck.State)
	}{
		{"vjLookupSizeFor", &cLookupSizeFor, func() (before, after fpcheck.State) {
			before = fpcheck.Caller()
			vjLookupSizeFor(nil)
			return before, fpcheck.Caller()
		}},
		{"vjLookupScratchSize", &cLookupScratchSize, func() (before, after fpcheck.State) {
			before = fpcheck.Caller()
			vjLookupScratchSize()
			return before, fpcheck.Caller()
		}},
		{"vjLookupInit", &cLookupInit, func() (before, after fpcheck.State) {
			before = fpcheck.Caller()
			vjLookupInit(nil, 0, nil)
			return before, fpcheck.Caller()
		}},
		{"vjLookupGetTier", &cLookupGetTier, func() (before, after fpcheck.State) {
			before = fpcheck.Caller()
			vjLookupGetTier(nil)
			return before, fpcheck.Caller()
		}},
		{"vjLookupFootprint", &cLookupFootprint, func() (before, after fpcheck.State) {
			before = fpcheck.Caller()
			vjLookupFootprint(nil)
			return before, fpcheck.Caller()
		}},
	} {
		// A subtest per entry: damage from one must not reach the next.
		t.Run(e.name, func(t *testing.T) {
			blob := *e.entry
			*e.entry = fpcheck.ScribblePC()
			before, after := e.call()
			*e.entry = blob
			if before != after {
				t.Errorf("frame pointer state %#x after the call, was %#x", after, before)
			}
		})
	}
}
