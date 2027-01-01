// Construction uses indexes while tables may grow, then resolves ABI pointers
// only after every backing slice is frozen.

package vbind

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"unsafe"

	"github.com/velox-io/json/gort"
	"github.com/velox-io/json/typ"
)

// Build constructs a TypeTree from a UniType graph when a caller needs an
// uncached shape table. Most users should call TypeTreeOf or TypeTreeFor so
// equal reflect.Type roots share one TypeTree for the whole process.
func Build(root *typ.UniType) (*TypeTree, error) {
	b := &builder{
		seen:          make(map[*typ.UniType]uint32),
		bySlot:        make(map[*typ.UniType]uint32),
		byMapWordSlot: make(map[*typ.UniType]uint32),
		bySliceSlot:   make(map[*typ.UniType]uint32),
		byStreamSlot:  make(map[*typ.UniType]uint32),
		byPrimSlot:    make(map[reflect.Type]uint32),
	}
	rootIdx, err := b.collect(root)
	if err != nil {
		return nil, err
	}

	b.propagateContainsUnmarshaler()
	b.registerMapValueSlots()

	// SCC classification requires the complete backing dependency graph.
	b.markSCCGroups()

	if err := b.attachFieldLookups(); err != nil {
		return nil, err
	}
	keyMemoLen := b.attachKeyMemoRows()

	b.attachMapDrainInfos()

	mapBufMinBytes := b.sizeMapBuffer()
	if len(b.fields) == 0 {
		b.fields = []BindField{{}}
		b.fieldNames = []string{""}
	}

	b.reapplyFieldFlags()

	b.propagateArenaUse()

	tapeBindUnsupported := b.computeTapeBindUnsupported(rootIdx)
	// Reads child and BindField.Type as in-tree indexes, so it must run before
	// resolveChildPointers rewrites both into ABI pointers.
	splitTapeSites := b.countSplitTapeSites(rootIdx)
	tapeBindMayAppendStrings := b.tapeBindMayAppendStrings()
	bounds := b.computeArenaBounds()

	if err := b.resolveChildPointers(); err != nil {
		return nil, err
	}

	if len(b.types) > 65536 {
		return nil, fmt.Errorf("vbind: type table size %d exceeds uint16 TypeIdx capacity", len(b.types))
	}
	return &TypeTree{
		Types:               b.types,
		Fields:              b.fields,
		FieldNames:          b.fieldNames,
		TypeMeta:            b.typeMeta,
		Slots:               b.slots,
		Root:                rootIdx,
		MapDrainInfo:        b.mapDrainInfo,
		AnyMetas:            b.anyMetas,
		AnyTypeIdx:          b.anyTypeIdx,
		GroupCount:          b.groupCount,
		UnmarshalHooks:      b.unmarshalHooks,
		MapBufMinBytes:      mapBufMinBytes,
		KeyMemoLen:          keyMemoLen,
		ReflectTypes:        b.reflectTypes,
		Polys:               b.polys,
		PolyCases:           b.polyCases,
		PtrHops:             b.ptrHops,
		TapeBindUnsupported: tapeBindUnsupported,

		HasValueField:            b.hasValueField,
		HasPolyField:             len(b.polys) > 0,
		HasSplitTape:             b.hasSplitTape,
		TapeBindMayAppendStrings: tapeBindMayAppendStrings,
		StrCopies:                bounds.strCopies,
		TapeBindStrCopies:        bounds.tapeBindStrCopies,
		TapeLevels:               bounds.tapeLevels,
		HasRawSpan:               b.hasRawSpan,
		SplitTapeSites:           splitTapeSites,
		HasStreamField:           b.hasStreamField,
		TypeWritesStr:            b.writesStr,
		TypeWritesTape:           b.writesTape,
		TypePublishesValue:       b.publishesValue,
	}, nil
}

type builder struct {
	types               []BindType
	typeMeta            []TypeMeta
	reflectTypes        []reflect.Type
	fields              []BindField
	fieldNames          []string // parallel to fields, JSON names for error paths
	slots               []SlotTemplate
	slotRecs            []slotRec // parallel to slots for backing dependency analysis
	seen                map[*typ.UniType]uint32
	bySlot              map[*typ.UniType]uint32 // pointer pointee slots for non-map pointees, plus map header slots
	byMapWordSlot       map[*typ.UniType]uint32 // *map pointee cells stay distinct from prewired map header slots
	bySliceSlot         map[*typ.UniType]uint32 // slice backing slots remain independent from pointee slots
	byStreamSlot        map[*typ.UniType]uint32 // Stream[T] slice backings get a distinct SlotClass from []T: stream batch sizing and EWMA must not cross-contaminate with regular slice growth
	byPrimSlot          map[reflect.Type]uint32
	structSites         []structSite
	mapSites            []mapSite
	mapDrainInfo        []MapDrainInfo
	anyMetas            []BindAnyMeta
	anyTypeIdx          uint32
	groupCount          uint32
	unmarshalHooks      []*typ.InterfaceHooks // parallel to types
	containsUnmarshaler []bool                // parallel to types; transitive once propagateContainsUnmarshaler ran
	writesStr           []bool                // transitive, parallel to types: subtree can append str_arena bytes
	writesTape          []bool                // transitive, parallel to types: subtree can append tape words
	publishesValue      []bool                // transitive, parallel to types: subtree can publish a Value doc
	polys               []BindPolyTable
	polyCases           []PolyCaseData // scannable owners of poly case arrays
	ptrHops             [][]BindPtrHop // scannable owners of per-struct hop arrays

	// Set during collect, published as the TypeTree fields of the same names.
	// hasPolyField is not here: it follows from the polys table.
	hasValueField  bool
	hasSplitTape   bool
	hasStreamField bool
	hasRawSpan     bool
}

var (
	anyStaticTrue  uint64 = 1
	anyStaticFalse uint64
)

type structSite struct {
	idx uint32
	si  *typ.StructTypeInfo
}

type mapSite struct {
	idx          uint32
	kvStride     uint32
	valIdx       uint32
	stride       uint32 // entry_slot stride (16 + sizeof(V) padded to 8)
	valSlotClass int32  // SlotClass for deferred val intermediate; -1 = N/A
	mapRType     unsafe.Pointer
	valRType     unsafe.Pointer // nil when V holds no pointers
	key          *typ.UniType
	val          *typ.UniType
}

// pointerCycle returns the first type that ut's chain of pointer layers
// revisits, as `type P *P` revisits P, or nil when the chain reaches a
// non-pointer kind. The chain holds each distinct type once, so the walk ends
// even when the cycle starts below ut.
func pointerCycle(ut *typ.UniType) reflect.Type {
	var chain []reflect.Type
	for ut.Kind == typ.KindPointer {
		if slices.Contains(chain, ut.Type) {
			return ut.Type
		}
		chain = append(chain, ut.Type)
		pi, _ := ut.Ext.(*typ.PointerTypeInfo)
		if pi == nil || pi.ElemType == nil {
			return nil
		}
		ut = pi.ElemType
	}
	return nil
}

// collect must store cross table references as indexes because every target
// slice can still reallocate. resolveChildPointers converts them only after
// collection and all attach passes have frozen the backing arrays.
func (b *builder) collect(ut *typ.UniType) (uint32, error) {
	if idx, ok := b.seen[ut]; ok {
		return idx, nil
	}
	idx := uint32(len(b.types))
	b.seen[ut] = idx
	b.types = append(b.types, BindType{})
	b.typeMeta = append(b.typeMeta, TypeMeta{})
	b.reflectTypes = append(b.reflectTypes, ut.Type)
	b.unmarshalHooks = append(b.unmarshalHooks, nil)
	b.containsUnmarshaler = append(b.containsUnmarshaler, false)
	b.writesStr = append(b.writesStr, false)
	b.writesTape = append(b.writesTape, false)
	b.publishesValue = append(b.publishesValue, false)

	var info BindType
	var meta TypeMeta
	meta.Size = uint32(ut.Size)
	// typ.ElemTypeKind and vbind.Kind share the same numeric range.
	info.Kind = Kind(ut.Kind)

	info.TypeIdx = uint16(idx)

	if ut.Hooks != nil && ut.Hooks.UnmarshalFn != nil {
		info.Kind = KindUnmarshaler
		info.flags = bindFlagCold
		b.unmarshalHooks[idx] = ut.Hooks
		b.containsUnmarshaler[idx] = true
		// Reached only for types in the tree, so this settles
		// TypeTree.HasRawSpan without a second pass over Types.
		b.hasRawSpan = true
		b.types[idx] = info
		b.typeMeta[idx] = meta
		return idx, nil
	}
	if ut.Hooks != nil && ut.Hooks.TextUnmarshalFn != nil {
		info.Kind = KindTextUnmarshaler
		info.flags = bindFlagCold
		b.unmarshalHooks[idx] = ut.Hooks
		b.containsUnmarshaler[idx] = true
		b.writesStr[idx] = true // decoded body bytes land in str_arena
		b.types[idx] = info
		b.typeMeta[idx] = meta
		return idx, nil
	}

	switch ut.Kind {
	case typ.KindBool,
		typ.KindInt, typ.KindInt8, typ.KindInt16, typ.KindInt32, typ.KindInt64,
		typ.KindUint, typ.KindUint8, typ.KindUint16, typ.KindUint32, typ.KindUint64,
		typ.KindFloat32, typ.KindFloat64,
		typ.KindString,
		typ.KindNumber:
		if ut.Kind == typ.KindString || ut.Kind == typ.KindNumber {
			b.writesStr[idx] = true
		}
	case typ.KindRawMessage:
		b.containsUnmarshaler[idx] = true
		b.hasRawSpan = true
	case typ.KindValue:
		// Value contains heap pointers, so an enclosing map value must use scannable
		// intermediate storage rather than the noscan staging buffer.
		b.containsUnmarshaler[idx] = true
		// Reached only for types in the tree, so this settles TypeTree.HasValueField
		// without a second pass over Types.
		b.hasValueField = true
		b.writesStr[idx] = true
		b.writesTape[idx] = true
		b.publishesValue[idx] = true
		// value.Value is reflect.Struct but collected as KindValue, so the struct
		// payload is never initialized by the KindStruct branch. Stamp the
		// inline-variant sentinel here: without it, buildOneVariantTable reads a
		// zero InlineVariantIdx and rejects an inline value.Value case as "hosts an
		// inline variant". Cold-kind case rejection is handled by checkVariantCaseTypes.
		meta.StructMeta().InlineVariantIdx = 0xFFFF
	case typ.KindPointer:
		pi, _ := ut.Ext.(*typ.PointerTypeInfo)
		if pi == nil || pi.ElemType == nil {
			return 0, fmt.Errorf("vbind: pointer ext missing")
		}
		// Every pointer walk, the native root unwrap included, resolves layers
		// until a non-pointer kind and relies on reaching one.
		if cyc := pointerCycle(ut); cyc != nil {
			return 0, fmt.Errorf("vbind: pointer type %s leads back to itself through pointers alone, so it has no pointee a JSON value other than null could fill", cyc)
		}
		childIdx, err := b.collect(pi.ElemType)
		if err != nil {
			return 0, err
		}
		p := info.Pointer()
		p.AllocClass = int32(b.registerSlotClass(pi.ElemType))
		info.child = uintptr(childIdx)
		meta.PointerMeta().PtrChildSize = uint32(pi.ElemType.Size)
	case typ.KindStruct:
		si, _ := ut.Ext.(*typ.StructTypeInfo)
		if si == nil {
			return 0, fmt.Errorf("vbind: struct ext missing")
		}
		// The typ layer collects fields without an error channel, so a shape it
		// could not represent arrives as a recorded reject. Fail here rather than
		// bind against offsets known to be wrong.
		if len(si.Rejects) > 0 {
			return 0, fmt.Errorf("vbind: %s", si.Rejects[0])
		}
		// Zero is a valid variant index. Initialize both copies so later copy back
		// cannot turn the 0xFFFF none sentinel into zero. ReserveUnknownFieldOff uses
		// 0xFFFFFFFF for the same reason: zero is a valid field offset.
		meta.StructMeta().InlineVariantIdx = 0xFFFF
		meta.StructMeta().ReserveUnknownFieldOff = 0xFFFFFFFF
		b.typeMeta[idx].StructMeta().InlineVariantIdx = 0xFFFF
		b.typeMeta[idx].StructMeta().ReserveUnknownFieldOff = 0xFFFFFFFF
		// Children must be collected first so this struct's fields remain contiguous.
		fieldTypeIdxs := make([]uint32, len(si.Fields))
		for i := range si.Fields {
			fIdx, err := b.collect(si.Fields[i].FieldType)
			if err != nil {
				return 0, err
			}
			fieldTypeIdxs[i] = fIdx
		}
		fieldsBase := uint32(len(b.fields))
		// Hops for every field promoted across an embedded pointer in this struct,
		// concatenated. A field records only where its run starts; the run ends at
		// the hop carrying the Last bit.
		var hops []BindPtrHop
		for i := range si.Fields {
			f := &si.Fields[i]
			flags := hotFieldFlagsFrom(f.TagFlags) | (uint32(b.types[fieldTypeIdxs[i]].flags) & ^uint32(bindFlagMayPhase2))
			if len(f.PtrPath) > 0 {
				hopStart := len(hops)
				if hopStart > 0xFFFF {
					return 0, fmt.Errorf("vbind: struct %s needs more than %d embedded-pointer hops", ut.Type, 0xFFFF)
				}
				for h := range f.PtrPath {
					hop := &f.PtrPath[h]
					// Each pointee gets a SlotClass so native can allocate one when
					// the pointer is nil, the same way a plain *T field does.
					cls := int32(b.registerSlotClass(hop.PointeeType))
					if hop.Unsettable {
						cls |= ptrHopUnsettableBit
					}
					if h == len(f.PtrPath)-1 {
						cls |= ptrHopLastBit
					}
					hops = append(hops, BindPtrHop{
						SlotOffset: uint32(hop.SlotOffset),
						AllocClass: cls,
					})
				}
				flags |= uint32(TagViaPtr) | (uint32(hopStart) << fieldFlagPolyIdxShift)
			}
			// Type remains an index until freeze. fieldNames is the scannable Go
			// side companion used by error paths and is not part of BindField's ABI.
			b.fields = append(b.fields, BindField{
				Type: uintptr(fieldTypeIdxs[i]),
				// For a via-ptr field this is relative to the last hop's pointee,
				// not to the struct base.
				Offset: uint32(f.Offset),
				// Native value dispatch tests this word without loading TypeMeta. Do not
				// inherit bindFlagMayPhase2 because it is a struct close path marker.
				Flags: flags,
			})
			b.fieldNames = append(b.fieldNames, f.JSONName)
		}
		if len(hops) > 0 {
			// PtrHops owns the array; the payload keeps only a raw base so it stays
			// noscan. Both meta copies are stamped for the same reason the variant
			// index is: the final whole-record assignment must not drop it.
			b.ptrHops = append(b.ptrHops, hops)
			base := unsafe.Pointer(unsafe.SliceData(hops))
			meta.StructMeta().PtrHops = base
			b.typeMeta[idx].StructMeta().PtrHops = base
		}
		if err := b.attachVariantsForStruct(ut, idx, si, fieldsBase); err != nil {
			return 0, err
		}
		// attachVariantsForStruct updates b.typeMeta directly. Copy its value into
		// local meta before the final whole record assignment can overwrite it.
		if ivIdx := b.typeMeta[idx].StructMeta().InlineVariantIdx; ivIdx != 0xFFFF {
			meta.StructMeta().InlineVariantIdx = ivIdx
		}
		if err := b.attachKindofsForStruct(ut, si, fieldsBase); err != nil {
			return 0, err
		}
		// Validate and stamp the reserve-unknown (`json:",embed"`) field. At most one per
		// struct; must be KindValue. Coexistence with an inline variant is fine: the
		// merged-tape pass at struct close classifies every taped entry against the
		// host's field table and the selected case's, so case content and genuinely
		// unknown keys separate even when interleaved.
		reserveUnknownIdx := -1
		for i := range si.Fields {
			if b.fields[fieldsBase+uint32(i)].Flags&uint32(TagReserveUnknown) != 0 {
				if reserveUnknownIdx >= 0 {
					return 0, fmt.Errorf("vbind: struct %s has multiple json:\"+\" reserve-unknown fields; only one is supported", ut.Type)
				}
				reserveUnknownIdx = i
			}
		}
		if reserveUnknownIdx >= 0 {
			reserveUnknownFieldTypeIdx := fieldTypeIdxs[reserveUnknownIdx]
			if b.types[reserveUnknownFieldTypeIdx].Kind != KindValue {
				return 0, fmt.Errorf("vbind: struct %s json:\"+\" reserve-unknown field %s must be value.Value (got kind %d / type %s); the typ layer should have dropped the flag for non-Value kinds",
					ut.Type, si.Fields[reserveUnknownIdx].JSONName, b.types[reserveUnknownFieldTypeIdx].Kind, b.reflectTypes[reserveUnknownFieldTypeIdx])
			}
			// The offset is stamped on struct metadata and applied to cur_dst
			// directly, with no field record to carry hops, so a promoted
			// reserve-unknown would finalize its Value into the host's own bytes.
			if len(si.Fields[reserveUnknownIdx].PtrPath) > 0 {
				return 0, fmt.Errorf("vbind: struct %s reserves unknown keys into a field promoted across an embedded pointer; the reserve-unknown Value is located from the host base, so embed %s by value or give the pointer an explicit JSON name",
					ut.Type, si.Fields[reserveUnknownIdx].PtrPath[0].PointeeType.Type)
			}
			reserveUnknownOff := uint32(si.Fields[reserveUnknownIdx].Offset)
			meta.StructMeta().ReserveUnknownFieldOff = reserveUnknownOff
			b.typeMeta[idx].StructMeta().ReserveUnknownFieldOff = reserveUnknownOff
		}
		// Native close reads this type flag off the register-live cur_type to
		// dismiss an ordinary struct without touching memory, so it is a superset
		// of "needs the merged-tape pass": an inline variant and a reserve-unknown
		// always need it, and a poly field may. Structs that pass this test re-split
		// precisely at the close, which is off the hot path by construction.
		hasPolyField := false
		for i := range si.Fields {
			if b.fields[fieldsBase+uint32(i)].Flags&(uint32(TagVariant)|uint32(TagInlineVariant)|uint32(TagKindof)) != 0 {
				hasPolyField = true
				break
			}
		}
		if hasPolyField || meta.StructMeta().InlineVariantIdx != 0xFFFF ||
			meta.StructMeta().ReserveUnknownFieldOff != 0xFFFFFFFF {
			info.flags |= bindFlagMayPhase2
			b.writesTape[idx] = true
		}
		// The pair, not either member alone, is what makes one merged tape serve two
		// consumers with different subsets, and so what sizes the tape arena. Both
		// members are already in hand here, so TypeTree.HasSplitTape costs nothing
		// beyond the conjunction.
		if meta.StructMeta().InlineVariantIdx != 0xFFFF &&
			meta.StructMeta().ReserveUnknownFieldOff != 0xFFFFFFFF {
			b.hasSplitTape = true
		}
		s := info.Struct()
		s.FieldCount = uint32(len(si.Fields))
		info.child = uintptr(fieldsBase)

		b.structSites = append(b.structSites, structSite{idx: idx, si: si})
		// Escaped field keys intern into str_arena, so a struct element can
		// append string bytes even when no field type does.
		b.writesStr[idx] = true
	case typ.KindSlice, typ.KindStream:
		li, _ := ut.Ext.(*typ.SliceTypeInfo)
		if li == nil || li.ElemType == nil {
			return 0, fmt.Errorf("vbind: slice ext missing")
		}
		childIdx, err := b.collect(li.ElemType)
		if err != nil {
			return 0, err
		}
		sl := info.Slice()
		sl.ChildSize = uint32(li.ElemType.Size)
		info.child = uintptr(childIdx)
		sm := meta.SliceMeta()
		sm.ElemRType = li.ElemType.Ptr
		if li.EmptySliceData != nil {
			sm.EmptySliceData = uintptr(li.EmptySliceData)
		}
		// Slice backing demand and pointer pointee demand use independent SlotClasses.
		// Stream[T] backings take a further distinct SlotClass from regular []T so
		// batch sizing and EWMA do not cross-contaminate across pooled parses.
		isStream := typ.IsStreamType(ut.Type)
		if isStream {
			b.hasStreamField = true
		}
		var elemHasStream bool
		if isStream {
			// T must be a value type: the slice backing holds T by value and
			// the native binder writes element slots in place. A pointer T
			// would need per-element heap allocation and break the SlotClass
			// value-slot model.
			if li.ElemType.Type.Kind() == reflect.Pointer {
				return 0, fmt.Errorf("vbind: stream.Stream[T] element type must not be a pointer, got %s", li.ElemType.Type)
			}
			// Stream[T] must not recurse through a Stream edge: a T that
			// transitively contains Stream[T] makes the stream type tree
			// cyclic and the per-element yield model non-terminating.
			if streamRecurses(li.ElemType.Type) {
				return 0, fmt.Errorf("vbind: stream.Stream[T] element type %s recursively contains Stream[%s]", li.ElemType.Type, li.ElemType.Type)
			}
			// Stream[T] whose element type tree contains a Stream field: the
			// batch model would bind element bodies (including nested stream
			// fields) before Go can register nested OnRead via Item.Target().
			// Mark the stream type so native array_value yields per-element
			// (BIND_PHASE_ARRAY_VALUE_BEGIN), letting Go register handlers first.
			// Leaf streams (no nested Stream field) keep the batch path.
			_, elemHasStream = findStreamField(li.ElemType.Type, nil)
			if elemHasStream {
				info.flags |= bindFlagElemHasStream
			}
		}
		ac := b.registerSliceSlotClass(li.ElemType, isStream, elemHasStream)
		sm.AllocClass = int32(ac)
		// A byte slice accepts a JSON string, which becomes a deferred record
		// decoding base64 in Go, so it behaves as a deferred value for staging
		// and containment flags.
		if li.ElemType.Kind == typ.KindUint8 {
			b.containsUnmarshaler[idx] = true
		}
	case typ.KindArray:
		ai, _ := ut.Ext.(*typ.ArrayTypeInfo)
		if ai == nil || ai.ElemType == nil {
			return 0, fmt.Errorf("vbind: array ext missing")
		}
		childIdx, err := b.collect(ai.ElemType)
		if err != nil {
			return 0, err
		}
		ap := info.Array()
		ap.ChildSize = uint32(ai.ElemType.Size)
		info.child = uintptr(childIdx)
		meta.ArrayMeta().ArrayLen = uint32(ai.ArrayLen)
	case typ.KindMap:
		mi, _ := ut.Ext.(*typ.MapTypeInfo)
		if mi == nil || mi.KeyType == nil || mi.ValType == nil {
			return 0, fmt.Errorf("vbind: map ext missing")
		}
		keyIdx, err := b.collect(mi.KeyType)
		if err != nil {
			return 0, err
		}
		valIdx, err := b.collect(mi.ValType)
		if err != nil {
			return 0, err
		}

		// A Stream[T] as a map value is rejected: handlers are pre-registered
		// on a specific Stream[T] field instance before Decode, but a map
		// value is dynamically dispatched (the value slot is recycled across
		// entries), so there is no stable instance to register a handler on.
		// The map_value path also memsets the value slot to zero, which would
		// wipe any pre-registered handler pointer. The check covers both a
		// direct Stream[T] value and an indirect one (e.g. a struct value
		// containing a Stream[T] field).
		if path, ok := findStreamField(mi.ValType.Type, nil); ok {
			return 0, fmt.Errorf("vbind: map value type %s contains stream.Stream[T] at %s; stream fields require a pre-registered handler on a specific field instance, which map values cannot provide", mi.ValType.Type, path)
		}

		// Native sizes a region, and adds it to the buffer cursor, in 32 bits.
		if region := RegionHeaderSize + RegionSlotsPerMap*(MapValOff+uint64(mi.ValType.Size)+7); region > maxMapBufBytes {
			return 0, fmt.Errorf("vbind: map value type %s of %d bytes is too large; use a pointer value", mi.ValType.Type, mi.ValType.Size)
		}
		valSize := uint32(mi.ValType.Size)
		// Map staging owns its key bytes in str_arena.
		b.writesStr[idx] = true
		stride := MapValOff + ((valSize + 7) &^ 7)
		kvStride := stride
		var valRType unsafe.Pointer
		if mi.ValHasPtr {
			valRType = mi.ValType.Ptr
		}
		mp := info.Map()
		mp.AllocClass = int32(b.registerMapSlotClass(ut))
		info.child = uintptr(valIdx)
		mm := meta.MapMeta()
		mm.KeyType = keyIdx
		mm.Stride = stride
		b.mapSites = append(b.mapSites, mapSite{
			idx:          idx,
			kvStride:     kvStride,
			valIdx:       valIdx,
			stride:       stride,
			valSlotClass: -1, // registerMapValueSlots
			mapRType:     ut.Ptr,
			valRType:     valRType,
			key:          mi.KeyType,
			val:          mi.ValType,
		})
	case typ.KindAny:
		// The seen entry must already exist before collecting []any and map[string]any,
		// which recurse back to this universal any type.
		b.anyTypeIdx = idx
		// Boxing writes string and number text bytes into str_arena. Set before
		// the recursive collects so []any and map[string]any propagate it.
		b.writesStr[idx] = true
		sliceAnyUt := typ.UniTypeOf(reflect.TypeFor[[]any]())
		mapAnyUt := typ.UniTypeOf(reflect.TypeFor[map[string]any]())
		sliceAnyIdx, err := b.collect(sliceAnyUt)
		if err != nil {
			return 0, err
		}
		mapAnyIdx, err := b.collect(mapAnyUt)
		if err != nil {
			return 0, err
		}
		float64Sc := b.registerPrimitiveSlotClass(reflect.TypeFor[float64](), 8)
		stringSc := b.registerPrimitiveSlotClass(reflect.TypeFor[string](), 16)
		sliceSc := b.registerPrimitiveSlotClass(reflect.TypeFor[[]any](), 24)
		mapSc := b.registerMapSlotClass(mapAnyUt)
		b.anyMetas = append(b.anyMetas, BindAnyMeta{
			Float64Type:      gort.TypePtr(reflect.TypeFor[float64]()),
			StringType:       gort.TypePtr(reflect.TypeFor[string]()),
			BoolType:         gort.TypePtr(reflect.TypeFor[bool]()),
			NilType:          nil, // null writes a zero eface
			SliceType:        gort.TypePtr(reflect.TypeFor[[]any]()),
			MapType:          gort.TypePtr(reflect.TypeFor[map[string]any]()),
			StaticTrue:       &anyStaticTrue,
			StaticFalse:      &anyStaticFalse,
			Float64SlotClass: int32(float64Sc),
			StringSlotClass:  int32(stringSc),
			SliceSlotClass:   int32(sliceSc),
			MapSlotClass:     int32(mapSc),
			SliceAnyTypeIdx:  uint16(sliceAnyIdx),
			MapAnyTypeIdx:    uint16(mapAnyIdx),
			NumberType:       gort.TypePtr(reflect.TypeFor[json.Number]()),
		})
		// AnyMetas may still reallocate, so child remains an index until freeze.
		info.child = uintptr(len(b.anyMetas) - 1)
	case typ.KindIface:
		// A non-empty interface slot dispatches through a deferred record: Go
		// reads the dynamic value and applies the encoding/json strategy, which
		// dispatches an Unmarshaler held as a pointer, decodes into a non-hook
		// pointee, or reports a type error. The slot itself stays untouched by
		// native code, so no BindAnyMeta hangs off the type.
		b.containsUnmarshaler[idx] = true
		b.hasRawSpan = true
	default:
		return 0, fmt.Errorf("vbind: unsupported kind %d", ut.Kind)
	}
	// Preserve flags already set by kind specific collection. Allocator mode
	// belongs to SlotTemplate and must never enter this byte.
	info.flags |= kindFlags(info.Kind)
	b.types[idx] = info
	b.typeMeta[idx] = meta
	return idx, nil
}

// propagateContainsUnmarshaler closes containsUnmarshaler over the type graph
// and stamps the native flag that mirrors it. A recursive type reads its own
// in-progress entry during collect, so the bit is final only after this pass.
func (b *builder) propagateContainsUnmarshaler() {
	for changed := true; changed; {
		changed = false
		for i := range b.types {
			if b.containsUnmarshaler[i] {
				continue
			}
			t := &b.types[i]
			lo, hi := uint32(0), uint32(0)
			switch t.Kind {
			case KindPointer, KindSlice, KindStream, KindArray, KindMap:
				b.containsUnmarshaler[i] = b.containsUnmarshaler[uint32(t.child)]
			case KindStruct:
				lo = uint32(t.child)
				hi = lo + t.Struct().FieldCount
			}
			for f := lo; f < hi; f++ {
				if b.containsUnmarshaler[uint32(b.fields[f].Type)] {
					b.containsUnmarshaler[i] = true
					break
				}
			}
			changed = changed || b.containsUnmarshaler[i]
		}
	}
	for i := range b.types {
		switch b.types[i].Kind {
		case KindStruct, KindArray, KindSlice, KindMap:
			// An aggregate that reaches a deferred type has to be redirected to
			// scannable storage when it lands in the noscan map staging buffer. All
			// four are stamped, not just the two with inline storage: a slice header
			// and an *hmap are written into the entry just as directly, and the drain
			// dereferences the entry for any of them (mapValueNeedsIndirection).
			//
			// The flag is read only at the two map-value dispatch sites, so stamping
			// it here costs the ordinary struct-field and element paths nothing.
			if b.containsUnmarshaler[i] {
				b.types[i].flags |= bindFlagContainsDeferred
			}
		}
	}
}

// registerMapValueSlots gives every map whose values stage in typed storage
// the slot class native and the Go engine carve them from.
func (b *builder) registerMapValueSlots() {
	for i := range b.mapSites {
		if s := &b.mapSites[i]; b.mapValueNeedsIndirection(s.valIdx) {
			s.valSlotClass = int32(b.registerSlotClass(s.val))
		}
	}
}

// propagateArenaUse closes the transitive arena-use bits over aggregate edges
// and the cases of poly fields.
// Recursive types observe their own in-progress entry during collect, so
// propagation runs as a post-collect fixpoint while child and BindField.Type
// are still indexes.
func (b *builder) propagateArenaUse() {
	for changed := true; changed; {
		changed = false
		for i := range b.types {
			t := &b.types[i]
			var children []uint32
			switch t.Kind {
			case KindPointer, KindSlice, KindStream, KindArray, KindMap:
				children = []uint32{uint32(t.child)}
			case KindStruct:
				base := uint32(t.child)
				for f := uint32(0); f < t.Struct().FieldCount; f++ {
					field := &b.fields[base+f]
					children = append(children, uint32(field.Type))
					for _, c := range b.polyCaseRefs(field) {
						children = append(children, c.typeIdx)
					}
				}
			}
			for _, c := range children {
				if b.writesStr[c] && !b.writesStr[i] {
					b.writesStr[i] = true
					changed = true
				}
				if b.writesTape[c] && !b.writesTape[i] {
					b.writesTape[i] = true
					changed = true
				}
				if b.publishesValue[c] && !b.publishesValue[i] {
					b.publishesValue[i] = true
					changed = true
				}
			}
		}
	}
}

// mapValueNeedsIndirection defines both sides of the map staging representation.
// Pointer values already reference scannable pointee storage. Other values that
// can publish heap pointers use a scannable SlotClass, and the noscan KV entry
// carries only that slot address. Binder flags and drain metadata must derive
// from this same predicate.
func (b *builder) mapValueNeedsIndirection(valIdx uint32) bool {
	switch b.types[valIdx].Kind {
	case KindPointer:
		return false
	case KindUnmarshaler, KindTextUnmarshaler, KindRawMessage, KindValue, KindIface:
		return true
	}
	return b.containsUnmarshaler[valIdx]
}

func kindFlags(k Kind) uint8 {
	switch k {
	case KindPointer, KindValue, KindAny, KindIface,
		KindUnmarshaler, KindTextUnmarshaler, KindRawMessage:
		// Native dispatch treats flags == 0 as permission to skip predispatch work.
		return bindFlagCold
	default:
		return 0
	}
}

// Recursive references may observe a type before its flags are finalized.
// Reapply while Field.Type is still an index, preserving tag bits and the high
// 16 bit table index carried by variant targets, discriminators, and kindof fields.
func (b *builder) reapplyFieldFlags() {
	for i := range b.fields {
		typeIdx := uintptr(b.fields[i].Type)
		// Discriminator fields also carry VariantIdx, so preserve all high bits.
		// TagViaPtr must survive too: dropping it would leave the field's Offset
		// (relative to a pointee) applied to the struct base.
		preserveBits := b.fields[i].Flags & (uint32(TagQuoted) | uint32(TagVariant) | uint32(TagVDisc) | uint32(TagInlineVariant) | uint32(TagKindof) | uint32(TagReserveUnknown) | uint32(TagInlineVDisc) | uint32(TagViaPtr) | 0xFFFF0000)
		// bindFlagMayPhase2 is type local and must not enter the field gate.
		b.fields[i].Flags = preserveBits | (uint32(b.types[typeIdx].flags) & ^uint32(bindFlagMayPhase2))
	}
}

func (b *builder) tapeBindMayAppendStrings() bool {
	for i := range b.fields {
		f := &b.fields[i]
		if f.Flags&uint32(TagVDisc) != 0 || b.quotedString(f) {
			return true
		}
	}
	return false
}

// quotedString reports a `,string` field whose value is a string, which binds
// by decoding the body a second time.
func (b *builder) quotedString(f *BindField) bool {
	if f.Flags&uint32(TagQuoted) == 0 {
		return false
	}
	typeIdx := uintptr(f.Type)
	for b.types[typeIdx].Kind == KindPointer {
		typeIdx = b.types[typeIdx].child
	}
	return b.types[typeIdx].Kind == KindString
}

// resolveChildPointers publishes direct ABI pointers into frozen backing arrays.
// Appending to types, fields, or anyMetas after this call would invalidate them.
func (b *builder) resolveChildPointers() error {
	if len(b.types) == 0 {
		return nil
	}
	typesBase := unsafe.Pointer(unsafe.SliceData(b.types))
	typesLen := uintptr(len(b.types))
	// Fieldless trees retain one sentinel row so fieldsBase is always addressable.
	fieldsBase := unsafe.Pointer(unsafe.SliceData(b.fields))
	fieldsLen := uintptr(len(b.fields))
	typeSize := unsafe.Sizeof(BindType{})
	fieldSize := unsafe.Sizeof(BindField{})

	for i := range b.types {
		bt := &b.types[i]
		switch bt.Kind {
		case KindPointer, KindSlice, KindStream, KindArray, KindMap:
			childIdx := uintptr(bt.child)
			if childIdx >= typesLen {
				return fmt.Errorf("vbind: pass2: type %d child idx %d out of range (%d)", i, childIdx, typesLen)
			}
			bt.setChild(unsafe.Add(typesBase, childIdx*typeSize))
		case KindStruct:
			firstIdx := uintptr(bt.child)
			// Fieldless structs point at the sentinel row.
			if firstIdx > fieldsLen {
				return fmt.Errorf("vbind: pass2: type %d first_field %d out of range (%d)", i, firstIdx, fieldsLen)
			}
			bt.setChild(unsafe.Add(fieldsBase, firstIdx*fieldSize))
		case KindAny:
			amIdx := uintptr(bt.child)
			if amIdx >= uintptr(len(b.anyMetas)) {
				return fmt.Errorf("vbind: pass2: type %d anymeta idx %d out of range (%d)", i, amIdx, len(b.anyMetas))
			}
			bt.setChild(unsafe.Pointer(&b.anyMetas[amIdx]))
		}
	}
	for i := range b.fields {
		f := &b.fields[i]
		typeIdx := uintptr(f.Type)
		if typeIdx >= typesLen {
			return fmt.Errorf("vbind: pass2: field %d type idx %d out of range (%d)", i, typeIdx, typesLen)
		}
		f.setFieldType(unsafe.Add(typesBase, typeIdx*typeSize))
	}
	return nil
}

func (b *builder) registerSlotClass(elem *typ.UniType) uint32 {
	// A map-typed pointee is a bare published cell, never a prewired hmap
	// source. Sharing the map class would put live user storage (the *map word
	// a PTR unwrap hands out and map_open later fills) into the class whose
	// consumed slots Release sweeps after drain.
	if elem.Kind == typ.KindMap {
		if idx, ok := b.byMapWordSlot[elem]; ok {
			return idx
		}
		idx := uint32(len(b.slots))
		b.slots = append(b.slots, SlotTemplate{
			Batch:    4,
			ElemSize: uint32(elem.Size),
			RType:    elem.Ptr,
		})
		b.byMapWordSlot[elem] = idx
		b.slotRecs = append(b.slotRecs, slotRec{kind: slotPointer, roots: []*typ.UniType{elem}})
		return idx
	}
	if idx, ok := b.bySlot[elem]; ok {
		return idx
	}
	idx := uint32(len(b.slots))
	b.slots = append(b.slots, SlotTemplate{
		Batch:    4,
		ElemSize: uint32(elem.Size),
		RType:    elem.Ptr,
		Flags:    slotFlagsFor(elem),
	})
	b.bySlot[elem] = idx
	b.slotRecs = append(b.slotRecs, slotRec{kind: slotPointer, roots: []*typ.UniType{elem}})
	return idx
}

// slotFlagsFor records the one static property the clearing sites need: whether
// an element of this class can hold a GC pointer. A pointerless class keeps its
// element alignment, which for a 4-byte scalar leaves a byte count off the word
// grid, so its backings clear without the write barrier.
func slotFlagsFor(elem *typ.UniType) SlotFlag {
	if elem.Type != nil && !typ.TypeContainsPointer(elem.Type) {
		return SlotNoPtr
	}
	return 0
}

// Slice, pointer, and stream storage use distinct SlotClasses because they have
// independent sizing and consumption state. Stream Batch is the fixed buffer
// capacity: one for nested-stream elements and the template batch otherwise.
// Recursion mode is assigned after the backing dependency graph is complete.
func (b *builder) registerSliceSlotClass(elem *typ.UniType, isStream bool, elemHasStream bool) uint32 {
	table := b.bySliceSlot
	if isStream {
		table = b.byStreamSlot
	}
	if idx, ok := table[elem]; ok {
		return idx
	}
	tpl := SlotTemplate{
		Batch:    4,
		ElemSize: uint32(elem.Size),
		RType:    elem.Ptr,
		Flags:    slotFlagsFor(elem),
	}
	if isStream {
		tpl.IsStream = true
		if elemHasStream {
			tpl.Batch = 1 // non-leaf: single-slot buffer, reused per element
		}
	}
	idx := uint32(len(b.slots))
	b.slots = append(b.slots, tpl)
	table[elem] = idx
	b.slotRecs = append(b.slotRecs, slotRec{kind: slotSlice, roots: []*typ.UniType{elem}})
	return idx
}

// roots describe which typed values a slot backing can own. SCC edges cross the
// first pointer, slice, map, or any backing boundary reachable from each root.
type slotRec struct {
	kind  slotKind
	roots []*typ.UniType
}

type slotKind uint8

const (
	slotPointer slotKind = iota
	slotSlice
	slotMap
	slotPrim
)

// The SCC graph models backing ownership, not merely type recursion. An edge
// A to B means values stored in backing A can retain backing B. A self loop is
// therefore a nontrivial SCC. Recursive slice backings use RecBatch; other SCC
// members use RecBump so the allocator can detach retained cycles as a group.
func (b *builder) markSCCGroups() {
	n := len(b.slots)
	adj := make([][]uint32, n)
	visited := make([]int, len(b.types))
	token := 0
	for i := range n {
		token++
		var edges []uint32
		for _, root := range b.slotRecs[i].roots {
			edges = b.slotEdgesFrom(root, edges, visited, token)
		}
		adj[i] = edges
	}

	// Tarjan SCC, iterative to avoid deep recursion on large type graphs.
	index := make([]int, n)
	low := make([]int, n)
	for i := range index {
		index[i] = -1
	}
	onStack := make([]bool, n)
	var stack []int
	comp := make([]int, n)
	for i := range comp {
		comp[i] = -1
	}
	var idxCounter, compID int
	type frame struct {
		v int
		i int
	}
	var work []frame
	for s := range n {
		if index[s] != -1 {
			continue
		}
		index[s] = idxCounter
		low[s] = idxCounter
		idxCounter++
		stack = append(stack, s)
		onStack[s] = true
		work = append(work, frame{v: s, i: 0})
		for len(work) > 0 {
			f := &work[len(work)-1]
			if f.i < len(adj[f.v]) {
				w := int(adj[f.v][f.i])
				f.i++
				if index[w] == -1 {
					index[w] = idxCounter
					low[w] = idxCounter
					idxCounter++
					stack = append(stack, w)
					onStack[w] = true
					work = append(work, frame{v: w, i: 0})
				} else if onStack[w] && index[w] < low[f.v] {
					low[f.v] = index[w]
				}
			} else {
				if low[f.v] == index[f.v] {
					for {
						w := stack[len(stack)-1]
						stack = stack[:len(stack)-1]
						onStack[w] = false
						comp[w] = compID
						if w == f.v {
							break
						}
					}
					compID++
				}
				doneV := f.v
				work = work[:len(work)-1]
				if len(work) > 0 {
					p := &work[len(work)-1]
					if low[doneV] < low[p.v] {
						low[p.v] = low[doneV]
					}
				}
			}
		}
	}

	compSize := make([]int, compID)
	for v := range n {
		compSize[comp[v]]++
	}
	// A single-member component is nontrivial iff its slot has a self-loop.
	selfLoop := make([]bool, n)
	for v := range n {
		for _, w := range adj[v] {
			if int(w) == v {
				selfLoop[v] = true
				break
			}
		}
	}
	groupOf := make([]int, compID)
	groupID := 0
	for c := 0; c < compID; c++ {
		nontrivial := compSize[c] > 1
		if !nontrivial {
			for v := range n {
				if comp[v] == c && selfLoop[v] {
					nontrivial = true
					break
				}
			}
		}
		if nontrivial {
			groupID++
			groupOf[c] = groupID
		}
	}
	for v := range n {
		g := uint32(groupOf[comp[v]])
		b.slots[v].Group = g
		if g == 0 {
			b.slots[v].Mode = slotBump
		} else if b.slotRecs[v].kind == slotSlice {
			b.slots[v].Mode = slotRecBatch
		} else {
			b.slots[v].Mode = slotRecBump
		}
	}
	b.groupCount = uint32(groupID)

	// The any type's two retain edges name the []any header and map[string]any
	// hmap slot classes, so their SCC is the any group. Flagging every member
	// slot lets the allocator pick a detach policy without a group table.
	if len(b.anyMetas) > 0 {
		am := &b.anyMetas[0]
		anyGroups := [2]uint32{b.slots[am.SliceSlotClass].Group, b.slots[am.MapSlotClass].Group}
		for i := range b.slots {
			if g := b.slots[i].Group; g != 0 && (g == anyGroups[0] || g == anyGroups[1]) {
				b.slots[i].Flags |= SlotAnyGroup
			}
		}
	}
}

// Structs and arrays do not create backing boundaries, so traversal continues
// through them. Pointer, slice, map, and any record the first owned backing and
// stop that branch. The token isolates cycle detection for each source slot.
func (b *builder) slotEdgesFrom(ut *typ.UniType, out []uint32, visited []int, token int) []uint32 {
	idx, ok := b.seen[ut]
	if !ok || visited[idx] == token {
		return out
	}
	visited[idx] = token
	switch ut.Kind {
	case typ.KindStruct:
		si, _ := ut.Ext.(*typ.StructTypeInfo)
		if si != nil {
			for i := range si.Fields {
				out = b.slotEdgesFrom(si.Fields[i].FieldType, out, visited, token)
			}
		}
	case typ.KindArray:
		ai, _ := ut.Ext.(*typ.ArrayTypeInfo)
		if ai != nil {
			out = b.slotEdgesFrom(ai.ElemType, out, visited, token)
		}
	case typ.KindPointer:
		pi, _ := ut.Ext.(*typ.PointerTypeInfo)
		if pi != nil {
			if s, ok := b.bySlot[pi.ElemType]; ok {
				out = append(out, s)
			}
		}
	case typ.KindSlice:
		li, _ := ut.Ext.(*typ.SliceTypeInfo)
		if li != nil {
			if s, ok := b.bySliceSlot[li.ElemType]; ok {
				out = append(out, s)
			}
		}
	case typ.KindMap:
		if s, ok := b.bySlot[ut]; ok {
			out = append(out, s)
		}
	case typ.KindAny:
		// eface.data can retain either container backing, and both recurse to any.
		if len(b.anyMetas) > 0 {
			am := &b.anyMetas[0]
			out = append(out, uint32(am.SliceSlotClass), uint32(am.MapSlotClass))
		}
	}
	return out
}

func (b *builder) registerMapSlotClass(mt *typ.UniType) uint32 {
	if idx, ok := b.bySlot[mt]; ok {
		return idx
	}
	idx := uint32(len(b.slots))
	b.slots = append(b.slots, SlotTemplate{
		Batch:    4,
		ElemSize: uint32(mt.Size), // sizeof(map[K]V) == one word
		RType:    mt.Ptr,          // map type; UnsafeNewArray + MakeMap both use it
		Flags:    SlotIsMap,
	})
	b.bySlot[mt] = idx
	// An hmap backing can retain backings reachable from both keys and values.
	mi, _ := mt.Ext.(*typ.MapTypeInfo)
	var roots []*typ.UniType
	if mi != nil {
		roots = []*typ.UniType{mi.KeyType, mi.ValType}
	}
	b.slotRecs = append(b.slotRecs, slotRec{kind: slotMap, roots: roots})
	return idx
}

func (b *builder) registerPrimitiveSlotClass(rt reflect.Type, size uintptr) uint32 {
	if idx, ok := b.byPrimSlot[rt]; ok {
		return idx
	}
	idx := uint32(len(b.slots))
	b.slots = append(b.slots, SlotTemplate{
		Batch:    4,
		ElemSize: uint32(size),
		RType:    gort.TypePtr(rt),
	})
	b.byPrimSlot[rt] = idx
	// Primitive roots are leaf nodes except []any headers, whose Data field owns
	// the element backing.
	b.slotRecs = append(b.slotRecs, slotRec{kind: slotPrim, roots: []*typ.UniType{typ.UniTypeOf(rt)}})
	return idx
}

// Only tag bits consumed directly by native value dispatch belong in BindField.
func hotFieldFlagsFrom(t typ.TagFlag) uint32 {
	var f uint32
	if t&typ.TagFlagQuoted != 0 {
		f |= uint32(TagQuoted)
	}
	if t&typ.TagFlagReserveUnknown != 0 {
		f |= uint32(TagReserveUnknown)
	}
	return f
}

// Native lookup requires a valid NONE sentinel even for fieldless structs.
func (b *builder) attachFieldLookups() error {
	for _, s := range b.structSites {
		blob, err := getStructLookup(s.si)
		if err != nil {
			return err
		}
		var ptr unsafe.Pointer
		if len(blob) > 0 {
			ptr = unsafe.Pointer(unsafe.SliceData(blob))
		} else {
			ptr = unsafe.Pointer(&emptyLookupSentinel[0])
		}
		b.typeMeta[s.idx].StructMeta().Lookup = ptr
	}
	return nil
}

// attachKeyMemoRows lays out each struct's row of the native key transition
// memo and returns the memo's length. Rows start past byte 0, which marks a
// struct without one; a struct whose row would end past the uint16 offset
// range keeps none and binds without the memo.
func (b *builder) attachKeyMemoRows() int {
	n := 1
	for _, s := range b.structSites {
		size := int(b.types[s.idx].Struct().FieldCount) + 1
		if n+size > 1<<16 {
			continue
		}
		b.typeMeta[s.idx].StructMeta().KeyMemo = uint16(n)
		n += size
	}
	return n
}

// Value size and deferred reachability must be final before drain records are
// published through raw pointers.
func (b *builder) attachMapDrainInfos() {
	if len(b.mapSites) == 0 {
		return
	}
	b.mapDrainInfo = make([]MapDrainInfo, len(b.mapSites))
	for i, s := range b.mapSites {
		valMeta := &b.typeMeta[s.valIdx]
		info := MapDrainInfo{
			MapRType:      s.mapRType,
			KVStride:      s.kvStride,
			KeyKind:       mapKeyKind(s.key),
			ValSize:       valMeta.Size,
			ValIsDeferred: s.valSlotClass >= 0,
			ValIndirect:   gort.MapValueIsIndirect(uintptr(valMeta.Size)),
			ValSlotClass:  s.valSlotClass,
			KeySize:       uint32(s.key.Size),
			KeyRType:      s.key.Ptr,
			ValRType:      s.valRType,
		}
		if info.KeyKind == KindTextUnmarshaler {
			info.KeyText = s.key.Hooks.TextUnmarshalFn
		}
		b.mapDrainInfo[i] = info
		b.typeMeta[s.idx].MapMeta().DrainInfo = unsafe.Pointer(&b.mapDrainInfo[i])
	}
}

// maxMapChainDepth must match native BIND_MAX_DEPTH because each active map
// region corresponds to one level of the native bind frame stack.
const maxMapChainDepth = 255

// maxMapBufBytes keeps the sum of the buffer cursor and one region, which
// native computes in 32 bits, from wrapping.
const maxMapBufBytes = 1<<31 - 1

// Map-region staging layout. These are the single Go definitions; bind_bridge.h
// mirrors them as BIND_MAP_* and ndec aliases them as BindMap*, so every side
// computes identical region boundaries.
const (
	// RegionSlotsPerMap is the entry-slot count each live region reserves.
	RegionSlotsPerMap = 32
	// RegionHeaderSize is the region header size (BindMapRegionHeader).
	RegionHeaderSize = 32
	// MapValOff is the value's byte offset within an entry slot. The key area
	// is one 16-byte Go string header, so MapValOff doubles as the key-area
	// size and stride base: stride = MapValOff + sizeof(V) padded to 8.
	MapValOff = 16
)

// The capacity floor is the greatest total size of map regions simultaneously
// live on one descent path. Each map type M contributes
// RegionHeaderSize + RegionSlotsPerMap * stride(M) bytes per live region;
// recursive paths are capped by maxMapChainDepth. Past maxMapBufBytes the floor
// stops growing, and a document that nests deeper fails with an error.
func (b *builder) sizeMapBuffer() uint32 {
	if len(b.mapSites) == 0 {
		return 0
	}
	adj := b.buildTypeAdjacency()
	regionSizeOf := make(map[uint32]uint64, len(b.mapSites))
	var maxRegionSize uint64
	for i := range b.mapSites {
		s := &b.mapSites[i]
		rs := RegionHeaderSize + RegionSlotsPerMap*uint64(s.stride)
		regionSizeOf[s.idx] = rs
		if rs > maxRegionSize {
			maxRegionSize = rs
		}
	}

	// The largest region bounds every level when a cycle reaches the depth cap.
	byteCap := min(maxMapChainDepth*maxRegionSize, maxMapBufBytes)

	longestLabeled := func(weight func(uint32) uint64) uint64 {
		memo := make(map[uint32]uint64, len(b.types))
		onStack := make(map[uint32]bool, len(b.types))
		var dfs func(idx uint32) uint64
		dfs = func(idx uint32) uint64 {
			if v, ok := memo[idx]; ok {
				return v
			}
			if onStack[idx] {
				return byteCap
			}
			onStack[idx] = true
			var best uint64
			for _, c := range adj[idx] {
				best = max(best, dfs(c))
			}
			onStack[idx] = false
			// A type that reaches a cycle takes the cap from any starting point, so
			// its result is final too. Without it, types that all reach each other
			// would be walked once per path.
			memo[idx] = min(weight(idx)+best, byteCap)
			return memo[idx]
		}
		var maxAll uint64
		for i := range b.types {
			maxAll = max(maxAll, dfs(uint32(i)))
		}
		return maxAll
	}

	maxBytes := longestLabeled(func(idx uint32) uint64 {
		if sz, ok := regionSizeOf[idx]; ok {
			return sz
		}
		return 0
	})
	if maxBytes == 0 {
		maxBytes = RegionHeaderSize + RegionSlotsPerMap*MapValOff // at least one minimal region
	}
	return uint32(maxBytes)
}

func (b *builder) buildTypeAdjacency() [][]uint32 {
	adj := make([][]uint32, len(b.types))
	for i := range b.types {
		bt := &b.types[i]
		switch bt.Kind {
		case KindPointer, KindSlice, KindStream, KindArray, KindMap:
			adj[i] = append(adj[i], uint32(bt.child))
		case KindStruct:
			first := uint32(bt.child)
			n := bt.Struct().FieldCount
			for k := range n {
				f := &b.fields[first+k]
				adj[i] = append(adj[i], uint32(f.Type))
				for _, c := range b.polyCaseRefs(f) {
					adj[i] = append(adj[i], c.typeIdx)
				}
			}
		case KindAny:
			am := &b.anyMetas[bt.child]
			adj[i] = append(adj[i], uint32(am.SliceAnyTypeIdx), uint32(am.MapAnyTypeIdx))
		}
	}
	return adj
}

// isTapeBindUnsupportedRootKind mirrors the root gate after pointer unwrapping.
// KindValue binds by whole-tape aliasing, while kinds requiring JSON-path hooks,
// source spelling, dynamic boxing, or stream yields are rejected.
func isTapeBindUnsupportedRootKind(k Kind) bool {
	switch k {
	case KindAny, KindIface, KindUnmarshaler, KindTextUnmarshaler, KindRawMessage, KindNumber, KindStream:
		return true
	}
	return false
}

// tapeBindNestedUnsupportedReason describes capabilities unavailable to the
// nested tape walker. Deferred values require rebuilding source bytes, Number
// requires source spelling across every numeric tag, and Stream requires the
// JSON path's yield driver. Dynamic boxing and Value aliasing are supported.
func tapeBindNestedUnsupportedReason(k Kind) string {
	switch k {
	case KindUnmarshaler, KindTextUnmarshaler, KindRawMessage:
		return "deferred value field unsupported by tape-bind"
	case KindIface:
		return "non-empty interface field unsupported by tape-bind (interface dispatch needs the JSON bind path)"
	case KindNumber:
		return "json.Number field unsupported by tape-bind (not every numeric tag retains source text)"
	case KindStream:
		return "stream.Stream[T] field unsupported by tape-bind (requires JSON bind path yield/scope-driver)"
	}
	return ""
}

// computeTapeBindUnsupported records the first position outside the tape
// walker's capabilities. Root and nested positions use separate predicates
// because the root supports whole-tape Value aliasing while nested dynamic
// values use the boxing path. Pointer chains are checked at their pointee.
func (b *builder) computeTapeBindUnsupported(rootIdx uint32) *TapeBindUnsupportedPos {
	visited := make([]bool, len(b.types))

	var walk func(typeIdx uint32, isRoot bool, path string) *TapeBindUnsupportedPos
	walk = func(typeIdx uint32, isRoot bool, path string) *TapeBindUnsupportedPos {
		if int(typeIdx) >= len(b.types) || visited[typeIdx] {
			return nil
		}
		visited[typeIdx] = true
		t := b.types[typeIdx]

		if isRoot {
			cur := typeIdx
			for b.types[cur].Kind == KindPointer {
				cur = uint32(b.types[cur].child)
			}
			if isTapeBindUnsupportedRootKind(b.types[cur].Kind) {
				return &TapeBindUnsupportedPos{Path: path, TypeIdx: uint16(cur), Reason: "unsupported root type for tape-bind"}
			}
		}

		if !isRoot && t.Kind == KindPointer {
			childIdx := uint32(t.child)
			ck := b.types[childIdx].Kind
			if ck == KindAny || ck == KindIface {
				return &TapeBindUnsupportedPos{Path: path, TypeIdx: uint16(typeIdx), Reason: "*any / *interface{} field unsupported by tape-bind"}
			}
			return walk(childIdx, false, path)
		}

		// Non-root kind the tape-bind sub-routine cannot walk (deferred value
		// or Number): reject at build time so UnmarshalValue fails fast at
		// entry with a path/reason instead of runtime t_unsupported. Pointer
		// was unwrapped above so *Unmarshaler surfaces here via the pointee.
		if !isRoot {
			if r := tapeBindNestedUnsupportedReason(t.Kind); r != "" {
				return &TapeBindUnsupportedPos{Path: path, TypeIdx: uint16(typeIdx), Reason: r}
			}
		}

		switch t.Kind {
		case KindStruct:
			fieldCount := t.inner
			fieldsBase := uint32(t.child)
			for i := range fieldCount {
				f := b.fields[fieldsBase+i]
				fname := b.fieldNames[fieldsBase+i]
				childPath := path + "." + fname
				if f.Flags&(uint32(TagVariant)|uint32(TagKindof)|uint32(TagInlineVariant)) != 0 {
					if pos := b.checkVariantCaseTypes(f.Flags, childPath); pos != nil {
						return pos
					}
				}
				if pos := walk(uint32(f.Type), false, childPath); pos != nil {
					return pos
				}
			}
		case KindSlice, KindArray:
			if pos := walk(uint32(t.child), false, path+"[]"); pos != nil {
				return pos
			}
		case KindMap:
			if pos := walk(uint32(t.child), false, path+"[V]"); pos != nil {
				return pos
			}
		}
		return nil
	}

	rootName := ""
	if int(rootIdx) < len(b.reflectTypes) && b.reflectTypes[rootIdx] != nil {
		rootName = b.reflectTypes[rootIdx].String()
	}
	return walk(rootIdx, true, rootName)
}

// checkVariantCaseTypes applies the tape walker's case-entry gate, then checks
// each accepted case subtree for nested unsupported positions.
func (b *builder) checkVariantCaseTypes(fieldFlags uint32, path string) *TapeBindUnsupportedPos {
	polyIdx := int(fieldFlags >> 16)
	if polyIdx >= len(b.polys) {
		return nil
	}
	isKindof := fieldFlags&uint32(TagKindof) != 0
	reason := "variant case has unsupported cold kind for tape-bind"
	if isKindof {
		reason = "kindof case has unsupported cold kind for tape-bind"
	}
	pt := b.polys[polyIdx]
	for caseIdx := range int(pt.CaseCount) {
		// A kindof table leaves the rtype of an unregistered kind nil.
		if isKindof && pt.CaseRType(caseIdx) == nil {
			continue
		}
		caseTypeIdx := pt.CaseTypeIdx(caseIdx)
		ct := b.types[caseTypeIdx]
		// An any-target case is the passthrough: the field binds with the
		// default any boxing instead of a published case interface.
		if (ct.flags&bindFlagCold != 0) && ct.Kind != KindPointer && ct.Kind != KindValue && ct.Kind != KindAny {
			return &TapeBindUnsupportedPos{Path: path, TypeIdx: caseTypeIdx, Reason: reason}
		}
		if pos := b.walkVariantCaseIntoType(caseTypeIdx, path+".case"); pos != nil {
			return pos
		}
	}
	return nil
}

// walkVariantCaseIntoType checks nested positions after the case-entry gate has
// accepted typeIdx.
func (b *builder) walkVariantCaseIntoType(typeIdx uint16, path string) *TapeBindUnsupportedPos {
	visited := make([]bool, len(b.types))
	var walk func(idx uint32, p string) *TapeBindUnsupportedPos
	walk = func(idx uint32, p string) *TapeBindUnsupportedPos {
		if int(idx) >= len(b.types) || visited[idx] {
			return nil
		}
		visited[idx] = true
		t := b.types[idx]
		if t.Kind == KindPointer {
			childIdx := uint32(t.child)
			ck := b.types[childIdx].Kind
			if ck == KindAny || ck == KindIface {
				return &TapeBindUnsupportedPos{Path: p, TypeIdx: uint16(idx), Reason: "*any / *interface{} field unsupported by tape-bind"}
			}
			return walk(childIdx, p)
		}
		if r := tapeBindNestedUnsupportedReason(t.Kind); r != "" {
			return &TapeBindUnsupportedPos{Path: p, TypeIdx: uint16(idx), Reason: r}
		}
		switch t.Kind {
		case KindStruct:
			fieldCount := t.inner
			fieldsBase := uint32(t.child)
			for i := range fieldCount {
				f := b.fields[fieldsBase+i]
				fname := b.fieldNames[fieldsBase+i]
				if pos := walk(uint32(f.Type), p+"."+fname); pos != nil {
					return pos
				}
			}
		case KindSlice, KindArray:
			return walk(uint32(t.child), p+"[]")
		case KindMap:
			return walk(uint32(t.child), p+"[V]")
		}
		return nil
	}
	return walk(uint32(typeIdx), path)
}

// countSplitTapeSites bounds how many dual-view merged tapes one parse can
// build, or returns SplitTapeSitesUnbounded when the document decides. See
// TypeTree.SplitTapeSites for why the count is what sizes the tape arena.
//
// Two things make it unbounded, and they are different failures:
//
//   - A collection on the path (slice, array, map, stream). Element count is a
//     property of the input, so one field position becomes arbitrarily many tapes.
//     KindArray is included even though its length is fixed: the bound would be a
//     product over nesting depth, and a [1024][1024]T would compute a K larger
//     than any arena it was meant to shrink.
//   - A cycle. Only pointers and the collections above can form one in a Go type
//     graph, so with collections already rejected, a cycle means a pointer chain
//     whose depth the document chooses.
//
// Both are detected on the path rather than globally: the count is over POSITIONS,
// so a type reached twice from two fields is two tapes and must be visited twice.
// That rules out a visited set, which is exactly what would have masked the cycle
// too. onPath carries the recursion stack instead, and the traversal is otherwise
// a plain DFS whose cost is bounded by the tree's field count.
func (b *builder) countSplitTapeSites(rootIdx uint32) int {
	onPath := make([]bool, len(b.types))

	var walk func(typeIdx uint32) int
	walk = func(typeIdx uint32) int {
		if int(typeIdx) >= len(b.types) {
			return 0
		}
		if onPath[typeIdx] {
			return SplitTapeSitesUnbounded // a cycle: depth is the document's choice
		}
		onPath[typeIdx] = true
		defer func() { onPath[typeIdx] = false }()

		t := b.types[typeIdx]
		switch t.Kind {
		case KindSlice, KindArray, KindMap, KindStream:
			// Reaching a dual-view host under any of these makes the count the
			// document's to decide. A collection whose subtree hosts none is not a
			// problem, so recurse and only propagate what is found.
			if walk(uint32(t.child)) != 0 {
				return SplitTapeSitesUnbounded
			}
			return 0
		case KindPointer:
			return walk(uint32(t.child))
		case KindStruct:
			n := 0
			sm := b.typeMeta[typeIdx].StructMeta()
			if sm.ReserveUnknownFieldOff != 0xFFFFFFFF && sm.InlineVariantIdx != 0xFFFF {
				n = 1
			}
			fieldsBase := uint32(t.child)
			for i := range t.inner {
				f := b.fields[fieldsBase+i]
				sub := walk(uint32(f.Type))
				if sub == SplitTapeSitesUnbounded {
					return SplitTapeSitesUnbounded
				}
				n += sub
				// A poly field's case is bound into the host from the same merged
				// tape, so a case that is itself a dual-view host is another site.
				if f.Flags&(uint32(TagVariant)|uint32(TagKindof)|uint32(TagInlineVariant)) != 0 {
					cases, ok := b.countSplitTapeSitesInCases(f.Flags, walk)
					if !ok {
						return SplitTapeSitesUnbounded
					}
					n += cases
				}
			}
			return n
		}
		return 0
	}

	return walk(rootIdx)
}

// countSplitTapeSitesInCases sums the sites reachable through a poly field's case
// types. Reported as (count, ok) so an unbounded case propagates without being
// confused for a count.
func (b *builder) countSplitTapeSitesInCases(fieldFlags uint32, walk func(uint32) int) (int, bool) {
	tableIdx := int(fieldFlags >> 16)
	n := 0
	add := func(caseTypeIdx uint16) bool {
		sub := walk(uint32(caseTypeIdx))
		if sub == SplitTapeSitesUnbounded {
			return false
		}
		n += sub
		return true
	}
	if tableIdx >= len(b.polys) {
		return 0, true
	}
	isKindof := fieldFlags&uint32(TagKindof) != 0
	pt := b.polys[tableIdx]
	for caseIdx := range int(pt.CaseCount) {
		if isKindof && pt.CaseRType(caseIdx) == nil {
			continue
		}
		if !add(pt.CaseTypeIdx(caseIdx)) {
			return 0, false
		}
	}
	return n, true
}
