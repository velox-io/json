package vbind

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/velox-io/json/value"
)

type mvsHook struct{}

func (*mvsHook) UnmarshalJSON([]byte) error { return nil }

type mvsText struct{}

func (*mvsText) UnmarshalText([]byte) error { return nil }

// Map values that lead back to their own map, with the deferred leaf ahead of
// the map, behind it, and outside the value's own struct.
type (
	mvsBefore struct {
		B []byte
		M map[string]mvsBefore
	}
	mvsAfter struct {
		M map[string]mvsAfter
		B []byte
	}
	mvsOuter struct {
		M map[string]mvsInner
		B []byte
	}
	mvsInner struct{ X mvsOuter }
	mvsArray struct {
		M map[string][2]mvsArray
		R json.RawMessage
	}
	mvsSlice struct {
		M map[string][]mvsSlice
		H mvsHook
	}
	mvsMaps struct {
		M map[string]map[string]mvsMaps
		T mvsText
	}
	mvsValue struct {
		M map[int]mvsValue
		V value.Value
	}
	mvsIface struct {
		M map[string]mvsIface
		U encoding.TextUnmarshaler
	}
	mvsPointer struct {
		M map[string]*mvsPointer
		B []byte
	}
	mvsNamed      map[string]mvsNamedValue
	mvsNamedValue struct {
		N mvsNamed
		H *mvsHook
	}
	mvsPlain struct {
		M map[string]mvsPlain
		S []string
		A any
	}
	mvsMutualA struct {
		P *mvsMutualB
		M map[string]mvsMutualB
	}
	mvsMutualB struct {
		L []mvsMutualA
		H mvsHook
	}
)

// mvsStaged reports whether a map value of type t must stage in typed storage:
// a hook, raw, base64, Value, or interface target lies in it or behind it.
func mvsStaged(t reflect.Type, root bool, seen map[reflect.Type]bool) bool {
	if root && t.Kind() == reflect.Pointer || seen[t] {
		return false
	}
	seen[t] = true
	if t == reflect.TypeFor[value.Value]() || t == reflect.TypeFor[json.RawMessage]() ||
		reflect.PointerTo(t).Implements(reflect.TypeFor[json.Unmarshaler]()) ||
		reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return t.NumMethod() > 0
	case reflect.Slice:
		return t.Elem().Kind() == reflect.Uint8 || mvsStaged(t.Elem(), false, seen)
	case reflect.Pointer, reflect.Array, reflect.Map:
		return mvsStaged(t.Elem(), false, seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if mvsStaged(t.Field(i).Type, false, seen) {
				return true
			}
		}
	}
	return false
}

// Native and the Go engine carve a staged map value from the slot class the
// tree names. A recursive value once got the staging flag without a class, so
// native carved from slot_classes[-1], or got neither, which left hook targets
// in memory the GC does not scan.
func TestMapValueSlotClassOfRecursiveTypes(t *testing.T) {
	staged := 0
	for _, rt := range []reflect.Type{
		reflect.TypeFor[mvsBefore](), reflect.TypeFor[mvsAfter](), reflect.TypeFor[mvsOuter](), reflect.TypeFor[mvsInner](),
		reflect.TypeFor[mvsArray](), reflect.TypeFor[mvsSlice](), reflect.TypeFor[mvsMaps](), reflect.TypeFor[mvsValue](),
		reflect.TypeFor[mvsIface](), reflect.TypeFor[mvsPointer](), reflect.TypeFor[mvsNamed](), reflect.TypeFor[mvsNamedValue](),
		reflect.TypeFor[mvsPlain](), reflect.TypeFor[mvsMutualA](), reflect.TypeFor[mvsMutualB](),
		reflect.TypeFor[[]mvsBefore](), reflect.TypeFor[*mvsOuter](), reflect.TypeFor[map[string]mvsAfter](),
	} {
		tt, err := TypeTreeOf(rt)
		if err != nil {
			t.Fatal(rt, err)
		}
		for i := range tt.Types {
			if tt.Types[i].Kind != KindMap {
				continue
			}
			mt := tt.ReflectTypes[i]
			at := fmt.Sprintf("%v: %v", rt, mt)
			info := (*MapDrainInfo)(tt.TypeMeta[i].MapMeta().DrainInfo)
			want := mvsStaged(mt.Elem(), true, map[reflect.Type]bool{})
			if info.ValIsDeferred != want || (info.ValSlotClass >= 0) != want {
				t.Errorf("%s: deferred %v, slot class %d, want staged %v", at, info.ValIsDeferred, info.ValSlotClass, want)
				continue
			}
			vt := &tt.Types[tt.Types[i].ChildIndex(&tt.Types[0])]
			switch vt.Kind {
			case KindStruct, KindArray, KindSlice, KindMap:
				if vt.HasContainsDeferred() != want {
					t.Errorf("%s: native flag %v, want %v", at, vt.HasContainsDeferred(), want)
				}
			}
			if !want {
				continue
			}
			staged++
			if int(info.ValSlotClass) >= len(tt.Slots) || tt.Slots[info.ValSlotClass].ElemSize != uint32(mt.Elem().Size()) {
				t.Errorf("%s: slot class %d does not hold the value", at, info.ValSlotClass)
			}
		}
	}
	if staged < 15 {
		t.Errorf("only %d staged maps checked", staged)
	}
}
