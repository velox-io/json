package venc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/stream"
)

type (
	nestBox     struct{ A any }
	nestIface   interface{ nested() }
	nestIfaces  []nestIface
	nestNode    struct{ Next *nestNode }
	nestAnyNode struct {
		Next *nestAnyNode `json:",omitempty"`
		Any  any          `json:",omitempty"`
	}
	nestHook struct{ V any }
)

func (nestIfaces) nested() {}

func (h nestHook) MarshalJSON() ([]byte, error) { return Marshal(h.V) }
func nestSlices(n int) any                      { return nestValue(n, func(v any) any { return []any{v} }) }

func nestValue(n int, wrap func(any) any) any {
	var v any = 1.0
	for range n {
		v = wrap(v)
	}
	return v
}

// encodeEntries are the ways into the encoder; each returns its output without
// the Encoder's newline.
var encodeEntries = []struct {
	name string
	run  func(v any) ([]byte, error)
}{
	{"Marshal", func(v any) ([]byte, error) { return Marshal(v) }},
	{"AppendMarshal", func(v any) ([]byte, error) { return AppendMarshal(nil, v) }},
	{"Encoder", func(v any) ([]byte, error) {
		var out bytes.Buffer
		err := NewEncoder(&out).Encode(v)
		return bytes.TrimSuffix(out.Bytes(), []byte("\n")), err
	}},
	{"EncodeValue", func(v any) ([]byte, error) {
		var out bytes.Buffer
		err := EncodeValue(NewEncoder(&out), v)
		return bytes.TrimSuffix(out.Bytes(), []byte("\n")), err
	}},
	{"InStruct", func(v any) ([]byte, error) {
		b, err := Marshal(&struct{ V any }{v})
		return bytes.TrimSuffix(bytes.TrimPrefix(b, []byte(`{"V":`)), []byte("}")), err
	}},
	{"InStream", func(v any) ([]byte, error) {
		b, err := Marshal(nestStream(v))
		return bytes.TrimSuffix(bytes.TrimPrefix(b, []byte("[")), []byte("]")), err
	}},
}

func nestStream(v any) *stream.Stream[any] {
	st := new(stream.Stream[any])
	st.OnWrite(func(sink stream.Sink[any]) error { return sink.Encode(&v) })
	return st
}

// cycleShape builds a value that contains itself. stdOverflows marks a shape
// encoding/json itself recurses through without end.
type cycleShape struct {
	make         func() any
	stdOverflows bool
}

var cycles = map[string]cycleShape{
	"slice":        {make: func() any { s := make([]any, 1); s[0] = s; return s }},
	"map":          {make: func() any { m := map[string]any{}; m["m"] = m; return m }},
	"sliceMap":     {make: func() any { m := map[string]any{}; m["m"] = []any{1, m}; return m }},
	"typedMap":     {make: func() any { m := map[int]any{}; m[1] = m; return m }},
	"mapOfSlices":  {make: func() any { a := make([]any, 1); a[0] = map[string][]any{"a": a}; return a }},
	"struct":       {make: func() any { s := make([]any, 1); s[0] = nestBox{s}; return s }},
	"structPtr":    {make: func() any { b := &nestBox{}; b.A = b; return b }},
	"structFields": {make: func() any { n := &nestAnyNode{}; n.Next = &nestAnyNode{Any: []any{n}}; return n }},
	"node":         {make: func() any { n := &nestNode{}; n.Next = n; return n }},
	"iface":        {make: func() any { s := make(nestIfaces, 1); s[0] = s; return s }},
	"anyPtr":       {make: func() any { var x any; x = &x; return x }, stdOverflows: true},
}

func TestMarshal_Cycle(t *testing.T) { testCycles(t, cycles) }

// testCycles runs every shape in a child process: a missed cycle ends the
// process, which would hide the other results.
func testCycles(t *testing.T, shapes map[string]cycleShape) {
	if shape := os.Getenv("VENC_CYCLE_SHAPE"); shape != "" {
		runCycle(t, shapes[shape])
		return
	}
	for shape := range shapes {
		t.Run(shape, func(t *testing.T) {
			parent, _, _ := strings.Cut(t.Name(), "/")
			cmd := exec.Command(os.Args[0], "-test.run=^"+parent+"$")
			cmd.Env = append(os.Environ(), "VENC_CYCLE_SHAPE="+shape)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out[:min(len(out), 2000)])
			}
		})
	}
}

func runCycle(t *testing.T, c cycleShape) {
	if !c.stdOverflows {
		if _, err := json.Marshal(c.make()); err == nil {
			t.Fatal("encoding/json accepts the value")
		}
	}
	entries := encodeEntries[:len(encodeEntries):len(encodeEntries)]
	entries = append(entries, struct {
		name string
		run  func(v any) ([]byte, error)
	}{"MarshalIndent", func(v any) ([]byte, error) { return MarshalIndent(v, ">", "\t") }})
	for _, e := range entries {
		v := c.make()
		_, err := e.run(v)
		if err == nil {
			t.Errorf("%s: no error", e.name)
			continue
		}
		var cycle *json.UnsupportedValueError
		if !errors.As(err, &cycle) && !strings.Contains(err.Error(), "nesting depth exceeds limit") {
			t.Errorf("%s: unexpected error %v", e.name, err)
		}
		// A failed encode must leave nothing behind for the next one.
		if b, err := e.run([]any{map[string]any{"a": nestBox{1}}}); err != nil || string(b) != `[{"a":{"A":1}}]` && e.name != "MarshalIndent" {
			t.Errorf("%s: next encode: %s, %v", e.name, b, err)
		}
	}
}

func TestMarshal_CycleError(t *testing.T) {
	s := make([]any, 1)
	s[0] = s
	m := map[string]any{}
	m["m"] = m
	for _, v := range []any{s, m} {
		want := "encountered a cycle via " + reflect.TypeOf(v).String()
		_, err := Marshal(v)
		var cycle *UnsupportedValueError
		if !errors.As(err, &cycle) || cycle.Str != want {
			t.Errorf("%T: got error %v, want %q", v, err, want)
		}
	}
}

// Deep values without a cycle encode as encoding/json encodes them.
func TestMarshal_DeepAcyclic(t *testing.T) {
	shapes := map[string]func(n int) any{
		"slice":    nestSlices,
		"map":      func(n int) any { return nestValue(n, func(v any) any { return map[string]any{"k": v} }) },
		"typedMap": func(n int) any { return nestValue(n, func(v any) any { return map[int]any{1: v} }) },
		"anyPtr":   func(n int) any { return nestValue(n, func(v any) any { return &v }) },
	}
	testDeepAcyclic(t, shapes, false)
	// encoding/json stops at 10000 levels since go1.27, so compare the shape.
	for _, n := range []int{10000, 10001, maxNestDepth} {
		want := strings.Repeat("[", n) + "1" + strings.Repeat("]", n)
		if got, err := Marshal(nestSlices(n)); err != nil || string(got) != want {
			t.Errorf("%d levels: %v, output equal: %v", n, err, string(got) == want)
		}
	}
}

// testDeepAcyclic compares deep values with encoding/json. Unless everyEntry is
// set, it leaves out the entries that start in a compiled plan.
func testDeepAcyclic(t *testing.T, shapes map[string]func(int) any, everyEntry bool) {
	t.Helper()
	for name, shape := range shapes {
		for _, n := range []int{1, 63, 64, 65, 999, 1000, 1001, 9990} {
			v := shape(n)
			want, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("%s/%d: encoding/json: %v", name, n, err)
			}
			for _, e := range encodeEntries {
				if !everyEntry && (e.name == "InStruct" || e.name == "Encoder") {
					continue // starts in a compiled plan, whose own limit is 64 levels
				}
				got, err := e.run(v)
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s/%d/%s: %v, output equal: %v", name, n, e.name, err, bytes.Equal(got, want))
				}
			}
		}
	}
}

// The deepest frames must fit a stack of 256 MB, a quarter of the runtime's
// limit, and nesting past the limit must be an error.
func TestMarshal_DepthLimit(t *testing.T) {
	wraps := map[string]func(any) any{
		"slice":    func(v any) any { return []any{v} },
		"map":      func(v any) any { return map[string]any{"k": v} },
		"typedMap": func(v any) any { return map[int]any{1: v} },
		"struct":   func(v any) any { return nestBox{v} },
		"array":    func(v any) any { return [2]any{1, v} },
		"stream":   func(v any) any { return nestStream(v) },
	}
	if os.Getenv("VENC_DEPTH_LIMIT") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMarshal_DepthLimit$")
		cmd.Env = append(os.Environ(), "VENC_DEPTH_LIMIT=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out[:min(len(out), 2000)])
		}
		return
	}
	// The race detector enlarges the frames; there the runtime's limit applies.
	if unsafe.Sizeof(poolGuard{}) == 0 {
		debug.SetMaxStack(300 << 20) // stacks grow by doubling
	}
	for name, wrap := range wraps {
		v := nestValue(maxNestDepth+2, wrap) // the outermost run is not counted
		if _, err := Marshal(v); err == nil || !strings.Contains(err.Error(), "nesting depth exceeds limit") {
			t.Errorf("%s: got error %v", name, err)
		}
		if err := NewEncoder(io.Discard).Encode(v); err == nil {
			t.Errorf("%s: Encoder: no error", name)
		}
	}
}

// Wide values reuse levels: siblings and shared containers are not cycles.
func TestMarshal_SharedValuesAreNotCycles(t *testing.T) {
	leaf := []any{"x"}
	m := map[string]any{"a": leaf, "b": leaf}
	row := []any{m, m, leaf, leaf, &leaf, &leaf, map[int]any{1: m}, map[int]any{1: m}}
	v := any(row)
	for range 1200 {
		v = []any{v}
	}
	got, err := Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(got), `"x"`) != 12 || !json.Valid(got) {
		t.Fatalf("unexpected output %.200s", got)
	}
}

// A stream whose producer emits the stream again nests without end too.
func TestMarshal_StreamCycle(t *testing.T) {
	var self any
	st := new(stream.Stream[any])
	st.OnWrite(func(sink stream.Sink[any]) error { return sink.Encode(&self) })
	for _, v := range []any{st, *st} {
		self = v
		if _, err := Marshal(v); err == nil {
			t.Errorf("%T: no error", v)
		}
	}
}

// A producer may recover a hook's panic and carry on; the levels the panic
// skipped must not count against the rest of the encode.
func TestMarshal_RecoveredPanicKeepsCount(t *testing.T) {
	bad := any([]any{[]any{panicHook{}}})
	st := new(stream.Stream[any])
	st.OnWrite(func(sink stream.Sink[any]) error {
		defer func() { _ = recover() }()
		return sink.Encode(&bad)
	})
	es := acquireEncodeState()
	defer releaseEncodeState(es)
	if err := EncTypeInfoOf(reflect.TypeOf(st)).Encode(es, reflect.ValueOf(&st).UnsafePointer()); err != nil {
		t.Fatal(err)
	}
	if es.nest != 0 || len(es.open) != 0 {
		t.Fatalf("nest %d, open %d after the encode", es.nest, len(es.open))
	}
}

type panicHook struct{}

func (panicHook) MarshalJSON() ([]byte, error) { panic("hook") }

// A hook that calls Marshal starts its own count.
func TestMarshal_HookStartsNewCount(t *testing.T) {
	inner := nestSlices(900)
	v := nestValue(900, func(v any) any { return []any{v} })
	outer := []any{v, nestHook{[]any{nestHook{inner}}}}
	want, err := json.Marshal(outer)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Marshal(any(outer)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%v, output equal: %v", err, bytes.Equal(got, want))
	}
}
