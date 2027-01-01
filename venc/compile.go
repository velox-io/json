package venc

import (
	"encoding/json"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unsafe"

	"github.com/velox-io/json/typ"
)

func typeName(t reflect.Type) string {
	s := t.String()
	if !strings.HasPrefix(s, "struct {") {
		return s
	}
	const maxLen = 48
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + " ...}"
}

func alignedOps(data []byte) []byte {
	n := len(data)
	if n == 0 {
		return data
	}
	buf := make([]uint64, (n+7)/8)
	dst := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), len(buf)*8)[:n]
	copy(dst, data)
	return dst
}

type fieldContext struct {
	FieldOff uintptr // field offset within struct
	KeyOff   uint16  // key position in global pool
	KeyLen   uint8   // key length; 0 = no key
}

func fieldFBInfo(fi *EncFieldInfo, fc fieldContext, reason int32) *fbInfo {
	return &fbInfo{
		TI:         fi.Type,
		Offset:     fc.FieldOff,
		Reason:     reason,
		TagFlags:   fi.TagFlags,
		KeyBytes:   fi.KeyBytes,
		IsZeroFn:   fi.IsZeroFn,
		OmitZeroFn: fi.OmitZeroFn,
		PtrPath:    fi.PtrPath,
		ValueFn:    fi.ValueFn,
	}
}

// nestedFieldFBInfo is the fallback of a field whose struct lies baseOff bytes
// into the base the plan runs on: a nested struct is inlined, and the fallback
// receives the outer base. The field's place in its struct starts with the
// first hop of its pointer path, or with its offset when it has no path; only
// that start moves, as the later offsets are relative to a pointee.
func nestedFieldFBInfo(fi *EncFieldInfo, baseOff uintptr, reason int32) *fbInfo {
	if len(fi.PtrPath) == 0 {
		return fieldFBInfo(fi, fieldContext{FieldOff: baseOff + fi.Offset}, reason)
	}
	fb := fieldFBInfo(fi, fieldContext{FieldOff: fi.Offset}, reason)
	fb.PtrPath = slices.Clone(fi.PtrPath)
	fb.PtrPath[0].SlotOffset += baseOff
	return fb
}

func typeFBInfo(ti *EncTypeInfo, offset uintptr, reason int32) *fbInfo {
	return &fbInfo{
		TI:     ti,
		Offset: offset,
		Reason: reason,
	}
}

func compileBlueprint(et *EncTypeInfo) *Blueprint {
	b := &irBuilder{
		visiting: make(map[*EncTypeInfo]Label),
	}

	switch {
	case et.Kind == typ.KindValue:
		// A root value.Value is a single tape-walk op: the native VM walks
		// the tape, the interpreter mirrors it through appendTapeValue.
		// Precedes the marshal-hook branch: Value implements Marshaler, and
		// the hook path would route it through MarshalJSON's intermediate
		// allocation.
		emitValue(b, fieldContext{}, typeFBInfo(et, 0, fbReasonValue))
	case et.TypeFlags&(EncTypeFlagHasMarshalFn|EncTypeFlagHasTextMarshalFn) != 0:
		// Marshal-hook types route through the Go fallback at every position.
		// A root blueprint for them exists for the stream driver's
		// interpreter-mode elements; their Encode never compiles one.
		if isTimeType(et) {
			emitTime(b, et, fieldContext{}, typeFBInfo(et, 0, fbReasonMarshaler))
		} else {
			b.emit(IRInst{
				Op:       opFallback,
				Fallback: typeFBInfo(et, 0, fallbackReasonFromFlags(et.TypeFlags, 0)),
			})
		}
	default:
		switch et.Kind {
		case typ.KindStruct:
			rootLabel := b.allocLabel()
			b.visiting[et] = rootLabel
			b.defineLabel(rootLabel)
			b.emit(IRInst{
				Op:         opObjOpen,
				Annotation: typeName(et.Type),
				SourceType: et.Type,
			})
			emitStructBody(b, et.ResolveStruct(), 0)
			b.emit(IRInst{Op: opObjClose})
		case typ.KindSlice:
			si := et.ResolveSlice()
			if si.ElemType.Kind == typ.KindUint8 && si.ElemSize == 1 {
				b.emit(IRInst{Op: opByteSlice, FieldOff: 0})
			} else {
				emitSlice(b, et, fieldContext{})
			}
		case typ.KindArray:
			emitArray(b, et, fieldContext{})
		case typ.KindMap:
			emitMap(b, et, fieldContext{})
		default:
			// Root blueprints for the remaining kinds exist for the stream
			// driver's interpreter-mode elements, which encode through the
			// blueprint so the element-position newline protocol holds;
			// every op writes its own leading newline there. Mirrors
			// emitTypeBody's element positions.
			emitTypeBody(b, et)
		}
	}

	b.emit(IRInst{Op: opRet})

	drainCycleSubs(b)

	insts := runPasses(b.insts, b.nextLabel)
	ops, fallbacks, annotations := lower(insts)
	gain, rise := planIndent(insts)

	return &Blueprint{
		Name:        et.Type.String(),
		Ops:         alignedOps(ops),
		Fallbacks:   fallbacks,
		Annotations: annotations,
		IndentGain:  gain,
		IndentRise:  rise,
	}
}

func drainCycleSubs(b *irBuilder) {
	for len(b.cycleSubs) > 0 {
		sub := b.cycleSubs[0]
		b.cycleSubs = b.cycleSubs[1:]

		b.visiting[sub.ti] = sub.label
		b.defineLabel(sub.label)

		b.emit(IRInst{
			Op:         opObjOpen,
			Annotation: typeName(sub.ti.Type),
			SourceType: sub.ti.Type,
		})
		emitStructBody(b, sub.ti.ResolveStruct(), 0)
		b.emit(IRInst{Op: opObjClose})
		b.emit(IRInst{Op: opRet})
	}
}

// compileBodyBlueprint compiles the struct's field emissions without the
// OBJ_OPEN/OBJ_CLOSE pair: the body of an inline variant case, run by
// OP_UNFOLD directly inside the host object. Fields keep absolute offsets
// from the struct base, so the data word the unfold frame installs serves
// as base unchanged.
func compileBodyBlueprint(et *EncTypeInfo) *Blueprint {
	if bp, ok := bodyBlueprintCache.Load(uintptr(et.Ptr)); ok {
		return bp.(*Blueprint)
	}

	// The type is being compiled but has no entry to call: a value of it below
	// the body needs its braces, which this code does not write, so the first
	// reference gives it a subroutine of its own.
	b := &irBuilder{
		visiting: map[*EncTypeInfo]Label{et: InvalidLabel},
	}
	emitStructBody(b, et.ResolveStruct(), 0)
	b.emit(IRInst{Op: opRet})
	drainCycleSubs(b)

	insts := runPasses(b.insts, b.nextLabel)
	ops, fallbacks, annotations := lower(insts)
	gain, rise := planIndent(insts)

	bp := &Blueprint{
		Name:        et.Type.String() + " (body)",
		Ops:         alignedOps(ops),
		Fallbacks:   fallbacks,
		Annotations: annotations,
		IndentGain:  gain,
		IndentRise:  rise,
	}

	actual, _ := bodyBlueprintCache.LoadOrStore(uintptr(et.Ptr), bp)
	return actual.(*Blueprint)
}

func emitStructBody(b *irBuilder, si *EncStructInfo, baseOff uintptr) {
	for i := range si.Fields {
		fi := &si.Fields[i]
		fieldOff := baseOff + fi.Offset

		needsOmitempty := fi.TagFlags&EncTagFlagOmitEmpty != 0
		// value.Value and stream.Stream carry no OmitZeroFn, so omitzero on
		// them is a silent no-op.
		needsOmitZero := fi.TagFlags&EncTagFlagOmitZero != 0 && fi.OmitZeroFn != nil
		ozMethod := needsOmitZero && fi.OmitZeroMethod

		// A reserve-unknown Value spreads its collected members inline. The
		// op is keyless: the field has no JSON name of its own. Placement is
		// first so no key-pool entry is interned for the sentinel name.
		if fi.TagFlags&typ.TagFlagReserveUnknown != 0 {
			if len(fi.PtrPath) > 0 || fieldOff > math.MaxUint16 {
				b.emit(IRInst{
					Op:       opFallback,
					Fallback: nestedFieldFBInfo(fi, baseOff, fbReasonSpread),
				})
				continue
			}
			b.emit(IRInst{
				Op:       opValueSpread,
				FieldOff: uint16(fieldOff),
				Fallback: fieldFBInfo(fi, fieldContext{FieldOff: fieldOff}, fbReasonSpread),
			})
			continue
		}

		// An embedded interface field is an inline variant target: the stored
		// concrete struct's fields unfold into the host object, with no key and
		// no braces of their own. The op is keyless and the hdr flag records a
		// non-empty interface (itab in word 0).
		if fi.TagFlags&typ.TagFlagEmbed != 0 &&
			(fi.Type.Kind == typ.KindAny || fi.Type.Kind == typ.KindIface) {
			if len(fi.PtrPath) > 0 || fieldOff > math.MaxUint16 {
				b.emit(IRInst{
					Op:       opFallback,
					Fallback: nestedFieldFBInfo(fi, baseOff, fbReasonUnfold),
				})
				continue
			}
			var opFlags uint8
			if fi.Type.Kind == typ.KindIface {
				opFlags = opFlagIfaceField
			}
			b.emit(IRInst{
				Op:       opUnfold,
				Flags:    opFlags,
				FieldOff: uint16(fieldOff),
			})
			continue
		}

		// A field promoted across an embedded pointer is not reachable by adding
		// offsets: its bytes are in a pointee that may not exist. The blueprint
		// has no way to express "walk a pointer, and skip this key entirely if it
		// is nil", so the whole field goes to the Go fallback, which does both.
		if len(fi.PtrPath) > 0 {
			b.emit(IRInst{
				Op:       opFallback,
				Fallback: nestedFieldFBInfo(fi, baseOff, fbReasonViaPtr),
			})
			continue
		}

		if fieldOff > math.MaxUint16 || len(fi.KeyBytes) > 255 {
			emitFieldFallbackOverflow(b, fi, fieldOff)
			continue
		}

		fc, ok := addKeyForField(b, fi, fieldOff)
		if !ok {
			emitFieldFallbackOverflow(b, fi, fieldOff)
			continue
		}

		// A Stream field is a producer activation point, not storage: its
		// emptiness is only known after the producer runs, so neither
		// SKIP_IF_ZERO nor the generic fallback's eager prefix applies. The
		// stream driver commits key, comma, and omitempty lazily on the
		// first element.
		if fi.Type.Kind == typ.KindStream {
			emitFieldFallback(b, fc, fieldFBInfo(fi, fc, fbReasonStream))
			continue
		}

		// value.Value walks its tape natively. The check precedes the
		// marshal-hook branch: Value implements json.Marshaler, and the hook
		// path would route it through MarshalJSON's intermediate allocation.
		if fi.Type.Kind == typ.KindValue {
			if needsOmitempty {
				emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
			}
			emitValue(b, fc, fieldFBInfo(fi, fc, fbReasonValue))
			continue
		}

		// time.Time has native VM support; other marshal hooks → fallback.
		if fi.Type.TypeFlags&(EncTypeFlagHasMarshalFn|EncTypeFlagHasTextMarshalFn) != 0 {
			if isTimeType(fi.Type) {
				// time.Time implements isZeroer, so omitzero always binds the
				// method; the RFC3339 emission itself stays native.
				if needsOmitZero {
					emitOmitZeroGo(b, fieldOff, fi, fc, func() {
						emitTime(b, fi.Type, fc, fieldFBInfo(fi, fc, fbReasonMarshaler))
					})
					continue
				}
				emitTime(b, fi.Type, fc, fieldFBInfo(fi, fc, fbReasonMarshaler))
				continue
			}
			if needsOmitempty {
				emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
			}
			reason := fallbackReasonFromFlags(fi.Type.TypeFlags, fi.TagFlags)
			emitFieldFallback(b, fc, fieldFBInfo(fi, fc, reason))
			continue
		}

		if nestsWithoutStruct(fi.Type) {
			emitFieldFallback(b, fc, fieldFBInfo(fi, fc, fbReasonRecursive))
			continue
		}

		// `,string` tag: only int/int64 stays native.
		if fi.TagFlags&EncTagFlagQuoted != 0 {
			if fi.Type.Kind == typ.KindInt || fi.Type.Kind == typ.KindInt64 {
				if ozMethod {
					emitOmitZeroGo(b, fieldOff, fi, fc, func() {
						if needsOmitempty {
							emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
						}
						emitQuotedInt(b, fi.Type.Kind, fc)
					})
					continue
				}
				// For int kinds the omitempty and omitzero checks coincide.
				if needsOmitempty || needsOmitZero {
					emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
				}
				emitQuotedInt(b, fi.Type.Kind, fc)
				continue
			}
			if needsOmitempty {
				emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
			}
			emitFieldFallback(b, fc, fieldFBInfo(fi, fc, fbReasonQuoted))
			continue
		}

		switch fi.Type.Kind {
		case typ.KindBool,
			typ.KindInt, typ.KindInt8, typ.KindInt16, typ.KindInt32, typ.KindInt64,
			typ.KindUint, typ.KindUint8, typ.KindUint16, typ.KindUint32, typ.KindUint64,
			typ.KindFloat32, typ.KindFloat64,
			typ.KindString,
			typ.KindNumber:
			if ozMethod {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					if needsOmitempty {
						emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
					}
					emitPrimitive(b, fi.Type.Kind, fc)
				})
				continue
			}
			// For these kinds the omitempty and omitzero checks coincide.
			if needsOmitempty || needsOmitZero {
				emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
			}
			emitPrimitive(b, fi.Type.Kind, fc)

		case typ.KindStruct:
			// A nested struct is inlined into this blueprint, so it never reaches
			// its own bound Encode. Route a refused shape through the fallback,
			// whose Encode is the error-returning closure bindEncodeFn installed.
			if nsi := fi.Type.ResolveStruct(); nsi != nil && len(nsi.Rejects) > 0 {
				emitFieldFallback(b, fc, fieldFBInfo(fi, fc, fbReasonUnknown))
				continue
			}
			// omitempty never elides a struct; omitzero consults the field's
			// closure (IsZero method or all-fields reflect walk) in Go.
			if needsOmitZero {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					emitNestedStruct(b, fi.Type, fc)
				})
				continue
			}
			emitNestedStruct(b, fi.Type, fc)

		case typ.KindPointer:
			if ozMethod {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					emitPointerChecked(b, fi.Type, fc, omitCheckTag(fi, needsOmitempty, false))
				})
				continue
			}
			emitPointerChecked(b, fi.Type, fc, omitCheckTag(fi, needsOmitempty, needsOmitZero))

		case typ.KindSlice:
			si := fi.Type.ResolveSlice()
			// []byte stays native via OP_BYTE_SLICE.
			if si.ElemType.Kind == typ.KindUint8 && si.ElemSize == 1 {
				if ozMethod {
					emitOmitZeroGo(b, fieldOff, fi, fc, func() {
						emitByteSliceChecked(b, fc, omitCheckTag(fi, needsOmitempty, false))
					})
					continue
				}
				emitByteSliceChecked(b, fc, omitCheckTag(fi, needsOmitempty, needsOmitZero))
				continue
			}
			if ozMethod {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					emitSliceChecked(b, fi.Type, fc, omitCheckTag(fi, needsOmitempty, false))
				})
				continue
			}
			emitSliceChecked(b, fi.Type, fc, omitCheckTag(fi, needsOmitempty, needsOmitZero))

		case typ.KindArray:
			if needsOmitZero {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					emitArray(b, fi.Type, fc)
				})
				continue
			}
			emitArray(b, fi.Type, fc)

		case typ.KindMap:
			mi := fi.Type.ResolveMap()
			if ozMethod {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					emitMapChecked(b, fi.Type, fc, mi, omitCheckTag(fi, needsOmitempty, false))
				})
				continue
			}
			emitMapChecked(b, fi.Type, fc, mi, omitCheckTag(fi, needsOmitempty, needsOmitZero))

		case typ.KindAny:
			// Nil is the only zero and the only empty value; `any` has no
			// static method set, so a method binding is impossible here.
			if needsOmitempty || needsOmitZero {
				emitSkipIfZero(b, fieldOff, 16+8, typ.KindAny)
			}
			emitInterface(b, fc, 0)

		case typ.KindIface:
			// An IsZero method in the interface's method set runs on the
			// dynamic value in Go; without one, nil is the only zero.
			if ozMethod {
				emitOmitZeroGo(b, fieldOff, fi, fc, func() {
					if needsOmitempty {
						emitSkipIfZero(b, fieldOff, 16+8, typ.KindIface)
					}
					emitInterface(b, fc, opFlagIfaceField)
				})
				continue
			}
			if needsOmitempty || needsOmitZero {
				emitSkipIfZero(b, fieldOff, 16+8, typ.KindIface)
			}
			emitInterface(b, fc, opFlagIfaceField)

		default:
			// json.RawMessage lands here as a single-op fallback. Its
			// omitempty check is len==0; omitzero is nil-only, so an
			// empty-but-non-nil value differs between the two tags.
			if fi.Type.Kind == typ.KindRawMessage && needsOmitZero && !needsOmitempty {
				emitSkipIfZeroTag(b, fieldOff, 16+8, zctOZRaw)
			} else if needsOmitempty {
				emitSkipIfZero(b, fieldOff, 16+8, fi.Type.Kind)
			}
			emitFieldFallback(b, fc, fieldFBInfo(fi, fc, fbReasonUnknown))
		}
	}
}

func addKeyForField(b *irBuilder, fi *EncFieldInfo, fieldOff uintptr) (fieldContext, bool) {
	off, klen, ok := b.addKey(fi.KeyBytes)
	return fieldContext{FieldOff: fieldOff, KeyOff: off, KeyLen: klen}, ok
}

func emitFieldFallback(b *irBuilder, fc fieldContext, fb *fbInfo) {
	b.emit(IRInst{
		Op:       opFallback,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		Fallback: fb,
	})
}

func emitFieldFallbackOverflow(b *irBuilder, fi *EncFieldInfo, fieldOff uintptr) {
	b.emit(IRInst{
		Op:       opFallback,
		FieldOff: 0,
		Fallback: fieldFBInfo(fi, fieldContext{FieldOff: fieldOff}, fbReasonOverflow),
	})
}

func emitPrimitive(b *irBuilder, kind typ.ElemTypeKind, fc fieldContext) {
	op := kindToOpcode(kind)
	if fc.KeyLen > 0 {
		switch op {
		case opString:
			op = opKString
		case opInt:
			op = opKInt
		case opInt64:
			op = opKInt64
		}
	}
	b.emit(IRInst{
		Op:       op,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
	})
}

func emitQuotedInt(b *irBuilder, kind typ.ElemTypeKind, fc fieldContext) {
	var op uint16
	switch kind {
	case typ.KindInt:
		op = opKQInt
	case typ.KindInt64:
		op = opKQInt64
	default:
		panic("emitQuotedInt: unsupported kind")
	}
	b.emit(IRInst{
		Op:       op,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
	})
}

func emitNestedStruct(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	b.emit(IRInst{
		Op:         opObjOpen,
		KeyLen:     fc.KeyLen,
		KeyOff:     fc.KeyOff,
		Annotation: typeName(ti.Type),
		SourceType: ti.Type,
	})

	prevLabel, wasVisiting := b.visiting[ti]
	if !wasVisiting {
		b.visiting[ti] = InvalidLabel
	}

	emitStructBody(b, ti.ResolveStruct(), fc.FieldOff)

	if !wasVisiting {
		delete(b.visiting, ti)
	} else {
		b.visiting[ti] = prevLabel
	}

	b.emit(IRInst{Op: opObjClose})
}

func emitPointer(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	elemTI := ti.ResolvePointer().ElemType
	afterLabel := b.allocLabel()

	b.emit(IRInst{
		Op:       opPtrDeref,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		Target:   afterLabel,
	})

	emitTypeBody(b, elemTI)

	b.emit(IRInst{Op: opPtrEnd})

	b.defineLabel(afterLabel)
}

func emitSlice(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	si := ti.ResolveSlice()
	if !loopFitsPlan(ti) {
		emitGoLoop(b, ti, fc)
		return
	}
	if seqOp := seqOpcode(si.ElemType); seqOp != 0 {
		b.emit(IRInst{
			Op:       seqOp,
			KeyLen:   fc.KeyLen,
			KeyOff:   fc.KeyOff,
			FieldOff: uint16(fc.FieldOff),
			OperandA: 0, // slice: operand_a == 0
			Fallback: typeFBInfo(ti, fc.FieldOff, fbReasonOverflow),
		})
		return
	}

	bodyLabel := b.allocLabel()
	afterLabel := b.allocLabel()

	b.emit(IRInst{
		Op:       opSliceBegin,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		OperandA: int32(si.ElemSize),
		Target:   afterLabel,
		Fallback: typeFBInfo(ti, fc.FieldOff, fbReasonOverflow),
	})

	b.defineLabel(bodyLabel)

	emitTypeBody(b, si.ElemType)

	b.emit(IRInst{
		Op:       opSliceEnd,
		LoopBack: bodyLabel,
		OperandB: int32(si.ElemSize),
	})

	b.defineLabel(afterLabel)
}

// loopFitsPlan reports whether the loop ops can hold the numbers of the slice or
// array type ti: 16 bits for the length of an array, an int32 for the distance
// between elements. The low 16 bits an array op keeps of its element size only
// tell a sequence op that it reads an array.
func loopFitsPlan(ti *EncTypeInfo) bool {
	if ti.Kind == typ.KindArray {
		ai := ti.ResolveArray()
		return ai.ArrayLen <= math.MaxUint16 && ai.ElemSize <= math.MaxInt32
	}
	return ti.ResolveSlice().ElemSize <= math.MaxInt32
}

// emitGoLoop hands a slice or array to its Encode, which loops in Go for the
// types loopFitsPlan refuses.
func emitGoLoop(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	fb := typeFBInfo(ti, fc.FieldOff, fbReasonOverflow)
	fb.KeyBytes = keyPoolBytes(fc.KeyOff, fc.KeyLen)
	emitFieldFallback(b, fc, fb)
}

func emitArray(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	ai := ti.ResolveArray()
	if !loopFitsPlan(ti) {
		emitGoLoop(b, ti, fc)
		return
	}
	if seqOp := seqOpcode(ai.ElemType); seqOp != 0 {
		packed := int32(ai.ElemSize&0xFFFF) | int32(ai.ArrayLen&0xFFFF)<<16
		b.emit(IRInst{
			Op:       seqOp,
			KeyLen:   fc.KeyLen,
			KeyOff:   fc.KeyOff,
			FieldOff: uint16(fc.FieldOff),
			OperandA: packed, // array: operand_a != 0
		})
		return
	}

	packed := int32(ai.ElemSize&0xFFFF) | int32(ai.ArrayLen&0xFFFF)<<16

	bodyLabel := b.allocLabel()
	afterLabel := b.allocLabel()

	b.emit(IRInst{
		Op:       opArrayBegin,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		OperandA: packed,
		Target:   afterLabel,
	})

	b.defineLabel(bodyLabel)

	emitTypeBody(b, ai.ElemType)

	b.emit(IRInst{
		Op:       opSliceEnd,
		LoopBack: bodyLabel,
		OperandB: int32(ai.ElemSize),
	})

	b.defineLabel(afterLabel)
}

func emitMap(b *irBuilder, mapTI *EncTypeInfo, fc fieldContext) {
	mi := mapTI.ResolveMap()
	if canSwissMapIterInC(mi) {
		emitMapSwissIter(b, mapTI, fc)
		return
	}

	b.emit(IRInst{
		Op:       opMap,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		Fallback: &fbInfo{
			TI:     mapTI,
			Offset: fc.FieldOff,
		},
	})
}

func emitMapSwiss(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	inst := IRInst{
		Op:       swissMapOpcode(ti.ResolveMap().MapKind),
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
	}
	inst.Fallback = &fbInfo{TI: ti, Offset: fc.FieldOff}
	b.emit(inst)
}

func emitMapSwissIter(b *irBuilder, ti *EncTypeInfo, fc fieldContext) {
	mi := ti.ResolveMap()
	stride := int32(mi.SlotSize)
	var flags uint8
	if mi.Indirect {
		flags = opFlagIndirectElem
	}

	bodyLabel := b.allocLabel()
	afterLabel := b.allocLabel()

	b.emit(IRInst{
		Op:       opMapStrIter,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		Flags:    flags,
		OperandA: stride,
		Target:   afterLabel,
		Fallback: &fbInfo{TI: ti, Offset: fc.FieldOff},
	})

	b.defineLabel(bodyLabel)

	emitTypeBody(b, mi.ValType)

	b.defineLabel(afterLabel)
	b.emit(IRInst{
		Op:       opMapStrIterEnd,
		Flags:    flags,
		LoopBack: bodyLabel,
		OperandB: stride,
	})
}

// emitInterface emits an OP_INTERFACE; flags carries opFlagIfaceField for a
// non-empty interface.
func emitInterface(b *irBuilder, fc fieldContext, flags uint8) {
	b.emit(IRInst{
		Op:       opInterface,
		Flags:    flags,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
	})
}

func emitByteSlice(b *irBuilder, fc fieldContext) {
	b.emit(IRInst{
		Op:       opByteSlice,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
	})
}

func emitTime(b *irBuilder, ti *EncTypeInfo, fc fieldContext, fb *fbInfo) {
	b.emit(IRInst{
		Op:       opTime,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		Fallback: fb,
	})
}

// emitValue emits the native tape-walk op for a value.Value field. The
// fallback serves the depth-guard yield: nesting beyond the walk's kind
// stack (or the indent template) re-enters Go, whose recursive walk has no
// depth bound.
func emitValue(b *irBuilder, fc fieldContext, fb *fbInfo) {
	b.emit(IRInst{
		Op:       opValue,
		KeyLen:   fc.KeyLen,
		KeyOff:   fc.KeyOff,
		FieldOff: uint16(fc.FieldOff),
		Fallback: fb,
	})
}

func emitSkipIfZero(b *irBuilder, fieldOff uintptr, skipBytes int, kind typ.ElemTypeKind) {
	emitSkipIfZeroTag(b, fieldOff, skipBytes, int32(kind))
}

// emitSkipIfZeroTag emits the static-form SKIP_IF_ZERO: the skipped region is
// the 16-byte check op plus skipBytes-16 of emission. tag is a ZeroCheckTag,
// either an ElemTypeKind (omitempty semantics) or an omitzero nil-only tag.
func emitSkipIfZeroTag(b *irBuilder, fieldOff uintptr, skipBytes int, tag int32) {
	b.emit(IRInst{
		Op:       opSkipIfZero,
		FieldOff: uint16(fieldOff),
		OperandA: int32(skipBytes),
		OperandB: tag,
	})
}

// ozKindTag selects the SKIP_IF_ZERO tag for a reflect-mode omitzero field:
// the nil-only variants where the kind's omitempty semantics differ (empty
// counts as empty, not as zero), the kind itself where they coincide.
func ozKindTag(kind typ.ElemTypeKind) int32 {
	switch kind {
	case typ.KindSlice:
		return zctOZSlice
	case typ.KindMap:
		return zctOZMap
	case typ.KindRawMessage:
		return zctOZRaw
	}
	return int32(kind)
}

// omitCheckTag picks the SKIP_IF_ZERO tag for a reflect-mode field: 0 when
// no omit tag applies, the kind's omitempty tag when omitempty is present
// (its len==0 check subsumes nil), and the omitzero nil-only tag otherwise.
func omitCheckTag(fi *EncFieldInfo, needsOmitempty, needsOmitZero bool) int32 {
	switch {
	case needsOmitempty:
		return int32(fi.Type.Kind)
	case needsOmitZero:
		return ozKindTag(fi.Type.Kind)
	}
	return 0
}

// emitPointerChecked wraps the pointer emission in a label-form SKIP_IF_ZERO
// when tag is non-zero. Nil is the only zero and the only empty value, so
// both tags share the same check.
func emitPointerChecked(b *irBuilder, ti *EncTypeInfo, fc fieldContext, tag int32) {
	if tag == 0 {
		emitPointer(b, ti, fc)
		return
	}
	afterLabel := b.allocLabel()
	b.emit(IRInst{
		Op:       opSkipIfZero,
		FieldOff: uint16(fc.FieldOff),
		Target:   afterLabel,
		OperandB: tag,
	})
	emitPointer(b, ti, fc)
	b.defineLabel(afterLabel)
}

// emitByteSliceChecked emits the static SKIP_IF_ZERO before the []byte op
// when tag is non-zero.
func emitByteSliceChecked(b *irBuilder, fc fieldContext, tag int32) {
	if tag != 0 {
		emitSkipIfZeroTag(b, fc.FieldOff, 16+8, tag)
	}
	emitByteSlice(b, fc)
}

// emitSliceChecked wraps the slice emission in a label-form SKIP_IF_ZERO
// when tag is non-zero.
func emitSliceChecked(b *irBuilder, ti *EncTypeInfo, fc fieldContext, tag int32) {
	if tag == 0 {
		emitSlice(b, ti, fc)
		return
	}
	afterLabel := b.allocLabel()
	b.emit(IRInst{
		Op:       opSkipIfZero,
		FieldOff: uint16(fc.FieldOff),
		Target:   afterLabel,
		OperandB: tag,
	})
	emitSlice(b, ti, fc)
	b.defineLabel(afterLabel)
}

// emitMapChecked wraps the map emission in a label-form SKIP_IF_ZERO when
// tag is non-zero.
func emitMapChecked(b *irBuilder, ti *EncTypeInfo, fc fieldContext, mi *EncMapInfo, tag int32) {
	if tag == 0 {
		if canSwissMapInC(mi.MapKind) {
			emitMapSwiss(b, ti, fc)
		} else {
			emitMap(b, ti, fc)
		}
		return
	}
	afterLabel := b.allocLabel()
	b.emit(IRInst{
		Op:       opSkipIfZero,
		FieldOff: uint16(fc.FieldOff),
		Target:   afterLabel,
		OperandB: tag,
	})
	if canSwissMapInC(mi.MapKind) {
		emitMapSwiss(b, ti, fc)
	} else {
		emitMap(b, ti, fc)
	}
	b.defineLabel(afterLabel)
}

// emitOmitZeroGo wraps emit in an OP_SKIP_IF_ZERO_GO check: the field's
// omitzero closure is Go code (an IsZero method binding, or a struct/array
// reflect walk), so the VM yields before writing anything and resumes past
// the emission (zero) or at its start (non-zero). The emission itself stays
// native.
func emitOmitZeroGo(b *irBuilder, fieldOff uintptr, fi *EncFieldInfo, fc fieldContext, emit func()) {
	after := b.allocLabel()
	b.emit(IRInst{
		Op:       opSkipIfZeroGo,
		FieldOff: uint16(fieldOff),
		Target:   after,
		Fallback: fieldFBInfo(fi, fc, fbReasonOmitZero),
	})
	emit()
	b.defineLabel(after)
}

func emitTypeBody(b *irBuilder, elemTI *EncTypeInfo) {
	// value.Value precedes the marshal-hook branch for the same reason as in
	// emitStructBody: the hook path would allocate through MarshalJSON.
	if elemTI.Kind == typ.KindValue {
		emitValue(b, fieldContext{}, typeFBInfo(elemTI, 0, fbReasonValue))
		return
	}

	if elemTI.TypeFlags&(EncTypeFlagHasMarshalFn|EncTypeFlagHasTextMarshalFn) != 0 {
		if isTimeType(elemTI) {
			emitTime(b, elemTI, fieldContext{}, typeFBInfo(elemTI, 0, fbReasonMarshaler))
			return
		}
		b.emit(IRInst{
			Op:       opFallback,
			Fallback: typeFBInfo(elemTI, 0, fbReasonUnknown),
		})
		return
	}

	if nestsWithoutStruct(elemTI) {
		b.emit(IRInst{
			Op:       opFallback,
			Fallback: typeFBInfo(elemTI, 0, fbReasonRecursive),
		})
		return
	}

	switch elemTI.Kind {
	case typ.KindBool,
		typ.KindInt, typ.KindInt8, typ.KindInt16, typ.KindInt32, typ.KindInt64,
		typ.KindUint, typ.KindUint8, typ.KindUint16, typ.KindUint32, typ.KindUint64,
		typ.KindFloat32, typ.KindFloat64,
		typ.KindString,
		typ.KindNumber:
		b.emit(IRInst{
			Op:       kindToOpcode(elemTI.Kind),
			FieldOff: 0,
		})

	case typ.KindStruct:
		// As in emitStructBody: a refused shape must not be inlined. Here the
		// element has no key or offset of its own, so hand it to the generic
		// fallback, which calls the type's error-returning Encode.
		if nsi := elemTI.ResolveStruct(); nsi != nil && len(nsi.Rejects) > 0 {
			b.emit(IRInst{
				Op:       opFallback,
				Fallback: typeFBInfo(elemTI, 0, fbReasonUnknown),
			})
			return
		}
		if _, visiting := b.visiting[elemTI]; visiting {
			emitCall(b, elemTI, 0)
			return
		}
		b.visiting[elemTI] = InvalidLabel
		b.emit(IRInst{
			Op:         opObjOpen,
			Annotation: typeName(elemTI.Type),
			SourceType: elemTI.Type,
		})
		emitStructBody(b, elemTI.ResolveStruct(), 0)
		b.emit(IRInst{Op: opObjClose})
		delete(b.visiting, elemTI)

	case typ.KindSlice:
		sliceSI := elemTI.ResolveSlice()
		if sliceSI.ElemType.Kind == typ.KindUint8 && sliceSI.ElemSize == 1 {
			b.emit(IRInst{Op: opByteSlice, FieldOff: 0})
		} else {
			emitSlice(b, elemTI, fieldContext{})
		}

	case typ.KindArray:
		emitArray(b, elemTI, fieldContext{})

	case typ.KindMap:
		mi := elemTI.ResolveMap()
		if canSwissMapInC(mi.MapKind) {
			emitMapSwiss(b, elemTI, fieldContext{})
		} else {
			emitMap(b, elemTI, fieldContext{})
		}

	case typ.KindAny:
		emitInterface(b, fieldContext{}, 0)

	case typ.KindIface:
		emitInterface(b, fieldContext{}, opFlagIfaceField)

	case typ.KindPointer:
		afterLabel := b.allocLabel()
		b.emit(IRInst{
			Op:     opPtrDeref,
			Target: afterLabel,
		})
		emitTypeBody(b, elemTI.ResolvePointer().ElemType)
		b.emit(IRInst{Op: opPtrEnd})
		b.defineLabel(afterLabel)

	case typ.KindStream:
		// Element position: the stream driver owns the comma and the array
		// framing; the keyless fallback yields before writing anything.
		b.emit(IRInst{
			Op:       opFallback,
			Fallback: typeFBInfo(elemTI, 0, fbReasonStream),
		})

	default:
		b.emit(IRInst{
			Op:       opFallback,
			Fallback: typeFBInfo(elemTI, 0, fbReasonUnknown),
		})
	}
}

// nestsWithoutStruct reports whether the element types below ti lead back to one
// of them through slices, arrays, maps and pointers alone, as in type S []S.
// Such a type has no finite inline plan, and only a struct has a subroutine to
// call, so the plan hands its values to the type's Encode, a loop in Go.
func nestsWithoutStruct(ti *EncTypeInfo) bool {
	var seen map[*EncTypeInfo]bool
	for {
		if ti.TypeFlags&(EncTypeFlagHasMarshalFn|EncTypeFlagHasTextMarshalFn) != 0 {
			return false
		}
		var next *EncTypeInfo
		switch ti.Kind {
		case typ.KindSlice:
			next = ti.ResolveSlice().ElemType
		case typ.KindArray:
			next = ti.ResolveArray().ElemType
		case typ.KindMap:
			next = ti.ResolveMap().ValType
		case typ.KindPointer:
			next = ti.ResolvePointer().ElemType
		default:
			return false
		}
		if seen[ti] {
			return true
		}
		if seen == nil {
			seen = make(map[*EncTypeInfo]bool)
		}
		seen[ti] = true
		ti = next
	}
}

func emitCall(b *irBuilder, ti *EncTypeInfo, fieldOff uintptr) {
	existingLabel := b.visiting[ti]

	if existingLabel != InvalidLabel {
		b.emit(IRInst{
			Op:         opCall,
			FieldOff:   uint16(fieldOff),
			Target:     existingLabel,
			Annotation: typeName(ti.Type),
		})
	} else {
		var targetLabel Label
		for _, p := range b.cycleSubs {
			if p.ti == ti {
				targetLabel = p.label
				break
			}
		}
		if targetLabel == InvalidLabel {
			targetLabel = b.allocLabel()
			b.cycleSubs = append(b.cycleSubs, cycleSub{ti: ti, label: targetLabel})
		}

		b.visiting[ti] = targetLabel

		b.emit(IRInst{
			Op:         opCall,
			FieldOff:   uint16(fieldOff),
			Target:     targetLabel,
			Annotation: typeName(ti.Type),
		})
	}
}

func fallbackReasonFromFlags(typeFlags typ.TypeFlag, tagFlags typ.TagFlag) int32 {
	if typeFlags&EncTypeFlagHasMarshalFn != 0 {
		return fbReasonMarshaler
	}
	if typeFlags&EncTypeFlagHasTextMarshalFn != 0 {
		return fbReasonTextMarshaler
	}
	if tagFlags&EncTagFlagQuoted != 0 {
		return fbReasonQuoted
	}
	return fbReasonUnknown
}

func isTimeType(ti *EncTypeInfo) bool {
	if ti.Type == timeType {
		return true
	}
	return isTimeWrapper(ti.Type)
}

// isTimeWrapper reports whether the struct type t encodes exactly as the
// time.Time embedded at its offset 0: its json.Marshaler is the MarshalJSON
// method of that value, promoted and not overridden, so the output is the
// one of time.Time and the layout leads with the embedded value (the shape
// of github.Timestamp and go-github's Timestamp).
func isTimeWrapper(t reflect.Type) bool {
	if t.Kind() != reflect.Struct || t.NumField() == 0 {
		return false
	}
	f := t.Field(0)
	if !f.Anonymous || f.Type != timeType || f.Offset != 0 {
		return false
	}
	// A wrapper may override the promoted method with other output, as
	// metav1.Time does, which encodes a zero time as null. Reflect gives a
	// promoted method the same signature as a declared one, so the code is
	// asked. Anything unexpected is taken as an override, which leaves the
	// type on the fallback path.
	return t.Implements(marshalerIface) && isPromotedMethod(t, "MarshalJSON")
}

var marshalerIface = reflect.TypeFor[json.Marshaler]()

// generatedWrapperFile is the file the compiler reports for the wrapper of a
// promoted method.
const generatedWrapperFile = "<autogenerated>"

// isPromotedMethod reports whether every method of the name which the type
// and the pointer to it have is the compiler-generated wrapper of a method
// promoted from an embedded field. A method declared by the type reports the
// file of the type, which is not generated.
func isPromotedMethod(t reflect.Type, name string) bool {
	promoted := false
	for _, holder := range [2]reflect.Type{t, reflect.PointerTo(t)} {
		m, ok := holder.MethodByName(name)
		if !ok {
			continue
		}
		fn := runtime.FuncForPC(m.Func.Pointer())
		if fn == nil {
			return false
		}
		if file, _ := fn.FileLine(fn.Entry()); file != generatedWrapperFile {
			return false
		}
		promoted = true
	}
	return promoted
}

func seqOpcode(elemTI *EncTypeInfo) uint16 {
	if elemTI.TypeFlags&(EncTypeFlagHasMarshalFn|EncTypeFlagHasTextMarshalFn) != 0 {
		return 0
	}
	switch elemTI.Kind {
	case typ.KindFloat64:
		return opSeqFloat64
	case typ.KindInt:
		return opSeqInt
	case typ.KindInt64:
		return opSeqInt64
	case typ.KindString:
		return opSeqString
	}
	return 0
}

// canSwissMapInC reports whether the specialized map opcodes can walk this
// variant. They traverse both small and large maps in C, so every variant
// needs the small-map probe for its type plus the shared large-map guard.
func canSwissMapInC(variant typ.MapVariant) bool {
	switch variant {
	case typ.MapVariantStrStr:
		return SwissMapLayoutOK && SwissMapLargeLayoutOK
	case typ.MapVariantStrInt:
		return SwissMapStrIntLayoutOK && SwissMapLargeLayoutOK
	case typ.MapVariantStrInt64:
		return SwissMapStrInt64LayoutOK && SwissMapLargeLayoutOK
	}
	return false
}

// canSwissMapIterInC reports whether MAP_STR_ITER can walk this map. That opcode
// addresses each value by stride, so it needs a stride the layout probe
// confirmed; a SlotSize of zero reports that none exists. It encodes each
// value in its map slot, so a value type whose methods may write it stays
// on the Go map loop, which hands them a copy.
func canSwissMapIterInC(mi *EncMapInfo) bool {
	return mi.IsStringKey && mi.SlotSize != 0 && mi.ValType.TypeFlags&EncTypeFlagNeedsAddr == 0
}

func swissMapOpcode(variant typ.MapVariant) uint16 {
	switch variant {
	case typ.MapVariantStrStr:
		return opMapStrStr
	case typ.MapVariantStrInt:
		return opMapStrInt
	case typ.MapVariantStrInt64:
		return opMapStrInt64
	}
	panic("unreachable")
}
