package venc

import (
	"reflect"
	"unsafe"

	"github.com/velox-io/json/typ"
)

func bindEncodeFn(ti *EncTypeInfo) {
	if ti.Encode != nil {
		return
	}

	// value.Value walks its tape straight into es.buf. It implements
	// json.Marshaler, so the hook branches below would otherwise route it
	// through MarshalJSON and its intermediate allocation; a single-op
	// blueprint runs the native tape walk, and the interpreter mirrors it.
	// The Go appendTapeValue stays reachable as the yield fallback's
	// handler (vm_exec intercepts opValue yields).
	if ti.Kind == typ.KindValue {
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			return es.exec(ti, ptr)
		}
		return
	}

	if ti.TypeFlags&EncTypeFlagHasMarshalFn != 0 {
		hooks := ti.Hooks
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			data, err := hooks.MarshalFn(ptr)
			if err != nil {
				return err
			}
			if len(data) == 0 {
				es.buf = append(es.buf, litNull...)
			} else {
				es.buf = append(es.buf, data...)
			}
			return nil
		}
		return
	}
	if ti.TypeFlags&EncTypeFlagHasTextMarshalFn != 0 {
		hooks := ti.Hooks
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			data, err := hooks.TextMarshalFn(ptr)
			if err != nil {
				return err
			}
			es.encodeString(unsafeString(data))
			return nil
		}
		return
	}

	switch ti.Kind {
	case typ.KindBool:
		ti.Encode = fnEncodeBool
	case typ.KindInt:
		ti.Encode = fnEncodeInt
	case typ.KindInt8:
		ti.Encode = fnEncodeInt8
	case typ.KindInt16:
		ti.Encode = fnEncodeInt16
	case typ.KindInt32:
		ti.Encode = fnEncodeInt32
	case typ.KindInt64:
		ti.Encode = fnEncodeInt64
	case typ.KindUint:
		ti.Encode = fnEncodeUint
	case typ.KindUint8:
		ti.Encode = fnEncodeUint8
	case typ.KindUint16:
		ti.Encode = fnEncodeUint16
	case typ.KindUint32:
		ti.Encode = fnEncodeUint32
	case typ.KindUint64:
		ti.Encode = fnEncodeUint64
	case typ.KindFloat32:
		ti.Encode = fnEncodeFloat32
	case typ.KindFloat64:
		ti.Encode = fnEncodeFloat64
	case typ.KindString:
		ti.Encode = fnEncodeString
	case typ.KindRawMessage:
		ti.Encode = fnEncodeRawMessage
	case typ.KindNumber:
		ti.Encode = fnEncodeNumber

	case typ.KindStruct:
		// A shape the typ layer refused to represent must not encode: its
		// promoted field offsets do not address the values they name. This
		// covers the root; emitStructBody rejects the same shape when it is
		// reached as a nested field, since those are inlined into the caller's
		// blueprint and never consult this function.
		if si := ti.ResolveStruct(); si != nil && len(si.Rejects) > 0 {
			msg, rtype := si.Rejects[0], ti.Type
			ti.Encode = func(_ *encodeState, _ unsafe.Pointer) error {
				return &UnsupportedShapeError{Type: rtype, Msg: msg}
			}
			return
		}
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			return es.exec(ti, ptr)
		}

	case typ.KindSlice:
		si := ti.ResolveSlice()
		if si.ElemType.Kind == typ.KindUint8 && si.ElemSize == 1 {
			ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
				sh := (*SliceHeader)(ptr)
				if sh.Data == nil {
					es.buf = append(es.buf, litNull...)
					return nil
				}
				return es.encodeByteSlice(sh)
			}
		} else if nestsWithoutStruct(ti) || !loopFitsPlan(ti) {
			ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
				sh := (*SliceHeader)(ptr)
				if sh.Data == nil {
					es.buf = append(es.buf, litNull...)
					return nil
				}
				if err := es.enter(openValue{rtype: ti.Ptr, ptr: sh.Data, n: sh.Len}); err != nil {
					return err
				}
				err := es.encodeElems(si.ElemType, sh.Data, sh.Len)
				es.leave()
				return err
			}
		} else {
			ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
				sh := (*SliceHeader)(ptr)
				if sh.Data == nil {
					es.buf = append(es.buf, litNull...)
					return nil
				}
				return es.exec(ti, ptr)
			}
		}

	case typ.KindArray:
		if nestsWithoutStruct(ti) || !loopFitsPlan(ti) {
			ai := ti.ResolveArray()
			ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
				if err := es.enter(openValue{rtype: ti.Ptr, ptr: ptr}); err != nil {
					return err
				}
				err := es.encodeElems(ai.ElemType, ptr, ai.ArrayLen)
				es.leave()
				return err
			}
			return
		}
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			return es.exec(ti, ptr)
		}

	case typ.KindMap:
		mi := ti.ResolveMap()
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			// Only for a native run: the interpreter hands the map back here.
			if mi.IsStringKey && !es.inVM && es.useNativeVM && es.runsNative(ti.getBlueprint()) {
				return es.exec(ti, ptr)
			}
			if mi.MapKind == typ.MapVariantStrStr {
				return es.encodeMapStringString(ptr)
			}
			return es.encodeMapGeneric(mi, ptr)
		}

	case typ.KindPointer:
		pi := ti.ResolvePointer()
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			elemPtr := *(*unsafe.Pointer)(ptr)
			if elemPtr == nil {
				es.buf = append(es.buf, litNull...)
				return nil
			}
			if err := es.enter(openValue{rtype: ti.Ptr, ptr: elemPtr}); err != nil {
				return err
			}
			err := pi.ElemType.Encode(es, elemPtr)
			es.leave()
			return err
		}

	case typ.KindStream:
		// Encode drives the OnWrite producer with prefix-free framing: every
		// caller that reaches here (encodeTop, map values, interface payloads,
		// pointer pointees) has already written its own member prefix, and
		// struct-field positions dispatch through the stream fallback
		// instead, whose driver commits the prefix lazily.
		sti := ti
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			return es.encodeStreamField(sti, ptr, streamPrefixNone, false, nil, false, false, false)
		}

	case typ.KindAny:
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			return es.encodeAny(*(*any)(ptr))
		}

	case typ.KindIface:
		rtype := ti.Type
		ti.Encode = func(es *encodeState, ptr unsafe.Pointer) error {
			rv := reflect.NewAt(rtype, ptr).Elem()
			if rv.IsNil() {
				es.buf = append(es.buf, litNull...)
				return nil
			}
			return es.encodeAnyReflect(rv.Elem().Interface())
		}

	default:
		rtype := ti.Type
		ti.Encode = func(_ *encodeState, _ unsafe.Pointer) error {
			return &UnsupportedTypeError{Type: rtype}
		}
	}
}

func fnEncodeBool(es *encodeState, ptr unsafe.Pointer) error {
	if *(*bool)(ptr) {
		es.buf = append(es.buf, litTrue...)
	} else {
		es.buf = append(es.buf, litFalse...)
	}
	return nil
}

func fnEncodeInt(es *encodeState, ptr unsafe.Pointer) error {
	es.appendInt64(int64(*(*int)(ptr)))
	return nil
}

func fnEncodeInt8(es *encodeState, ptr unsafe.Pointer) error {
	es.appendInt64(int64(*(*int8)(ptr)))
	return nil
}

func fnEncodeInt16(es *encodeState, ptr unsafe.Pointer) error {
	es.appendInt64(int64(*(*int16)(ptr)))
	return nil
}

func fnEncodeInt32(es *encodeState, ptr unsafe.Pointer) error {
	es.appendInt64(int64(*(*int32)(ptr)))
	return nil
}

func fnEncodeInt64(es *encodeState, ptr unsafe.Pointer) error {
	es.appendInt64(*(*int64)(ptr))
	return nil
}

func fnEncodeUint(es *encodeState, ptr unsafe.Pointer) error {
	es.appendUint64(uint64(*(*uint)(ptr)))
	return nil
}

func fnEncodeUint8(es *encodeState, ptr unsafe.Pointer) error {
	es.appendUint64(uint64(*(*uint8)(ptr)))
	return nil
}

func fnEncodeUint16(es *encodeState, ptr unsafe.Pointer) error {
	es.appendUint64(uint64(*(*uint16)(ptr)))
	return nil
}

func fnEncodeUint32(es *encodeState, ptr unsafe.Pointer) error {
	es.appendUint64(uint64(*(*uint32)(ptr)))
	return nil
}

func fnEncodeUint64(es *encodeState, ptr unsafe.Pointer) error {
	es.appendUint64(*(*uint64)(ptr))
	return nil
}

func fnEncodeFloat32(es *encodeState, ptr unsafe.Pointer) error {
	return es.encodeFloat32(ptr)
}

func fnEncodeFloat64(es *encodeState, ptr unsafe.Pointer) error {
	return es.encodeFloat64(ptr)
}

func fnEncodeString(es *encodeState, ptr unsafe.Pointer) error {
	es.encodeString(*(*string)(ptr))
	return nil
}

func fnEncodeRawMessage(es *encodeState, ptr unsafe.Pointer) error {
	raw := *(*[]byte)(ptr)
	if len(raw) == 0 {
		es.buf = append(es.buf, litNull...)
	} else {
		es.buf = append(es.buf, raw...)
	}
	return nil
}

func fnEncodeNumber(es *encodeState, ptr unsafe.Pointer) error {
	s := *(*string)(ptr)
	if s == "" {
		es.buf = append(es.buf, '0')
	} else {
		es.buf = append(es.buf, s...)
	}
	return nil
}
