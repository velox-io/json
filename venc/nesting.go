package venc

import (
	"fmt"
	"reflect"
	"unsafe"

	"github.com/velox-io/json/gort"
)

// The Go side of the encoder recurses once per nested value, so a value that
// contains itself would grow the goroutine stack until the runtime ends the
// process, which no recover can stop. Every recursion passes an enter call,
// which counts the open levels of the whole encode: the any walk, the map
// loops, pointers, streams, and each nested run of a compiled plan share one
// count.
//
// Like encoding/json, enter looks for a cycle only once the nesting is deep,
// so ordinary values pay for a counter alone.
const (
	// cycleCheckDepth is the level after which open values are recorded and
	// looked up; encoding/json uses the same threshold.
	cycleCheckDepth = 1000
	// maxNestDepth bounds the levels of a value without a cycle. A test holds
	// the deepest recursion to a quarter of the runtime's 1 GB stack limit.
	maxNestDepth = 100000
)

// openValue identifies a value being encoded. n is the length of a slice,
// boxedValue for a value identified by the interface holding it, 0 otherwise.
type openValue struct {
	rtype unsafe.Pointer
	ptr   unsafe.Pointer
	n     int
}

// boxedValue keeps an interface payload apart from the value it holds: both
// can have the same type and pointer, as a map does.
const boxedValue = -1

var (
	anySliceRType = gort.TypePtr(reflect.TypeFor[[]any]())
	anyMapRType   = gort.TypePtr(reflect.TypeFor[map[string]any]())
)

// enter opens one level of nesting for v. A caller that gets no error calls
// leave once v is written; it may skip that when it fails, because an error ends
// the encode.
func (es *encodeState) enter(v openValue) error {
	es.nest++
	if es.nest <= cycleCheckDepth {
		return nil
	}
	return es.enterDeep(v)
}

// enterDeep records v, so that open and openPath hold one entry for every level
// past cycleCheckDepth.
func (es *encodeState) enterDeep(v openValue) error {
	if es.nest > maxNestDepth {
		es.nest--
		return fmt.Errorf("venc: nesting depth exceeds limit (%d)", maxNestDepth)
	}
	if _, ok := es.open[v]; ok {
		es.nest--
		return &UnsupportedValueError{Str: "encountered a cycle via " + gort.TypeFromRType(v.rtype).String()}
	}
	if es.open == nil {
		es.open = make(map[openValue]struct{})
	}
	es.open[v] = struct{}{}
	es.openPath = append(es.openPath, v)
	return nil
}

func (es *encodeState) leave() {
	if es.nest > cycleCheckDepth {
		es.leaveDeep()
	}
	es.nest--
}

func (es *encodeState) leaveDeep() {
	last := len(es.openPath) - 1
	delete(es.open, es.openPath[last])
	es.openPath = es.openPath[:last]
}

// unwindNest returns to an earlier level after a panic that a stream producer
// recovered skipped the leave calls in between.
func (es *encodeState) unwindNest(level int) {
	for es.nest > level {
		es.leave()
	}
}
