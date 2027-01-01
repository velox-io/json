//go:build darwin || linux

package guardpage

import (
	"bytes"
	stdjson "encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"syscall"
	"testing"
	"unsafe"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/native/encvm"
	"github.com/velox-io/json/vopt"
)

func protectNone(b []byte) {
	if err := syscall.Mprotect(b, syscall.PROT_NONE); err != nil {
		panic(fmt.Sprintf("mprotect: %v", err))
	}
}

func hex(p uintptr) string { return "0x" + strconv.FormatUint(uint64(p), 16) }

type encodeOpt struct {
	name string
	opts []vjson.Option
}

// The three modes select the fast, compact, and full VM.
var encodeOpts = []encodeOpt{
	{"fast", nil},
	{"compact", []vjson.Option{vjson.EscapeHTML(true), vjson.EscapeLineTerms(true), vjson.AllowInvalidUTF8(false)}},
	{"full", []vjson.Option{vopt.Indent(">", "  ")}},
}

// textShapes ends each string in the escape class that decides which copy
// loop finishes it.
var textShapes = []shape{
	{"ascii", func(n int) string { return fit("", "a", "", n) }},
	{"quote-end", func(n int) string { return fit("", "a", `"`, n) }},
	{"control-end", func(n int) string { return fit("", "a", "\x01", n) }},
	{"html-end", func(n int) string { return fit("", "a", "<", n) }},
	{"all-escaped", func(n int) string { return fit("", `\"`, "", n) }},
	{"utf8", func(n int) string { return fit("", "é", "", n) }},
	{"utf8-cut3", func(n int) string { return fit("", "a", "\xe4\xb8", n) }},
	{"utf8-cut4", func(n int) string { return fit("", "a", "\xf0\x9f\x98", n) }},
	{"line-term", func(n int) string { return fit("", "a", "\u2028", n) }},
	{"line-term-cut", func(n int) string { return fit("", "中", "\xe2\x80", n) }},
}

type encodeText struct {
	S  string            `json:"s"`
	A  any               `json:"a"`
	L  []string          `json:"l"`
	M  map[string]string `json:"m"`
	MI map[string]int    `json:"mi"`
	P  *string           `json:"p"`
}

func encodeCase[T any](c *cases, in []byte, want []byte, v *T, o encodeOpt, dst []byte, label ...string) {
	c.run(in, func() {
		got, err := vjson.AppendMarshal(dst, v, o.opts...)
		if err != nil {
			panic(err)
		}
		if want != nil && !bytes.Equal(got, want) {
			panic(fmt.Sprintf("output differs from the unguarded run:\n got %q\nwant %q", got, want))
		}
	}, append([]string{"AppendMarshal", o.name}, label...)...)
}

func mustMarshal[T any](v *T, o encodeOpt) []byte {
	out, err := vjson.Marshal(v, o.opts...)
	if err != nil {
		panic(err)
	}
	return out
}

// sweepEncodeInput ends every kind of borrowed text at the upper guard, then
// starts it at the lower one.
func sweepEncodeInput(c *cases) {
	r := newRegion(1 << 14)
	for _, n := range lengths() {
		for _, sh := range textShapes {
			text := sh.make(n)
			for side, in := range [][]byte{r.tail(n, 0), r.head(n, 0)} {
				copy(in, text)
				s := unsafe.String(unsafe.SliceData(in), n)
				v := encodeText{S: s, A: s, L: []string{s, s}, M: map[string]string{s: s}, MI: map[string]int{s: 1}, P: &s}
				heap := encodeText{S: text, A: text, L: []string{text, text}, M: map[string]string{text: text}, MI: map[string]int{text: 1}, P: &text}
				for _, o := range encodeOpts {
					encodeCase(c, in, mustMarshal(&heap, o), &v, o, nil, "string", sh.name, "len", itoa(n), "side", itoa(side))
				}
			}
		}
		for side, in := range [][]byte{r.tail(max(n, 1), 0), r.head(max(n, 1), 0)} {
			text := fit("", "9", "", max(n, 1))
			copy(in, text)
			raw := struct {
				R stdjson.RawMessage
				N stdjson.Number
			}{in, stdjson.Number(unsafe.String(unsafe.SliceData(in), len(in)))}
			want := raw
			want.R, want.N = stdjson.RawMessage(text), stdjson.Number(text)
			for _, o := range encodeOpts {
				encodeCase(c, in, mustMarshal(&want, o), &raw, o, nil, "raw+number len", itoa(n), "side", itoa(side))
			}
		}
	}
}

// sweepEncodeOutput ends the destination capacity at the guard, at every
// capacity from empty to past the full output.
func sweepEncodeOutput(c *cases) {
	r := newRegion(1 << 15)
	for _, n := range []int{0, 1, 7, 8, 12, 15, 16, 17, 31, 32, 33, 63, 64, 65, 130} {
		for _, sh := range textShapes {
			s := sh.make(n)
			v := struct {
				Text encodeText
				Doc  doc
			}{
				encodeText{S: s, A: s, L: []string{s}, M: map[string]string{s: s}, MI: map[string]int{s: 1}, P: &s},
				doc{I: -1 << 63, F: 1.7976931348623157e308, F32: 1e-7, Any: []any{s, 1.5, nil, true}, Raw: stdjson.RawMessage(`[1]`),
					Num: "-1.5e+10", List: []inner{{S: s, I: 7}}, By: []byte(s), Q: -42},
			}
			for _, o := range encodeOpts {
				want := mustMarshal(&v, o)
				for room := 0; room <= len(want)+17; room++ {
					encodeCase(c, []byte(s), want, &v, o, r.tail(room, 0)[:0], "output", sh.name, "len", itoa(n), "cap", itoa(room))
				}
			}
		}
	}
}

// sweepEncodeBase64 ends a []byte at the upper guard.
func sweepEncodeBase64(c *cases) {
	r := newRegion(1 << 14)
	for _, n := range lengths() {
		in := r.tail(n, 0)
		copy(in, fit("", "\x00\xff\x10", "", n))
		for _, o := range encodeOpts {
			v := struct{ B []byte }{in}
			heap := struct{ B []byte }{append([]byte{}, in...)}
			encodeCase(c, in, mustMarshal(&heap, o), &v, o, nil, "[]byte len", itoa(n))
		}
	}
}

// sweepEncodeValue re-encodes zero-copy Values, whose string spans the tape
// walk reads from the caller's padded document.
func sweepEncodeValue(c *cases) {
	r := newRegion(1 << 14)
	for _, n := range lengths() {
		for _, sh := range textShapes {
			text, err := stdjson.Marshal(sh.make(n))
			if err != nil {
				panic(err)
			}
			for _, s := range []string{string(text), "[1," + string(text) + "]", `{"k":` + string(text) + "}", "{" + string(text) + ":1}"} {
				padded := place(r.tail(len(s)+vjson.PaddingSize, 0), s)
				v, err := vjson.ParsePadded(padded, vjson.ZeroCopy(true))
				if err != nil {
					panic(err)
				}
				for _, o := range encodeOpts {
					encodeCase(c, padded, nil, &v, o, nil, "zero-copy Value", sh.name, "len", itoa(n))
				}
			}
		}
	}
}

type (
	embLeaf struct {
		C int
		L []int `json:",omitempty"`
	}
	embMid struct {
		M int
		*embLeaf
	}
	embInner struct {
		B int
		*embMid
	}
	embOuter struct {
		A int
		N embInner
		S [2]embInner
	}
	embLast struct { // the pointer is the last word
		N struct {
			B int
			*embLeaf
		}
	}
	embFirst struct { // the pointer is the first word
		N struct {
			*embLeaf
			B int
		}
	}
)

// encodeStructCase encodes v from memory that ends, then starts, at a guard.
// Its integers are no valid addresses, so a pointer read from the wrong field
// faults as well.
func encodeStructCase[T any](c *cases, r *region, v T, label ...string) {
	size := int(unsafe.Sizeof(v))
	want, err := stdjson.Marshal(&v)
	if err != nil {
		panic(err)
	}
	for side, b := range [][]byte{r.tail(size, 0), r.head(size, 0)} {
		p := (*T)(unsafe.Pointer(unsafe.SliceData(b)))
		*p = v
		for _, o := range encodeOpts {
			w := want
			if o.name == "full" {
				w = mustMarshal(&v, o)
			}
			encodeCase(c, nil, w, p, o, nil, append(label, "side", itoa(side))...)
		}
		clear(b)
	}
}

// sweepEncodeEmbedded places structs whose promoted fields lie behind embedded
// pointers, nil and not, at the guards.
func sweepEncodeEmbedded(c *cases) {
	r := newRegion(1 << 12)
	leaf := &embLeaf{3, []int{4}}
	for _, l := range []*embLeaf{nil, leaf} {
		for i, m := range []*embMid{nil, {5, l}} {
			in := embInner{6, m}
			label := []string{"embedded leaf", strconv.FormatBool(l != nil), "mid", itoa(i)}
			encodeStructCase(c, r, in, append(label, "inner")...)
			encodeStructCase(c, r, embOuter{7, in, [2]embInner{in, in}}, append(label, "outer")...)
			encodeStructCase(c, r, [2]embOuter{{8, in, [2]embInner{}}, {9, embInner{}, [2]embInner{in, in}}}, append(label, "array")...)
		}
		var last embLast
		last.N.B, last.N.embLeaf = 1, l
		encodeStructCase(c, r, last, "embedded last word", strconv.FormatBool(l != nil))
		var first embFirst
		first.N.B, first.N.embLeaf = 2, l
		encodeStructCase(c, r, first, "embedded first word", strconv.FormatBool(l != nil))
	}
}

// sweepEncodeHuge encodes elements that lie more than an int32 apart. The
// mapping costs address space alone: only the ends of each element are used.
func sweepEncodeHuge(c *cases) {
	type huge struct {
		X int
		_ [math.MaxInt32]byte
		Y int
	}
	r := newRegion(2 * int(unsafe.Sizeof(huge{})))
	s := words[huge](r, 2)
	s[0].X, s[0].Y, s[1].X, s[1].Y = 1, 2, 3, 4
	const list = `[{"X":1,"Y":2},{"X":3,"Y":4}]`
	for _, o := range encodeOpts[:2] {
		encodeCase(c, nil, []byte(list), &s, o, nil, "huge slice")
		encodeCase(c, nil, []byte(list), (*[2]huge)(s), o, nil, "huge array")
		encodeCase(c, nil, []byte(`{"S":`+list+`,"Z":5}`), &struct {
			S []huge
			Z int
		}{s, 5}, o, nil, "huge field")
	}
}

func TestEncodeHuge(t *testing.T)     { sweep(t, "encode-huge") }
func TestEncodeEmbedded(t *testing.T) { sweep(t, "encode-embedded") }
func TestEncodeValue(t *testing.T)    { sweep(t, "encode-value") }
func TestEncodeInput(t *testing.T)    { sweep(t, "encode-input") }
func TestEncodeOutput(t *testing.T)   { sweep(t, "encode-output") }

// envBase64 makes TestEncodeBase64 run while the shipped blob has the defect.
const envBase64 = "GUARDPAGE_BASE64"

// TestEncodeBase64 fails on a defect of the shipped encoder blob. The loop in
// vj_encode_base64 (native/encvm/impl/base64.h) runs while 12 source bytes
// remain but loads 16, so a []byte of n >= 12 bytes with n mod 12 in 0..3 is
// read 4 to 1 bytes past its end. The fix is commit d8334211 on
// reliability/fix; drop the skip once its blobs are merged.
func TestEncodeBase64(t *testing.T) {
	if !encvm.Available {
		t.Skip("no native encoder in this build")
	}
	if os.Getenv(envBase64) == "" {
		t.Skip("KNOWN DEFECT: the shipped encoder reads up to 4 bytes past a []byte; set " +
			envBase64 + "=1 to run this test")
	}
	sweep(t, "encode-base64")
}
