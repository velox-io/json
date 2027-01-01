package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/stream"
)

// verify reports whether a decoded result still equals its expected value.
// The expected value and the documents come from encoding/json and never share
// memory with Velox, so a mismatch is damage to the result.
type verify func() bool

func equal(got, want any) verify {
	return func() bool { return reflect.DeepEqual(got, want) }
}

// workload performs one operation: one or a few related Velox calls. It
// returns an error for a wrong outcome and a verify for the result it built.
type workload struct {
	name   string
	weight int // share of operations out of the sum of weights
	run    func(r *rand.Rand) (verify, error)
}

var workloads = []workload{
	{"struct", 20, runStruct},
	{"map_any", 14, runMapAny},
	{"recursive", 10, runRecursive},
	{"small_large", 1, runSmallLarge},
	{"malformed", 10, runMalformed},
	{"hooks", 10, runHooks},
	{"many_types", 12, runManyTypes},
	{"stream", 5, runStream},
	{"feed", 4, runFeed},
	{"value", 10, runValue},
	{"encode", 10, runEncode},
	{"variant", 10, runVariant},
	{"stream_tail", 4, runStreamTail},
	{"populated", 8, runPopulated},
	{"invalid", 6, runInvalid},
	{"promoted", 6, runPromoted},
	{"deep", 3, runDeep},
	{"deepcopy", 5, runDeepCopy},
	{"map_cycle", 8, runMapCycle},
	{"unbound_value", 8, runUnboundValue},
}

type inner struct {
	X, Y  int
	Label string
}

type record struct {
	ID    uint64
	Name  string
	Note  string
	Score float64
	OK    bool
	Tags  []string
	Nums  []int64
	Sub   inner
	Ptr   *inner
	Attr  map[string]string
	List  []inner
}

func text(r *rand.Rand) string { return fmt.Sprintf("%016x", r.Uint64()) }

// escaped yields text whose JSON form carries escapes, so the decoder has to
// build it in an arena and cannot alias the input.
func escaped(r *rand.Rand) string { return "a\n<\"é" + text(r) }

func newInner(r *rand.Rand) inner {
	return inner{X: r.IntN(1000), Y: -r.IntN(1000), Label: text(r)}
}

func newRecord(r *rand.Rand, n int) record {
	in := newInner(r)
	rec := record{
		ID: r.Uint64(), Name: text(r), Note: escaped(r), Score: r.Float64(), OK: r.IntN(2) == 0,
		Sub: newInner(r), Ptr: &in, Attr: map[string]string{text(r): escaped(r), "k": text(r)},
	}
	for range n {
		rec.Tags = append(rec.Tags, text(r))
		rec.Nums = append(rec.Nums, r.Int64())
		rec.List = append(rec.List, newInner(r))
	}
	return rec
}

func encodeStd(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// decode runs one Unmarshal with ZeroCopy on, off or unset. After a copying
// decode it overwrites the input, so a result that aliases it shows damage.
func decode(r *rand.Rand, doc []byte, dst any) error {
	switch r.IntN(4) {
	case 0:
		return vjson.Unmarshal(doc, dst)
	case 1:
		return vjson.Unmarshal(doc, dst, vjson.ZeroCopy(true))
	case 2:
		return vjson.UnmarshalPadded(vjson.Pad(doc), dst, vjson.ZeroCopy(true))
	default:
		err := vjson.Unmarshal(doc, dst, vjson.ZeroCopy(false))
		scribble(doc)
		return err
	}
}

func scribble(b []byte) {
	for i := range b {
		b[i] = '#'
	}
}

func runStruct(r *rand.Rand) (verify, error) {
	want := newRecord(r, 1+r.IntN(6))
	got := new(record)
	if err := decode(r, encodeStd(want), got); err != nil {
		return nil, err
	}
	return equal(got, &want), nil
}

func newAny(r *rand.Rand, depth int) any {
	kind := r.IntN(8)
	if depth == 0 {
		kind = r.IntN(5)
	}
	switch kind {
	case 0:
		return nil
	case 1:
		return r.IntN(2) == 0
	case 2:
		return float64(r.IntN(1 << 30))
	case 3:
		return text(r)
	case 4:
		return escaped(r)
	case 5:
		list := make([]any, 1+r.IntN(4))
		for i := range list {
			list[i] = newAny(r, depth-1)
		}
		return list
	default:
		return newMap(r, depth-1)
	}
}

func newMap(r *rand.Rand, depth int) map[string]any {
	m := map[string]any{}
	// Up to 12 members cross the 8 entry limit of a single map group.
	for range 1 + r.IntN(12) {
		m[text(r)] = newAny(r, depth)
	}
	return m
}

func runMapAny(r *rand.Rand) (verify, error) {
	want := newMap(r, 2)
	if r.IntN(2) == 0 {
		var got any
		if err := decode(r, encodeStd(want), &got); err != nil {
			return nil, err
		}
		return equal(got, want), nil
	}
	var got map[string]any
	if err := decode(r, encodeStd(want), &got); err != nil {
		return nil, err
	}
	return equal(got, want), nil
}

type node struct {
	Name  string
	Next  *node            `json:",omitempty"`
	Kids  []node           `json:",omitempty"`
	Named map[string]*node `json:",omitempty"`
}

func newNode(r *rand.Rand, depth int) *node {
	n := &node{Name: text(r)}
	if depth == 0 {
		return n
	}
	if r.IntN(2) == 0 {
		n.Name = escaped(r)
	}
	n.Next = newNode(r, depth-1)
	for range r.IntN(3) {
		n.Kids = append(n.Kids, *newNode(r, depth/2))
	}
	if r.IntN(3) == 0 {
		n.Named = map[string]*node{text(r): newNode(r, depth/2)}
	}
	return n
}

func runRecursive(r *rand.Rand) (verify, error) {
	want := newNode(r, 1+r.IntN(5))
	got := new(node)
	if err := decode(r, encodeStd(want), got); err != nil {
		return nil, err
	}
	return equal(got, want), nil
}

// runSmallLarge follows a large document with a small one of the same type,
// so the small result comes out of buffers that the large one sized.
func runSmallLarge(r *rand.Rand) (verify, error) {
	wantLarge, wantSmall := newRecord(r, 500+r.IntN(1500)), newRecord(r, 1)
	large, small := new(record), new(record)
	if err := decode(r, encodeStd(wantLarge), large); err != nil {
		return nil, err
	}
	if err := decode(r, encodeStd(wantSmall), small); err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(large, &wantLarge) {
		return nil, errors.New("large result differs")
	}
	return equal(small, &wantSmall), nil
}

func runMalformed(r *rand.Rand) (verify, error) {
	want := newRecord(r, 1+r.IntN(4))
	doc := encodeStd(want)
	bad := bytes.Clone(doc)
	mustFail := true
	switch r.IntN(4) {
	case 0: // truncated
		bad = bad[:1+r.IntN(len(bad)-1)]
	case 1: // trailing garbage
		bad = append(bad, '}')
	case 2: // wrong type for a field
		bad = bytes.Replace(bad, []byte(`"Sub":{`), []byte(`"Sub":3,"Skip":{`), 1)
	default: // random damage, which may still be valid
		mustFail = false
		for range 1 + r.IntN(3) {
			bad[r.IntN(len(bad))] = byte(r.Uint32())
		}
	}
	for _, dst := range []any{new(record), new(any), new(vjson.Value)} {
		if _, typed := dst.(*record); !typed && json.Valid(bad) {
			continue
		}
		if err := vjson.Unmarshal(bad, dst); err == nil && mustFail {
			return nil, fmt.Errorf("accepted malformed input into %T: %q", dst, bad)
		}
	}
	// The parsers that failed have to serve the next call.
	got := new(record)
	if err := decode(r, doc, got); err != nil {
		return nil, fmt.Errorf("after malformed input: %w", err)
	}
	return equal(got, &want), nil
}

// hook decodes and encodes re-entrantly. Mode selects a failure. Encoding
// panics only for hookPanicEncode, so documents stay buildable.
type hook struct {
	Mode int
	Rec  inner
	More []hook
}

const (
	hookPlain = iota
	hookPanic
	hookError
	hookPanicEncode
)

type hookPanicValue struct{}

var errHook = errors.New("hook error")

type plainHook hook

func (h *hook) UnmarshalJSON(data []byte) error {
	if err := vjson.Unmarshal(data, (*plainHook)(h), vjson.ZeroCopy(false)); err != nil {
		return err
	}
	switch h.Mode {
	case hookPanic:
		panic(hookPanicValue{})
	case hookError:
		return errHook
	}
	return nil
}

func (h hook) MarshalJSON() ([]byte, error) {
	if h.Mode == hookPanicEncode {
		panic(hookPanicValue{})
	}
	return vjson.Marshal(plainHook(h))
}

type hooked struct {
	Before string
	One    hook
	Map    map[string]hook
	List   []hook
	After  record
}

func newHook(r *rand.Rand, depth int) hook {
	h := hook{Rec: newInner(r)}
	if depth > 0 {
		h.More = []hook{newHook(r, depth-1), newHook(r, depth-1)}
	}
	return h
}

// catchHook runs f and reports whether the hook sentinel escaped from it. Any
// other panic belongs to the library and continues.
func catchHook(f func() error) (panicked bool, err error) {
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(hookPanicValue); !ok {
				panic(v)
			}
			panicked = true
		}
	}()
	return false, f()
}

func runHooks(r *rand.Rand) (verify, error) {
	want := hooked{
		Before: escaped(r), One: newHook(r, 2), Map: map[string]hook{text(r): newHook(r, 1)},
		List: []hook{newHook(r, 0), newHook(r, 1), newHook(r, 0)}, After: newRecord(r, 1),
	}
	mode := r.IntN(4)
	want.List[1].More[r.IntN(2)].Mode = mode
	var doc []byte
	panicked, err := catchHook(func() (err error) { doc, err = vjson.Marshal(&want); return err })
	if err != nil || panicked != (mode == hookPanicEncode) {
		return nil, fmt.Errorf("encode with hook mode %d: panicked %v, error %v", mode, panicked, err)
	}
	if mode == hookPanicEncode {
		want.List[1] = hook{Rec: want.List[1].Rec}
		mode = hookPlain
		if doc, err = vjson.Marshal(&want); err != nil {
			return nil, err
		}
	}
	got := new(hooked)
	panicked, err = catchHook(func() error { return decode(r, doc, got) })
	if panicked != (mode == hookPanic) || errors.Is(err, errHook) != (mode == hookError) || (err != nil && mode != hookError) {
		return nil, fmt.Errorf("decode with hook mode %d: panicked %v, error %v", mode, panicked, err)
	}
	if mode == hookPlain {
		return equal(got, &want), nil
	}
	return nil, nil
}

// manyTypes are distinct root types. Their number is fixed, because Velox
// keeps a descriptor per type for the life of the process.
var manyTypes = func() []reflect.Type {
	fields := []reflect.Type{
		reflect.TypeFor[int32](), reflect.TypeFor[string](), reflect.TypeFor[[]string](),
		reflect.TypeFor[map[string]int](), reflect.TypeFor[*inner](), reflect.TypeFor[[]inner](),
		reflect.TypeFor[any](), reflect.TypeFor[float64](),
	}
	types := make([]reflect.Type, 96)
	for i := range types {
		var fs []reflect.StructField
		for bit, f := range fields {
			if (i+1)&(1<<bit) != 0 {
				fs = append(fs, reflect.StructField{Name: fmt.Sprintf("F%d", bit), Type: f})
			}
		}
		fs = append(fs, reflect.StructField{Name: "S", Type: reflect.TypeFor[string]()})
		types[i] = reflect.StructOf(fs)
	}
	return types
}()

func runManyTypes(r *rand.Rand) (verify, error) {
	t := manyTypes[r.IntN(len(manyTypes))]
	want := reflect.New(t)
	for i := range t.NumField() {
		var v any
		switch t.Field(i).Type {
		case reflect.TypeFor[int32]():
			v = r.Int32()
		case reflect.TypeFor[string]():
			v = escaped(r)
		case reflect.TypeFor[[]string]():
			v = []string{text(r), escaped(r)}
		case reflect.TypeFor[map[string]int]():
			v = map[string]int{text(r): r.IntN(100)}
		case reflect.TypeFor[*inner]():
			in := newInner(r)
			v = &in
		case reflect.TypeFor[[]inner]():
			v = []inner{newInner(r), newInner(r)}
		case reflect.TypeFor[any]():
			v = any(newMap(r, 1))
		case reflect.TypeFor[float64]():
			v = r.Float64()
		}
		want.Elem().Field(i).Set(reflect.ValueOf(v))
	}
	got := reflect.New(t).Interface()
	if err := decode(r, encodeStd(want.Interface()), got); err != nil {
		return nil, err
	}
	return equal(got, want.Interface()), nil
}

type streamed struct {
	Head  string
	Items vjson.Stream[record]
	Tail  string
}

func runStream(r *rand.Rand) (verify, error) {
	want := make([]record, r.IntN(200))
	for i := range want {
		want[i] = newRecord(r, 1)
	}
	head, tail := escaped(r), text(r)
	out := streamed{Head: head, Tail: tail}
	out.Items.OnWrite(func(sink stream.Sink[record]) error {
		for i := range want {
			if err := sink.Encode(&want[i]); err != nil {
				return err
			}
		}
		return nil
	})
	doc, err := vjson.Marshal(&out)
	if err != nil {
		return nil, err
	}

	// Stop early in some runs: by breaking, or with a handler error.
	stop, fail := len(want), false
	if len(want) > 0 && r.IntN(3) == 0 {
		stop, fail = r.IntN(len(want)), r.IntN(2) == 0
	}
	reuse := r.IntN(2) == 0
	var got []*record
	seen := 0
	in := new(streamed)
	in.Items.OnRead(func(s stream.Scope[record]) error {
		if reuse {
			s.AllowValueReuse()
		}
		for item := range s.Iter() {
			if seen == stop {
				if fail {
					return errHook
				}
				break
			}
			if itemErr := item.Decode(); itemErr != nil {
				return itemErr
			}
			if !reflect.DeepEqual(item.Target(), &want[seen]) {
				return fmt.Errorf("stream element %d differs", seen)
			}
			if !reuse {
				got = append(got, item.Target())
			}
			seen++
		}
		return nil
	})
	err = decode(r, doc, in)
	if fail {
		if !errors.Is(err, errHook) {
			return nil, fmt.Errorf("stream handler error lost: %v", err)
		}
	} else if err != nil {
		return nil, err
	} else if seen != stop || in.Head != head || in.Tail != tail {
		return nil, fmt.Errorf("stream saw %d of %d elements", seen, stop)
	}
	return func() bool {
		for i, g := range got {
			if !reflect.DeepEqual(g, &want[i]) {
				return false
			}
		}
		return true
	}, nil
}

// chunkReader hands out short reads, so values cross window edges.
type chunkReader struct {
	r    *rand.Rand
	data []byte
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.data[:min(1+c.r.IntN(2000), len(c.data))])
	c.data = c.data[n:]
	return n, nil
}

// runFeed decodes newline separated values, some malformed, through a window
// far smaller than the input.
func runFeed(r *rand.Rand) (verify, error) {
	want := make([]record, 1+r.IntN(30))
	var input []byte
	bad := make([]bool, len(want))
	for i := range want {
		want[i] = newRecord(r, r.IntN(8)+1)
		line := encodeStd(want[i])
		if r.IntN(8) == 0 {
			bad[i] = true
			line = append([]byte(`{"ID":"no",`), line[1:]...)
		}
		input = append(append(input, line...), '\n')
	}
	dec := vjson.NewDecoder(&chunkReader{r, input}, vjson.WithBufferSize(512+r.IntN(4096)),
		vjson.WithSkipErrors(func(error) bool { return true }))
	got := make([]record, len(want))
	for i := range want {
		if err := dec.Decode(&got[i]); (err != nil) != bad[i] {
			return nil, fmt.Errorf("feed value %d of %d, bad %v: %v", i, len(want), bad[i], err)
		}
	}
	if err := dec.Decode(new(record)); err != io.EOF {
		return nil, fmt.Errorf("feed end: %v", err)
	}
	return func() bool {
		for i := range want {
			if !bad[i] && !reflect.DeepEqual(got[i], want[i]) {
				return false
			}
		}
		return true
	}, nil
}

// navigate rebuilds a document through the accessors of a Value.
func navigate(v vjson.Value) any {
	switch v.Type() {
	case vjson.ValueBool:
		b, _ := v.Bool()
		return b
	case vjson.ValueNumber:
		f, _ := v.Float()
		return f
	case vjson.ValueString:
		s, _ := v.Str()
		return strings.Clone(s)
	case vjson.ValueArray:
		list := []any{}
		v.ForEachElem(func(_ int, e vjson.Value) bool { list = append(list, navigate(e)); return true })
		return list
	case vjson.ValueObject:
		m := map[string]any{}
		v.ForEachKey(func(k string, e vjson.Value) bool { m[strings.Clone(k)] = navigate(e); return true })
		return m
	}
	return nil
}

type withValue struct {
	ID   int
	Data vjson.Value
	Raw  json.RawMessage
}

func runValue(r *rand.Rand) (verify, error) {
	want := newMap(r, 2)
	doc := encodeStd(want)
	var v vjson.Value
	var err error
	switch r.IntN(4) {
	case 0:
		v, err = vjson.Parse(doc)
		scribble(doc)
	case 1:
		v, err = vjson.ParsePadded(vjson.Pad(doc), vjson.ZeroCopy(true))
	case 2:
		err = vjson.Unmarshal(doc, &v)
		scribble(doc)
	default:
		got := new(withValue)
		err = vjson.Unmarshal(fmt.Appendf(nil, `{"ID":7,"Data":%s,"Raw":%s}`, doc, doc), got)
		if err == nil && (got.ID != 7 || !bytes.Equal(got.Raw, doc)) {
			err = errors.New("fields around a Value differ")
		}
		v = got.Data
		if err == nil {
			var bound map[string]any
			if err = vjson.UnmarshalValue(v, &bound); err == nil && !reflect.DeepEqual(bound, want) {
				err = errors.New("UnmarshalValue result differs")
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return func() bool { return reflect.DeepEqual(navigate(v), any(want)) }, nil
}

func runEncode(r *rand.Rand) (verify, error) {
	want := newRecord(r, 1+r.IntN(20))
	if r.IntN(100) == 0 {
		want = newRecord(r, 1000)
	}
	var doc []byte
	var err error
	prefix := 0
	switch r.IntN(5) {
	case 0:
		doc, err = vjson.Marshal(&want)
	case 1:
		doc, err = vjson.Marshal(want, vjson.EscapeHTML(true), vjson.BufSize(256))
	case 2:
		doc, err = vjson.MarshalIndent(&want, "", "  ")
	case 3:
		prefix = 4
		doc, err = vjson.AppendMarshal([]byte("head"), any(&want))
	default:
		var buf bytes.Buffer
		err = vjson.NewEncoder(&buf).Encode(&want)
		doc = buf.Bytes()
	}
	if err != nil {
		return nil, err
	}
	return func() bool {
		body := doc[prefix:]
		var got record
		return string(doc[:prefix]) == "head"[:prefix] && vjson.Valid(body) &&
			json.Unmarshal(body, &got) == nil && reflect.DeepEqual(got, want)
	}, nil
}
