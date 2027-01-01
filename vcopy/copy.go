// Package vcopy implements type-driven deep copy for Go values.
//
// It reuses the precompiled type descriptors from package typ (the same
// descriptors powering venc) to drive an unsafe, zero-reflect hot path
// for primitives, structs, slices, arrays, pointers, and maps. Empty
// interface (any) and non-empty interface fields resolve the dynamic rtype
// directly from the interface header and reuse the same type cache, and
// reflect.Value boxing never occurs anywhere on the copy path.
//
// The dispatch shape is a switch on UniType.Kind that
// recurses through the type graph. There is no tokenize step, so the cost
// per value is one branch plus one typed memmove (for scalars) or one
// allocation (for containers).
//
// Pointers keep their identity within one call: every occurrence of a pointer
// becomes the same new pointer, inside interfaces too, so shared pointees stay
// shared and pointer cycles stay cycles. A slice or map that contains itself
// becomes one that contains itself; otherwise each occurrence of a slice or map
// is copied on its own, so two references to one map become two maps. Memory
// reached in two ways, such as a pointer into a slice also being copied, is
// copied once for each. Map keys are not copied.
//
// Every struct field is copied, whether or not JSON sees it: unexported fields,
// fields tagged json:"-", and fields another one shadows. Some things are not
// copied in depth, because a second one would not work like the first:
//   - A *time.Location, a unique.Handle and a reflect.Type are shared, since
//     they are compared by address. time.Time and netip.Addr rely on it.
//   - A sync.Mutex, RWMutex, Once or WaitGroup is left alone, so it is unlocked
//     and unused in new memory, and CopyInto keeps the one in its destination.
//   - A func or chan at or below a field that JSON does not see is shared.
//     Elsewhere it is an error, as is an unsafe.Pointer; a hidden one may be
//     nil. A used sync.Map, sync.Pool or atomic.Pointer therefore is an error.
//
// A type that must not be copied by assignment, such as a strings.Builder in
// use, does not work after DeepCopy either.
package vcopy

import (
	"fmt"
	"reflect"
	"unsafe"

	"github.com/velox-io/json/gort"
	"github.com/velox-io/json/jerr"
	"github.com/velox-io/json/typ"
)

// UnsupportedTypeError is re-exported from jerr for symmetry with venc.
type UnsupportedTypeError = jerr.UnsupportedTypeError

// A Copier drives deep-copy traversal. Obtain one via NewCopier or use the
// package-level DeepCopy helper.
//
// A Copier carries the state of one call:
//   - visit: from source pointer to its already allocated destination, which
//     keeps shared pointers shared and breaks cycles.
//   - open: the slices and maps being copied, outermost first, so that one
//     that contains itself resolves to its copy. Those nested deeper than
//     maxOpenScan are in visit instead, while they are being copied.
//
// A Copier is not safe for concurrent use.
type Copier struct {
	visit map[srcRef]unsafe.Pointer
	open  []openContainer
	depth int // copyNested calls on the Go call stack
	// hidden counts the enclosing fields that JSON does not see.
	hidden int
}

// srcRef identifies a source pointee, slice or map. The type is part of it: a
// struct and its first field share an address. n is the length of a slice.
type srcRef struct {
	rtype unsafe.Pointer
	ptr   unsafe.Pointer
	n     int
}

type openContainer struct {
	src srcRef
	dst unsafe.Pointer
}

const (
	// maxOpenScan is the number of open slices and maps searched one by one,
	// which costs less than a map for the depth of ordinary values.
	maxOpenScan = 16
	// maxDepth bounds the recursion, which would otherwise overflow the
	// goroutine stack and end the process. DeepCopy documents it.
	maxDepth = 500000
)

// NewCopier returns a Copier. Options are reserved for future use.
func NewCopier(opts ...Option) *Copier {
	c := &Copier{}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Option configures a Copier. Reserved for future use; no options are
// currently defined.
type Option func(*Copier)

// beginCall resets per-call state. Called by the public entry points.
func (c *Copier) beginCall() {
	clear(c.visit)
	c.open = c.open[:0]
	c.depth = 0
	c.hidden = 0
}

// openCopy returns the copy of src if src is a slice or map being copied.
func (c *Copier) openCopy(src srcRef) (unsafe.Pointer, bool) {
	for i := range c.open {
		if c.open[i].src == src {
			return c.open[i].dst, true
		}
	}
	if len(c.open) < maxOpenScan {
		return nil, false
	}
	dst, ok := c.visit[src]
	return dst, ok
}

// pushOpen records dst as the copy of src until the matching popOpen, and
// reports whether it went to c.open.
func (c *Copier) pushOpen(src srcRef, dst unsafe.Pointer) bool {
	if len(c.open) < maxOpenScan {
		c.open = append(c.open, openContainer{src, dst})
		return true
	}
	c.markVisited(src, dst)
	return false
}

func (c *Copier) popOpen(src srcRef, scanned bool) {
	if scanned {
		c.open = c.open[:len(c.open)-1]
	} else {
		delete(c.visit, src)
	}
}

func (c *Copier) markVisited(src srcRef, dst unsafe.Pointer) {
	if c.visit == nil {
		c.visit = make(map[srcRef]unsafe.Pointer)
	}
	c.visit[src] = dst
}

// copyValue dispatches on UniType.Kind: every kind either emits a typed
// memmove (scalars) or recurses through the type descriptor (containers).
func (c *Copier) copyValue(ut *typ.UniType, src, dst unsafe.Pointer) error {
	switch ut.Kind {
	case typ.KindBool,
		typ.KindInt, typ.KindInt8, typ.KindInt16, typ.KindInt32, typ.KindInt64,
		typ.KindUint, typ.KindUint8, typ.KindUint16, typ.KindUint32, typ.KindUint64,
		typ.KindFloat32, typ.KindFloat64:
		// Scalars: one typed memmove. Write barrier semantics handled by
		// the runtime via the rtype pointer.
		gort.TypedMemmove(ut.Ptr, dst, src)
		return nil

	case typ.KindString:
		// Deep copy semantics: force a fresh backing array. The source
		// string header is moved, then the bytes are cloned so that the
		// destination never aliases the source's storage.
		s := *(*string)(src)
		if len(s) == 0 {
			*(*string)(dst) = ""
			return nil
		}
		b := make([]byte, len(s))
		copy(b, s)
		*(*string)(dst) = unsafe.String(&b[0], len(b))
		return nil

	case typ.KindStruct:
		return c.copyStruct(ut, src, dst)

	case typ.KindSlice:
		return c.copySlice(ut, src, dst)

	case typ.KindArray:
		return c.copyArray(ut, src, dst)

	case typ.KindPointer:
		return c.copyPointer(ut, src, dst)

	case typ.KindMap:
		return c.copyMap(ut, src, dst)

	case typ.KindRawMessage:
		// json.RawMessage is a []byte; deep copy clones the bytes.
		srcSlice := *(*[]byte)(src)
		var dstSlice []byte
		if srcSlice != nil {
			dstSlice = make([]byte, len(srcSlice))
			copy(dstSlice, srcSlice)
		}
		*(*[]byte)(dst) = dstSlice
		return nil

	case typ.KindValue:
		// value.Value is a 24-byte descriptor with one document pointer.
		// The document is immutable after publication, so sharing it is safe.
		// TypedMemmove preserves the pointer's write-barrier semantics.
		gort.TypedMemmove(ut.Ptr, dst, src)
		return nil

	case typ.KindNumber:
		// json.Number is a string; same deep-copy semantics as string.
		s := *(*string)(src)
		if len(s) == 0 {
			*(*string)(dst) = ""
			return nil
		}
		b := make([]byte, len(s))
		copy(b, s)
		*(*string)(dst) = unsafe.String(&b[0], len(b))
		return nil

	case typ.KindAny, typ.KindIface:
		return c.copyInterface(ut, src, dst)

	default:
		// uintptr and complex have no kind of their own.
		if !typ.TypeContainsPointer(ut.Type) {
			gort.TypedMemmove(ut.Ptr, dst, src)
			return nil
		}
		if c.hidden > 0 {
			switch ut.Type.Kind() {
			case reflect.Func, reflect.Chan:
				gort.TypedMemmove(ut.Ptr, dst, src)
				return nil
			case reflect.UnsafePointer:
				if *(*unsafe.Pointer)(src) == nil {
					*(*unsafe.Pointer)(dst) = nil
					return nil
				}
			}
		}
		return &UnsupportedTypeError{Type: ut.Type}
	}
}

// copyNested copies a value held by the one being copied. Every recursion goes
// through it, a struct field through the holder of its struct.
func (c *Copier) copyNested(ut *typ.UniType, src, dst unsafe.Pointer) error {
	c.depth++
	if c.depth > maxDepth {
		return fmt.Errorf("vcopy: nesting depth exceeds limit (%d)", maxDepth)
	}
	err := c.copyValue(ut, src, dst)
	c.depth--
	return err
}

func (c *Copier) copyStruct(ut *typ.UniType, src, dst unsafe.Pointer) error {
	for _, st := range structPlan(ut) {
		fsrc, fdst := unsafe.Add(src, st.Offset), unsafe.Add(dst, st.Offset)
		switch st.Op {
		case opBytes:
			copy(unsafe.Slice((*byte)(fdst), st.Size), unsafe.Slice((*byte)(fsrc), st.Size))
		case opShare:
			gort.TypedMemmove(st.Type.Ptr, fdst, fsrc)
		case opZero:
			for _, b := range unsafe.Slice((*byte)(fsrc), st.Size) {
				if b != 0 {
					return &UnsupportedTypeError{Type: st.Type.Type}
				}
			}
			gort.TypedMemmove(st.Type.Ptr, fdst, fsrc)
		case opHidden:
			c.hidden++
			err := c.copyValue(st.Type, fsrc, fdst)
			c.hidden--
			if err != nil {
				return err
			}
		default:
			if err := c.copyValue(st.Type, fsrc, fdst); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Copier) copySlice(ut *typ.UniType, src, dst unsafe.Pointer) error {
	si := ut.Ext.(*typ.SliceTypeInfo)
	srcHdr := (*gort.SliceHeader)(src)
	if srcHdr.Data == nil || srcHdr.Len == 0 {
		// Preserve nil vs empty distinction: a nil source stays nil.
		if srcHdr.Data == nil {
			*(*unsafe.Pointer)(unsafe.Pointer(dst)) = nil
			*(*int)(unsafe.Add(unsafe.Pointer(dst), unsafe.Sizeof(uintptr(0)))) = 0
			*(*int)(unsafe.Add(unsafe.Pointer(dst), 2*unsafe.Sizeof(uintptr(0)))) = 0
			return nil
		}
	}

	elemUT := si.ElemType
	elemSize := elemUT.Size

	ref := srcRef{ut.Ptr, srcHdr.Data, srcHdr.Len}
	if si.ElemHasPtr {
		if existing, ok := c.openCopy(ref); ok {
			*(*gort.SliceHeader)(dst) = gort.SliceHeader{Data: existing, Len: srcHdr.Len, Cap: srcHdr.Len}
			return nil
		}
	}

	// Allocate destination backing array with the correct element type so
	// the GC can scan pointer-bearing elements.
	dstData := gort.UnsafeNewArray(elemUT.Ptr, srcHdr.Len)
	dstHdr := (*gort.SliceHeader)(dst)
	dstHdr.Data = dstData
	dstHdr.Len = srcHdr.Len
	dstHdr.Cap = srcHdr.Len

	// Element-wise deep copy. We cannot use gort.TypedSliceCopy here because
	// that is a shallow memmove; we must recurse for any element containing
	// pointers, strings, slices, maps, etc.
	//
	// Fast path: if the element type is plain bytes, a single copy over the
	// whole run is correct and much faster than recursing per element.
	if !si.ElemHasPtr && !holdsLock(elemUT.Type) {
		// Not TypedSliceCopy: the runtime's function assumes that elements
		// hold pointers, and throws on an unaligned size during a mark phase.
		gort.Memmove(dstData, srcHdr.Data, uintptr(srcHdr.Len)*elemSize)
		return nil
	}

	scanned := c.pushOpen(ref, dstData)
	for i := 0; i < srcHdr.Len; i++ {
		esrc := unsafe.Add(srcHdr.Data, uintptr(i)*elemSize)
		edst := unsafe.Add(dstData, uintptr(i)*elemSize)
		if err := c.copyNested(elemUT, esrc, edst); err != nil {
			return err
		}
	}
	c.popOpen(ref, scanned)
	return nil
}

func (c *Copier) copyArray(ut *typ.UniType, src, dst unsafe.Pointer) error {
	ai := ut.Ext.(*typ.ArrayTypeInfo)
	elemUT := ai.ElemType
	elemSize := elemUT.Size

	// Arrays are inline storage; no allocation. Same scalar fast path as
	// slices.
	if !ai.ElemHasPtr && !holdsLock(elemUT.Type) {
		gort.TypedMemmove(ut.Ptr, dst, src)
		return nil
	}

	for i := 0; i < ai.ArrayLen; i++ {
		esrc := unsafe.Add(src, uintptr(i)*elemSize)
		edst := unsafe.Add(dst, uintptr(i)*elemSize)
		if err := c.copyNested(elemUT, esrc, edst); err != nil {
			return err
		}
	}
	return nil
}

func (c *Copier) copyPointer(ut *typ.UniType, src, dst unsafe.Pointer) error {
	pi := ut.Ext.(*typ.PointerTypeInfo)
	srcElem := *(*unsafe.Pointer)(src)
	if srcElem == nil {
		// nil pointer copies as nil.
		*(*unsafe.Pointer)(dst) = nil
		return nil
	}

	if pi.ElemType.Ptr == locationRType || pi.ElemType.Ptr == rtypeRType {
		gort.TypedMemmove(ut.Ptr, dst, src)
		return nil
	}

	// The visiting map keeps shared pointers shared and closes pointer cycles.
	ref := srcRef{rtype: pi.ElemType.Ptr, ptr: srcElem}
	if existing, ok := c.visit[ref]; ok {
		*(*unsafe.Pointer)(dst) = existing
		return nil
	}
	dstElem := gort.UnsafeNew(pi.ElemType.Ptr)
	*(*unsafe.Pointer)(dst) = dstElem
	c.markVisited(ref, dstElem)
	return c.copyNested(pi.ElemType, srcElem, dstElem)
}

func (c *Copier) copyMap(ut *typ.UniType, src, dst unsafe.Pointer) error {
	mi := ut.Ext.(*typ.MapTypeInfo)
	srcMap := *(*unsafe.Pointer)(src)
	if srcMap == nil {
		*(*unsafe.Pointer)(dst) = nil
		return nil
	}

	ref := srcRef{rtype: ut.Ptr, ptr: srcMap}
	if existing, ok := c.openCopy(ref); ok {
		*(*unsafe.Pointer)(dst) = existing
		return nil
	}

	// Allocate an empty destination map of the same type. MapLen gives the
	// prealloc hint to avoid rehashing during copy.
	hint := gort.MapLen(srcMap)
	dstMap := gort.MakeMap(ut.Ptr, hint, nil)
	*(*unsafe.Pointer)(dst) = dstMap
	scanned := c.pushOpen(ref, dstMap)

	keyUT := mi.KeyType
	valUT := mi.ValType
	keySize := keyUT.Size
	valSize := valUT.Size

	// Iterate the source map via the runtime iterator. MapsIterKey/Elem
	// return pointers valid only until MapsIterNext is called, so we deep
	// copy each entry in-place before advancing.
	var it gort.MapsIter
	gort.MapsIterInit(ut.Ptr, srcMap, &it)
	for gort.MapsIterKey(&it) != nil {
		keyPtr := gort.MapsIterKey(&it)
		elemPtr := gort.MapsIterElem(&it)

		// Map keys are not deep-copied: keys are immutable by Go spec
		// (strings, numbers, bools, comparable structs/arrays of these).
		// MapAssign returns a slot to write the value into; we copy the
		// key into the slot's key side, then deep-copy the value.
		dstElemSlot := gort.MapAssign(ut.Ptr, dstMap, keyPtr)
		if err := c.copyNested(valUT, elemPtr, dstElemSlot); err != nil {
			return err
		}
		_ = keySize
		_ = valSize
		gort.MapsIterNext(&it)
	}
	c.popOpen(ref, scanned)
	return nil
}

// copyInterface handles KindAny (empty interface) and KindIface (non-empty
// interface). The dynamic type is read directly from the interface header
// via gort.EfaceRType / gort.IfaceConcreteRType, then the runtime rtype is
// rewrapped into a reflect.Type via gort.TypeFromRType so it can key into
// typ.UniTypeOf's cache. No reflect.Value boxing occurs on the hot path.
//
// Cycle safety: a pointer, slice or map boxed in an interface goes through the
// same bookkeeping as one in a typed field. The box itself needs none, since an
// interface payload is immutable and cannot lead back to itself directly.
func (c *Copier) copyInterface(ut *typ.UniType, src, dst unsafe.Pointer) error {
	hdr := (*[2]unsafe.Pointer)(src)
	if hdr[0] == nil {
		// Nil interface. A nil data word alone is a typed nil, which keeps
		// its type.
		*(*[2]unsafe.Pointer)(dst) = [2]unsafe.Pointer{}
		return nil
	}

	// Resolve the concrete rtype. KindAny is eface (word 0 is rtype);
	// KindIface is iface (word 0 is *itab, rtype at offset 8).
	var rtype unsafe.Pointer
	if ut.Kind == typ.KindAny {
		rtype = gort.EfaceRType(src)
	} else {
		rtype = gort.IfaceConcreteRType(src)
	}
	concreteType := gort.TypeFromRType(rtype)
	concreteUT := typ.UniTypeOf(concreteType)

	// The data word points at the concrete value, except for a type Go stores
	// in the word itself: a pointer, a map, or a struct or array of just one.
	direct := typ.IsDirectIface(concreteType)
	srcVal := hdr[1]
	if direct {
		srcVal = unsafe.Pointer(&hdr[1])
	}

	// Allocate destination storage for the concrete value. UnsafeNew gives
	// us zeroed, GC-aware memory of the right type.
	dstVal := gort.UnsafeNew(rtype)

	if err := c.copyNested(concreteUT, srcVal, dstVal); err != nil {
		return err
	}

	// Box the copy in the same form, keeping the original type or itab word.
	boxedData := dstVal
	if direct {
		boxedData = *(*unsafe.Pointer)(dstVal)
	}
	*(*[2]unsafe.Pointer)(dst) = [2]unsafe.Pointer{hdr[0], boxedData}
	return nil
}
