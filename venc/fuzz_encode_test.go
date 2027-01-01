package venc

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/native/encvm"
	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vopt"
)

// FuzzEncodeTypes generates a type and a value of it, and compares the native
// VM and the interpreter with a reference encoder written on reflect. Where
// encoding/json knows every type of the value, it checks the reference.
//
// Maps hold one entry at most, as the member order of others is unspecified.

type (
	fgHook    struct{ N int }
	fgPtrHook struct{ N int }
	fgText    struct{ N int }
	fgByte    byte

	// The recursive types, which reflect cannot generate.
	fgList struct {
		X    int
		Next *fgList
	}
	fgTree struct {
		Kids []fgTree `json:",omitempty"`
		M    map[string]fgTree
		V    value.Value
		A    any
		H    fgPtrHook
	}
	fgMutual struct {
		N struct {
			B int
			*FgBack
		}
		P [2]*fgMutual
		R json.RawMessage
	}
	FgBack struct {
		Up *fgMutual
		U  any `json:",embed" vjson:"variant=type"`
	}
	fgVariant struct {
		V    any         `json:",embed" vjson:"variant=type"`
		Rest value.Value `json:",embed"`
		Next *fgVariant
	}
	fgSelf []fgSelf
)

func (h fgHook) MarshalJSON() ([]byte, error)     { return fmt.Appendf(nil, `{"hook":[%d]}`, h.N), nil }
func (h *fgPtrHook) MarshalJSON() ([]byte, error) { return fmt.Appendf(nil, `{"ptr":%d}`, h.N), nil }
func (h fgText) MarshalText() ([]byte, error)     { return fmt.Append(nil, "t", h.N), nil }

var (
	fgAny    = reflect.TypeFor[any]()
	fgValue  = reflect.TypeFor[value.Value]()
	fgRaw    = reflect.TypeFor[json.RawMessage]()
	fgTime   = reflect.TypeFor[time.Time]()
	fgOnes   = reflect.TypeFor[stream.Stream[int]]()  // always produces 1, 2
	fgNones  = reflect.TypeFor[stream.Stream[bool]]() // never produces
	fgLeaves = []reflect.Type{
		reflect.TypeFor[int](), reflect.TypeFor[int](), reflect.TypeFor[string](), reflect.TypeFor[string](),
		reflect.TypeFor[bool](), reflect.TypeFor[int8](), reflect.TypeFor[uint16](), reflect.TypeFor[int32](),
		reflect.TypeFor[uint64](), reflect.TypeFor[int64](), reflect.TypeFor[float32](), reflect.TypeFor[float64](),
		reflect.TypeFor[json.Number](), fgRaw, fgRaw, fgValue, fgValue, fgAny, fgAny, fgTime,
		reflect.TypeFor[[]byte](), reflect.TypeFor[fgByte](), reflect.TypeFor[struct{}](),
		reflect.TypeFor[fgHook](), reflect.TypeFor[fgPtrHook](), reflect.TypeFor[fgPtrHook](), reflect.TypeFor[fgText](),
	}
	fgRecursive = []reflect.Type{
		reflect.TypeFor[fgList](), reflect.TypeFor[fgTree](), reflect.TypeFor[fgMutual](),
		reflect.TypeFor[fgVariant](), reflect.TypeFor[fgSelf](),
	}
	fgLengths = []int{0, 1, 2, 3, 255, 256, 257, 65535, 65536, 65537}
)

// fgTypes generates one type. Field names are unique in it, so that no
// promoted field hides another.
type fgTypes struct {
	*rand.Rand
	names  int
	budget int // elements of long arrays left
}

func (g *fgTypes) one(n int) bool { return g.IntN(n) == 0 }

func (g *fgTypes) typ(depth int) reflect.Type {
	if depth <= 0 || g.one(4) {
		return fgLeaves[g.IntN(len(fgLeaves))]
	}
	switch g.IntN(10) {
	case 0:
		return reflect.PointerTo(g.typ(depth - 1))
	case 1:
		return reflect.SliceOf(g.typ(depth - 1))
	case 2:
		n := fgLengths[g.IntN(4)]
		if g.one(2) && g.budget > 0 && !gcStressBuild {
			n = fgLengths[g.IntN(len(fgLengths))]
		}
		if n > 3 {
			g.budget -= n
			return reflect.ArrayOf(n, fgLeaves[g.IntN(len(fgLeaves))])
		}
		return reflect.ArrayOf(n, g.typ(depth-1))
	case 3:
		return reflect.MapOf(reflect.TypeFor[string](), g.typ(depth-1))
	case 4:
		return reflect.MapOf(reflect.TypeFor[int](), g.typ(depth-1))
	case 5:
		return fgRecursive[g.IntN(len(fgRecursive))]
	}
	rest := true
	return g.strct(depth, &rest)
}

// strct generates a struct. rest says that the object it writes has no
// embedded value.Value yet; it can have one.
func (g *fgTypes) strct(depth int, rest *bool) reflect.Type {
	var fields []reflect.StructField
	add := func(t reflect.Type, tag string, anonymous bool) {
		g.names++
		f := reflect.StructField{Name: "F" + strconv.Itoa(g.names), Type: t, Anonymous: anonymous}
		if tag != "" {
			f.Tag = reflect.StructTag(tag)
		}
		fields = append(fields, f)
	}
	if g.one(40) {
		add(reflect.TypeFor[[70000]byte](), `json:"-"`, false)
	}
	for range g.IntN(5) {
		switch k := g.IntN(16); {
		case k < 2 && depth > 0:
			t := g.strct(depth-1, rest)
			if g.one(3) {
				t = reflect.PointerTo(t)
			}
			add(t, "", true)
		case k == 2 && depth > 0:
			add(reflect.PointerTo(g.strct(depth-1, rest)), "", true)
		case k == 3 && *rest:
			*rest = false
			add(fgValue, `json:",embed"`, false)
		case k == 4:
			add(fgAny, `json:",embed" vjson:"variant=type"`, false)
		case k == 5:
			t := fgOnes
			if g.one(2) {
				t = fgNones
			}
			add(t, []string{"", `json:",omitempty"`}[g.IntN(2)], false)
		case k == 6:
			add(fgLeaves[g.IntN(12)], `json:",string"`, false)
		default:
			t := g.typ(depth - 1)
			tag := []string{"", "", `json:",omitempty"`, `json:",omitzero"`, `json:",omitempty,omitzero"`}[g.IntN(5)]
			if t.Kind() == reflect.Array && t.Len() == 0 && strings.Contains(tag, "omitempty") {
				tag = "" // encoding/json omits it, Velox writes []
			}
			add(t, tag, false)
		}
	}
	return reflect.StructOf(fields)
}

var fgTypeCache sync.Map

// fgTypeOf returns the type of a selector. The runtime and the encoder keep
// every type they see, so the selectors are bounded.
func fgTypeOf(sel uint16) reflect.Type {
	sel %= 1 << 13
	if t, ok := fgTypeCache.Load(sel); ok {
		return t.(reflect.Type)
	}
	g := &fgTypes{Rand: rand.New(rand.NewPCG(uint64(sel), 1)), budget: 1}
	t := g.typ(1 + int(sel)%5)
	fgTypeCache.Store(sel, t)
	return t
}

// fgValues fills values. left bounds how many it makes.
type fgValues struct {
	*rand.Rand
	left int
}

func (g *fgValues) one(n int) bool { return g.IntN(n) == 0 }

// doc returns a JSON object, deep one time in three.
func (g *fgValues) doc() string {
	depth := g.IntN(4)
	if g.one(3) {
		depth = []int{14, 15, 16, 17, 18, 33, 63, 64, 65, 100, 200}[g.IntN(11)]
	}
	inner := `{}`
	for range depth {
		switch g.IntN(6) {
		case 0:
			inner = `[` + inner + `]`
		case 1:
			inner = `{"k":` + inner + `}`
		case 2:
			inner = `[1,` + inner + `,"s",` + `{"a":2}]`
		case 3:
			inner = `{"a":[],"k":` + inner + `,"b":null}`
		case 4:
			inner = `[` + inner + `,true]`
		default:
			inner = `{"k":` + inner + `,"z\n":-7}`
		}
	}
	if inner[0] == '{' {
		return inner
	}
	return `{"r":` + inner + `}`
}

func (g *fgValues) fill(v reflect.Value, depth int) {
	g.left--
	if g.left < 0 || g.one(8) {
		depth = 0
	}
	t := v.Type()
	switch t {
	case fgValue:
		if g.one(6) {
			return
		}
		src := []byte(g.doc())
		d, err := dom.Parse(src)
		if err != nil {
			panic(fmt.Sprintf("%v: %s", err, src))
		}
		v.Set(reflect.ValueOf(d))
		return
	case fgRaw:
		if !g.one(4) {
			v.SetBytes([]byte([]string{`{"a":[1,{}]}`, `"r"`, `12`, `[]`}[g.IntN(4)]))
		}
		return
	case fgTime:
		v.Set(reflect.ValueOf(time.Unix(g.Int64N(1<<33), g.Int64N(3)*500).UTC()))
		return
	case fgOnes:
		v.Addr().Interface().(*stream.Stream[int]).OnWrite(func(s stream.Sink[int]) error {
			for i := range 2 {
				i++
				if err := s.Encode(&i); err != nil {
					return err
				}
			}
			return nil
		})
		return
	case fgNones:
		v.Addr().Interface().(*stream.Stream[bool]).OnWrite(func(stream.Sink[bool]) error { return nil })
		return
	case reflect.TypeFor[json.Number]():
		v.SetString([]string{"", "12", "-1.50"}[g.IntN(3)])
		return
	}
	switch t.Kind() {
	case reflect.Bool:
		v.SetBool(g.one(2))
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if !g.one(4) {
			v.SetInt(g.Int64() >> (64 - t.Bits() + g.IntN(t.Bits())))
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if !g.one(4) {
			v.SetUint(g.Uint64() >> (64 - t.Bits() + g.IntN(t.Bits())))
		}
	case reflect.Float32, reflect.Float64:
		v.SetFloat([]float64{0, 1, -2.5, 0.125, 1e6}[g.IntN(5)])
	case reflect.String:
		v.SetString([]string{"", "s", "a\"b\\\n\x01", "é中", strings.Repeat("long ", 20)}[g.IntN(5)])
	case reflect.Pointer:
		if depth > 0 && !g.one(5) {
			v.Set(reflect.New(t.Elem()))
			g.fill(v.Elem(), depth-1)
		}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			v.SetBytes(make([]byte, g.IntN(40)))
			return
		}
		if depth > 0 && !g.one(5) {
			v.Set(reflect.MakeSlice(t, g.IntN(4), 4))
			for i := range v.Len() {
				g.fill(v.Index(i), depth-1)
			}
		}
	case reflect.Array:
		for i := range v.Len() {
			if i < 3 || i == v.Len()-1 {
				g.fill(v.Index(i), depth-1)
			}
		}
	case reflect.Map:
		if g.one(5) {
			return
		}
		v.Set(reflect.MakeMap(t))
		if depth <= 0 || g.one(5) {
			return
		}
		k, e := reflect.New(t.Key()).Elem(), reflect.New(t.Elem()).Elem()
		g.fill(k, 0)
		g.fill(e, depth-1)
		v.SetMapIndex(k, e)
	case reflect.Interface:
		if depth <= 0 || g.one(6) {
			return
		}
		e := reflect.New(g.dynamic(false)).Elem()
		g.fill(e, depth-1)
		v.Set(e)
	case reflect.Struct:
		for i := range t.NumField() {
			f, fv := t.Field(i), v.Field(i)
			switch {
			case f.Tag.Get("json") == "-":
			case f.Tag.Get("vjson") != "":
				if depth > 0 && !g.one(6) {
					e := reflect.New(g.dynamic(true)).Elem()
					g.fill(e, depth-1)
					fv.Set(e)
				}
			default:
				g.fill(fv, depth-1)
			}
		}
	}
}

// dynamic picks the type of an interface's value: a struct or a pointer to
// one for a variant.
func (g *fgValues) dynamic(variant bool) reflect.Type {
	for {
		t := fgTypeOf(uint16(g.IntN(1 << 9)))
		switch g.IntN(3) {
		case 0:
			t = fgRecursive[g.IntN(len(fgRecursive))]
		case 1:
			t = []reflect.Type{
				reflect.TypeFor[[]any](), reflect.TypeFor[map[string]any](), reflect.TypeFor[int](),
				reflect.TypeFor[string](), fgValue, reflect.TypeFor[fgPtrHook](),
			}[g.IntN(6)]
		}
		if variant && (t.Kind() != reflect.Struct || fgWhole(t)) {
			continue
		}
		if g.one(3) {
			t = reflect.PointerTo(t)
		}
		return t
	}
}

// fgWhole reports a struct type that does not encode by its fields.
func fgWhole(t reflect.Type) bool {
	return t == fgValue || t == fgTime || t == fgOnes || t == fgNones ||
		reflect.PointerTo(t).Implements(marshalerIface) || reflect.PointerTo(t).Implements(textMarshalerType)
}

// fgRef is the reference encoder.
type fgRef struct {
	bytes.Buffer
	indent bool
	// foreign is set by a value encoding/json encodes otherwise.
	foreign bool
	// open counts the values around the current one, frames the most of them.
	open, frames int
}

const fgPrefix, fgStep = "\t", "  "

func (r *fgRef) line(depth int) {
	if r.indent {
		r.WriteString("\n" + fgPrefix + strings.Repeat(fgStep, depth))
	}
}

func (r *fgRef) next(first *bool, depth int) {
	if !*first {
		r.WriteByte(',')
	}
	*first = false
	r.line(depth)
}

func (r *fgRef) key(name string) {
	r.WriteString(name + ":")
	if r.indent {
		r.WriteByte(' ')
	}
}

// doc writes parsed JSON, or its members alone.
func (r *fgRef) doc(v value.Value, depth int, first *bool) {
	r.foreign = true
	src, err := v.MarshalJSON()
	if err != nil {
		panic(err)
	}
	if first == nil {
		if r.indent {
			_ = json.Indent(&r.Buffer, src, fgPrefix+strings.Repeat(fgStep, depth), fgStep)
		} else {
			r.Write(src)
		}
		return
	}
	if string(src) == "null" || string(src) == "{}" {
		return
	}
	var out bytes.Buffer
	if r.indent {
		_ = json.Indent(&out, src, fgPrefix+strings.Repeat(fgStep, depth-1), fgStep)
		src = out.Bytes()
		src = src[:bytes.LastIndexByte(src, '\n')+1]
		src = src[:len(src)-1]
		src = src[bytes.IndexByte(src, '"'):]
	} else {
		src = src[1 : len(src)-1]
	}
	r.next(first, depth)
	r.Write(src)
}

func fgScalar(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func (r *fgRef) members(v reflect.Value, depth int, first *bool) {
	r.open++
	r.frames = max(r.frames, r.open)
	defer func() { r.open-- }()
	t := v.Type()
	for i := range t.NumField() {
		f, fv := t.Field(i), v.Field(i)
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if f.Type == fgOnes || f.Type == fgNones {
			r.foreign = true // also when it is omitted
		}
		switch {
		case name == "-":
			continue
		case f.Anonymous:
			if fv.Kind() == reflect.Pointer {
				if fv.IsNil() {
					continue
				}
				fv = fv.Elem()
			}
			r.members(fv, depth, first)
			continue
		case opts == "embed" && f.Type == fgValue:
			r.doc(fv.Interface().(value.Value), depth, first)
			continue
		case opts == "embed":
			r.foreign = true
			for fv = fv.Elem(); fv.Kind() == reflect.Pointer; fv = fv.Elem() {
			}
			if fv.IsValid() {
				r.members(fv, depth, first)
			}
			continue
		case strings.Contains(opts, "omitempty") && fgEmpty(fv),
			strings.Contains(opts, "omitzero") && f.Type != fgValue && fgZero(fv):
			continue
		}
		r.next(first, depth)
		r.key(`"` + f.Name + `"`)
		if opts == "string" {
			text := fgScalar(fv.Interface())
			if fv.Kind() == reflect.String {
				text = fgScalar(text)
			} else {
				text = `"` + text + `"`
			}
			r.WriteString(text)
			continue
		}
		r.value(fv, depth)
	}
}

func fgEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Struct:
		return v.Type() == fgNones
	}
	return v.IsZero()
}

func fgZero(v reflect.Value) bool {
	if v.Kind() == reflect.Pointer && !v.IsNil() || v.Kind() == reflect.Struct {
		if t, ok := v.Interface().(interface{ IsZero() bool }); ok {
			return t.IsZero()
		}
	}
	return v.IsZero()
}

func (r *fgRef) value(v reflect.Value, depth int) {
	r.open++
	r.frames = max(r.frames, r.open)
	defer func() { r.open-- }()
	t := v.Type()
	switch t {
	case fgValue:
		r.doc(v.Interface().(value.Value), depth, nil)
		return
	case fgRaw:
		if v.Len() == 0 {
			r.WriteString("null")
		} else {
			r.Write(v.Bytes())
		}
		return
	case fgOnes, fgNones:
		r.foreign = true
		r.WriteByte('[')
		if t == fgOnes {
			first := true
			for _, s := range []string{"1", "2"} {
				r.next(&first, depth+1)
				r.WriteString(s)
			}
			r.line(depth)
		}
		r.WriteByte(']')
		return
	case reflect.TypeFor[fgPtrHook]():
		r.foreign = true // encoding/json needs an addressable value
		h := v.Interface().(fgPtrHook)
		b, _ := h.MarshalJSON()
		r.Write(b)
		return
	case fgTime, reflect.TypeFor[fgHook](), reflect.TypeFor[fgText](), reflect.TypeFor[json.Number]():
		r.WriteString(fgScalar(v.Interface()))
		return
	}
	first := true
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		r.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Bool:
		r.WriteString(strconv.FormatBool(v.Bool()))
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			r.WriteString("null")
			return
		}
		r.value(v.Elem(), depth)
	case reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice {
			if v.IsNil() {
				r.WriteString("null")
				return
			}
			if t.Elem().Kind() == reflect.Uint8 {
				r.WriteString(`"` + base64.StdEncoding.EncodeToString(v.Bytes()) + `"`)
				return
			}
		}
		r.WriteByte('[')
		for i := range v.Len() {
			r.next(&first, depth+1)
			r.value(v.Index(i), depth+1)
		}
		if !first {
			r.line(depth)
		}
		r.WriteByte(']')
	case reflect.Map:
		if v.IsNil() {
			r.WriteString("null")
			return
		}
		r.WriteByte('{')
		for it := v.MapRange(); it.Next(); {
			r.next(&first, depth+1)
			if name := it.Key(); name.Kind() == reflect.String {
				r.key(fgScalar(name.String()))
			} else {
				r.key(`"` + strconv.FormatInt(name.Int(), 10) + `"`)
			}
			r.value(it.Value(), depth+1)
		}
		if !first {
			r.line(depth)
		}
		r.WriteByte('}')
	case reflect.Struct:
		r.WriteByte('{')
		r.members(v, depth+1, &first)
		if !first {
			r.line(depth)
		}
		r.WriteByte('}')
	default:
		r.WriteString(fgScalar(v.Interface()))
	}
}

// fgEncode encodes the value p points to with one engine.
func fgEncode(p reflect.Value, native, indent bool, bufSize int) ([]byte, error) {
	es := acquireEncodeState()
	defer releaseEncodeState(es)
	if indent {
		es.applyOptions(vopt.Indent(fgPrefix, fgStep))
	}
	es.useNativeVM = es.useNativeVM && native
	if bufSize > 0 {
		es.buf = make([]byte, 0, bufSize)
	}
	err := es.encodeTop(EncTypeInfoOf(p.Type().Elem()), p.UnsafePointer())
	return bytes.Clone(es.buf), err
}

// fgCloseEmpty removes the line break the native VM leaves in an object without
// members.
func fgCloseEmpty(b []byte) []byte {
	out := b[:0:0]
	for {
		i := bytes.Index(b, []byte("{\n"))
		if i < 0 {
			return append(out, b...)
		}
		j := i + 2 + len(b[i+2:]) - len(bytes.TrimLeft(b[i+2:], fgPrefix+" "))
		out = append(out, b[:i+1]...)
		if j < len(b) && b[j] == '}' {
			b = b[j:]
		} else {
			out = append(out, b[i+1:j]...)
			b = b[j:]
		}
	}
}

func fgCheck(t *testing.T, sel uint16, seed uint64, bufSize uint16) {
	typ := fgTypeOf(sel)
	p := reflect.New(typ)
	g := &fgValues{Rand: rand.New(rand.NewPCG(seed, 2)), left: 400}
	depth := 6
	if seed%4 == 0 {
		depth = 200 // past the frames of the VM
	}
	g.fill(p.Elem(), depth)

	for _, indent := range []bool{false, true} {
		ref := &fgRef{indent: indent}
		ref.value(p.Elem(), 0)
		want := ref.Bytes()
		fail := func(what string, got []byte, err error) {
			t.Helper()
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			from := max(i-60, 0)
			t.Errorf("%s, indent %v, valid %v, error %v, differs at %d of %d (type %d, seed %d)\n got ...%.200q\nwant ...%.200q\ntype %.600s",
				what, indent, json.Valid(got), err, i, len(want), sel, seed,
				got[min(from, len(got)):], want[min(from, len(want)):], typ)
		}
		var parsed any
		if err := json.Unmarshal(want, &parsed); err != nil {
			at := len(want)
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) {
				at = int(syntax.Offset)
			}
			t.Fatalf("invalid reference (type %d, seed %d): %v after %q", sel, seed, err, want[max(at-150, 0):at])
		}
		if !ref.foreign && !indent {
			var std bytes.Buffer
			enc := json.NewEncoder(&std)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(p.Interface()); err != nil {
				t.Fatal(err)
			}
			if got := bytes.TrimSuffix(std.Bytes(), []byte("\n")); !bytes.Equal(got, want) {
				fail("encoding/json against the reference", got, nil)
			}
		}
		for _, native := range []bool{true, false} {
			if native && !encvm.Available {
				continue
			}
			for _, size := range []int{0, int(bufSize)%512 + 1} {
				got, err := fgEncode(p, native, indent, size)
				if err != nil && ref.frames >= VJ_MAX_STACK_DEPTH && strings.Contains(err.Error(), "nesting depth exceeds limit") {
					continue
				}
				if indent && native && !bytes.Equal(got, want) {
					got = fgCloseEmpty(got)
				}
				if err != nil || !bytes.Equal(got, want) {
					fail(fmt.Sprintf("native %v, buffer %d", native, size), got, err)
				}
			}
		}
	}
}

func FuzzEncodeTypes(f *testing.F) {
	for i := range 64 {
		f.Add(uint16(i*127), uint64(i), uint16(i*31))
	}
	f.Fuzz(fgCheck)
}

// TestEncodeTypes runs a fixed part of the fuzz target's inputs.
func TestEncodeTypes(t *testing.T) {
	n := 2000
	if testing.Short() || unsafe.Sizeof(poolGuard{}) != 0 { // the race build is slow
		n = 500
	}
	if gcStressBuild {
		n = 100
	}
	for i := range n {
		if fgCheck(t, uint16(i), uint64(i), uint16(i)); t.Failed() {
			return
		}
	}
}
