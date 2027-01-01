package venc

import (
	"fmt"
	"reflect"
	"unsafe"

	"github.com/velox-io/json/gort"
	"github.com/velox-io/json/internal/valueabi"
	"github.com/velox-io/json/native/encvm"
	"github.com/velox-io/json/typ"
	"github.com/velox-io/json/value"
)

func (es *encodeState) writeIndent(ctx *VjExecCtx) {
	if ctx.IndentStep == 0 {
		return
	}
	n := 1 + int(ctx.IndentPrefixLen) + int(ctx.IndentDepth)*int(ctx.IndentStep)
	tpl := es.indentTpl
	es.buf = append(es.buf, tpl[:n]...)
}

func (es *encodeState) writeKeySpace(ctx *VjExecCtx) {
	if ctx.IndentStep != 0 {
		es.buf = append(es.buf, ' ')
	}
}

// clearStackFrames zeroes the Go pointers a native run left in ctx.Stack, so
// a pooled or reused context retains no stale references. The depth is read
// from VMState at exit: zero on a clean run, the held frame count on an error
// or panic unwind.
func clearStackFrames(ctx *VjExecCtx) {
	depth := min(int(vmstateGetStackDepth(ctx.VMState)), VJ_MAX_STACK_DEPTH)
	for i := range depth {
		f := &ctx.Stack[i]
		f.RetBase = nil
		f.Payload = [20]byte{}
		f.State = 0
	}
}

// execVM runs one native VM execution against ctx, which may be the root
// context (&es.vmCtx) or a child invocation's. Nesting is tracked so es.inVM
// stays true while any run is active or suspended; cleanup runs via defer so
// error returns and panics both clear OpsPtr, CurBase, and the held frames.
func (es *encodeState) execVM(ctx *VjExecCtx, bp *Blueprint, base unsafe.Pointer) (err error) {
	es.vmDepth++
	es.inVM = true
	defer func() {
		es.vmDepth--
		if es.vmDepth == 0 {
			es.inVM = false
		}
		ctx.OpsPtr = nil
		ctx.CurBase = nil
		clearStackFrames(ctx)
	}()

	if vjTraceEnabled {
		es.traceRecordBlueprint(bp)
		defer es.traceFlushBlueprints()
	}

	ctx.OpsPtr = unsafe.Pointer(&bp.Ops[0])
	ctx.PC = 0
	// CurBase lives in heap state, so it must never point at stack memory.
	ctx.CurBase = base

	ctx.VMState = vmstateBuildInitial(es.flags | swissMapGlobalFlags)

	// These stores anchor the snapshots for the whole run: the traced ctx
	// fields keep the bound arrays live across concurrent copy-on-write
	// publishes.
	snap := loadIfaceCacheSnapshot()
	if len(snap.slots) > 0 {
		ctx.IfaceHashSlots = unsafe.Pointer(&snap.slots[0])
		ctx.IfaceHashShift = int32(snap.shift)
	}

	kpSnap := loadKeyPoolSnapshot()
	if kpSnap != nil && len(kpSnap.data) > 0 {
		ctx.KeyPoolBase = unsafe.Pointer(&kpSnap.data[0])
	} else {
		ctx.KeyPoolBase = nil
	}

	// Indent mode uses the full VM; compact mode selects compact vs fast escaping.
	var vmExec func(unsafe.Pointer)
	if es.indentString != "" {
		es.buildIndentTpl(es.indentPrefix, es.indentString)
		ctx.IndentTpl = unsafe.Pointer(&es.indentTpl[0])
		ctx.IndentStep = uint8(len(es.indentString))
		ctx.IndentPrefixLen = uint8(len(es.indentPrefix))
		// The invocation inherits the logical indent depth (a child element
		// encodes at its parent's depth; the root entry points set it to 0).
		ctx.IndentDepth = int16(es.indentDepth)
		defer func() {
			ctx.IndentTpl = nil
			ctx.IndentStep = 0
			ctx.IndentPrefixLen = 0
			ctx.IndentDepth = 0
		}()

		vmExec = encvm.VMExec
	} else {
		if es.flags&uint32(escapeStringFlags) != 0 {
			vmExec = encvm.VMExecCompact
		} else {
			vmExec = encvm.VMExecFast
		}
	}

	return es.execVMLoop(ctx, bp, vmExec)
}

func (es *encodeState) execVMLoop(ctx *VjExecCtx, bp *Blueprint, vmExec func(unsafe.Pointer)) error {
	bufFull := false
	produced := 0
	for {
		// The write window is es.buf[len:cap-vjWindowSlack]. The previous
		// iteration's bottom-of-loop reclaim guarantees it is non-empty, so
		// reclaim is not polled here on the hot path. Only a buffer without
		// room at entry (AppendMarshal into a tight dst) needs a pre-run
		// reclaim.
		if es.windowRoom() <= 0 {
			if err := es.reclaim(bufFull, produced); err != nil {
				return err
			}
		}

		workBuf := es.buf[len(es.buf):cap(es.buf)]
		bufStart := uintptr(unsafe.Pointer(&workBuf[0]))
		ctx.BufCur = bufStart
		ctx.BufEnd = bufStart + uintptr(len(workBuf)-vjWindowSlack)

		es.callvm(vmExec, ctx)

		es.flushVMTrace()

		produced = int(ctx.BufCur - bufStart)
		// Single commit point for VM output, regardless of exit reason.
		es.buf = es.buf[:len(es.buf)+produced]

		switch vmstateGetExit(ctx.VMState) {
		case vjExitOK:
			return nil

		case vjExitBufFull:
			// Window exhausted; the bottom-of-loop reclaim reopens it. produced
			// distinguishes partial progress (grow only the tail) from a
			// reservation larger than the whole window (produced == 0).
			bufFull = true

		case vjExitYieldToGo:
			bufFull = false

			// Go-side fallback paths must see the VM's current indent depth.
			if ctx.IndentStep > 0 {
				es.indentDepth = int(ctx.IndentDepth)
			}

			switch vmstateGetYield(ctx.VMState) {
			case yieldIfaceMiss:
				if err := es.handleIfaceCacheMiss(ctx, bp); err != nil {
					return err
				}
				snap := loadIfaceCacheSnapshot()
				if len(snap.slots) > 0 {
					ctx.IfaceHashSlots = unsafe.Pointer(&snap.slots[0])
					ctx.IfaceHashShift = int32(snap.shift)
				}
				// A newly compiled Blueprint may have extended the shared key pool.
				kpSnap := loadKeyPoolSnapshot()
				if kpSnap != nil && len(kpSnap.data) > 0 {
					ctx.KeyPoolBase = unsafe.Pointer(&kpSnap.data[0])
				}
			case yieldFallback:
				// SWITCH_OPS may have moved execution into a child Blueprint.
				activeBP := activeBlueprint(ctx, bp)
				es.traceRecordBlueprint(activeBP)

				if opHdrAt(activeBP.Ops, ctx.PC).OpType == opInterface {
					if err := es.handleInterfaceYield(ctx, activeBP); err == errVMContinue {
						continue
					} else if err != nil {
						return err
					}
				} else if opHdrAt(activeBP.Ops, ctx.PC).OpType == opValueSpread {
					if err := es.handleValueSpreadYield(ctx, activeBP); err != nil {
						return err
					}
				} else if opHdrAt(activeBP.Ops, ctx.PC).OpType == opValue {
					// A value.Value the walk refused (depth beyond the indent
					// bounds) is served by the Go walk directly: its Encode runs
					// the VM, so routing through it would re-enter and re-yield
					// without progress.
					if err := es.handleValueYield(ctx, activeBP); err != nil {
						return err
					}
				} else if fb := activeBP.Fallbacks[int(ctx.PC)]; fb != nil && isSliceLoop(opHdrAt(activeBP.Ops, ctx.PC).OpType) {
					if err := es.handleLongSliceYield(ctx, activeBP, fb); err != nil {
						return err
					}
				} else {
					if err := es.handleFallbackYield(ctx, activeBP); err != nil {
						return err
					}
				}

			case yieldMapHandoff:
				activeBP := activeBlueprint(ctx, bp)
				es.traceRecordBlueprint(activeBP)
				if err := es.handleMapIteration(ctx, activeBP); err != nil {
					return err
				}

			case yieldOmitZero:
				// The skip-go op may live in a child or body Blueprint reached via
				// SWITCH_OPS or UNFOLD, so resolve the active one.
				if err := es.handleOmitZeroYield(ctx, activeBlueprint(ctx, bp)); err != nil {
					return err
				}

			case yieldValueDeep:
				es.handleValueDeepYield(ctx)

			default:
				return fmt.Errorf("venc: unknown yield reason %d", vmstateGetYield(ctx.VMState))
			}

		case vjExitStackOvfl:
			return fmt.Errorf("venc: nesting depth exceeds limit (depth=%d/%d)",
				vmstateGetStackDepth(ctx.VMState), VJ_MAX_STACK_DEPTH)

		case vjExitStackUndfl:
			// A pop op ran with no frame to pop. The byte stream pairs every
			// push with one pop, so this is a VM or compiler invariant break,
			// never a property of the value being encoded.
			return fmt.Errorf("venc: internal error: VM frame stack underflow at PC=%d", ctx.PC)

		case vjExitNanInf:
			return &UnsupportedValueError{Str: "NaN or Inf float value"}

		default:
			return fmt.Errorf("venc: native encoder exit code %d", vmstateGetExit(ctx.VMState))
		}

		// Loop-back edge: the window was exhausted (BUF_FULL) or a yield
		// handler appended to es.buf. Reclaim space for the next VM entry:
		// buffer mode grows, stream mode flushes committed bytes (and grows only
		// on an oversized reservation). Runs once per loop-back, never on the
		// single-iteration fast path above.
		if err := es.reclaim(bufFull, produced); err != nil {
			return err
		}
	}
}

func typeFromRTypePtr(p unsafe.Pointer) reflect.Type {
	var dummy reflect.Type
	eface := (*[2]unsafe.Pointer)(unsafe.Pointer(&dummy))
	donor := reflect.TypeFor[int]()
	donorEface := (*[2]unsafe.Pointer)(unsafe.Pointer(&donor))
	eface[0] = donorEface[0]
	eface[1] = p
	return dummy
}

func (es *encodeState) handleIfaceCacheMiss(ctx *VjExecCtx, bp *Blueprint) error {
	typePtr := ctx.YieldTypePtr
	if typePtr == nil {
		return fmt.Errorf("venc: interface cache miss with nil type pointer")
	}

	rtype := typeFromRTypePtr(typePtr)

	// An unfold miss compiles the body-only Blueprint of the concrete struct
	// and attaches it to the cache entry; the miss re-executes OP_UNFOLD,
	// which then dispatches through the SWITCH_OPS frame. That frame reads
	// the fields in place, so a case it cannot address there gets no body:
	// each of its misses runs the unfold in Go and resumes past the op. A
	// typed nil pointer runs in Go too: it holds no case whatever its
	// pointee, so its type must not be compiled (a non-struct pointee would
	// fail where the Go engine skips).
	if hdr := opHdrAt(activeBlueprint(ctx, bp).Ops, ctx.PC); hdr.OpType == opUnfold {
		ifacePtr := unsafe.Add(ctx.CurBase, uintptr(hdr.FieldOff))
		word := *(*unsafe.Pointer)(unsafe.Add(ifacePtr, 8))
		if !unfoldInPlace(rtype) || rtype.Kind() == reflect.Pointer && word == nil {
			return es.unfoldInGo(ctx, ifacePtr, hdr.Flags&opFlagIfaceField != 0, vmstateGetFirst(ctx.VMState))
		}
		bodyBP, err := es.unfoldBodyBlueprint(rtype)
		if err != nil {
			return err
		}
		if bodyBP.IndentGain > maxSwitchGain {
			return es.unfoldInGo(ctx, ifacePtr, hdr.Flags&opFlagIfaceField != 0, vmstateGetFirst(ctx.VMState))
		}
		// A struct the interface stores in its data word starts at the word;
		// a boxed struct or a pointer case starts where the word points.
		var bodyFlags uint8
		if rtype.Kind() != reflect.Pointer && typ.IsDirectIface(rtype) {
			bodyFlags = ifaceFlagBodyIndirect
		}
		es.ensureIfaceEntry(typePtr, rtype)
		insertIfaceCacheBody(typePtr, bodyBP, bodyFlags)
		es.traceRecordBlueprint(bodyBP)
		return nil
	}

	es.ensureIfaceEntry(typePtr, rtype)
	return nil
}

// ensureIfaceEntry publishes the cache entry for rtype with the verdict
// OP_INTERFACE runs on: a primitive tag, a Blueprint to switch into, or
// neither, which sends every such payload to Go. Every entry carries its
// verdict from the moment it exists, so an entry an unfold miss creates
// serves OP_INTERFACE too; the unfold body attaches to it afterwards.
func (es *encodeState) ensureIfaceEntry(typePtr unsafe.Pointer, rtype reflect.Type) {
	if loadIfaceCacheSnapshot().lookup(typePtr) != nil {
		return
	}
	ti := EncTypeInfoOf(rtype)

	// Primitive tags are opcode values; tag=0 means the entry switches into
	// OpsPtr, or yields to Go when that is nil too.
	var tag uint8
	var fullBP *Blueprint
	var flags uint8

	switch {
	case ti.TypeFlags&EncTypeFlagNeedsAddr != 0:
		// A pointer-receiver method would run on the interface's payload,
		// which the caller may share or the runtime may keep read-only. The
		// empty entry makes OP_INTERFACE yield, and the Go path hands the
		// method a copy.
	case ti.TypeFlags&(EncTypeFlagHasMarshalFn|EncTypeFlagHasTextMarshalFn) != 0:
		// A hooked type of any kind runs its root blueprint, which hands the
		// value to the method; a primitive tag would encode the bare kind.
		fullBP = ti.getBlueprint()
	case ti.Kind <= typ.KindString:
		tag = uint8(kindToOpcode(ti.Kind))
	default:
		switch ti.Kind {
		case typ.KindStruct:
			fullBP = ti.getBlueprint()
		case typ.KindSlice:
			fullBP = ti.getBlueprint()
		case typ.KindArray:
			fullBP = ti.getBlueprint()
		case typ.KindMap:
			fullBP = ti.getBlueprint()
		case typ.KindPointer:
			// The root Blueprint derefs the pointer the data word holds and
			// writes null for a typed nil.
			fullBP = ti.getBlueprint()
		default:
		}
	}
	if fullBP != nil && fullBP.IndentGain > maxSwitchGain {
		fullBP = nil // yields to Go
	}
	// A type the interface stores in its data word (a pointer, a map, a
	// single-pointer struct or array) is encoded from the word itself, not
	// from what it points to.
	if fullBP != nil && typ.IsDirectIface(rtype) {
		flags = ifaceFlagIndirect
	}

	insertIfaceCache(typePtr, fullBP, tag, flags)
	if fullBP != nil {
		es.traceRecordBlueprint(fullBP)
	}
}

// encodeAnyIface encodes the interface at ifacePtr by its dynamic value. A
// non-empty interface (ifaceField) holds an itab in word 0, whose second
// word is the concrete type; with the data word that forms the same any.
func (es *encodeState) encodeAnyIface(ifacePtr unsafe.Pointer, ifaceField bool) error {
	if !ifaceField {
		return es.encodeAny(*(*any)(ifacePtr))
	}
	words := (*[2]unsafe.Pointer)(ifacePtr)
	if words[0] == nil {
		return es.encodeAny(nil)
	}
	var v any
	ev := (*[2]unsafe.Pointer)(unsafe.Pointer(&v))
	ev[0] = *(*unsafe.Pointer)(unsafe.Add(words[0], 8))
	ev[1] = words[1]
	return es.encodeAny(v)
}

// unfoldBodyBlueprint resolves the body-only Blueprint for the concrete type
// stored in an inline variant field. Pointer cases compile the pointee's
// body: the unfold base is the data-word deref, which addresses the struct
// directly. Non-struct values are a misuse of the decode-side construct.
func (es *encodeState) unfoldBodyBlueprint(rtype reflect.Type) (*Blueprint, error) {
	ti, err := unfoldStructTI(rtype)
	if err != nil {
		return nil, err
	}
	return compileBodyBlueprint(ti), nil
}

func unfoldStructTI(rtype reflect.Type) (*EncTypeInfo, error) {
	ti := EncTypeInfoOf(rtype)
	for ti.Kind == typ.KindPointer {
		ti = ti.ResolvePointer().ElemType
	}
	if ti.Kind != typ.KindStruct {
		return nil, &UnsupportedValueError{
			Str: "inline variant field must hold a struct or nil, got " + rtype.String(),
		}
	}
	return ti, nil
}

// handleOmitZeroYield serves an OP_SKIP_IF_ZERO_GO yield: the field's
// omitzero closure is Go code (an IsZero method binding, or a struct/array
// reflect walk), so the VM handed control back before writing anything. A
// zero value jumps past the whole emission (operand_a, the same relative
// encoding OP_SKIP_IF_ZERO uses); otherwise execution continues at the next
// op and the emission stays native.
func (es *encodeState) handleOmitZeroYield(ctx *VjExecCtx, bp *Blueprint) error {
	fb, ok := bp.Fallbacks[int(ctx.PC)]
	if !ok {
		return fmt.Errorf("venc: omitzero yield at PC=%d with no fallback info", ctx.PC)
	}
	ext := opExtAt(bp.Ops, ctx.PC)
	if fb.OmitZeroFn(unsafe.Add(ctx.CurBase, fb.Offset)) {
		ctx.PC += ext.OperandA
	} else {
		ctx.PC += 16
	}
	return nil
}

func (es *encodeState) handleFallbackYield(ctx *VjExecCtx, bp *Blueprint) error {
	isFirst := vmstateGetFirst(ctx.VMState)

	fb, ok := bp.Fallbacks[int(ctx.PC)]
	if !ok {
		return fmt.Errorf("venc: native VM yield at PC=%d with no fallback info", ctx.PC)
	}

	// A reserve-unknown spread beyond the native bounds (deep nesting, or a
	// non-object root the Go walk must reject) runs member-mode in Go: no
	// key, comma state driven by the first latch.
	if fb.Reason == fbReasonSpread {
		return es.spreadFromYield(ctx, bp, fb, isFirst)
	}

	// An unfold field beyond the native bounds (pointer hops, oversized
	// offset) runs the case struct's field loop in Go.
	if fb.Reason == fbReasonUnfold {
		return es.unfoldFromYield(ctx, fb, isFirst)
	}

	fieldBase := ctx.CurBase
	if len(fb.PtrPath) > 0 {
		// Promoted across an embedded pointer, so the offset is relative to the
		// pointee the hops reach. A nil hop means the field has no storage, so
		// the key is skipped entirely, exactly as the interpreter does.
		hopBase, ok := resolveFieldBase(ctx.CurBase, fb.PtrPath)
		if !ok {
			ctx.PC += 8
			return nil
		}
		fieldBase = hopBase
	}
	fieldPtr := unsafe.Add(fieldBase, fb.Offset)

	// A Stream field runs the OnWrite producer: its omitempty and key commit
	// lazily on the first element, so it must bypass the generic prefix logic
	// below.
	if fb.TI.Kind == typ.KindStream {
		return es.streamFromYield(ctx, fb, fieldPtr, isFirst)
	}

	if fb.TagFlags&EncTagFlagOmitZero != 0 && fb.OmitZeroFn != nil {
		if fb.OmitZeroFn(fieldPtr) {
			ctx.PC += 8
			return nil
		}
	}

	if fb.TagFlags&EncTagFlagOmitEmpty != 0 && fb.IsZeroFn != nil {
		if fb.IsZeroFn(fieldPtr) {
			ctx.PC += 8
			return nil
		}
	}

	if !isFirst {
		es.buf = append(es.buf, ',')
		es.writeIndent(ctx)
	}

	if len(fb.KeyBytes) > 0 {
		es.buf = append(es.buf, fb.KeyBytes...)
		es.writeKeySpace(ctx)
	}

	if err := es.encodeFieldValue(fb.TI, fb.ValueFn, fieldPtr); err != nil {
		return err
	}

	ctx.PC += 8

	ctx.VMState &^= vjStFirstBit

	return nil
}

// handleValueYield serves a yield whose op is OP_VALUE itself (indent-depth
// guard): the fb entry carries the field coordinates, the Go walk emits the
// value body.
func (es *encodeState) handleValueYield(ctx *VjExecCtx, bp *Blueprint) error {
	isFirst := vmstateGetFirst(ctx.VMState)
	fb, ok := bp.Fallbacks[int(ctx.PC)]
	if !ok {
		return fmt.Errorf("venc: value yield at PC=%d with no fallback info", ctx.PC)
	}

	fieldBase := ctx.CurBase
	if len(fb.PtrPath) > 0 {
		hopBase, ok := resolveFieldBase(ctx.CurBase, fb.PtrPath)
		if !ok {
			ctx.PC += 8
			return nil
		}
		fieldBase = hopBase
	}
	fieldPtr := unsafe.Add(fieldBase, fb.Offset)

	if !isFirst {
		es.buf = append(es.buf, ',')
		es.writeIndent(ctx)
	}

	if len(fb.KeyBytes) > 0 {
		es.buf = append(es.buf, fb.KeyBytes...)
		es.writeKeySpace(ctx)
	}

	if err := es.appendTapeValue((*value.Value)(fieldPtr)); err != nil {
		return err
	}

	ctx.PC += 8
	ctx.VMState &^= vjStFirstBit
	return nil
}

// handleValueDeepYield writes the container a compact tape walk stopped at,
// which its kindstack cannot hold, and moves the walk past it. The walk wrote
// the separator and left its flags as after an element, and the pc stays: the
// op resumes the walk from its frame.
func (es *encodeState) handleValueDeepYield(ctx *VjExecCtx) {
	frame := &ctx.Stack[vmstateGetStackDepth(ctx.VMState)-1]
	desc := valueabi.Load(frame.walkValue())
	cursor := frame.walkCursor()
	idx := int(*cursor)
	es.appendTapeElem(&desc, idx)
	*cursor = int32(desc.ValueEnd(idx))
}

// isSliceLoop reports the ops that loop over a slice.
func isSliceLoop(op uint16) bool {
	switch op {
	case opSliceBegin, opSeqFloat64, opSeqInt, opSeqInt64, opSeqString:
		return true
	}
	return false
}

// handleLongSliceYield writes a slice with more elements than the int32
// iteration index of a frame counts. The op yields before it writes anything.
func (es *encodeState) handleLongSliceYield(ctx *VjExecCtx, bp *Blueprint, fb *fbInfo) error {
	hdr := opHdrAt(bp.Ops, ctx.PC)
	if !vmstateGetFirst(ctx.VMState) {
		es.buf = append(es.buf, ',')
		es.writeIndent(ctx)
	}
	if hdr.KeyLen > 0 {
		es.buf = append(es.buf, keyPoolBytes(hdr.KeyOff, hdr.KeyLen)...)
		es.writeKeySpace(ctx)
	}
	sh := (*SliceHeader)(unsafe.Add(ctx.CurBase, fb.Offset))
	if err := es.encodeElems(fb.TI.ResolveSlice().ElemType, sh.Data, sh.Len); err != nil {
		return err
	}
	if hdr.OpType == opSliceBegin {
		ctx.PC += opExtAt(bp.Ops, ctx.PC).OperandB + 16 // the body and SLICE_END
	}
	ctx.PC += 16
	ctx.VMState &^= vjStFirstBit
	return nil
}

// handleValueSpreadYield serves a yield whose op is OP_VALUE_SPREAD itself
// (depth guard or non-object root): the fb entry carries the same field
// coordinates as the op.
func (es *encodeState) handleValueSpreadYield(ctx *VjExecCtx, bp *Blueprint) error {
	isFirst := vmstateGetFirst(ctx.VMState)
	fb, ok := bp.Fallbacks[int(ctx.PC)]
	if !ok {
		return fmt.Errorf("venc: value spread yield at PC=%d with no fallback info", ctx.PC)
	}
	return es.spreadFromYield(ctx, bp, fb, isFirst)
}

// spreadFromYield runs the Go member-mode spread for a yielded spread op.
// The first latch is consumed only when a member is written; an empty or
// zero Value leaves it untouched, mirroring the native walk.
func (es *encodeState) spreadFromYield(ctx *VjExecCtx, bp *Blueprint, fb *fbInfo, isFirst bool) error {
	fieldBase := ctx.CurBase
	if len(fb.PtrPath) > 0 {
		hopBase, ok := resolveFieldBase(ctx.CurBase, fb.PtrPath)
		if !ok {
			ctx.PC += 8
			return nil
		}
		fieldBase = hopBase
	}
	fieldPtr := unsafe.Add(fieldBase, fb.Offset)

	first := isFirst
	if err := es.appendTapeSpread((*value.Value)(fieldPtr), &first, false); err != nil {
		return err
	}
	ctx.PC += 8
	if !first {
		ctx.VMState &^= vjStFirstBit
	}
	return nil
}

// unfoldFromYield runs an unfold field the blueprint could not address
// (pointer hops, oversized offset) in Go.
func (es *encodeState) unfoldFromYield(ctx *VjExecCtx, fb *fbInfo, isFirst bool) error {
	fieldBase := ctx.CurBase
	if len(fb.PtrPath) > 0 {
		hopBase, ok := resolveFieldBase(ctx.CurBase, fb.PtrPath)
		if !ok {
			ctx.PC += 8
			return nil
		}
		fieldBase = hopBase
	}
	return es.unfoldInGo(ctx, unsafe.Add(fieldBase, fb.Offset), fb.TI.Kind == typ.KindIface, isFirst)
}

// unfoldCase resolves the case an inline variant field holds: its concrete
// type and the address its fields are read from. A pointer case reads the
// end of its pointer chain, a boxed value its box, and a value the interface
// stores in its data word reads the word itself. A value case whose methods
// may write it reads a copy instead. A nil interface, or a nil anywhere
// along a pointer chain, holds no case.
func unfoldCase(ifacePtr unsafe.Pointer, ifaceField bool) (reflect.Type, unsafe.Pointer, bool) {
	typePtr := *(*unsafe.Pointer)(ifacePtr)
	if typePtr == nil {
		return nil, nil, false
	}
	if ifaceField {
		// A non-empty interface stores an itab; the concrete type is its
		// second word.
		typePtr = *(*unsafe.Pointer)(unsafe.Add(typePtr, 8))
	}
	rtype := typeFromRTypePtr(typePtr)
	word := unsafe.Add(ifacePtr, 8)
	if rtype.Kind() == reflect.Pointer {
		p := *(*unsafe.Pointer)(word)
		for t := rtype.Elem(); p != nil && t.Kind() == reflect.Pointer; t = t.Elem() {
			p = *(*unsafe.Pointer)(p)
		}
		return rtype, p, p != nil
	}
	val := word
	if !typ.IsDirectIface(rtype) {
		val = *(*unsafe.Pointer)(word)
	}
	if ti := EncTypeInfoOf(rtype); ti.TypeFlags&EncTypeFlagNeedsAddr != 0 {
		val = addressableCopy(ti, val)
	}
	return rtype, val, true
}

// unfoldInPlace reports whether the native unfold, which reads a case's
// fields where the interface holds them, may run there: a single pointer
// case, or a value none of whose methods may write it, boxed or in the data
// word. A pointer chain reaches its struct through more than one deref,
// which the native unfold does not do.
func unfoldInPlace(rtype reflect.Type) bool {
	if rtype.Kind() == reflect.Pointer {
		return rtype.Elem().Kind() != reflect.Pointer
	}
	return EncTypeInfoOf(rtype).TypeFlags&EncTypeFlagNeedsAddr == 0
}

// unfoldInGo emits the fields of the case the inline variant field at
// ifacePtr holds and resumes the VM past the unfold op.
func (es *encodeState) unfoldInGo(ctx *VjExecCtx, ifacePtr unsafe.Pointer, ifaceField bool, isFirst bool) error {
	first := isFirst
	if err := es.appendCaseMembers(ifacePtr, ifaceField, &first, false); err != nil {
		return err
	}
	ctx.PC += 8
	if !first {
		ctx.VMState &^= vjStFirstBit
	}
	return nil
}

// appendCaseMembers writes the fields of the case the inline variant field at
// ifacePtr holds into the host object: the cold mirror of the body-only
// Blueprint. Field order, omitempty, keys, and the comma state follow
// emitStructBody's compiled form. ownLine says that the host's first member
// starts its own line, as in the interpreter; the VM writes that line break
// with the opening brace.
func (es *encodeState) appendCaseMembers(ifacePtr unsafe.Pointer, ifaceField bool, first *bool, ownLine bool) error {
	rtype, dataPtr, ok := unfoldCase(ifacePtr, ifaceField)
	if !ok {
		return nil
	}
	ti, err := unfoldStructTI(rtype)
	if err != nil {
		return err
	}
	si := ti.ResolveStruct()

	// A case may hold a variant in turn, so a value can contain itself here.
	// The interface's words identify it: the fields may be those of a copy.
	words := (*[2]unsafe.Pointer)(ifacePtr)
	if err := es.enter(openValue{rtype: gort.TypePtr(rtype), ptr: words[1], n: boxedValue}); err != nil {
		return err
	}
	for i := range si.Fields {
		fi := &si.Fields[i]
		// The offset is relative to the base the hops reach for promoted
		// fields; a nil hop means no storage, and the field is omitted.
		fbase := dataPtr
		if len(fi.PtrPath) > 0 {
			hopBase, ok := resolveFieldBase(dataPtr, fi.PtrPath)
			if !ok {
				continue
			}
			fbase = hopBase
		}
		fptr := unsafe.Add(fbase, uintptr(fi.Offset))
		// These have no key of their own, or commit it with their first element.
		switch {
		case fi.TagFlags&typ.TagFlagReserveUnknown != 0:
			if err := es.appendTapeSpread((*value.Value)(fptr), first, ownLine); err != nil {
				return err
			}
			continue
		case fi.TagFlags&typ.TagFlagEmbed != 0 && (fi.Type.Kind == typ.KindAny || fi.Type.Kind == typ.KindIface):
			if err := es.appendCaseMembers(fptr, fi.Type.Kind == typ.KindIface, first, ownLine); err != nil {
				return err
			}
			continue
		case fi.Type.Kind == typ.KindStream:
			prefix := streamPrefixNative
			if ownLine {
				prefix = streamPrefixInterp
			}
			err := es.encodeStreamField(fi.Type, fptr, prefix, true, fi.KeyBytes,
				fi.TagFlags&EncTagFlagOmitEmpty != 0, *first, false)
			if err == errStreamOmitted {
				continue
			} else if err != nil {
				return err
			}
			*first = false
			continue
		}
		if fi.TagFlags&EncTagFlagOmitZero != 0 && fi.OmitZeroFn != nil && fi.OmitZeroFn(fptr) {
			continue
		}
		if fi.TagFlags&EncTagFlagOmitEmpty != 0 && fi.IsZeroFn != nil && fi.IsZeroFn(fptr) {
			continue
		}
		if !*first {
			es.buf = append(es.buf, ',')
		}
		if es.indentString != "" && (ownLine || !*first) {
			es.appendNewlineIndent()
		}
		*first = false
		es.buf = append(es.buf, fi.KeyBytes...)
		if es.indentString != "" {
			es.buf = append(es.buf, ' ')
		}
		if err := es.encodeFieldValue(fi.Type, fi.ValueFn, fptr); err != nil {
			return err
		}
	}
	es.leave()
	return nil
}

func (es *encodeState) handleMapIteration(ctx *VjExecCtx, bp *Blueprint) error {
	hdr := opHdrAt(bp.Ops, ctx.PC)
	opCodeVal := hdr.OpType

	isFirst := vmstateGetFirst(ctx.VMState)

	mapPtr := unsafe.Add(ctx.CurBase, uintptr(hdr.FieldOff))

	fb, ok := bp.Fallbacks[int(ctx.PC)]
	if !ok {
		return fmt.Errorf("venc: native VM map at PC=%d (op=%d) with no fallback info", ctx.PC, opCodeVal)
	}

	mapInfo := fb.TI.ResolveMap()

	if !isFirst {
		es.buf = append(es.buf, ',')
		es.writeIndent(ctx)
	}

	if hdr.KeyLen > 0 {
		es.buf = append(es.buf, keyPoolBytes(hdr.KeyOff, hdr.KeyLen)...)
		es.writeKeySpace(ctx)
	}

	if mapInfo.ValType.Kind == typ.KindAny && mapInfo.IsStringKey {
		mp := *(*map[string]any)(mapPtr)
		if err := es.encodeAnyMap(mp); err != nil {
			return err
		}
	} else {
		if err := fb.TI.Encode(es, mapPtr); err != nil {
			return err
		}
	}

	ctx.PC += 8

	ctx.VMState &^= vjStFirstBit

	return nil
}
