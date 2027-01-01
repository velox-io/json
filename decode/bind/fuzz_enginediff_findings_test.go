//go:build vj_enginediff

package bind

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/venc"
	"github.com/velox-io/json/vopt"
)

// Reproducers of the defects the FuzzEngineDiff targets found. One that skips
// is unfixed and listed in fzFindings; the others guard their fix.

// TestFuzzFindingsMatchTheirReproducer runs each pinned input through the
// targets' checks. The finding must be seen, and every difference must belong
// to a finding, so a fix or a matcher that drifts shows up here. Unlike the
// reproducers it always runs: when a fix lands, delete its row and matcher and
// the reproducer's skip.
func TestFuzzFindingsMatchTheirReproducer(t *testing.T) {
	needNativeForDiff(t)
	contiguous := (*fzCase).contiguous
	stream := func(sizes ...byte) func(*fzCase) {
		return func(c *fzCase) { c.stream(fzChunks{sizes: sizes, buf: 64}) }
	}
	for _, tc := range []struct {
		id, kind, in string
		run          func(*fzCase)
	}{
		{"HooksRunBeforeFailure", "map[string]text", `{"h":"x","t":{}}`, contiguous},
		{"MapKeyHookOrder", "hooks", `{"km":{"k":1},"h":1}`, contiguous},
		{"UnsettableEmbedPosition", "hiddenptr", `{"h":65536,"a":-129,"h":1E+2}`, contiguous},
		{"ScanFailureDestination", "hooks", `{"km":{"k":1},"a":1,"s":"x`, contiguous},
		{"StreamUnclosedStringPosition", "any", `[1 "a`, stream()},
		{"Base64ErrorOffset", "[]byte", `"a"`, contiguous},
		{"StreamErrorOffset", "[]int64", `1[2,3]`, stream()},
		{"FailedSliceLength", "[]hook", `[{`, contiguous},
		{"QuotedPointerAllocated", "quoted", `{"p":"\0"}`, contiguous},
		{"IfaceErrorOffset", "ifaces", `{"e":{"A":1}}`, stream(3, 8, 11)},
		{"DecoderRejectsAdjacentScalars", "any", `01`, stream()},
		{"MalformedTextValueClass", "map[string]text", `{"a":lx}`, contiguous},
		{"UnsignedNegativeZero", "[]uint64", `[-0]`, contiguous},
		{"EmptyArrayKeepsStaleElements", "tree", `{"kids":[{"val":1}],"kids":[],"kids":[{}]}`, contiguous},
		{"ShorterArrayClearsDroppedElements", "containers", `{"sl":[{"a":1},{"a":2}],"sl":[{}],"sl":[{},{}]}`, contiguous},
	} {
		c := &fzCase{k: fzKinds[fzKindNamed(tc.kind)], data: []byte(tc.in)}
		tc.run(c)
		if !slices.Contains(c.seen, tc.id) && fzStdLeg {
			t.Errorf("%s: not seen for %q, only %q", tc.id, tc.in, c.seen)
		}
		for _, f := range c.fails {
			t.Errorf("%s: %q also shows %s", tc.id, tc.in, f)
		}
	}
}

func fzNeedFindings(t *testing.T, why string) {
	t.Helper()
	needNativeForDiff(t)
	if os.Getenv("VJ_FUZZ_FINDINGS") != "1" {
		t.Skip("unfixed fuzz finding: " + why)
	}
}

func fzBoth[T any](in string, init func(*T), opts ...UnmarshalOption) (n, g *fzOutcome) {
	run := func(goCore bool) *fzOutcome {
		v := new(T)
		if init != nil {
			init(v)
		}
		return fzDecode(goCore, v, func(dst any) error { return Unmarshal([]byte(in), dst.(*T), opts...) })
	}
	return run(false), run(true)
}

// fzBothFeed decodes in through UnmarshalFeed, in the given chunk sizes or in
// one read.
func fzBothFeed[T any](in string, sizes ...byte) (n, g *fzOutcome) {
	run := func(goCore bool) *fzOutcome {
		return fzDecode(goCore, new(T), func(dst any) error {
			return fzParser(fzOf[T]("")).UnmarshalFeed(&fzChunkReader{data: []byte(in), sizes: sizes}, dst)
		})
	}
	return run(false), run(true)
}

// The view is what the next native decode overwrites with a write barrier. By
// then a collection may have freed the old arena, and shading it corrupts the
// heap: of 6 runs that decoded native, Go, native on 20000 Parsers during
// marking, 6 died with "found pointer to free object". Only vj_enginediff
// builds can switch engines, so production was never affected.
func TestFuzzFindingEngineSwitchStaleArena(t *testing.T) {
	needNativeForDiff(t)
	p := fzParser(fzOf[string](""))
	var s string
	for _, step := range []struct {
		goCore bool
		in     string
	}{{false, `"\n"`}, {true, `"` + strings.Repeat("x", 200) + `\n"`}} {
		if o := fzDecode(step.goCore, &s, func(dst any) error { return p.Unmarshal([]byte(step.in), dst) }); o.err != nil {
			t.Fatal(o.err)
		}
	}
	m := (*ndec.BindMachine)(unsafe.Pointer(unsafe.SliceData(p.machine)))
	if m.Alloc.StrArena != nil {
		t.Error("the machine still names the string arena the Go decode replaced")
	}
}

func fzWantSame(t *testing.T, in, an, bn string, a, b *fzOutcome) {
	t.Helper()
	if a.desc != b.desc || a.dump != b.dump || fmt.Sprint(a.calls) != fmt.Sprint(b.calls) {
		t.Errorf("%q\n %s: err=%s dst=%s calls=%v\n %s: err=%s dst=%s calls=%v",
			in, an, a.desc, a.dump, a.calls, bn, b.desc, b.dump, b.calls)
	}
}

// The second Decode used to read from inside the first value and return [1 2],
// which no value of the stream is. Decode documents that a mismatch that
// aborted mid-value sticks; encoding/json goes on with [6].
func TestFuzzFindingDecoderResumesInsideFailedValue(t *testing.T) {
	needNativeForDiff(t)
	type doc struct {
		A int
		L []int64
	}
	for _, tc := range []struct {
		in     string
		dst    func() any
		sticks bool
	}{
		{`[[1,2],3] [6]`, func() any { return new([]int64) }, true},
		{`{"a":[1,2]} {"a":6}`, func() any { return new(map[string]int64) }, true},
		{`1e999 6`, func() any { return new(any) }, true},
		{`{"A":"x","L":[[1,2]]} {"A":6}`, func() any { return new(doc) }, true},
		{`{"A":"x","L":[1,2]} {"A":6}`, func() any { return new(doc) }, false},
		{`{"a":1} 6`, func() any { return new(int64) }, false},
	} {
		for _, goCore := range []bool{false, true} {
			for _, sizes := range [][]byte{nil, {1}, {3}} {
				d := NewDecoder(&fzChunkReader{data: []byte(tc.in), sizes: sizes})
				first := fzDecode(goCore, tc.dst(), d.Decode)
				if !fzIsType(first.err) {
					t.Fatalf("%s goCore=%v sizes=%v: first Decode: %v", tc.in, goCore, sizes, first.err)
				}
				next := fzDecode(goCore, tc.dst(), d.Decode)
				if tc.sticks != (d.Err() != nil) || tc.sticks != (next.err != nil) {
					t.Errorf("%s goCore=%v sizes=%v: Decode after the failed value: %s %v, sticky %v",
						tc.in, goCore, sizes, next.dump, next.err, d.Err())
				}
			}
		}
	}
}

// Both report the same error, but native runs the hooks staged before it and
// the Go engine drops them. Which records a slice growth or a window edge
// flushed early decides the rest. encoding/json calls every hook ahead of a
// type error, and none for a malformed document.
func TestFuzzFindingHooksRunBeforeFailure(t *testing.T) {
	fzNeedFindings(t, "whether hooks staged before a failure run differs between the engines and input paths")
	for _, in := range []string{`{"h":"x","t":{}}`} {
		n, g := fzBoth[map[string]fzText](in, nil)
		fzWantSame(t, in, "native", "go", n, g)
	}
	const grown = `{"rs":[null,"",1,9,`
	n, g := fzBoth[fzRaws](grown, nil)
	fzWantSame(t, grown, "native", "go", n, g)
	const in = `1e` // the document fails; native invalidates the old Value
	n, g = fzBoth(in, func(v *value.Value) { fzFill(reflect.ValueOf(v).Elem(), &fzRand{}, 1) })
	fzWantSame(t, in, "native", "go", n, g)
	const cut = `[[],`
	n, g = fzBothFeed[[]fzHook](cut)
	fzWantSame(t, cut, "native feed", "go feed", n, g)
}

// drainMapSlotsOnAbort publishes the staged entries, and settleStaged, which
// runs once the walk ended, must not publish them again.
func TestFuzzFindingMapKeyHookRunsTwice(t *testing.T) {
	needNativeForDiff(t)
	for _, in := range []string{`{"km":{"k":1},"a":"x"}`, `{"a":"x","km":{"k":1,"l":2}}`} {
		n, g := fzBoth[fzHooks](in, nil)
		fzWantSame(t, in, "native", "go", n, g)
		n, g = fzBothFeed[fzHooks](in, 5)
		fzWantSame(t, in, "native feed", "go feed", fzPositionOnly(n), fzPositionOnly(g))
		if want := strings.Count(in, `"k":`) + strings.Count(in, `"l":`); len(n.calls) != want {
			t.Errorf("%s: %d key calls for %d keys: %v", in, len(n.calls), want, n.calls)
		}
	}
}

// encoding/json calls in document order: key, then hook.
func TestFuzzFindingMapKeyHookOrder(t *testing.T) {
	fzNeedFindings(t, "native runs value hooks before map key hooks, the Go engine the reverse, neither in document order")
	for _, in := range []string{`{"km":{"k":1},"h":1}`, `{"h":1,"km":{"k":1}}`} {
		n, g := fzBoth[fzHooks](in, nil)
		fzWantSame(t, in, "native", "go", n, g)
	}
}

// encoding/json reports a number at offset 5.
func TestFuzzFindingUnsettableEmbedPosition(t *testing.T) {
	fzNeedFindings(t, "native reports no position or value kind for a field behind an unexported embedded pointer")
	const in = `{"h":1,"a":2}`
	n, g := fzBoth[fzHiddenPtr](in, nil)
	fzWantSame(t, in, "native", "go", n, g)
}

// encoding/json validates first and leaves the destination alone, as native
// does; the Go engine scans only after its walk failed (gbind.Bind).
func TestFuzzFindingScanFailureDestination(t *testing.T) {
	fzNeedFindings(t, "the Go engine binds and runs key hooks before reporting an unclosed string or a strict scan failure")
	const in = `{"km":{"k":1},"a":1,"s":"x`
	n, g := fzBoth[fzHooks](in, nil)
	fzWantSame(t, in, "native", "go", n, g)
	const strict = "{\"a\":1,\"s\":\"\xff\"}"
	n, g = fzBoth[fzLeaf](strict, nil, vopt.AllowInvalidUTF8(false))
	fzWantSame(t, strict, "native", "go", n, g)
}

// The contiguous decode and the Go engine put both errors at the same offset.
func TestFuzzFindingStreamUnclosedStringPosition(t *testing.T) {
	fzNeedFindings(t, "a native stream reports another error for malformed input ahead of an unclosed string or at a stray backslash")
	for _, in := range []string{`1"`, `[1 "a`, `[1\"a"`} {
		n, g := fzBothFeed[any](in)
		fzWantSame(t, in, "native feed", "go feed", n, g)
	}
}

// The scanner withholds a scalar that touches the window's end, and the error
// then names the end, so the offset depends on the reader's chunks.
func TestFuzzFindingStreamErrorOffset(t *testing.T) {
	fzNeedFindings(t, "a native stream's error offset moves with the window's end")
	n, g := fzBothFeed[any](`[1 ""1`)
	fzWantSame(t, `[1 ""1`, "native feed", "go feed", n, g)
	n, g = fzBothFeed[[]int64](`1[2,3]`) // offset 3 for the mismatch at 1
	fzWantSame(t, `1[2,3]`, "native feed", "go feed", n, g)
	n, g = fzBothFeed[any](`{"":[]: `, 1)
	fzWantSame(t, `{"":[]: `, "native feed", "go feed", n, g)
}

// Callers test errors.Is(err, io.ErrUnexpectedEOF) to tell a truncated document
// from a malformed one. Every proper prefix of a document is truncated, on every
// input path, unless it is a document itself.
func fzWantTruncation[T any](t *testing.T, doc string) {
	t.Helper()
	want := func(leg, in string, o *fzOutcome) {
		t.Helper()
		if !errors.Is(o.err, io.ErrUnexpectedEOF) {
			t.Errorf("%T %s %q: %s, want the end of input", *new(T), leg, in, o.desc)
		}
	}
	for i := 1; i < len(doc); i++ {
		in := doc[:i]
		if json.Valid([]byte(in)) {
			continue
		}
		n, g := fzBoth[T](in, nil)
		want("native", in, n)
		want("go", in, g)
		for _, sizes := range [][]byte{nil, {1}, {5}} {
			n, g = fzBothFeed[T](in, sizes...)
			want("native feed", in, n)
			want("go feed", in, g)
			for _, goCore := range []bool{false, true} {
				d := NewDecoder(&fzChunkReader{data: []byte(in), sizes: sizes})
				want("Decoder", in, fzDecode(goCore, new(T), d.Decode))
			}
		}
	}
}

const fzTruncated = `{"a":[1,-2.5e+3,true,false,null,"s\\\u00e9",[],{}],"b":{"c":{"d":[ ]}, "e":0.5}}`

func TestFuzzFindingValueTruncationClass(t *testing.T) {
	needNativeForDiff(t)
	fzWantTruncation[value.Value](t, fzTruncated)
	fzWantTruncation[map[string]value.Value](t, fzTruncated)
	fzWantTruncation[fzValues](t, `{"v":`+fzTruncated+`,"vs":[1e5,null]}`)
	for i := 1; i < len(fzTruncated); i++ {
		if _, err := dom.Parse([]byte(fzTruncated[:i])); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("dom.Parse(%q): %v", fzTruncated[:i], err)
		}
	}
}

func TestFuzzFindingStreamTruncationClass(t *testing.T) {
	needNativeForDiff(t)
	fzWantTruncation[any](t, fzTruncated)
	fzWantTruncation[map[string]any](t, fzTruncated)
	fzWantTruncation[struct{}](t, fzTruncated)
	fzWantTruncation[json.RawMessage](t, fzTruncated)
	fzWantTruncation[struct {
		A []any          `json:"a"`
		B map[string]any `json:"b"`
	}](t, fzTruncated)
	fzWantTruncation[[]float64](t, `[1, -2.5e+3]`)
	// Malformed input is not truncated, wherever it ends.
	for _, in := range []string{
		`[tru]`, `[tru `, `{tru`, `{"a" tru`, `{"a":1 tru`, `[1 tru`, `[1 -`, `{-`, `{"a":trx`, `[01`, `[1.]`, `{"a":1]`, `tru `, `[-x`, `[}`,
	} {
		check := func(leg string, o *fzOutcome) {
			t.Helper()
			if o.err == nil || errors.Is(o.err, io.ErrUnexpectedEOF) {
				t.Errorf("%s %q: %v", leg, in, o.err)
			}
		}
		for _, sizes := range [][]byte{nil, {1}} {
			n, g := fzBothFeed[any](in, sizes...)
			check("native feed", n)
			check("go feed", g)
			n, g = fzBothFeed[value.Value](in, sizes...)
			check("native feed Value", n)
			check("go feed Value", g)
			n, g = fzBothFeed[struct{}](in, sizes...)
			check("native feed struct", n)
			check("go feed struct", g)
			d := NewDecoder(&fzChunkReader{data: []byte(in), sizes: sizes})
			check("go Decoder", fzDecode(true, new(any), d.Decode))
		}
		n, g := fzBoth[any](in, nil)
		check("native", n)
		check("go", g)
		if _, err := dom.Parse([]byte(in)); err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("dom.Parse(%q): %v", in, err)
		}
	}
}

// Trailing data fails the call after the value is bound. The maps it filled
// keep their entries, as on the contiguous path.
func TestFuzzFindingFeedTrailingDataDropsMaps(t *testing.T) {
	needNativeForDiff(t)
	for _, in := range []string{`{"p":1} 1`, `{"p":{"q":[{"r":1}]}} ]`} {
		n, g := fzBothFeed[map[string]any](in)
		fzWantSame(t, in, "native feed", "go feed", n, g)
		c, _ := fzBoth[map[string]any](in, nil)
		fzWantSame(t, in, "native contiguous", "native feed", c, n)
		if len(*n.dst.(*map[string]any)) != 1 {
			t.Errorf("%s: destination %s", in, n.dump)
		}
	}
}

// The length counts the element that failed in one engine and not in the other,
// and native leaves the header alone until the first element is accepted.
func TestFuzzFindingFailedSliceLength(t *testing.T) {
	fzNeedFindings(t, "the engines leave different slice lengths behind an element that failed")
	for _, in := range []string{`{"xx":["x"]}`, `{"xx":[`} {
		n, g := fzBoth(in, func(v *fzContainers) { v.XX = [][]int{{9, 9}} })
		fzWantSame(t, in, "native", "go", n, g)
	}
	n, g := fzBoth[[]fzHook](`[{`, nil)
	fzWantSame(t, `[{`, "native", "go", n, g)
}

// recordDocOffset has no document offset for an arena-backed body.
func TestFuzzFindingBase64ErrorOffset(t *testing.T) {
	fzNeedFindings(t, "the offset of a base64 error is lost under ZeroCopy(false)")
	const in = `"a"`
	an, ag := fzBoth[[]byte](in, nil)
	cn, cg := fzBoth[[]byte](in, nil, vopt.ZeroCopy(false))
	fzWantSame(t, in, "native aliased", "native copied", an, cn)
	fzWantSame(t, in, "go aliased", "go copied", ag, cg)
}

// The amd64 scanner folds bit 5 to classify operators, which takes the control
// bytes 0x0c and 0x1a for a comma and a colon, and the error names the token
// after the offending one. Both engines reject the document.
func TestFuzzFindingOperatorControlByteOffset(t *testing.T) {
	fzNeedFindings(t, "a control byte 0x0c or 0x1a outside a string moves the native error offset on amd64")
	for _, in := range []string{"[1 0\x0c", "[\"\"\x1a0"} {
		n, g := fzBoth[any](in, nil)
		fzWantSame(t, in, "native", "go", n, g)
	}
}

func fzWantStd[T any](t *testing.T, in string, init func(*T)) {
	t.Helper()
	std := new(T)
	if init != nil {
		init(std)
	}
	if err := json.Unmarshal([]byte(in), std); err != nil {
		t.Fatal(err)
	}
	n, g := fzBoth(in, init)
	for _, o := range []*fzOutcome{n, g} {
		if o.err != nil || o.dump != fzDump(std) {
			t.Errorf("%q\n velox: err=%s %s\n std:   %s", in, o.desc, o.dump, fzDump(std))
		}
	}
}

func TestFuzzFindingAnyPointerReplaced(t *testing.T) {
	fzNeedFindings(t, "a non-nil pointer held in an any is replaced instead of decoded into, unlike encoding/json")
	fzWantStd(t, `{"a":1}`, func(v *any) { *v = &fzLeaf{S: "old"} })
}

// tests/unmarshal_array_test.go keeps the capacity of a slice [] empties on
// purpose. The elements past its length then show through a later array.
// encoding/json starts from a new backing. Clearing the elements at [] instead
// would zero them for a caller who kept the slice from an earlier decode, whom
// neither decoder disturbs today, so the fix is a choice between the two.
func TestFuzzFindingEmptyArrayKeepsStaleElements(t *testing.T) {
	fzNeedFindings(t, "elements dropped by [] reappear in fields a later array leaves out")
	fzWantStd[fzTree](t, `{"kids":[{"val":1}],"kids":[],"kids":[{}]}`, nil)
}

// encoding/json appends over the old backing, so the third array shows a:2
// again. Velox zeroes what the second one cut off, but not what [] cuts off,
// the case above, where encoding/json starts from a new backing.
func TestFuzzFindingShorterArrayClearsDroppedElements(t *testing.T) {
	fzNeedFindings(t, "elements a shorter array dropped do not reappear in a later longer one, unlike encoding/json")
	fzWantStd[fzContainers](t, `{"sl":[{"a":1},{"a":2}],"sl":[{}],"sl":[{},{}]}`, nil)
}

// The integer forms of a tape hold no sign for zero, so -0 is a double there.
// It still binds to the integers a direct decode binds it to.
func TestFuzzFindingValueNegativeZero(t *testing.T) {
	needNativeForDiff(t)
	type dst struct {
		I   int
		I8  int8
		U   uint
		U64 uint64
		F   float64
		F32 float32
		Any any
	}
	const doc = `{"I":-0,"I8":-0,"U":-0,"U64":-0,"F":-0,"F32":-0,"Any":-0}`
	check := func(leg string, v value.Value) {
		t.Helper()
		e := v.Get("Any")
		f, fok := e.Float()
		i, iok := e.Int()
		u, uok := e.Uint()
		if !fok || f != 0 || !math.Signbit(f) || !iok || i != 0 || !uok || u != 0 {
			t.Errorf("%s: Float %v %v, Int %v %v, Uint %v %v", leg, f, fok, i, iok, u, uok)
		}
		if b, err := venc.Marshal(&v); err != nil || string(b) != doc || v.String() != doc {
			t.Errorf("%s: Marshal = %s, %v; String() = %s", leg, b, err, v.String())
		}
		for _, goCore := range []bool{false, true} {
			want := fzDecode(goCore, new(dst), func(d any) error { return Unmarshal([]byte(doc), d.(*dst)) })
			got := fzDecode(goCore, new(dst), func(d any) error { return UnmarshalValue(v, d) })
			fzWantSame(t, leg, "bytes", "Value", want, got)
			if want.err != nil {
				t.Errorf("goCore=%v: %v", goCore, want.err)
			}
		}
	}
	n, g := fzBoth[value.Value](doc, nil)
	check("native", *n.dst.(*value.Value))
	check("go", *g.dst.(*value.Value))
	v, err := dom.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	check("dom", v)
	// 0.0 stays a real no integer takes.
	for _, in := range []string{`-0.0`, `0.0`, `-0e0`, `0e1`} {
		if v, err = dom.Parse([]byte(in)); err != nil {
			t.Fatal(err)
		}
		for _, goCore := range []bool{false, true} {
			if o := fzDecode(goCore, new(int), func(d any) error { return UnmarshalValue(v, d) }); !fzIsType(o.err) {
				t.Errorf("%s into int, goCore=%v: %v", in, goCore, o.err)
			}
		}
	}
	for _, in := range []string{`-01`, `-0x`, `-00`} {
		if _, err = dom.Parse([]byte(in)); err == nil {
			t.Errorf("%s parsed", in)
		}
	}
}

// A number past the float64 range has no binary form and RFC 8259 no spelling
// for an infinity, so a Value keeps its text. Its accessors then answer as for
// 1e400: not a float64.
func TestFuzzFindingValueNumberOverflow(t *testing.T) {
	needNativeForDiff(t)
	for _, num := range []string{
		`8e308`, `-1.8e308`, `1.7976931348623159e308`, `179769313486231590000e289`, `0.18e309`, `1e400`,
	} {
		check := func(leg string, v value.Value) {
			t.Helper()
			if s := v.String(); s != num {
				t.Errorf("%s %s: String() = %s", leg, num, s)
			}
			if b, err := venc.Marshal(&v); err != nil || string(b) != num {
				t.Errorf("%s %s: Marshal = %.40s, %v", leg, num, b, err)
			}
			if f, ok := v.Float(); ok {
				t.Errorf("%s %s: Float() = %v, true", leg, num, f)
			}
			for _, goCore := range []bool{false, true} {
				var f float64
				if o := fzDecode(goCore, &f, func(dst any) error { return UnmarshalValue(v, dst) }); !fzIsType(o.err) {
					t.Errorf("%s %s goCore=%v: UnmarshalValue into float64: %v", leg, num, goCore, o.err)
				}
			}
		}
		n, g := fzBoth[value.Value](num, nil)
		for leg, o := range map[string]*fzOutcome{"native": n, "go": g} {
			if o.err != nil {
				t.Errorf("%s %s: %v", leg, num, o.err)
				continue
			}
			check(leg, *o.dst.(*value.Value))
		}
		v, err := dom.Parse([]byte("[" + num + "]"))
		if err != nil {
			t.Fatal(err)
		}
		check("dom", v.Index(0))
	}
	// The largest float64 stays one.
	n, g := fzBoth[value.Value](`1.7976931348623157e308`, nil)
	for _, o := range []*fzOutcome{n, g} {
		if f, ok := o.dst.(*value.Value).Float(); !ok || f != math.MaxFloat64 {
			t.Errorf("largest float64: %v %v", f, ok)
		}
	}
}

// A reader may return 0, nil or white space alone between the braces of an empty
// object. The refill then adds no token, and the '}' must still close the map.
func TestFuzzFindingStreamRejectsEmptyObject(t *testing.T) {
	needNativeForDiff(t)
	type doc struct {
		M map[string]map[string]int
		A []any
	}
	splits := [][]byte{{1}, {0, 1}, {2, 1}, {1, 3, 0}, {3}}
	for _, sizes := range splits {
		for _, in := range []string{`{ }`, `{}`, "{ \n\t }", `{ "a":{   } }`, `{ ,}`, `{ 1}`, `{ "a":1, }`} {
			n, g := fzBothFeed[any](in, sizes...)
			fzWantSame(t, in, "native feed", "go feed", fzPositionOnly(n), fzPositionOnly(g))
			n, g = fzBothFeed[map[string]map[string]any](in, sizes...)
			fzWantSame(t, in, "native feed", "go feed", fzPositionOnly(n), fzPositionOnly(g))
		}
		const nested = `{ "M" : { "x" : {  } , "y" : { } } , "A" : [ {  } , { } ] }`
		n, g := fzBothFeed[doc](nested, sizes...)
		fzWantSame(t, nested, "native feed", "go feed", n, g)
		if n.err != nil {
			t.Errorf("sizes %v: %v", sizes, n.err)
		}
		d := NewDecoder(&fzChunkReader{data: []byte("{ } 1"), sizes: sizes})
		for i := range 2 {
			var v any
			if o := fzDecode(false, &v, d.Decode); o.err != nil {
				t.Errorf("sizes %v: Decode %d of \"{ } 1\": %v", sizes, i, o.err)
			}
		}
	}
}

// A string bound to []byte stages a record that decodes later. A null or array
// under the same key must not be overwritten by it, nor may the elements a
// shorter fixed array drops come back.
func TestFuzzFindingBase64OverridesLaterDuplicate(t *testing.T) {
	needNativeForDiff(t)
	type inner struct{ By []byte }
	type doc struct {
		By []byte
		P  *[]byte
		S  [][]byte
		A  [2][]byte
		R  [2]json.RawMessage
		N  [2]inner
		L  []inner
		M  map[string]inner
	}
	for _, in := range []string{
		`{"By":"aGk=","By":null}`, `{"By":"aGk=","By":[1,2]}`, `{"By":"aGk=","By":[]}`,
		`{"By":"aGk=","By":null,"By":"aGk="}`, `{"By":[1],"By":"aGk="}`, `{"P":"aGk=","P":[1]}`,
		`{"S":["aGk="],"S":[null]}`, `{"S":["aGk=","aGk="],"S":["aGk=",[3]]}`,
		`{"A":["aGk=","aGk="],"A":["eW8="]}`, `{"A":["aGk=","aGk="],"A":[null,"eW8="]}`, `{"A":["aGk=","aGk="],"A":[]}`,
		`{"R":[1,2],"R":[3]}`, `{"R":[1,2],"R":[]}`,
		`{"N":[{"By":"aGk="},{"By":"aGk="}],"N":[{"By":null}]}`, `{"L":[{"By":"aGk="}],"L":[{"By":null}]}`,
		`{"M":{"a":{"By":"aGk=","By":null},"b":{"By":"aGk="}}}`,
	} {
		fzWantStd[doc](t, in, nil)
		for _, sizes := range [][]byte{{1}, {7}} {
			n, g := fzBothFeed[doc](in, sizes...)
			fzWantSame(t, in, "native feed", "go feed", n, g)
			c, _ := fzBoth[doc](in, nil, vopt.ZeroCopy(false))
			fzWantSame(t, in, "native", "native feed", c, n)
		}
	}
	// The replaced string still has to be base64.
	for _, in := range []string{`{"By":"a","By":null}`, `{"By":"a","By":[1]}`} {
		n, g := fzBoth[doc](in, nil)
		fzWantSame(t, in, "native", "go", n, g)
		if !fzIsType(n.err) || json.Unmarshal([]byte(in), new(doc)) == nil {
			t.Errorf("%s: %v", in, n.err)
		}
	}
}

func TestFuzzFindingQuotedPointerAllocated(t *testing.T) {
	fzNeedFindings(t, "native sets a nil ,string pointer to a new zero before it rejects the quoted text, the Go engine leaves it nil")
	const in = `{"p":"\0"}`
	n, g := fzBoth[fzQuoted](in, nil)
	fzWantSame(t, in, "native", "go", n, g)
}

// recordDocOffset finds no document offset for a value that a window edge
// moved to the raw scratch.
func TestFuzzFindingIfaceErrorOffset(t *testing.T) {
	fzNeedFindings(t, "native streams report offset 0 for a value a non-empty interface cannot hold")
	const in = `{"e":{"A":1}}`
	n, g := fzBothFeed[fzIfaces](in, 3, 8, 11) // the value crosses a window edge
	fzWantSame(t, in, "native feed", "go feed", fzPositionOnly(n), fzPositionOnly(g))
}

// encoding/json yields 0, then 1. Both engines want a delimiter after a number
// or literal; strings and containers need none: "a""b" and [1][2] are streams.
func TestFuzzFindingDecoderRejectsAdjacentScalars(t *testing.T) {
	fzNeedFindings(t, "Decoder rejects a number or literal the next token touches, which encoding/json reads as two values")
	for _, in := range []string{`01`, `1"a"`, `true1`} {
		for _, goCore := range []bool{false, true} {
			d := NewDecoder(strings.NewReader(in))
			std := json.NewDecoder(strings.NewReader(in))
			for range 2 {
				var v, w any
				o := fzDecode(goCore, &v, d.Decode)
				if err := std.Decode(&w); (err == nil) != (o.err == nil) || !reflect.DeepEqual(v, w) {
					t.Errorf("%q goCore=%v: velox %v %v, std %v %v", in, goCore, v, o.err, w, err)
				}
			}
		}
	}
}

// A field of any other type reports the syntax error, or the end of input.
func TestFuzzFindingMalformedTextValueClass(t *testing.T) {
	fzNeedFindings(t, "a malformed or missing token at a TextUnmarshaler is an UnmarshalTypeError, not a syntax error")
	for _, in := range []string{`{"a":lx}`, `{"a":`} {
		n, g := fzBoth[map[string]fzText](in, nil)
		for _, o := range []*fzOutcome{n, g} {
			if fzIsType(o.err) {
				t.Errorf("%q: %s", in, o.desc)
			}
		}
	}
}

// internal/gbind/scalar.go states the choice; no document or test covers it.
func TestFuzzFindingUnsignedNegativeZero(t *testing.T) {
	fzNeedFindings(t, "-0 binds to unsigned integers, which encoding/json rejects")
	n, g := fzBoth[[]uint64](`[-0]`, nil)
	for _, o := range []*fzOutcome{n, g} {
		if o.err == nil {
			t.Errorf("accepted: %s", o.dump)
		}
	}
}

// The lax scan accepts a raw control byte in a string, which RFC 8259 section 7
// lets no encoder write. A Value writes it as an escape, as a string field does.
func TestFuzzFindingValueControlBytes(t *testing.T) {
	needNativeForDiff(t)
	for n := range 70 {
		for _, at := range []int{0, n / 2, n} {
			for _, ctl := range []byte{0, 1, '\n', 0x1f} {
				body := strings.Repeat("\u00e9", at) + string(rune(ctl)) + strings.Repeat(" ", n-at)
				esc, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				in, want := `{"`+body+`":["`+body+`"]}`, `{`+string(esc)+`:[`+string(esc)+`]}`
				check := func(leg string, v value.Value) {
					t.Helper()
					b, err := venc.Marshal(&v)
					if err != nil || string(b) != want {
						t.Fatalf("%s %q: Marshal = %q, %v", leg, in, b, err)
					}
					if b, err = venc.Marshal(struct{ V value.Value }{v}, vopt.Indent("", " ")); err != nil || !json.Valid(b) {
						t.Fatalf("%s %q: indented Marshal = %q, %v", leg, in, b, err)
					}
					if s := v.String(); s != want {
						t.Fatalf("%s %q: String() = %q", leg, in, s)
					}
					e := v.Get(body)
					if e = e.Index(0); e.Type() != value.KindString {
						t.Fatalf("%s %q: key not found", leg, in)
					}
				}
				vn, vg := fzBoth[value.Value](in, nil)
				if vn.err != nil || vg.err != nil {
					t.Fatal(vn.err, vg.err)
				}
				check("native", *vn.dst.(*value.Value))
				check("go", *vg.dst.(*value.Value))
				for _, opts := range [][]dom.ParseOption{nil, {vopt.ZeroCopy(true)}} {
					v, err := dom.ParsePadded(dom.Pad([]byte(in)), opts...)
					if err != nil {
						t.Fatal(err)
					}
					check("dom", v)
				}
			}
		}
	}
}
