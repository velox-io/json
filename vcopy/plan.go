package vcopy

import (
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/velox-io/json/gort"
	"github.com/velox-io/json/typ"
)

const (
	opValue  uint8 = iota // copy in depth
	opHidden              // copy in depth what JSON does not see
	opBytes               // copy Size bytes, which hold no pointer
	opShare               // copy the words, sharing what they refer to
	opZero                // refuse anything but the zero value
)

var (
	locationRType = gort.TypePtr(reflect.TypeFor[time.Location]())
	rtypeRType    = gort.TypePtr(reflect.TypeOf(reflect.TypeFor[int]()).Elem())
)

// structPlan returns the steps that copy a struct of type ut.
func structPlan(ut *typ.UniType) []typ.CopyStep {
	si := ut.Ext.(*typ.StructTypeInfo)
	if p := si.CopyPlan.Load(); p != nil {
		return *p
	}
	plan := appendStruct(nil, ut.Type, 0, false)
	si.CopyPlan.Store(&plan) // racing builds store equal plans
	return plan
}

// appendStruct walks the Go fields rather than StructTypeInfo.Fields, which
// holds only what JSON sees, promoted fields in place of the embedded ones.
func appendStruct(plan []typ.CopyStep, t reflect.Type, base uintptr, hide bool) []typ.CopyStep {
	if isLock(t) {
		return plan
	}
	handle := t.PkgPath() == "unique" && strings.HasPrefix(t.Name(), "Handle[")
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Name == "_" || f.Type.Size() == 0 {
			continue
		}
		off := base + f.Offset
		if !typ.TypeContainsPointer(f.Type) && !holdsLock(f.Type) {
			if n := len(plan); n > 0 && plan[n-1].Op == opBytes && plan[n-1].Offset+plan[n-1].Size == off {
				plan[n-1].Size += f.Type.Size()
			} else {
				plan = append(plan, typ.CopyStep{Op: opBytes, Offset: off, Size: f.Type.Size()})
			}
			continue
		}
		ut := typ.UniTypeOf(f.Type)
		unseen := hide || hidden(f)
		if ut.Kind == typ.KindStruct {
			plan = appendStruct(plan, f.Type, off, unseen)
			continue
		}
		op := opValue
		switch {
		case handle:
			op = opShare
		case unseen && ut.Kind == typ.KindStream:
			op = opZero
		case unseen:
			op = opHidden
		}
		plan = append(plan, typ.CopyStep{Op: op, Offset: off, Size: f.Type.Size(), Type: ut})
	}
	return plan
}

// hidden reports whether JSON leaves the field out by its declaration. An
// unexported embedded struct still promotes its fields.
func hidden(f reflect.StructField) bool {
	if f.Tag.Get("json") == "-" {
		return true
	}
	t := f.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return !f.IsExported() && (!f.Anonymous || t.Kind() != reflect.Struct)
}

var lockTypes = map[reflect.Type]bool{
	reflect.TypeFor[sync.Mutex]():     true,
	reflect.TypeFor[sync.RWMutex]():   true,
	reflect.TypeFor[sync.Once]():      true,
	reflect.TypeFor[sync.WaitGroup](): true,
}

func isLock(t reflect.Type) bool { return t.PkgPath() == "sync" && lockTypes[t] }

var lockHolders sync.Map // reflect.Type of a struct or array -> bool

// holdsLock reports whether memory of type t has a lock in it, pointers aside.
func holdsLock(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Array:
		return t.Len() > 0 && holdsLock(t.Elem())
	case reflect.Struct:
	default:
		return false
	}
	if v, ok := lockHolders.Load(t); ok {
		return v.(bool)
	}
	holds := isLock(t)
	for i := 0; i < t.NumField() && !holds; i++ {
		holds = holdsLock(t.Field(i).Type)
	}
	lockHolders.Store(t, holds)
	return holds
}
