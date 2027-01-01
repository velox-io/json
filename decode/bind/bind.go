// Package bind decodes JSON into Go values described by a vbind.TypeTree
// using the native full-buffered binder.
package bind

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/velox-io/json/gort"
	"github.com/velox-io/json/internal/gbind"
	"github.com/velox-io/json/internal/gdec"
	"github.com/velox-io/json/internal/valueabi"
	"github.com/velox-io/json/jerr"
	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/rtcache"
	"github.com/velox-io/json/vbind"
	"github.com/velox-io/json/vopt"
)

// UnmarshalOption is an alias for vopt.Options
type UnmarshalOption = vopt.Options

// optFlagsOf translates o into the C-side opt flag bits every input model
// shares. The zero-copy bit depends on the input model and is left to the
// entry.
func optFlagsOf(o vopt.Options) uint32 {
	var flags uint32
	if o.Enabled(vopt.FlagUseNumber) {
		flags |= ndec.BindOptUseNumber
	}
	if o.Enabled(vopt.FlagRejectUnknownMembers) {
		flags |= ndec.BindOptDisallowUnknown
	}
	if v, ok := o.Get(vopt.FlagAllowInvalidUTF8); ok && !v {
		flags |= ndec.BindOptStrictScan
	}
	if o.Enabled(vopt.FlagSkipLenient) {
		flags |= ndec.BindOptSkipLenient
	}
	return flags
}

// applyOpts sets p.optFlags and the allocator ceiling for a drive whose input
// cannot be aliased, and returns the resolved options so the entry can reject a
// zero-copy demand.
func applyOpts(p *Parser, opts []UnmarshalOption) vopt.Options {
	o := vopt.Join(opts...)
	p.optFlags = optFlagsOf(o)
	p.applySlotBatchMax(o)
	return o
}

// applySlotBatchMax applies the call's block ceiling. A call that does not name
// the option restores the tree-aware default because parsers are pooled across
// calls, so an earlier call's ceiling must not stick.
func (p *Parser) applySlotBatchMax(o vopt.Options) {
	n, ok := o.SlotBatchMax()
	if !ok || n < 1 || n > vbind.SlotBatchMax {
		p.alloc.SetSlotBatchMax(0)
		return
	}
	p.alloc.SetSlotBatchMax(uint32(n))
}

// contiguousOptFlags resolves o for a drive over caller-owned bytes, which
// zero-copy strings may alias. The default aliases, except on trees carrying
// value.Value or poly fields: their strings flow through the tape and stay
// arena-backed, so an explicit demand there is rejected rather than downgraded.
func contiguousOptFlags(tt *vbind.TypeTree, o vopt.Options) (uint32, error) {
	flags := optFlagsOf(o)
	zeroCopy, named := o.Get(vopt.FlagZeroCopy)
	if tt.HasValueField || tt.HasPolyField {
		if named && zeroCopy {
			return 0, ErrZeroCopyTypedTree
		}
		return flags, nil
	}
	if !named || zeroCopy {
		flags |= ndec.BindOptZeroCopyStr
	}
	return flags, nil
}

// resolveContiguousOpts sets p.optFlags for a drive over caller-owned bytes.
// A call without options takes the shape's precomputed default.
func resolveContiguousOpts(p *Parser, opts []UnmarshalOption) error {
	if len(opts) == 0 {
		p.optFlags = p.defaultOptFlags
		p.alloc.SetSlotBatchMax(0)
		return nil
	}
	o := vopt.Join(opts...)
	flags, err := contiguousOptFlags(p.tt, o)
	if err != nil {
		return err
	}
	p.optFlags = flags
	p.applySlotBatchMax(o)
	return nil
}

// Unmarshal parses JSON data into the value pointed to by v. v must be a non-nil
// pointer, directly or via an interface{}.
func Unmarshal[T any](data []byte, v T, opts ...UnmarshalOption) error {
	rt := reflect.TypeFor[T]()
	var ptr unsafe.Pointer
	var elemType reflect.Type

	if rt.Kind() == reflect.Pointer {
		ptr = *(*unsafe.Pointer)(unsafe.Pointer(&v))
		if ptr == nil {
			return &InvalidUnmarshalError{Type: rt}
		}
		elemType = rt.Elem()
	} else if rt.Kind() == reflect.Interface {
		rv := reflect.ValueOf(v)
		if !rv.IsValid() {
			return &InvalidUnmarshalError{Type: nil}
		}
		if rv.Kind() != reflect.Pointer {
			return &InvalidUnmarshalError{Type: rv.Type()}
		}
		if rv.IsNil() {
			return &InvalidUnmarshalError{Type: rv.Type()}
		}
		ptr = rv.UnsafePointer()
		elemType = rv.Elem().Type()
	} else {
		return &InvalidUnmarshalError{Type: rt}
	}
	if len(data) == 0 {
		return jerr.NewSyntaxErrorWrap("vjson: unexpected end of input", 0, io.ErrUnexpectedEOF)
	}
	sh, err := shapeFor(elemType)
	if err != nil {
		return err
	}
	p := getParser(sh)
	defer putParser(sh, p)
	if err := resolveContiguousOpts(p, opts); err != nil {
		return err
	}
	return p.unmarshal(data, ptr)
}

// Pad returns a buffer holding data followed by PaddingSize bytes of 0x20
// scan sentinel.
//
// If data has at least PaddingSize bytes of spare capacity past its length,
// Pad reuses data's backing array and writes the padding in place. Otherwise
// it allocates a new buffer and copies. The returned slice has len equal to
// len(data) and cap equal to len(data) + PaddingSize.
func Pad(data []byte) []byte {
	n := len(data)
	need := n + ndec.BindScanPad
	if cap(data) >= need {
		out := data[:need:need]
		*(*[ndec.BindScanPad]byte)(unsafe.Pointer(&out[n])) = scanPad
		return out[:n:need]
	}
	out := make([]byte, need)
	copy(out, data)
	*(*[ndec.BindScanPad]byte)(unsafe.Pointer(&out[n])) = scanPad
	return out[:n:need]
}

// UnmarshalPadded parses JSON data into the value pointed to by v using a
// caller-padded buffer. v must be a non-nil pointer, directly or via an
// interface{}.
//
// paddedData must carry at least PaddingSize bytes of 0x20 padding past its
// length; use Pad to construct it. The native parser reads up to 64 bytes
// past the actual JSON end.
func UnmarshalPadded[T any](paddedData []byte, v T, opts ...UnmarshalOption) error {
	rt := reflect.TypeFor[T]()
	var ptr unsafe.Pointer
	var elemType reflect.Type

	if rt.Kind() == reflect.Pointer {
		ptr = *(*unsafe.Pointer)(unsafe.Pointer(&v))
		if ptr == nil {
			return &InvalidUnmarshalError{Type: rt}
		}
		elemType = rt.Elem()
	} else if rt.Kind() == reflect.Interface {
		rv := reflect.ValueOf(v)
		if !rv.IsValid() {
			return &InvalidUnmarshalError{Type: nil}
		}
		if rv.Kind() != reflect.Pointer {
			return &InvalidUnmarshalError{Type: rv.Type()}
		}
		if rv.IsNil() {
			return &InvalidUnmarshalError{Type: rv.Type()}
		}
		ptr = rv.UnsafePointer()
		elemType = rv.Elem().Type()
	} else {
		return &InvalidUnmarshalError{Type: rt}
	}
	if len(paddedData) == 0 {
		return jerr.NewSyntaxErrorWrap("vjson: unexpected end of input", 0, io.ErrUnexpectedEOF)
	}
	if err := checkPadded(paddedData); err != nil {
		return err
	}
	sh, err := shapeFor(elemType)
	if err != nil {
		return err
	}
	p := getParser(sh)
	defer putParser(sh, p)
	if err := resolveContiguousOpts(p, opts); err != nil {
		return err
	}
	return p.unmarshalPadded(paddedData, ptr, nil)
}

// shape is the immutable binding plan and parser pool for one Go root type.
type shape struct {
	tt *vbind.TypeTree
	// ctxTemplate holds the shape fields of BindContext, installed once into
	// each parser's machine. Its per-call fields stay zero.
	ctxTemplate ndec.BindContext

	// defaultOptFlags is contiguousOptFlags over the zero Config, the flag set
	// of a contiguous drive called without options.
	defaultOptFlags uint32

	// rtp keys this shape's parsers in parserReserve. Held here because Put
	// sites have the shape but not the reflect.Type it was built from.
	rtp uintptr

	// inFlight counts parsers borrowed from parserPool, distinguishing
	// reserve-eligible surplus from the pool's sole parser. A hot slot borrow
	// bypasses the pool and stays uncounted.
	inFlight atomic.Int32

	// hot parks one parser outside sync.Pool, so a serial caller borrows and
	// returns it with one swap and one CAS instead of a pool pin and the
	// inFlight pair. The slot roots its parser for the shape's lifetime, so
	// hotParserMax admits only small-document scratch.
	hot atomic.Pointer[Parser]

	parserPool sync.Pool // *Parser

	gplan goPlan
}

// Parser is reusable state for one caller decoding one root type. Not safe
// for concurrent use; give each goroutine its own Parser or use package
// Unmarshal to borrow from the pool.
type Parser struct {
	*shape

	alloc      *vbind.Allocator
	machine    []byte
	atofBuf    []byte // atof_ctx storage
	structural []uint32
	padBuf     []byte
	keyMemo    []byte      // native key transition memo; the machine names it
	gstate     gbind.State // Go engine bind storage
	optFlags   uint32      // BIND_OPT_* bits of the current call; setCallCtx installs them

	// counted records that getParser charged this borrow to inFlight, so
	// putParser releases exactly what was charged.
	counted bool

	// mapDrain backs drainAllMapSlots. One instance suffices because FLUSH
	// handling is synchronous and the only user code it runs, key hooks, sees
	// no handle on this Parser, so drains never nest.
	mapDrain mapDrainScratch

	// mapKeys is the key storage every map drain of this Parser converts
	// non-string keys into.
	mapKeys vbind.KeyScratch

	// failed collects the current root drive's hook and map-key failures;
	// driveRoot resets it.
	failed deferredErrs

	// recordTargets roots the targets of the staged deferred records, by
	// record index; recordsRooted counts them. runNative documents why.
	recordTargets [vbind.DeferredDrainRecords]unsafe.Pointer
	recordsRooted int

	// streamScopes is the stack of active stream scopes.
	streamScopes []streamScopeEntry

	// tapeScope is the innermost stream scope with a tape arena view, or nil.
	tapeScope *scopeViews

	// tapeShared reports that the destination of the current drive holds a Value
	// whose doc already points into the tape arena.
	tapeShared bool

	// doc roots what the machine's ValueDoc slot names; see setDoc.
	doc *valueabi.Doc

	// src is the source of the active contiguous drive: the padded document
	// for an unmarshal call, or the walked document's source for a tape-bind
	// walk. Nil while the feed driver owns the input; curSrc reads the live
	// window then.
	src []byte

	// pathSrc is the active drive's source when it holds the bound value from
	// its root, with pathBase the document offset of its first byte. Errors
	// raised inside a deferred drain resolve their field path against it.
	// Nil when the source is a sliding window or a tape walk's document.
	pathSrc  []byte
	pathBase uint64
	// pathEnds reports that the input ends with pathSrc, so a value cut off
	// there is truncated.
	pathEnds bool

	// aliasSrc is the caller-owned original this call's zero-copy aliases
	// reference when src is an internal copy of it. It is also the GC root
	// for that backing through the native call, which otherwise outlives
	// padInputInto's last read of it. Nil on every direct padded drive.
	aliasSrc []byte

	// feed is the active streaming-input driver state. Nil on contiguous
	// calls; serveYield consults it for BindYieldInput and error rebasing.
	feed *feedState
}

// NewParserForType creates a Parser bound to t. Shape construction is shared
// through the cache; mutable parser resources are owned by the returned Parser.
func NewParserForType(t reflect.Type) (*Parser, error) {
	sh, err := shapeFor(t)
	if err != nil {
		return nil, err
	}
	return newParserFromShape(sh), nil
}

// NewParser is a convenience wrapper over NewParserForType using reflect.TypeFor[T].
func NewParser[T any]() (*Parser, error) {
	return NewParserForType(reflect.TypeFor[T]())
}

func newParserFromShape(sh *shape) *Parser {
	p := &Parser{
		shape:   sh,
		alloc:   vbind.NewAllocator(sh.tt),
		machine: make([]byte, ndec.BindMachineSize),
		atofBuf: make([]byte, ndec.AtofStateSize),
		keyMemo: make([]byte, sh.tt.KeyMemoLen),
	}
	// Slot classes, atof storage, the fixed-size drain staging buffers, and
	// the shape's context fields are constant for the Parser's lifetime, so
	// they are burned into the bridge once. Each drive writes only the
	// per-call fields through setCallCtx.
	m := (*ndec.BindMachine)(unsafe.Pointer(unsafe.SliceData(p.machine)))
	m.Alloc.SlotClasses = unsafe.SliceData(p.alloc.Slots)
	m.Core.Atof = uintptr(unsafe.Pointer(unsafe.SliceData(p.atofBuf)))
	*m.KeyMemo() = unsafe.SliceData(p.keyMemo)
	m.Ctx = sh.ctxTemplate
	m.Alloc.DeferredDrain = unsafe.SliceData(p.alloc.DeferredDrain)
	m.Alloc.DeferredDrainCap = uint32(cap(p.alloc.DeferredDrain))
	m.Alloc.MapBuf = unsafe.SliceData(p.alloc.MapBuf)
	m.Alloc.MapBufCap = uint32(cap(p.alloc.MapBuf))
	return p
}

// setCallCtx writes every per-call BindContext field. Neither Go nor native
// writes the shape fields after construction, so overwriting the per-call
// set fully resets the context for the next drive.
func (p *Parser) setCallCtx(m *ndec.BindMachine, src *byte, srcLen uint64, rootDst unsafe.Pointer,
	aliasDelta uintptr, viewMode uint32) {
	m.Ctx.Src = src
	m.Ctx.SrcLen = srcLen
	m.Ctx.RootViewMode = viewMode
	m.Ctx.RootDst = rootDst
	m.Ctx.OptFlags = p.optFlags
	m.Ctx.SrcAliasDelta = aliasDelta
}

// resetDrainCursors empties the deferred and map staging buffers, whose
// backings are bound once in newParserFromShape.
func resetDrainCursors(allocABI *ndec.BindAllocator) {
	allocABI.DeferredDrainUsed = 0
	allocABI.MapBufUsed = 0
}

// RefreshAllocatorStats is a test-only hook for the vbind SlotClass stats facility.
func (p *Parser) RefreshAllocatorStats() {
	vbind.RefreshFinalBatch(p.alloc)
}

// SnapshotOffsets records per-SlotClass Offset for consumption delta accounting.
// Test-only hook.
func (p *Parser) SnapshotOffsets() vbind.OffsetSnapshot {
	return p.alloc.SnapshotOffsets()
}

// ConsumedSince returns per-class slot consumption since the snapshot. Test-only hook.
func (p *Parser) ConsumedSince(s vbind.OffsetSnapshot) []uint32 {
	return p.alloc.ConsumedSince(s)
}

// RetainedCount reports the Allocator's current staged-backing count. Test-only hook.
func (p *Parser) RetainedCount() int {
	return p.alloc.RetainedCount()
}

// FinalOffsets returns the current per-SlotClass Offset. Test-only hook.
func (p *Parser) FinalOffsets() []uint32 {
	out := make([]uint32, len(p.alloc.Slots))
	for i := range p.alloc.Slots {
		out[i] = p.alloc.Slots[i].Offset
	}
	return out
}

// FinalSlotState returns the live MuBlock/Cap/Limit/Offset for each SlotClass.
// Test-only hook for debugging EWMA convergence.
func (p *Parser) FinalSlotState() (muBlock, cap, limit, offset []uint32) {
	return vbind.LiveSlotState(p.alloc)
}

// Unmarshal parses data into dst. dst must be a non-nil *T matching the type
// the Parser was created for, the hot path does not recheck that contract.
func (p *Parser) Unmarshal(data []byte, dst any, opts ...UnmarshalOption) error {
	rt := reflect.TypeOf(dst)
	if rt == nil || rt.Kind() != reflect.Pointer {
		return &InvalidUnmarshalError{Type: rt}
	}
	dstPtr := (*gort.GoIface)(unsafe.Pointer(&dst)).Data
	if dstPtr == nil {
		return &InvalidUnmarshalError{Type: rt}
	}
	if len(data) == 0 {
		return jerr.NewSyntaxErrorWrap("vjson: unexpected end of input", 0, io.ErrUnexpectedEOF)
	}
	if err := resolveContiguousOpts(p, opts); err != nil {
		return err
	}
	return p.unmarshal(data, dstPtr)
}

// UnmarshalPadded parses paddedData into dst. dst must be a non-nil *T
// matching the Parser's type.
func (p *Parser) UnmarshalPadded(paddedData []byte, dst any, opts ...UnmarshalOption) error {
	rt := reflect.TypeOf(dst)
	if rt == nil || rt.Kind() != reflect.Pointer {
		return &InvalidUnmarshalError{Type: rt}
	}
	dstPtr := (*gort.GoIface)(unsafe.Pointer(&dst)).Data
	if dstPtr == nil {
		return &InvalidUnmarshalError{Type: rt}
	}
	if len(paddedData) == 0 {
		return jerr.NewSyntaxErrorWrap("vjson: unexpected end of input", 0, io.ErrUnexpectedEOF)
	}
	if err := checkPadded(paddedData); err != nil {
		return err
	}
	if err := resolveContiguousOpts(p, opts); err != nil {
		return err
	}
	return p.unmarshalPadded(paddedData, dstPtr, nil)
}

var shapeCache rtcache.Cache[*shape]

// parserReserve retains surplus parsers by root type across sync.Pool eviction.
var parserReserve = rtcache.NewObjPool(parserFootprint, 0, 0)

// hotParserMax bounds the footprint a parser may carry into a shape's hot
// slot. The slot is a strong root, so a parser that grew on a large document
// returns to sync.Pool, where GC can still reclaim it. A large parse also
// amortizes the pool cost the slot would save.
const hotParserMax = 256 << 10

// hotSlotsDisabled keeps putParser from parking parsers in hot slots. It is a
// test hook, set together with the reserve, for observing reclamation.
var hotSlotsDisabled atomic.Bool

// setParserReserveEnabled toggles the resident parser floor and clears it when
// disabled. It is a test hook for observing parser reclamation. Hot slots
// follow it: a disabled slot admits nothing, and the parser it held drains on
// the next borrow.
func setParserReserveEnabled(on bool) {
	hotSlotsDisabled.Store(!on)
	parserReserve.SetEnabled(on)
}

// parserFootprint reports the retained bytes of a pooled Parser, for the reserve's
// admission and budget accounting.
func parserFootprint(p *Parser) int {
	return len(p.machine) + len(p.atofBuf) + len(p.keyMemo) + cap(p.padBuf) + cap(p.structural)*4 + p.gstate.Footprint() +
		p.alloc.Footprint()
}

// getParser borrows a Parser for this shape, preferring the hot slot. A pool
// borrow counts as in flight, so putParser can tell whether the pool has
// surplus to spare. Callers must pair it with putParser.
func getParser(sh *shape) *Parser {
	if bypassParserCache {
		return sh.parserPool.Get().(*Parser)
	}
	if p := sh.hot.Swap(nil); p != nil {
		p.counted = false
		return p
	}
	sh.inFlight.Add(1)
	p := sh.parserPool.Get().(*Parser)
	p.counted = true
	return p
}

// putParser parks p in the hot slot when the slot is empty and p fits
// hotParserMax. Otherwise p joins the reserve only when another pool parser
// for this shape remains in flight, which preserves one parser in the pool.
func putParser(sh *shape, p *Parser) {
	if bypassParserCache {
		sh.parserPool.Put(p)
		return
	}
	var others int32
	if p.counted {
		others = sh.inFlight.Add(-1)
	} else {
		others = sh.inFlight.Load()
	}
	if !hotSlotsDisabled.Load() && parserFootprint(p) <= hotParserMax &&
		sh.hot.CompareAndSwap(nil, p) {
		return
	}
	if others > 0 && parserReserve.Offer(sh.rtp, p) {
		return
	}
	sh.parserPool.Put(p)
}

// shapeFor returns the canonical shape for t within this process. A warm type
// hits the cache without constructing the build closure.
func shapeFor(t reflect.Type) (*shape, error) {
	rtp := uintptr(gort.TypePtr(t))
	if sh, ok := shapeCache.Lookup(rtp); ok {
		return sh, nil
	}
	return shapeCache.GetOrBuild(rtp, func() (*shape, error) {
		return buildShape(rtp, t)
	})
}

func buildShape(rtp uintptr, t reflect.Type) (*shape, error) {
	tt, err := vbind.TypeTreeOf(t)
	if err != nil {
		return nil, err
	}
	sh := &shape{
		tt:  tt,
		rtp: rtp,
		ctxTemplate: ndec.BindContext{
			Types:      unsafe.SliceData(tt.Types),
			RootType:   tt.Root,
			AnyTypeIdx: tt.AnyTypeIdx,
			Polys:      unsafe.SliceData(tt.Polys),
			// The bind machine reads the field-name lookup blob from TypeMeta.
			TypeMeta: unsafe.SliceData(tt.TypeMeta),
		},
	}

	// The zero Config demands nothing, so it cannot fail.
	sh.defaultOptFlags, _ = contiguousOptFlags(tt, vopt.Options{})

	// The Go engine view is built with the shape, so the cache's publication
	// orders its write; the differential build defers it to the first Go bind.
	sh.gplan.build(tt)

	// A warm parser from the reserve outlives the pool's GC-driven eviction, so
	// New prefers one over building cold.
	sh.parserPool.New = func() any {
		if p := parserReserve.Take(sh.rtp); p != nil {
			return p
		}
		return newParserFromShape(sh)
	}
	return sh, nil
}

// scanPad is the 0x20 fill written past src so the SIMD scanner can read past srcLen without
// faulting: 0x20 (space) can never open or close a token, so reads into the pad are inert.
var scanPad = func() [ndec.BindScanPad]byte {
	var p [ndec.BindScanPad]byte
	for i := range p {
		p[i] = 0x20
	}
	return p
}()

// padInputInto returns data backed by p.padBuf with BindScanPad bytes of scan padding in capacity.
// Reusing padBuf avoids allocating on same-type steady-state parses.
func (p *Parser) padInputInto(data []byte) []byte {
	n := len(data)
	need := n + ndec.BindScanPad
	if cap(p.padBuf) < need {
		newCap := need
		if g := cap(p.padBuf) * 2; g > newCap {
			newCap = g
		}
		p.padBuf = make([]byte, newCap)
	}
	buf := p.padBuf[:need]
	copy(buf, data)
	*(*[ndec.BindScanPad]byte)(unsafe.Pointer(&buf[n])) = scanPad
	return buf[:n:need]
}

// syncStructural sizes the structural-index scan buffer for this parse
// (srcLen+64 u32 slots) and syncs the base/cap into the Alloc ABI view.
//
// A regrow orphans the current backing, whose only GC root is *structural;
// DropStructuralViews clears the machine's views into it while that root is
// still live.
func syncStructural(m *ndec.BindMachine, structural *[]uint32, srcLen int) {
	allocABI := &m.Alloc
	needCap := srcLen + 64
	if cap(*structural) < needCap {
		m.DropStructuralViews()
		*structural = make([]uint32, needCap)
	} else {
		*structural = (*structural)[:needCap]
	}
	allocABI.Structural = unsafe.SliceData(*structural)
	allocABI.StructuralCap = uint32(len(*structural))
}

// syncStrArena ensures the string arena has room for this parse and syncs
// the writable view's base/cap into the Alloc ABI view. The arena is pooled
// on the Allocator, cursor is amortized across parses.
func syncStrArena(alloc *vbind.Allocator, allocABI *ndec.BindAllocator, srcLen, need int) {
	alloc.EnsureStrArena(srcLen, need)
	allocABI.StrArena = (*byte)(unsafe.SliceData(alloc.StrArena))
	allocABI.StrArenaCap = uint64(cap(alloc.StrArena))
}

// scanMode is the structural scan policy of the current call.
func (p *Parser) scanMode() gdec.ScanMode {
	if p.optFlags&ndec.BindOptStrictScan != 0 {
		return gdec.ScanStrict
	}
	return gdec.ScanLax
}

// walkCompleted reports whether err is a type mismatch of a walk that ended.
// A walk that recorded the mismatch and carried on bound every later value, so
// its staged map entries and deferred records are whole, and the destination
// completes as best it can, like encoding/json. A walk that aborted on the
// mismatch matches as well, and its staged hooks run
// (TestFuzzFindingHooksRunBeforeFailure). walkConsumed tells the two apart.
func walkCompleted(m *ndec.BindMachine, err error) bool {
	var ute *UnmarshalTypeError
	return m.Core.Phase == ndec.BindPhaseDocumentEnd && errors.As(err, &ute)
}

// walkConsumed reports whether the ended walk consumed the whole root value,
// which leaves the cursor at the next one. An abort ends at the same phase, but
// inside a container or without a recorded mismatch: every root that records
// one skips on to its end.
func walkConsumed(m *ndec.BindMachine) bool {
	return m.Core.Phase == ndec.BindPhaseDocumentEnd && m.Core.Depth == 0 &&
		(m.Yield.PendingAction == ndec.BindYieldNone || m.Core.FirstErrorKind != 0)
}

// settleAfterWalkError publishes the staged entries of a completed walk that
// returns err. The walk error keeps precedence over drain failures.
func (p *Parser) settleAfterWalkError(m *ndec.BindMachine, err error) {
	if walkCompleted(m, err) {
		_ = p.settleStaged(m)
	}
}

// sealFailedArenas advances past what a failed parse wrote and caller-visible
// values may already reference, so later calls begin after that extent.
func (p *Parser) sealFailedArenas(m *ndec.BindMachine) {
	if used := m.Core.StrUsed; used <= uint64(cap(p.alloc.StrArena)) {
		p.alloc.CommitStrArena(int(used))
	}
	p.sealFailedTape(m)
}

// sealFailedTape keeps the tape words of a failed parse when a Value in the
// destination reads them. Every other doc publishes only on success.
func (p *Parser) sealFailedTape(m *ndec.BindMachine) {
	if used := m.Alloc.TapeUsed; p.tapeShared && used <= uint64(cap(p.alloc.TapeArena)) {
		p.alloc.CommitTapeArena(int(used))
	}
	p.tapeShared = false
}

// maxSeamDistance is the 31-bit word distance encoded by each seam field. It
// must match TAPE_SEAM_MASK in the native tape ABI and seamMask in value. It is
// a variable only so tests can reach the limit without gigabytes of input.
var maxSeamDistance = 0x7FFFFFFF

// checkTapeWords rejects a tape need no seam could span. Callers check before
// growing, so a rejected input leaves the pooled arena as it was.
func checkTapeWords(words int) error {
	if words > maxSeamDistance {
		return fmt.Errorf("vjson: input too large: a %d-word tape arena exceeds the %d-word seam distance limit",
			words, maxSeamDistance)
	}
	return nil
}

// checkStrBound rejects a string arena whose offsets would not fit the 32 bits
// a tape word gives them.
func checkStrBound(bound int) error {
	if uint64(bound) > maxStrOffset {
		return fmt.Errorf("vjson: input too large: a %d-byte string arena exceeds the %d-byte offset limit",
			bound, maxStrOffset)
	}
	return nil
}

// storesStrOffsets reports whether binding this tree keeps 32-bit string arena
// offsets: in tape words, or in the records of TextUnmarshaler and base64
// []byte values. Other trees store pointers and may stream longer values. It
// scans the types, so callers ask only once a bound is past the limit.
func (p *Parser) storesStrOffsets() bool {
	if p.tt.HasValueField || p.tt.HasPolyField {
		return true
	}
	for i := range p.tt.Types {
		t := &p.tt.Types[i]
		switch t.Kind {
		case vbind.KindTextUnmarshaler:
			return true
		case vbind.KindSlice:
			if p.tt.Types[t.ChildIndex(&p.tt.Types[0])].Kind == vbind.KindUint8 {
				return true
			}
		}
	}
	return false
}

// maxStrOffset is a variable only so tests can reach it without gigabytes of
// input.
var maxStrOffset uint64 = math.MaxUint32

// syncTapeArena installs a fresh ABI view with TapeUsed reset. Its capacity is
// limited to the 31-bit seam distance so unchecked seam writes remain
// representable.
//
// Native compares TapeArenaCap with the bound its scan measures, which covers
// one level of merged tapes. The view therefore reports the share of one level.
func syncTapeArena(alloc *vbind.Allocator, allocABI *ndec.BindAllocator, words int) error {
	if err := checkTapeWords(words); err != nil {
		return err
	}
	alloc.EnsureTapeArena(words, maxSeamDistance)
	allocABI.TapeArena = (*uint64)(unsafe.SliceData(alloc.TapeArena))
	allocABI.TapeArenaCap = uint64(cap(alloc.TapeArena) / alloc.Tree.TapeLevels)
	allocABI.TapeUsed = 0
	return nil
}

// newDoc installs a fresh Doc that native writes into each Value descriptor.
// publishDoc fills its arena views after native determines their extents. Those
// views retain the same bases used to encode tape and string offsets.
func (p *Parser) newDoc(m *ndec.BindMachine) *valueabi.Doc {
	doc := &valueabi.Doc{}
	p.setDoc(m, doc)
	return doc
}

// setDoc is the only writer of m.Alloc.ValueDoc. The store hands the pointer it
// replaces to the write barrier, and the machine is noscan, so p.doc has to root
// that doc until the slot has let go of it: a document that binds no Value
// leaves the doc with no other reference.
func (p *Parser) setDoc(m *ndec.BindMachine, doc *valueabi.Doc) {
	m.Alloc.ValueDoc = unsafe.Pointer(doc)
	p.doc = doc
}

// publishDoc exposes the source and arena extents whose bases native encoded.
// Tape is stored last to publish the completed document. Feed docs never borrow
// the source, because windows relocate between native runs.
func publishDoc(p *Parser, doc *valueabi.Doc, m *ndec.BindMachine) {
	if doc == nil {
		return
	}
	doc.StrArena = p.alloc.StrArena[:m.Core.StrUsed]
	doc.Src = p.docSrc()
	doc.Tape = p.alloc.TapeArena[:m.Alloc.TapeUsed]
}

func (p *Parser) unmarshal(data []byte, rootDst unsafe.Pointer) error {
	if useGoCore() {
		// The Go engine reads no padding, so the caller's bytes serve directly.
		return p.goUnmarshal(data, rootDst, nil)
	}
	return p.unmarshalPadded(p.padInputInto(data), rootDst, data)
}

// checkPadded verifies the caller-supplied padded buffer meets the scan sentinel contract:
// at least BindScanPad bytes of capacity past len, all 0x20.
func checkPadded(paddedData []byte) error {
	n := len(paddedData)
	if cap(paddedData)-n < ndec.BindScanPad {
		return fmt.Errorf("vjson: padded buffer must have at least %d bytes of capacity past len", ndec.BindScanPad)
	}
	w := (*[ndec.BindScanPad / 8]uint64)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(paddedData)), uintptr(n)))
	const sp = uint64(0x2020202020202020)
	acc := w[0] ^ sp
	acc |= w[1] ^ sp
	acc |= w[2] ^ sp
	acc |= w[3] ^ sp
	acc |= w[4] ^ sp
	acc |= w[5] ^ sp
	acc |= w[6] ^ sp
	acc |= w[7] ^ sp
	if acc != 0 {
		return errors.New("vjson: padded buffer tail must be all 0x20")
	}
	return nil
}

func (p *Parser) unmarshalPadded(src []byte, rootDst unsafe.Pointer, aliasSrc []byte) error {
	if useGoCore() {
		return p.goUnmarshal(src, rootDst, aliasSrc)
	}
	srcLen := len(src)
	p.src = src
	p.pathSrc, p.pathBase, p.pathEnds = src, 0, true
	p.aliasSrc = aliasSrc

	m := (*ndec.BindMachine)(unsafe.Pointer(unsafe.SliceData(p.machine)))
	alloc := p.alloc
	allocABI := &m.Alloc
	m.Core.Phase = 0 // Select the native root bootstrap phase.
	// The cleanup below seals the string arena up to StrUsed, so the previous
	// call's extent and its shared tape must be gone before any exit can run it.
	m.Core.StrUsed = 0
	p.tapeShared = false

	// committed flips once the arenas advance past this parse's output. Every
	// other exit, an error or a panic escaping a user hook, seals the string
	// bytes already written: destination strings may reference them. The
	// cleanup is registered ahead of the first borrow it undoes.
	committed := false
	defer func() {
		if !committed {
			p.sealFailedArenas(m)
		}
		p.dropRecordTargets()
		m.DropTapeViews(p.structural)
		alloc.Release() // Publish native writes, then stage reusable backings.
		// Clear borrowed ABI pointers before the machine is reused. KeepAlive
		// preserves their Go owners through the final stores.
		p.src = nil
		p.pathSrc = nil
		p.aliasSrc = nil
		m.DropWindowView()
		m.Ctx.RootDst = nil
		p.setDoc(m, nil)
		runtime.KeepAlive(rootDst) // Preserve ownership through ABI pointer clearing.
		runtime.KeepAlive(src)
		runtime.KeepAlive(aliasSrc) // Roots the zero-copy aliased backing.
	}()

	// Each call starts with an empty stream scope stack.
	p.streamScopes = p.streamScopes[:0]
	p.tapeScope, p.tapeShared = nil, false

	// A copied drive is byte-identical to the caller-owned original over
	// [0, srcLen), so the alias delta rebases every zero-copy alias from the
	// scan buffer back into the caller's backing.
	var aliasDelta uintptr
	if aliasSrc != nil {
		aliasDelta = uintptr(unsafe.Pointer(unsafe.SliceData(src))) -
			uintptr(unsafe.Pointer(unsafe.SliceData(aliasSrc)))
	}
	// Src and RootDst are borrowed for the native call.
	p.setCallCtx(m, unsafe.SliceData(src), uint64(srcLen), rootDst, aliasDelta, 0)

	// Align the real allocator (alloc) with the machine's ABI view (allocABI):
	// each field below mirrors allocator-owned state into the C-visible struct.
	// Structural indexes are 32-bit source offsets and never exceed this bound,
	// so the check covers them as well.
	strNeed := p.tt.StrArenaBound(srcLen)
	if err := checkStrBound(strNeed); err != nil {
		return err
	}
	syncStructural(m, &p.structural, srcLen)
	if p.tt.HasStreamField {
		// Scoped views bound stream content; level zero backs root content
		// alone but still needs the full input bound until the first scope.
		alloc.EnsureStrArenaExact(strNeed)
		allocABI.StrArena = (*byte)(unsafe.SliceData(alloc.StrArena))
		allocABI.StrArenaCap = uint64(cap(alloc.StrArena))
	} else {
		syncStrArena(alloc, allocABI, srcLen, strNeed)
	}
	allocABI.StrGenStart = 0

	var valueDoc *valueabi.Doc
	tape := p.tt.HasValueField || p.tt.HasPolyField
	if tape {
		var err error
		if valueDoc, err = p.syncTapeDrive(m, srcLen); err != nil {
			return err
		}
	} else {
		// Drop any arena view a prior tape-bind walk left on this machine.
		allocABI.TapeArena = nil
		allocABI.TapeArenaCap = 0
		allocABI.TapeUsed = 0
		p.setDoc(m, nil)
	}

	resetDrainCursors(allocABI)

	// The detach budget is charged in document bytes: this parse's output is
	// what a retained backing link would pin live.
	alloc.NoteParsedBytes(srcLen)

	if err := p.driveRoot(m); err != nil {
		p.settleAfterWalkError(m, err)
		return err
	}
	// Object close may leave complete entries after the final
	// BindYieldFlushMap, so completion drains the remainder.
	if err := p.settleStaged(m); err != nil {
		return err
	}

	// Native coordinates are relative to the current arena views, so the doc
	// publishes before either commit advances them.
	publishDoc(p, valueDoc, m)
	alloc.CommitStrArena(int(m.Core.StrUsed))
	committed = true
	if tape {
		alloc.CommitTapeArena(int(m.Alloc.TapeUsed))
		// A completed scan contributes the reusable sizing bound.
		alloc.NoteTapeBound(int(m.Alloc.TapeNeed))
	}
	return nil
}

// scanBoundFits reports whether the tape bound native measures for src fits the
// 32 bits it is summed in; a wrapped bound would undersize the arena. The sum
// charges a structural character up to 7/2 words, the scalar next to it two,
// and a quote half a word.
func scanBoundFits(src []byte) bool {
	if uint64(len(src)) <= math.MaxUint32/4 {
		return true
	}
	ops := 1
	for _, c := range []byte("{}[]:,") {
		ops += bytes.Count(src, []byte{c})
	}
	return uint64(ops)*11/2+uint64(bytes.Count(src, []byte{'"'}))/2 <= math.MaxUint32
}

// syncTapeDrive sizes and installs the tape arena for a contiguous drive over
// a tree that routes through the tape. It returns the doc to publish when the
// tree holds a Value field, and nil otherwise.
func (p *Parser) syncTapeDrive(m *ndec.BindMachine, srcLen int) (*valueabi.Doc, error) {
	alloc := p.alloc
	allocABI := &m.Alloc
	// The native scan computes the tape bound before writing. Go supplies an
	// initial guess and grows to TapeNeed on a BindYieldTapeArena yield.
	// TAPE_DUAL includes the split-tape surcharge in the scan bound.
	// Every bound below covers one level of merged tapes.
	levels := p.tt.TapeLevels
	measured := scanBoundFits(p.src)
	if measured {
		m.Ctx.OptFlags |= ndec.BindOptSizeTape
		if p.tt.HasSplitTape {
			m.Ctx.OptFlags |= ndec.BindOptTapeDual
		}
	}
	ceiling := srcLen
	if p.tt.HasSplitTape {
		if k := p.tt.SplitTapeSites; k != vbind.SplitTapeSitesUnbounded {
			ceiling = srcLen + 2*k
		} else {
			ceiling = 2 * srcLen
		}
	}
	ceiling += 3
	// Native clamps its measured bound to this ceiling before requesting growth.
	// It saturates, as a wrapped ceiling would undersize the arena.
	allocABI.TapeNeed = uint32(min(ceiling, math.MaxUint32))
	// Allocate a bounded initial guess; token-dense input grows to TapeNeed.
	guess := min(srcLen/8+64, ceiling)
	// Reuse the completed-scan high-water mark with growth headroom.
	if hw := alloc.TapeHighWater(); hw > 0 {
		guess = min(max(guess, hw+hw/4+16), ceiling)
	}
	if measured {
		// Only the scanned need decides whether the input fits the seam limit.
		guess = min(guess, maxSeamDistance/levels)
	} else {
		guess = ceiling
	}
	if err := syncTapeArena(alloc, allocABI, guess*levels); err != nil {
		return nil, err
	}
	// The doc is gated more tightly than the tape arena. A poly field needs the
	// arena for its intermediate tape, but that tape is scratch: it is consumed
	// by the case walker and never published. Only a reachable KindValue can put
	// a Value in the destination, and only then is there something to publish a
	// doc for.
	if p.tt.HasValueField {
		return p.newDoc(m), nil
	}
	return nil, nil
}

// driveBind is the unified main loop. It repeatedly runs the native entry and
// dispatches the resulting yield via serveYield until stop() returns true, an
// error surfaces, or native signals completion (BindYieldNone). A nil return
// covers both halt and completion; scope drivers tell the two apart from
// machine state (reason() reads Yield.PendingAction). stop() is consulted
// after each native run (before serveYield) and after each serveYield, so a
// BreakSignal stashed by an inner handler mid-drive is observed before the
// next native run would cross a stream boundary.
//
// The entry follows the input model: the feed driver runs the window-aware
// engine over the live window, every other drive runs the scanning engine
// over p.src. Root drives (unmarshal, feed, tape-bind walk) never halt early
// and run through driveRoot. Scoped drives come here: Item.Decode (non-leaf)
// passes scope.stop to bind one element body, and Scope.nextBatch (leaf)
// passes scope.stop to fill one batch. The recursion
// (Value -> driveBind -> serveYield -> serveStreamBatch -> OnRead -> Value ->
// driveBind) is what lets a non-leaf element's body bind activate nested
// stream handlers.
func (p *Parser) driveBind(m *ndec.BindMachine, stop func() bool) error {
	for {
		p.runNative(m)
		if stop() {
			return nil
		}
		done, err := p.serveYield(m)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if stop() {
			return nil
		}
	}
}

// driveRoot is driveBind without the stop predicate: it runs until
// completion or error. A drive that completes in one native run, the common
// case for small documents, returns without dispatching a yield.
func (p *Parser) driveRoot(m *ndec.BindMachine) error {
	p.failed = deferredErrs{}
	for {
		p.runNative(m)
		if m.Yield.PendingAction == ndec.BindYieldNone {
			return nil
		}
		if _, err := p.serveYield(m); err != nil {
			return err
		}
	}
}

// curSrc reports the source the machine currently reads: the feed window
// when streaming input is active, else the contiguous drive source.
func (p *Parser) curSrc() []byte {
	if p.feed != nil {
		return p.feed.src()
	}
	return p.src
}

// docSrc reports the source a published Doc may borrow. Feed windows
// relocate between native runs, so streaming docs never borrow the source.
func (p *Parser) docSrc() []byte {
	if p.feed != nil {
		return nil
	}
	return p.src
}

// feedRaw returns the streaming driver's raw scratch, the backing for
// scratch-backed deferred records. It is nil for every other driver.
func (p *Parser) feedRaw() []byte {
	if p.feed != nil {
		return p.feed.raw
	}
	return nil
}

// serveYield services Yield.PendingAction. BindYieldNone returns done so each
// caller can perform its own completion sequence.
func (p *Parser) serveYield(m *ndec.BindMachine) (done bool, err error) {
	switch m.Yield.PendingAction {
	case ndec.BindYieldNone:
		return true, nil
	case ndec.BindYieldError:
		// Reclaim the tails this parse borrowed and will never close. Purely a
		// memory optimization.
		sealOpenSlices(p, m)
		// A walk error strands the staged map entries; the destination already
		// holds the map headers, so publish what completed before the abort,
		// as the Go engine's error exits do. Runs before the error translation
		// because it touches no positions.
		drainMapSlotsOnAbort(p, m)
		if p.feed != nil {
			// Immediate errors carry a window-local position; a recorded skip
			// error was promoted to an absolute document offset at the first
			// input yield after its recording, so only the local form is
			// rebased before translation. The sliding window is not
			// value-rooted, so the mismatch identity comes from the facts
			// the walk recorded rather than a pointer rebuild.
			if m.Yield.FirstErrorPos != ^uint64(0) && m.Yield.FirstErrorPromoted == 0 {
				m.Yield.FirstErrorPos += p.feed.base
			}
			return false, mkBindErr(p, machineErrInfo(m), p.feed.src(), p.feed.base, false)
		}
		return false, mkBindErr(p, machineErrInfo(m), p.curSrc(), 0, true)
	case ndec.BindYieldBlockFull:
		return false, p.alloc.ServeNewBlock(m.Yield.Arg0, m.Yield.Arg1)
	case ndec.BindYieldMapPin:
		p.alloc.PinMap(m.Yield.Arg0, *(*unsafe.Pointer)(m.Yield.Target))
		return false, nil
	case ndec.BindYieldTapeArena:
		// Grow to the scanned bound and resume at BIND_PHASE_ROOT_SCANNED. Tape
		// writes begin after this yield, and syncTapeArena enforces the seam limit.
		return false, syncTapeArena(p.alloc, &m.Alloc, int(m.Alloc.TapeNeed)*p.tt.TapeLevels)
	case ndec.BindYieldSliceGrow:
		if p.alloc.Tree.IsStreamType(m.Yield.Arg0) {
			return false, p.serveStreamSliceGrow(m)
		}
		sc, hdr := p.slotForGrow(m)
		if err := p.alloc.ServeSliceGrow(sc, hdr); err != nil {
			return false, err
		}
		p.finishGrow(m, sc, hdr)
		return false, nil
	case ndec.BindYieldRecBatchRefill:
		sc, hdr := p.slotForGrow(m)
		if err := sc.RecBatch().ServeRefill(p.alloc, m.Yield.Arg1, hdr); err != nil {
			return false, err
		}
		p.finishGrow(m, sc, hdr)
		return false, nil
	case ndec.BindYieldRecBatchBypass:
		sc, hdr := p.slotForGrow(m)
		if err := sc.RecBatch().ServeBypass(p.alloc, m.Yield.Arg1, hdr); err != nil {
			return false, err
		}
		p.finishGrow(m, sc, hdr)
		return false, nil
	case ndec.BindYieldFlushMap:
		// Drain Unmarshaler records first: closure writes must land before
		// the map drain copies slots into *hmaps.
		drainDeferredRecords(p, m)
		used := m.Alloc.MapBufUsed
		drainAllMapSlots(p, m)
		// A map open asks because its region does not fit behind MapBufUsed, and
		// asks again until it does. Only a smaller MapBufUsed can change the
		// answer. The other flush asks for entries in the current map's region,
		// which the drain always empties.
		if mapOpenRetry(m.Core.Phase) && m.Alloc.MapBufUsed >= used {
			return false, errors.New("bind: map buffer too small for the maps open at once")
		}
		return false, nil
	case ndec.BindYieldFlushUnmarshal:
		drainDeferredRecords(p, m)
		return false, nil
	case ndec.BindYieldTapeBindValue:
		return false, p.serveTapeBindValue(m)
	case ndec.BindYieldInput:
		if p.feed == nil {
			return false, errors.New("bind: input yield outside the streaming driver")
		}
		// Records must drain before the window is reused: source-backed spans
		// die with the tail relocation and str_arena offsets die with the
		// arena growth the next mount may perform.
		drainDeferredRecords(p, m)
		return false, p.feed.serveInput(p, m)
	default:
		return false, errors.New("bind: unknown yield action")
	}
}

// slotForGrow resolves the slot class and slice header for BindYieldSliceGrow,
// BindYieldRecBatchRefill, and BindYieldRecBatchBypass. Arg0 identifies the
// slice type whose allocation class indexes Slots.
func (p *Parser) slotForGrow(m *ndec.BindMachine) (*vbind.SlotClass, *gort.SliceHeader) {
	hdr := (*gort.SliceHeader)(m.Yield.Target)
	ci := uint32(p.alloc.Tree.TypeMeta[m.Yield.Arg0].SliceMeta().AllocClass)
	return &p.alloc.Slots[ci], hdr
}

// finishGrow writes the Go-side cur_aux recovery: the next write position is
// data + len*child_size. For the array_begin init path hdr.Len is 0 (backing
// start); for the array_value grow path hdr.Len is the count already memmoved
// (next slot). C resumes at BIND_PHASE_ARRAY_VALUE with this in the spill.
func (p *Parser) finishGrow(m *ndec.BindMachine, sc *vbind.SlotClass, hdr *gort.SliceHeader) {
	m.Core.CurAux = uintptr(hdr.Data) + uintptr(hdr.Len)*uintptr(sc.ElemSize)
}
