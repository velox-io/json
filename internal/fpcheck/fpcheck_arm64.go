// Package fpcheck inspects saved frame pointers on arm64 for tests of the
// native trampolines. The runtime follows the same chain when the execution
// tracer or the block and mutex profilers record a stack, and it trusts every
// link.
package fpcheck

import "fmt"

// The bodies are assembly because the runtime never preempts assembly
// asynchronously, so the stack cannot move while they hold its addresses.

// links returns the word R29 points at, and the word that one points at when
// it is a plausible link, both as distances from R29. saved is zero otherwise.
func links(maxLink uintptr) (link, saved uintptr)

// walk follows the chain from R29 and returns the number of links it accepted.
// A broken link comes back in next, with the address it was read from in at;
// next is zero when the chain ended or maxDepth was reached.
func walk(maxLink, maxDepth uintptr) (depth, at, next uintptr)

func scribblePC() uintptr

// maxLink bounds the distance between two frames, so that a corrupt link is
// reported instead of followed.
const maxLink = 64 << 10

// State is what a function's frame pointer chain hangs on: R29, and the R29 of
// its caller, which the function saved on entry and reloads when it returns.
// Both are distances from a frame below, so a moved stack does not change them.
type State struct{ R29, Saved uintptr }

// Caller returns the State of the calling function. Go writes both words in the
// prologue only, so two calls around a trampoline call, all three made directly
// by one function, differ only if the trampoline damaged one of them. A call
// through a closure or wrapper hides damage: that function reloads its own R29.
//
//go:noinline
func Caller() State {
	link, saved := links(maxLink)
	return State{link, saved}
}

// ScribblePC returns the address of a C-callable function that fills the 16
// bytes below the SP it is entered with. A C function may store anything
// there, but whether a given build does depends on its frame layout.
func ScribblePC() uintptr { return scribblePC() }

// Walk follows the frame pointer chain from the calling function. It returns
// an error unless every link is aligned and rises, and the chain ends at the
// zero link of the goroutine entry.
//
//go:noinline
func Walk() error {
	const maxDepth = 1000
	depth, at, next := walk(maxLink, maxDepth)
	if next != 0 {
		return fmt.Errorf("frame pointer link %d is broken: %#x at %#x", depth, next, at)
	}
	if depth == maxDepth {
		return fmt.Errorf("frame pointer chain has not ended after %d links", depth)
	}
	return nil
}
