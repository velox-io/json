//go:build vj_enginediff

package bind

import (
	"encoding"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/value"
)

// Destination types of the engine differential fuzz targets. Each kind names
// one root type; value.Value has no encoding/json decoder, so kinds holding
// one pair with a mirror type that has json.RawMessage in its place.

type fzLeaf struct {
	A int     `json:"a"`
	S string  `json:"s"`
	B bool    `json:"b"`
	F float64 `json:"f"`
}

type fzScalars struct {
	I   int         `json:"i"`
	I8  int8        `json:"i8"`
	I16 int16       `json:"i16"`
	I32 int32       `json:"i32"`
	I64 int64       `json:"i64"`
	U   uint        `json:"u"`
	U8  uint8       `json:"u8"`
	U16 uint16      `json:"u16"`
	U32 uint32      `json:"u32"`
	U64 uint64      `json:"u64"`
	F32 float32     `json:"f32"`
	F64 float64     `json:"f64"`
	S   string      `json:"s"`
	B   bool        `json:"b"`
	N   json.Number `json:"n"`
	By  []byte      `json:"by"`
}

type fzContainers struct {
	Any any                       `json:"any"`
	L   []any                     `json:"l"`
	X   []int                     `json:"x"`
	Y   [2]int                    `json:"y"`
	YL  [2]fzLeaf                 `json:"yl"`
	SS  []string                  `json:"ss"`
	SL  []fzLeaf                  `json:"sl"`
	SP  []*fzLeaf                 `json:"sp"`
	XX  [][]int                   `json:"xx"`
	M   map[string]int            `json:"m"`
	ML  map[string]fzLeaf         `json:"ml"`
	MP  map[string]*fzLeaf        `json:"mp"`
	MI  map[int8]string           `json:"mi"`
	MM  map[string]map[string]int `json:"mm"`
	MA  map[string]any            `json:"ma"`
	MS  map[string][]int          `json:"ms"`
}

type fzPointers struct {
	P  *int             `json:"p"`
	PP **string         `json:"pp"`
	L  *fzLeaf          `json:"l"`
	LL **fzLeaf         `json:"ll"`
	X  *[]int           `json:"x"`
	M  *map[string]*int `json:"m"`
	A  *any             `json:"a"`
	Y  *[2]*int         `json:"y"`
}

type fzTree struct {
	Val  int                `json:"val"`
	Name string             `json:"name"`
	L    *fzTree            `json:"l"`
	R    *fzTree            `json:"r"`
	Kids []fzTree           `json:"kids"`
	Map  map[string]*fzTree `json:"map"`
}

type FzBase struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type FzPtrBase struct {
	Z  int      `json:"z"`
	ZS []string `json:"zs"`
}

type fzHidden struct {
	H int `json:"h"`
}

type fzEmbeds struct {
	FzBase
	*FzPtrBase
	fzHidden
	Name  string `json:"name"` // shadows FzBase.Name
	Extra any    `json:"extra"`
}

type fzHiddenPtr struct {
	*fzHidden
	A int `json:"a"`
}

type fzQuoted struct {
	I  int      `json:"i,string"`
	U8 uint8    `json:"u8,string"`
	F  float64  `json:"f,string"`
	F3 float32  `json:"f3,string"`
	B  bool     `json:"b,string"`
	S  string   `json:"s,string"`
	P  *int     `json:"p,string"`
	PF *float64 `json:"pf,string"`
}

type fzRaws struct {
	R  json.RawMessage            `json:"r"`
	RP *json.RawMessage           `json:"rp"`
	RS []json.RawMessage          `json:"rs"`
	RM map[string]json.RawMessage `json:"rm"`
	A  int                        `json:"a"`
}

type fzValues struct {
	V  value.Value            `json:"v"`
	VP *value.Value           `json:"vp"`
	VS []value.Value          `json:"vs"`
	VM map[string]value.Value `json:"vm"`
	A  int                    `json:"a"`
	S  string                 `json:"s"`
}

// fzValuesStd is fzValues' encoding/json mirror.
type fzValuesStd struct {
	V  json.RawMessage            `json:"v"`
	VP *json.RawMessage           `json:"vp"`
	VS []json.RawMessage          `json:"vs"`
	VM map[string]json.RawMessage `json:"vm"`
	A  int                        `json:"a"`
	S  string                     `json:"s"`
}

// fzCall is one recorded user callback.
type fzCall struct {
	kind string // "json", "text", or "key"
	data string
}

// fzCalls records the callbacks of the running decode. The targets run one
// decode at a time in each worker process.
var fzCalls []fzCall

type fzHook struct{ Raw json.RawMessage }

func (h *fzHook) UnmarshalJSON(b []byte) error {
	fzCalls = append(fzCalls, fzCall{"json", string(b)})
	if string(b) == `"fail"` {
		return errors.New("fzHook: fail")
	}
	h.Raw = append(json.RawMessage(nil), b...)
	return nil
}

type fzText struct{ V string }

func (x *fzText) UnmarshalText(b []byte) error {
	fzCalls = append(fzCalls, fzCall{"text", string(b)})
	if string(b) == "bad" {
		return errors.New("fzText: bad")
	}
	x.V = string(b)
	return nil
}

type fzKey string

func (k *fzKey) UnmarshalText(b []byte) error {
	fzCalls = append(fzCalls, fzCall{"key", string(b)})
	if string(b) == "bad" {
		return errors.New("fzKey: bad")
	}
	*k = fzKey(b)
	return nil
}

type fzHooks struct {
	H   fzHook             `json:"h"`
	HP  *fzHook            `json:"hp"`
	HS  []fzHook           `json:"hs"`
	HM  map[string]fzHook  `json:"hm"`
	HMP map[string]*fzHook `json:"hmp"`
	T   fzText             `json:"t"`
	TP  *fzText            `json:"tp"`
	TS  []fzText           `json:"ts"`
	TM  map[string]fzText  `json:"tm"`
	KM  map[fzKey]int      `json:"km"`
	A   int                `json:"a"`
}

type fzIfaces struct {
	U json.Unmarshaler         `json:"u"`
	T encoding.TextUnmarshaler `json:"t"`
	E error                    `json:"e"`
	A int                      `json:"a"`
}

// fzKind is one destination type. std is the encoding/json mirror when the
// type itself is outside encoding/json. deferred marks types whose hook or
// raw records drain at times that depend on allocator history, see
// ilStrictFail.
type fzKind struct {
	name     string
	typ, std reflect.Type
	deferred bool
}

func fzOf[T any](name string) fzKind {
	return fzKind{name: name, typ: reflect.TypeFor[T](), std: reflect.TypeFor[T]()}
}

func fzDeferred[T, S any](name string) fzKind {
	return fzKind{name: name, typ: reflect.TypeFor[T](), std: reflect.TypeFor[S](), deferred: true}
}

var fzKinds = []fzKind{
	fzOf[any]("any"),
	fzOf[[]any]("[]any"),
	fzOf[map[string]any]("map[string]any"),
	fzDeferred[fzScalars, fzScalars]("scalars"), // holds a []byte
	fzOf[fzContainers]("containers"),
	fzOf[fzPointers]("pointers"),
	fzOf[fzTree]("tree"),
	fzOf[fzEmbeds]("embeds"),
	fzOf[fzHiddenPtr]("hiddenptr"),
	fzOf[fzQuoted]("quoted"),
	fzOf[[]fzLeaf]("[]leaf"),
	fzOf[[]*fzLeaf]("[]*leaf"),
	fzOf[map[string]*fzLeaf]("map[string]*leaf"),
	fzOf[map[string][]fzLeaf]("map[string][]leaf"),
	fzOf[map[int]*fzTree]("map[int]*tree"),
	fzOf[[3]*fzLeaf]("[3]*leaf"),
	fzOf[[]float32]("[]float32"),
	fzOf[[]float64]("[]float64"),
	fzOf[[]int64]("[]int64"),
	fzOf[[]uint64]("[]uint64"),
	fzOf[string]("string"),
	fzOf[json.Number]("json.Number"),
	fzOf[**int]("**int"),
	fzDeferred[[]byte, []byte]("[]byte"),
	fzDeferred[json.RawMessage, json.RawMessage]("raw"),
	fzDeferred[fzRaws, fzRaws]("raws"),
	fzDeferred[value.Value, json.RawMessage]("value"),
	fzDeferred[fzValues, fzValuesStd]("values"),
	fzDeferred[fzHooks, fzHooks]("hooks"),
	fzDeferred[[]fzHook, []fzHook]("[]hook"),
	fzDeferred[map[string]fzText, map[string]fzText]("map[string]text"),
	fzDeferred[fzIfaces, fzIfaces]("ifaces"),
}

func fzKindOf(sel uint8) fzKind { return fzKinds[int(sel)%len(fzKinds)] }

func fzKindNamed(name string) uint8 {
	for i, k := range fzKinds {
		if k.name == name {
			return uint8(i)
		}
	}
	panic("no fuzz kind " + name)
}

// fzRand turns fuzz bytes into choices. An exhausted source yields zeros,
// which every consumer maps to its smallest choice.
type fzRand struct {
	b []byte
	i int
}

func (r *fzRand) byte() byte {
	if r.i >= len(r.b) {
		return 0
	}
	c := r.b[r.i]
	r.i++
	return c
}

func (r *fzRand) n(n int) int { return int(r.byte()) % n }

const fzFillValueDoc = `{"old":[1,"x"]}`

var (
	fzValueType = reflect.TypeFor[value.Value]()
	fzRawType   = reflect.TypeFor[json.RawMessage]()
	fzHookType  = reflect.TypeFor[fzHook]()
)

// fzFill populates v with non-zero content: live maps, non-nil pointers, and
// slices whose spare capacity holds stale elements. Equal seeds over a type
// and its mirror give equal content.
func fzFill(v reflect.Value, r *fzRand, depth int) {
	switch v.Type() {
	case fzValueType:
		doc, err := dom.Parse([]byte(fzFillValueDoc))
		if err != nil {
			panic(err)
		}
		v.Set(reflect.ValueOf(doc))
		return
	case fzRawType:
		v.SetBytes([]byte(fzFillValueDoc))
		return
	case fzHookType:
		v.Field(0).SetBytes([]byte(`"old"`))
		return
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(7 + r.n(5)))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(7 + r.n(5)))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7.5)
	case reflect.String:
		if v.Type() == reflect.TypeFor[json.Number]() {
			v.SetString("77")
		} else {
			v.SetString("old")
		}
	case reflect.Pointer:
		if depth > 0 && r.n(8) != 7 {
			v.Set(reflect.New(v.Type().Elem()))
			fzFill(v.Elem(), r, depth-1)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Field(i); f.CanSet() {
				fzFill(f, r, depth-1)
			}
		}
	case reflect.Array:
		for i := range v.Len() {
			fzFill(v.Index(i), r, depth-1)
		}
	case reflect.Slice:
		if depth <= 0 {
			return
		}
		c := 1 + r.n(5)
		s := reflect.MakeSlice(v.Type(), c, c)
		for i := range c {
			fzFill(s.Index(i), r, depth-1)
		}
		v.Set(s.Slice(0, r.n(c+1)))
	case reflect.Map:
		if depth <= 0 {
			return
		}
		m := reflect.MakeMap(v.Type())
		for _, k := range []string{"a", "old"} {
			key := reflect.New(v.Type().Key()).Elem()
			if key.Kind() == reflect.String {
				key.SetString(k)
			} else {
				key.SetInt(int64(len(k)))
			}
			val := reflect.New(v.Type().Elem()).Elem()
			fzFill(val, r, depth-1)
			m.SetMapIndex(key, val)
		}
		v.Set(m)
	case reflect.Interface:
		fzFillIface(v, r)
	}
}

// fzAnyPointers reports a prefill that puts pointers into any slots.
func fzAnyPointers(prefill []byte) bool { return len(prefill) > 0 && prefill[0]&0x80 != 0 }

func fzFillIface(v reflect.Value, r *fzRand) {
	switch v.Type() {
	case reflect.TypeFor[json.Unmarshaler]():
		v.Set(reflect.ValueOf(new(fzHook)))
		return
	case reflect.TypeFor[encoding.TextUnmarshaler]():
		v.Set(reflect.ValueOf(new(fzText)))
		return
	case reflect.TypeFor[error]():
		if r.n(2) == 1 {
			v.Set(reflect.ValueOf(&fzErrDst{A: 7}))
		}
		return
	}
	var x any
	kinds := 4
	if fzAnyPointers(r.b) {
		kinds = 6
	}
	switch r.n(kinds) {
	case 0:
		x = map[string]any{"old": 1.5, "a": "old"}
	case 1:
		x = []any{"old", 1.5}
	case 2:
		x = "old"
	case 3:
		x = fzLeaf{A: 7}
	case 4:
		x = &fzLeaf{A: 7, S: "old"}
	case 5:
		n := 7
		x = &n
	}
	v.Set(reflect.ValueOf(x))
}

// fzErrDst is a pointer destination behind a non-empty interface.
type fzErrDst struct {
	A int `json:"a"`
}

func (*fzErrDst) Error() string { return "fzErrDst" }
