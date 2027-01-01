//go:build darwin || linux

package guardpage

import (
	"bytes"
	stdjson "encoding/json"
	"strings"
	"testing"
	"unsafe"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/native/ndec"
)

var sweeps map[string]func(*cases)

func init() {
	sweeps = map[string]func(*cases){
		"unmarshal-padded": sweepUnmarshalPadded,
		"truncated":        sweepTruncated,
		"alignment":        sweepAlignment,
		"dom-entry":        sweepDOMEntry,
		"valid-entry":      sweepValidEntry,
		"window-entry":     sweepWindowEntry,
		"fmt-entry":        sweepFmtEntry,
		"encode-output":    sweepEncodeOutput,
		"encode-input":     sweepEncodeInput,
		"encode-value":     sweepEncodeValue,
		"encode-base64":    sweepEncodeBase64,
		"encode-embedded":  sweepEncodeEmbedded,
		"encode-huge":      sweepEncodeHuge,
		"control-overread": controlOverread,
		"control-overrun":  controlOverrun,
		"control-under":    controlUnderread,
	}
	for name := range readers {
		sweeps["reader-"+name] = func(c *cases) { probeReader(c, name) }
	}
}

type inner struct {
	S string `json:"s"`
	I int    `json:"i"`
}

type doc struct {
	S    string             `json:"s"`
	S2   string             `json:"s2"`
	I    int64              `json:"i"`
	U    uint8              `json:"u"`
	F    float64            `json:"f"`
	F32  float32            `json:"f32"`
	B    bool               `json:"b"`
	P    *inner             `json:"p"`
	Any  any                `json:"any"`
	Raw  stdjson.RawMessage `json:"raw"`
	Num  stdjson.Number     `json:"num"`
	List []inner            `json:"list"`
	Arr  [3]int             `json:"arr"`
	By   []byte             `json:"by"`
	M    map[string]int     `json:"m"`
	Q    int                `json:"q,string"`
}

type polyCase struct {
	Name string `json:"name"`
}

// polyDoc routes through the merged tape and both of its seam views.
type polyDoc struct {
	Kind string      `json:"kind"`
	Case any         `json:",embed" vjson:"variant=kind"`
	Rest vjson.Value `json:",embed"`
}

func init() {
	vjson.DefineVariantCases[polyDoc, struct {
		_ polyCase `case:"c1"`
	}]()
}

type target struct {
	name string
	// run decodes through UnmarshalPadded. Its verdict is not checked: most
	// inputs are malformed, and only memory accesses are under test.
	run func(padded []byte, opts ...vjson.Option)
	// tape marks trees that reject an explicit zero-copy demand.
	tape bool
}

func into[T any](name string, tape bool) target {
	return target{name, func(padded []byte, opts ...vjson.Option) {
		var v T
		_ = vjson.UnmarshalPadded(padded, &v, opts...)
	}, tape}
}

var targets = []target{
	into[any]("any", false),
	into[string]("string", false),
	into[float64]("float64", false),
	into[float32]("float32", false),
	into[int64]("int64", false),
	into[stdjson.Number]("Number", false),
	into[stdjson.RawMessage]("RawMessage", false),
	into[[]string]("[]string", false),
	into[map[string]any]("map", false),
	into[doc]("struct", false),
	into[vjson.Value]("Value", true),
	into[polyDoc]("poly", true),
}

type decodeOpt struct {
	name string
	opts []vjson.Option
}

var decodeOpts = []decodeOpt{
	{"default", nil},
	{"copy", []vjson.Option{vjson.ZeroCopy(false)}},
	{"strict", []vjson.Option{vjson.AllowInvalidUTF8(false)}},
	{"lenient", []vjson.Option{vjson.SkipLenient(true)}},
	{"usenumber", []vjson.Option{vjson.UseNumber(true)}},
}

var domOpts = []decodeOpt{
	{"dom-copy", nil},
	{"dom-zerocopy", []vjson.Option{vjson.ZeroCopy(true)}},
	{"dom-strict", []vjson.Option{vjson.AllowInvalidUTF8(false)}},
}

// place copies s into buf and fills the rest of buf with the scan padding.
func place(buf []byte, s string) []byte {
	copy(buf, s)
	for i := len(s); i < len(buf); i++ {
		buf[i] = 0x20
	}
	return buf[:len(s)]
}

func decodeAll(c *cases, padded []byte, where ...string) {
	for _, tg := range targets {
		for _, o := range decodeOpts {
			c.run(padded, func() { tg.run(padded, o.opts...) },
				append([]string{"UnmarshalPadded", tg.name, o.name}, where...)...)
		}
	}
	for _, o := range domOpts {
		c.run(padded, func() { _, _ = vjson.ParsePadded(padded, o.opts...) },
			append([]string{"ParsePadded", o.name}, where...)...)
	}
}

// sweepUnmarshalPadded ends the documented padding exactly at the upper
// guard, then starts the document exactly at the lower one.
func sweepUnmarshalPadded(c *cases) {
	r := newRegion(1 << 14)
	for _, n := range lengths() {
		for _, sh := range jsonShapes {
			s := sh.make(n)
			decodeAll(c, place(r.tail(n+vjson.PaddingSize, 0), s), sh.name, "len", itoa(n), "upper guard")
			decodeAll(c, place(r.head(n+vjson.PaddingSize, 0), s), sh.name, "len", itoa(n), "lower guard")
		}
	}
}

func sweepTruncated(c *cases) {
	r := newRegion(1 << 14)
	for n := 0; n <= len(mixedDoc); n++ {
		decodeAll(c, place(r.tail(n+vjson.PaddingSize, 0), mixedDoc[:n]), "mixed cut at", itoa(n))
	}
}

// sweepAlignment moves the document through all 64 start alignments for each
// length. Only slack 0 ends flush at the guard; there the length alone fixes
// the alignment, and lengths 0..130 cover each residue.
func sweepAlignment(c *cases) {
	r := newRegion(1 << 14)
	reduced := []target{into[any]("any", false), into[doc]("struct", false), into[vjson.Value]("Value", true)}
	for _, n := range lengths() {
		for _, sh := range jsonShapes {
			s := sh.make(n)
			for slack := range 64 {
				padded := place(r.tail(n+vjson.PaddingSize, slack), s)
				for _, tg := range reduced {
					c.run(padded, func() { tg.run(padded) },
						"UnmarshalPadded", tg.name, sh.name, "len", itoa(n), "slack", itoa(slack))
				}
			}
		}
	}
}

// inputs yields every shape at every length, then mixedDoc cut at each byte.
func inputs(yield func(name, s string)) {
	for _, n := range lengths() {
		for _, sh := range jsonShapes {
			yield(sh.name, sh.make(n))
		}
	}
	for n := 0; n <= len(mixedDoc); n++ {
		yield("mixed", mixedDoc[:n])
	}
}

// structuralSlack is the index capacity past the input length that the C
// contract asks for (extract.h, ValidContext).
const structuralSlack = 24

// sweepDOMEntry bounds every buffer of the DOM entries at a guard: source,
// index array, string arena, and a tape of exactly the reported need.
func sweepDOMEntry(c *cases) {
	src, idx := newRegion(1<<14), newRegion(1<<16)
	str, tape := newRegion(1<<14), newRegion(1<<17)
	state, atof := newRegion(ndec.DOMStateSize), newRegion(ndec.AtofStateSize)
	inputs(func(name, s string) {
		n := len(s)
		padded := place(src.tail(n+ndec.ScanPadding, 0), s)
		for mode := range 4 {
			c.run(padded, func() {
				ctx := ndec.DOMContext{
					Src: unsafe.SliceData(padded), SrcLen: uintptr(n),
					StrArena: unsafe.SliceData(str.tail(n+64, 0)), StrArenaCap: uintptr(n + 64),
					Structural: unsafe.SliceData(words[uint32](idx, n+structuralSlack)), StructuralCap: uint32(n + structuralSlack),
					StrMode: uint32(mode & 1), ScanStrict: uint32(mode >> 1),
					DOMState:  unsafe.Pointer(unsafe.SliceData(state.tail(ndec.DOMStateSize, 0))),
					AtofState: unsafe.Pointer(unsafe.SliceData(atof.tail(ndec.AtofStateSize, 0))),
				}
				ctx.RunCounted()
				if ctx.Err == ndec.DomTapeFull {
					ctx.Tape, ctx.TapeCap = unsafe.SliceData(words[uint64](tape, int(ctx.TapeNeed))), uintptr(ctx.TapeNeed)
					ctx.RunBuild()
				}
			}, "dom entry", name, "len", itoa(n), "mode", itoa(mode))
		}
	})
}

func sweepValidEntry(c *cases) {
	src, idx := newRegion(1<<14), newRegion(1<<16)
	inputs(func(name, s string) {
		n := len(s)
		padded := place(src.tail(n+ndec.ScanPadding, 0), s)
		c.run(padded, func() {
			ctx := ndec.ValidContext{
				Src: unsafe.SliceData(padded), SrcLen: uintptr(n),
				Structural: unsafe.SliceData(words[uint32](idx, n+structuralSlack)), StructuralCap: uint32(n + structuralSlack),
			}
			ctx.Run()
		}, "valid entry", name, "len", itoa(n))
	})
}

func sweepWindowEntry(c *cases) {
	src, idx := newRegion(1<<14), newRegion(1<<16)
	inputs(func(name, s string) {
		n := len(s)
		padded := place(src.tail(n+ndec.BindScanPad, 0), s)
		for mode := range 4 {
			c.run(padded, func() {
				ctx := ndec.BindWindowScanCtx{
					Src: unsafe.SliceData(padded), Len: uintptr(n),
					OutIndexes: unsafe.SliceData(words[uint32](idx, n+structuralSlack)), Capacity: uint32(n + structuralSlack),
					IsFinal: uint32(mode & 1), Strict: uint32(mode >> 1),
				}
				ndec.WindowScanRun(unsafe.Pointer(&ctx))
			}, "window entry", name, "len", itoa(n), "mode", itoa(mode))
		}
	})
}

// sweepFmtEntry gives the formatter no source padding, since its contract
// asks for none and Compact and Indent hand it the caller's bytes.
func sweepFmtEntry(c *cases) {
	src, dst, state := newRegion(1<<14), newRegion(1<<16), newRegion(ndec.FmtStateSize)
	prefix, indent := newRegion(1), newRegion(1)
	pre, ind := prefix.tail(3, 0), indent.tail(2, 0)
	copy(pre, ">>>")
	copy(ind, "  ")
	run := func(in []byte, compact uint32, room int) *ndec.FmtContext {
		out := dst.tail(room, 0)
		ctx := &ndec.FmtContext{
			Src: unsafe.SliceData(in), SrcLen: uintptr(len(in)),
			Dst: unsafe.SliceData(out), DstCap: uintptr(room), Compact: compact,
			PrefixLen: 3, IndentLen: 2, Prefix: unsafe.SliceData(pre), Indent: unsafe.SliceData(ind),
			State: unsafe.Pointer(unsafe.SliceData(state.tail(ndec.FmtStateSize, 0))),
		}
		ctx.Run()
		return ctx
	}
	inputs(func(name, s string) {
		in := src.tail(len(s), 0)
		copy(in, s)
		for compact := range uint32(2) {
			var need int
			label := []string{"fmt entry", name, "len", itoa(len(s)), "compact", itoa(int(compact)), "room"}
			c.run(in, func() {
				if ctx := run(in, compact, 0); ctx.Err == ndec.FmtFull {
					need = int(ctx.DstLen)
				}
			}, append(label, "0")...)
			// A deeply nested document needs more than the region at depth.
			if need == 0 || need > len(dst.mem) {
				continue
			}
			for _, room := range []int{1, need / 2, need - 1, need} {
				c.run(in, func() { run(in, compact, room) }, append(label, itoa(room))...)
			}
		}
	})
}

func TestUnmarshalPadded(t *testing.T) { sweep(t, "unmarshal-padded") }
func TestTruncated(t *testing.T)       { sweep(t, "truncated") }
func TestAlignment(t *testing.T)       { sweep(t, "alignment") }
func TestDOMEntry(t *testing.T)        { sweep(t, "dom-entry") }
func TestValidEntry(t *testing.T)      { sweep(t, "valid-entry") }
func TestFmtEntry(t *testing.T)        { sweep(t, "fmt-entry") }

func TestWindowEntry(t *testing.T) {
	if !ndec.Available {
		t.Skip("the window scanner is native only")
	}
	sweep(t, "window-entry")
}

// readers names, per public entry, whether the blob reads the caller's buffer
// or Go copies it first. A copy makes a guard around the caller's buffer say
// nothing about the blob, so the sweeps above use only the native readers.
var readers = map[string]struct {
	native bool
	call   func(b []byte)
}{
	"UnmarshalPadded": {true, func(b []byte) { var v any; _ = vjson.UnmarshalPadded(b, &v) }},
	"ParsePadded":     {true, func(b []byte) { _, _ = vjson.ParsePadded(b) }},
	"Compact":         {true, func(b []byte) { var o bytes.Buffer; _ = vjson.Compact(&o, b) }},
	"Indent":          {true, func(b []byte) { var o bytes.Buffer; _ = vjson.Indent(&o, b, "", " ") }},
	"Unmarshal":       {false, func(b []byte) { var v any; _ = vjson.Unmarshal(b, &v) }},
	"Parse":           {false, func(b []byte) { _, _ = vjson.Parse(b) }},
	"Valid":           {false, func(b []byte) { _ = vjson.Valid(b) }},
	"Decoder":         {false, func(b []byte) { var v any; _ = vjson.NewDecoder(bytes.NewReader(b)).Decode(&v) }},
}

// probeReader makes the middle page of a document inaccessible. Whoever reads
// the document first faults there.
func probeReader(c *cases, name string) {
	r := newRegion(3 * pageSize)
	n := 3*pageSize - vjson.PaddingSize
	padded := place(r.tail(3*pageSize, 0), fit(`["`, "a", `"]`, n))
	protectNone(r.mem[pageSize : 2*pageSize])
	c.run(nil, func() { readers[name].call(padded) }, "reader probe", name)
}

func TestWhoReadsCallerBuffer(t *testing.T) {
	if !ndec.Available {
		t.Skip("no native decoder in this build")
	}
	for name, want := range readers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := spawn(t, "reader-"+name, 0)
			if c == nil {
				t.Fatal("a document with an inaccessible page decoded without a fault")
			}
			if c.inNative() != want.native {
				t.Errorf("fault in native code = %v, want %v\n%s", c.inNative(), want.native, c.stderr)
			}
			if _, goFunc, _ := c.fault(); !want.native && goFunc != "runtime.memmove" {
				t.Errorf("the copying entry faulted in %q, not in its copy", goFunc)
			}
		})
	}
}

// The controls break a contract by one byte on purpose. A harness that lets
// any of them pass proves nothing with its clean sweeps.

func controlOverread(c *cases) {
	src, idx := newRegion(1), newRegion(1)
	short := place(src.tail(1+ndec.ScanPadding-2, 0), "1") // the scan loads 64 bytes, 63 are mapped
	c.run(short, func() {
		ctx := ndec.ValidContext{Src: unsafe.SliceData(short), SrcLen: 1,
			Structural: unsafe.SliceData(words[uint32](idx, 25)), StructuralCap: 25}
		ctx.Run()
	}, "guard", hex(src.upperGuard()))
}

func controlOverrun(c *cases) {
	dst := newRegion(1)
	in := []byte("[1,2,3]")
	out := dst.tail(len(in)-1, 0)
	state := make([]byte, ndec.FmtStateSize)
	c.run(in, func() {
		ctx := ndec.FmtContext{Src: unsafe.SliceData(in), SrcLen: uintptr(len(in)),
			Dst: unsafe.SliceData(out), DstCap: uintptr(len(in)), Compact: 1,
			State: unsafe.Pointer(unsafe.SliceData(state))}
		ctx.Run()
	}, "guard", hex(dst.upperGuard()))
}

func controlUnderread(c *cases) {
	src, idx := newRegion(pageSize), newRegion(1)
	in := place(src.head(1+ndec.ScanPadding, 0), "1")
	before := uintptr(unsafe.Pointer(unsafe.SliceData(in))) - 1
	c.run(in, func() {
		ctx := ndec.ValidContext{Src: (*byte)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(in)), -1)), SrcLen: 1,
			Structural: unsafe.SliceData(words[uint32](idx, 25)), StructuralCap: 25}
		ctx.Run()
	}, "guard", hex(before))
}

func TestGuardCatchesBrokenContract(t *testing.T) {
	if !ndec.Available {
		t.Skip("no native decoder in this build")
	}
	for _, name := range []string{"control-overread", "control-overrun", "control-under"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := spawn(t, name, 0)
			if c == nil {
				t.Fatal("an access one byte past the bound was not caught")
			}
			if !c.inNative() {
				t.Errorf("fault outside native code\n%s", c.stderr)
			}
			if addr, _, _ := c.fault(); strings.TrimSpace(c.label) != "guard "+hex(uintptr(addr)) {
				t.Errorf("fault at %#x, want %s\n%s", addr, c.label, c)
			}
		})
	}
}
