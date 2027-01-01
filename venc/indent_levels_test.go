package venc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/velox-io/json/native/encvm"
	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vopt"
)

type (
	lvlHook    struct{ V int }
	lvlPtrHook struct{ V int }
	lvlText    struct{ V int }
	lvlLeaf    struct {
		X int
		S string
	}
	lvlKids struct {
		N    int
		Kids []lvlKids
	}
	lvlInline struct {
		A struct {
			B struct{ C struct{ Next *lvlInline } }
		}
	}
	lvlStream struct {
		N int
		S stream.Stream[lvlLeaf]
		T stream.Stream[any]
	}
	lvlHost struct {
		V any `json:",embed" vjson:"variant=type"`
		Z int
	}
)

func (lvlHook) MarshalJSON() ([]byte, error)     { return []byte(`"hook"`), nil }
func (*lvlPtrHook) MarshalJSON() ([]byte, error) { return []byte(`"ptrhook"`), nil }
func (lvlText) MarshalText() ([]byte, error)     { return []byte("text"), nil }

// inlineStructs nests a leaf in n structs that open no native frame.
func inlineStructs(n int, leaf any) any {
	v := reflect.ValueOf(leaf)
	for range n {
		w := reflect.New(reflect.StructOf([]reflect.StructField{{Name: "F", Type: v.Type()}})).Elem()
		w.Field(0).Set(v)
		v = w
	}
	return v.Interface()
}

func lvlKidsOf(n int) lvlKids {
	v := lvlKids{N: n}
	for i := range n {
		v = lvlKids{N: i, Kids: []lvlKids{v, {}}}
	}
	return v
}

func lvlInlineOf(n int) *lvlInline {
	v := &lvlInline{}
	for range n {
		w := &lvlInline{}
		w.A.B.C.Next = v
		v = w
	}
	return v
}

func lvlStreamOf() (*lvlStream, any) {
	s := &lvlStream{N: 1}
	s.S.OnWrite(func(sink stream.Sink[lvlLeaf]) error {
		return sink.Encode(&lvlLeaf{1, "a"})
	})
	elems := []any{lvlLeaf{2, "b"}, []any{lvlLeaf{3, "c"}}, map[string]any{"k": &lvlLeaf{4, "d"}}}
	s.T.OnWrite(func(sink stream.Sink[any]) error {
		for i := range elems {
			if err := sink.Encode(&elems[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return s, struct {
		N int
		S []lvlLeaf
		T []any
	}{1, []lvlLeaf{{1, "a"}}, elems}
}

type levelCase struct {
	name  string
	value any
	std   any // what encoding/json encodes instead, for the types only we know
	// inGo marks a plan that yields for its containers, so that Go writes lines
	// IndentRise does not count.
	inGo bool
}

func levelCases(t *testing.T) []levelCase {
	t.Helper()
	hook, leaf, text := &lvlHook{1}, &lvlLeaf{1, "p"}, lvlText{1}
	streams, streamsStd := lvlStreamOf()
	const tapeSrc = `{"a":[1,{"b":[]}],"c":"d"}`
	tape := parseValue(t, tapeSrc)
	wideCase := inlineStructs(maxSwitchGain+3, 1)
	return []levelCase{
		{name: "struct", value: lvlLeaf{1, "x"}},
		{name: "structAny", value: nestBox{lvlLeaf{1, "x"}}},
		{name: "structAnyDeep", value: nestBox{[]any{nestBox{map[string]any{"k": nestBox{[]int{1}}}}}}},
		{name: "map", value: map[string]lvlLeaf{"k": {1, "x"}}},
		{name: "mapStrStr", value: map[string]string{"k": "v"}},
		{name: "mapStrInt", value: struct{ M map[string]int }{map[string]int{"k": 1}}},
		{name: "mapAny", value: map[string]any{"k": map[string]any{"l": lvlLeaf{1, "x"}}}},
		{name: "mapIntKey", value: map[int][]string{1: {"a", "b"}}, inGo: true},
		{name: "slice", value: [][]lvlLeaf{{{1, "x"}, {2, "y"}}, {}, nil}},
		{name: "sliceSeq", value: struct {
			F []float64
			S []string
			I [2]int64
		}{[]float64{1.5, 2}, []string{"a"}, [2]int64{1, 2}}},
		{name: "array", value: [2]lvlLeaf{{1, "x"}, {2, "y"}}},
		{name: "pointer", value: struct{ P, Q **lvlLeaf }{P: &leaf}},
		{name: "hooks", value: struct {
			H lvlHook
			P *lvlHook
			L []*lvlHook
			M map[string]*lvlHook
			A any
			X lvlText
			T time.Time
		}{*hook, hook, []*lvlHook{hook, hook}, map[string]*lvlHook{"k": hook}, hook, text, time.Unix(0, 0).UTC()}},
		{name: "ptrHook", value: []lvlPtrHook{{1}, {2}}},
		{name: "recursive", value: lvlKidsOf(20)},
		{name: "recursiveInline", value: lvlInlineOf(25)},
		{name: "inlineStructs", value: inlineStructs(40, []int{1})},
		{name: "inlineStructsAny", value: inlineStructs(40, nestBox{lvlLeaf{1, "x"}})},
		{name: "anyOfInlineStructs", value: []any{inlineStructs(40, []int{1}), 1, inlineStructs(40, nestBox{1})}},
		{name: "stream", value: streams, std: streamsStd, inGo: true},
		{name: "value", value: struct{ V value.Value }{tape}, std: struct{ V json.RawMessage }{json.RawMessage(tapeSrc)}, inGo: true},
		{
			name: "variant", value: lvlHost{V: lvlLeaf{1, "x"}, Z: 2},
			std: struct {
				X int
				S string
				Z int
			}{1, "x", 2},
		},
		{
			name: "variantInlineStructs", value: lvlHost{V: wideCase, Z: 2},
			std: struct{ F, Z any }{reflect.ValueOf(wideCase).Field(0).Interface(), 2},
		},
	}
}

// checkIndented reports a byte that cannot come from the value before it
// compares: such a byte was read from outside the template.
func checkIndented(t *testing.T, what string, got, want []byte) {
	t.Helper()
	var known [256]bool
	for _, c := range want {
		known[c] = true
	}
	for i, c := range got {
		if !known[c] {
			t.Errorf("%s: foreign byte %q at %d of %d", what, c, i, len(got))
			return
		}
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: output differs, %d bytes, want %d\n%.300q\nwant\n%.300q", what, len(got), len(want), got, want)
	}
}

const foreign = '#'

// guardIndentTpl gives es a template followed by foreign bytes, so a line
// break that reads past the levels shows in the output.
func guardIndentTpl(es *encodeState) {
	es.buildIndentTpl(es.indentPrefix, es.indentString)
	n := len(es.indentTpl)
	guarded := bytes.Repeat([]byte{foreign}, n+(1<<16))
	copy(guarded, es.indentTpl)
	es.indentTpl = guarded[:n]
}

// encodeAtLevel encodes v as it would be encoded level containers deep.
func encodeAtLevel(v any, level int, prefix, indent string, bufCap int) ([]byte, error) {
	rv := reflect.New(reflect.TypeOf(v))
	rv.Elem().Set(reflect.ValueOf(v))
	es := acquireEncodeState()
	defer releaseEncodeState(es)
	es.applyOptions(vopt.Indent(prefix, indent))
	if es.useNativeVM {
		guardIndentTpl(es)
		defer func() { es.indentTpl = nil }()
	}
	if bufCap > 0 {
		es.buf = make([]byte, 0, bufCap)
	}
	es.indentDepth = level
	defer func() { es.indentDepth = 0 }()
	err := es.encodeTop(EncTypeInfoOf(rv.Type().Elem()), rv.UnsafePointer())
	return bytes.Clone(es.buf), err
}

// A run that starts at any level writes what encoding/json writes with the
// levels in its prefix. This reaches levels whose whole document would take
// gigabytes, past the range of VjExecCtx.IndentDepth too.
func TestMarshalIndent_EntryLevels(t *testing.T) {
	levels := []int{0, 1, 62, 63, 64, 65, 66, 100, 112, 113, 114, 127, 128, 129, 130, 1000}
	for l := indentTplLevels - 3; l <= indentTplLevels+1; l++ {
		levels = append(levels, l)
	}
	for _, c := range levelCases(t) {
		std := c.std
		if std == nil {
			std = c.value
		}
		check := func(level int, prefix, indent string, bufCap int) {
			t.Helper()
			want, err := json.MarshalIndent(std, prefix+strings.Repeat(indent, level), indent)
			if err != nil {
				t.Fatal(err)
			}
			got, err := encodeAtLevel(c.value, level, prefix, indent, bufCap)
			what := fmt.Sprintf("%s at level %d, prefix %d, indent %q, buffer %d", c.name, level, len(prefix), indent, bufCap)
			if err != nil {
				t.Errorf("%s: %v", what, err)
				return
			}
			checkIndented(t, what, got, want)
		}
		for _, indent := range []string{" ", "  ", "        ", "\t"} {
			for _, prefix := range []string{"", ">", strings.Repeat(">", 255)} {
				for _, level := range levels {
					check(level, prefix, indent, 0)
				}
				check(63, prefix, indent, 40) // resumes after a full window
				check(113, prefix, indent, 40)
			}
		}
		for _, level := range []int{5000, 32766, 32767, 32768, 33000, 65536} {
			check(level, "", " ", 0)
		}
	}
}

// Whole documents, through the public entries.
func TestMarshalIndent_DeepDocuments(t *testing.T) {
	leaf := &lvlLeaf{1, "x"}
	elems := map[string]any{
		"struct": nestBox{1}, "map": map[string]int{"k": 1}, "slice": []int{1, 2}, "pointer": leaf, "hook": lvlHook{1},
	}
	wraps := map[string]func(any) any{
		"slice": func(v any) any { return []any{v} },
		"map":   func(v any) any { return map[string]any{"k": v} },
	}
	check := func(name string, v any, prefix, indent string) {
		t.Helper()
		want, err := json.MarshalIndent(v, prefix, indent)
		if err != nil {
			t.Fatal(err)
		}
		got, err := MarshalIndent(v, prefix, indent)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		checkIndented(t, name, got, want)
		var out bytes.Buffer
		enc := NewEncoder(&out)
		enc.SetIndent(prefix, indent)
		if err := enc.Encode(&v); err != nil {
			t.Errorf("%s: Encoder: %v", name, err)
		}
		checkIndented(t, name+" Encoder", bytes.TrimSuffix(out.Bytes(), []byte("\n")), want)
	}
	for elemName, elem := range elems {
		for wrapName, wrap := range wraps {
			for _, n := range []int{1, 62, 63, 64, 65, 66, 100, 127, 128, 129, 130, 1000} {
				v := elem
				for range n {
					v = wrap(v)
				}
				name := fmt.Sprintf("%s in %d of %s", elemName, n, wrapName)
				check(name, v, "", " ")
				if n <= 130 {
					check(name, v, ">", "        ")
					check(name, v, strings.Repeat(">", 255), "\t")
				}
			}
		}
	}
	check("struct in 5000 slices", nestValue(5000, func(v any) any { return []any{v, nestBox{1}} }), "", " ")
}

// The deepest line a native run writes stays within the plan's IndentRise,
// also when the run ends because the frame stack is full.
func TestPlanIndentBoundsNativeRun(t *testing.T) {
	if !encvm.Available {
		t.Skip("native encoder not available")
	}
	deepest := func(out []byte) (levels int) {
		for line := range bytes.Lines(out) {
			levels = max(levels, len(line)-len(bytes.TrimLeft(line, "\t")))
		}
		return levels
	}
	run := func(name string, v any, inGo, wantErr bool) {
		t.Helper()
		bp := EncTypeInfoOf(reflect.TypeOf(v)).getBlueprint()
		level := indentTplLevels - bp.IndentRise // the last level that runs native
		if level < 0 {
			t.Fatalf("%s: rise %d never runs native", name, bp.IndentRise)
		}
		out, err := encodeAtLevel(v, level, "", "\t", 0)
		if (err != nil) != wantErr {
			t.Errorf("%s: error %v", name, err)
		}
		if bytes.IndexByte(out, foreign) >= 0 {
			t.Errorf("%s: read past the template", name)
		}
		if got := deepest(out) - level; !inGo && got > bp.IndentRise {
			t.Errorf("%s: a line %d levels above the entry, IndentRise is %d", name, got, bp.IndentRise)
		}
	}
	for _, c := range levelCases(t) {
		if bp := EncTypeInfoOf(reflect.TypeOf(c.value)).getBlueprint(); bp.IndentRise <= indentTplLevels {
			run(c.name, c.value, c.inGo, false)
		}
	}
	run("recursive past the stack", lvlKidsOf(200), false, true)
	run("recursiveInline past the stack", *lvlInlineOf(200), false, true)
	// Every frame opens as many levels as a cached plan may.
	v := any(1)
	for range 2 * VJ_MAX_STACK_DEPTH {
		v = inlineStructs(maxSwitchGain-1, nestBox{v})
	}
	run("interface switches past the stack", nestBox{v}, false, true)
}

// Documents of ordinary depth stay on the native VM.
func TestIndentKeepsNative(t *testing.T) {
	if !encvm.Available {
		t.Skip("native encoder not available")
	}
	es := acquireEncodeState()
	defer releaseEncodeState(es)
	es.applyOptions(vopt.Indent("", "  "))
	defer func() { es.indentDepth = 0 }()
	es.indentDepth = VJ_MAX_STACK_DEPTH
	for _, v := range []any{
		nestBox{}, lvlLeaf{}, lvlKids{}, lvlInline{}, lvlStream{}, []any{}, map[string]any{}, [][]int{}, resumeNode{}, indentCheckDoc{},
	} {
		if bp := EncTypeInfoOf(reflect.TypeOf(v)).getBlueprint(); !es.runsNative(bp) {
			t.Errorf("%T: rise %d leaves the native VM at level %d", v, bp.IndentRise, es.indentDepth)
		}
	}
	if es.indentDepth = 1 << 15; es.runsNative(EncTypeInfoOf(reflect.TypeFor[nestBox]()).getBlueprint()) {
		t.Error("runs native past the template")
	}
	var ctx VjExecCtx
	if max := 1<<(8*unsafe.Sizeof(ctx.IndentDepth)-1) - 1; indentTplLevels > max {
		t.Errorf("template of %d levels, IndentDepth holds %d", indentTplLevels, max)
	}
}
