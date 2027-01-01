//go:build vj_enginediff

package bind

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/vopt"
)

// Three-way differential fuzzing: the native engine, the Go engine, and
// encoding/json read the same bytes. Any difference between the engines is a
// failure. A difference from encoding/json is a failure unless fzCompareStd
// names it with the document that declares it.
//
// A difference already pinned by a skipped test in
// fuzz_enginediff_findings_test.go still fails a fuzzing run. Setting
// VJ_FUZZ_SKIP_KNOWN=1 steps over exactly those, so a run can search past them;
// plain go test, which only replays seeds and testdata, always does.

var fzSkipKnown = func() bool {
	return os.Getenv("VJ_FUZZ_SKIP_KNOWN") == "1" || !fzFuzzing()
}

func fzFuzzing() bool {
	f := flag.Lookup("test.fuzz")
	w := flag.Lookup("test.fuzzworker")
	return f != nil && f.Value.String() != "" || w != nil && w.Value.String() == "true"
}

// fzOpts is a decode option set drawn from one byte.
type fzOpts struct {
	useNumber, reject, strict, lenient, zeroCopy, smallBatch bool
}

func fzOptsOf(b uint8) fzOpts {
	return fzOpts{b&1 != 0, b&2 != 0, b&4 != 0, b&8 != 0, b&16 != 0, b&32 != 0}
}

func (o fzOpts) list() []UnmarshalOption {
	out := []UnmarshalOption{}
	if o.useNumber {
		out = append(out, vopt.UseNumber(true))
	}
	if o.reject {
		out = append(out, vopt.RejectUnknownMembers(true))
	}
	if o.strict {
		out = append(out, vopt.AllowInvalidUTF8(false))
	}
	if o.lenient {
		out = append(out, vopt.SkipLenient(true))
	}
	if o.zeroCopy {
		out = append(out, vopt.ZeroCopy(true))
	}
	if o.smallBatch {
		out = append(out, vopt.SlotBatchMax(2))
	}
	return out
}

// fzOutcome is what one decode left behind.
type fzOutcome struct {
	dst   any
	err   error
	panic string
	desc  string // error identity: type, text, offset, path
	dump  string
	calls []fzCall

	// adjacent marks an encoding/json reading of a stream value that a
	// further token touches, see DecoderRejectsAdjacentScalars.
	adjacent bool
}

// fzNew returns a pointer to a T, zero or, with a non-nil prefill, populated.
func fzNew(t reflect.Type, prefill []byte) any {
	p := reflect.New(t)
	if prefill != nil {
		fzFill(p.Elem(), &fzRand{b: prefill}, 4)
	}
	return p.Interface()
}

// fzDecode runs one decode under the selected engine and records its outcome.
func fzDecode(goCore bool, dst any, run func(dst any) error) (o *fzOutcome) {
	prev := forceGoCore
	forceGoCore = goCore
	fzCalls = nil
	o = &fzOutcome{dst: dst}
	defer func() {
		forceGoCore = prev
		if r := recover(); r != nil {
			o.panic = fmt.Sprintf("PANIC: %v\n%s", r, debug.Stack())
			o.desc = o.panic
		}
		o.calls = fzCalls
	}()
	o.err = run(dst)
	o.desc = fzDescribe(o.err)
	o.dump = fzDump(dst)
	return o
}

func fzDescribe(err error) string {
	d := ilDescribeErr(err)
	var ute *UnmarshalTypeError
	if errors.As(err, &ute) && ute.Err != nil {
		d += " wraps " + ute.Err.Error()
	}
	return d
}

func fzParser(k fzKind) *Parser {
	p, err := NewParserForType(k.typ)
	if err != nil {
		panic(err)
	}
	return p
}

// fzAspect is one compared property of two outcomes. Each is judged alone, so
// a pinned difference in one leaves the others checked.
type fzAspect string

const (
	fzError  fzAspect = "error"
	fzState  fzAspect = "destination"
	fzHooked fzAspect = "hook calls"
	fzKeyed  fzAspect = "map key calls"
	fzOrder  fzAspect = "callback order"
	fzSticky fzAspect = "stickiness"
	fzStdlib fzAspect = "encoding/json"
)

// fzSite is the pair of decodes a difference was seen between.
type fzSite string

const (
	fzContiguous fzSite = "native vs go, contiguous"
	fzStream     fzSite = "native vs go, Decoder"
	fzFeed       fzSite = "native vs go, UnmarshalFeed"
	fzFeedNative fzSite = "native, contiguous vs feed"
	fzFeedGo     fzSite = "go, contiguous vs feed"
	fzCopyNative fzSite = "native, aliased vs copied"
	fzCopyGo     fzSite = "go, aliased vs copied"
	fzReused     fzSite = "fresh vs reused Parser"
	fzVsStd      fzSite = "velox vs encoding/json"
	fzEncode     fzSite = "Marshal vs encoding/json"
)

// fzDelta is one difference and everything a pinned finding matches on.
type fzDelta struct {
	site    fzSite
	aspect  fzAspect
	k       fzKind
	data    []byte
	o       fzOpts
	prefill []byte
	a, b    *fzOutcome
	msg     string
}

// fzCase collects the differences of one fuzz input.
type fzCase struct {
	k       fzKind
	data    []byte
	o       fzOpts
	prefill []byte
	fails   []string
	seen    []string // pinned findings stepped over
}

func (c *fzCase) fail(msg string) { c.fails = append(c.fails, msg) }

// differ reports a difference unless it is a pinned finding stepped over.
func (c *fzCase) differ(site fzSite, aspect fzAspect, a, b *fzOutcome, msg string) {
	d := &fzDelta{site, aspect, c.k, c.data, c.o, c.prefill, a, b, msg}
	if fzSkipKnown() {
		for _, f := range fzFindings {
			if f.match != nil && f.match(d) {
				c.seen = append(c.seen, f.id)
				return
			}
		}
	}
	c.fail(fmt.Sprintf("%s: %s differs\n%s", site, aspect, msg))
}

// compare checks two outcomes that must be identical and reports whether the
// errors agree.
func (c *fzCase) compare(site fzSite, a, b *fzOutcome) bool {
	if a.panic != "" || b.panic != "" {
		c.fail(fmt.Sprintf("%s: panic\n a: %s\n b: %s", site, a.desc, b.desc))
		return false
	}
	pair := func(aspect fzAspect, x, y string) bool {
		if x != y {
			c.differ(site, aspect, a, b, fmt.Sprintf(" a: %s\n b: %s\n a err: %s\n b err: %s", x, y, a.desc, b.desc))
		}
		return x == y
	}
	same := pair(fzError, a.desc, b.desc)
	pair(fzState, a.dump, b.dump)
	hooks := pair(fzHooked, fzCallsString(a.calls, false, false), fzCallsString(b.calls, false, false))
	keys := pair(fzKeyed, fzCallsString(a.calls, false, true), fzCallsString(b.calls, false, true))
	if hooks && keys {
		pair(fzOrder, fmt.Sprintf("%q", a.calls), fmt.Sprintf("%q", b.calls))
	}
	return same
}

// fzUnspecified reports a decode whose outcome the SkipLenient documentation
// (vj_decode.go) leaves unspecified: malformed bytes under a skip that does
// not validate.
func fzUnspecified(data []byte, o fzOpts) bool {
	return o.lenient && !json.Valid(fzEscapeCtl(data))
}

// contiguous decodes the input through both engines, with strings aliased
// and copied, and through encoding/json.
func (c *fzCase) contiguous() {
	run := func(goCore bool, extra ...UnmarshalOption) (*fzOutcome, []byte) {
		in := bytes.Clone(c.data)
		out := fzDecode(goCore, fzNew(c.k.typ, c.prefill), func(dst any) error {
			return fzParser(c.k).Unmarshal(in, dst, append(c.o.list(), extra...)...)
		})
		return out, in
	}
	n, nin := run(false)
	g, gin := run(true)
	if n.panic == "" && g.panic == "" && fzUnspecified(c.data, c.o) {
		return
	}
	c.compare(fzContiguous, n, g)
	if n.panic != "" || g.panic != "" {
		return
	}
	if !bytes.Equal(nin, c.data) || !bytes.Equal(gin, c.data) {
		c.fail("decode wrote to the caller's input")
	}
	if errors.Is(n.err, ErrZeroCopyTypedTree) {
		return // README, ZeroCopy: a demand on a tree holding a Value is rejected.
	}
	for _, leg := range []struct {
		site   fzSite
		goCore bool
		alias  *fzOutcome
	}{{fzCopyNative, false, n}, {fzCopyGo, true, g}} {
		cp, in := run(leg.goCore, vopt.ZeroCopy(false))
		c.compare(leg.site, leg.alias, cp)
		if cp.panic != "" {
			continue
		}
		for i := range in {
			in[i] = '#'
		}
		if now := fzDump(cp.dst); now != cp.dump {
			c.fail(fmt.Sprintf("%s: ZeroCopy(false) result changed with the input\n before: %s\n after:  %s", leg.site, cp.dump, now))
		}
	}
	if s, ok := fzStd(c.k, c.data, c.o, c.prefill); ok {
		c.std(c.data, g, s)
	}
}

func (c *fzCase) std(data []byte, v *fzOutcome, s *fzStdOutcome) {
	if msg := fzCompareStd(c.k, data, c.o, v, s); msg != "" {
		c.differ(fzVsStd, fzStdlib, v, &fzOutcome{err: s.err, desc: fmt.Sprint(s.err), dump: s.dump, adjacent: s.adjacent}, msg)
	}
}

// fzChunkReader serves data in the chunk sizes the fuzzer chose, cycling. A
// size of zero is an empty read; eofWithData returns io.EOF with the last
// bytes instead of after them.
type fzChunkReader struct {
	data        []byte
	sizes       []byte
	i           int
	eofWithData bool
}

func (r *fzChunkReader) Read(b []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := len(r.data)
	if len(r.sizes) > 0 {
		n = int(r.sizes[r.i%len(r.sizes)])
		// One empty read per cycle keeps the reader making progress.
		if n == 0 && r.i%len(r.sizes) != 0 {
			n = 1
		}
		if n == 0 && len(r.sizes) == 1 {
			n = 1
		}
		r.i++
	}
	n = copy(b, r.data[:min(n, len(r.data))])
	r.data = r.data[n:]
	if r.eofWithData && len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

// fzPositionOnly keeps what every input path reports of an error: a window
// that slid past the value's root cannot rebuild a mismatch's field path or
// value name (mkBindErr, valueRooted).
func fzPositionOnly(o *fzOutcome) *fzOutcome {
	c := *o
	var ute *UnmarshalTypeError
	var se *SyntaxError
	switch {
	case errors.As(o.err, &ute):
		c.desc = fmt.Sprintf("UTE{%d}", ute.Offset)
	case errors.As(o.err, &se):
		c.desc = fmt.Sprintf("SE{%s %d eof=%v}", se.Msg[strings.IndexByte(se.Msg, ':')+1:], se.Offset, errors.Is(o.err, io.ErrUnexpectedEOF))
	}
	return &c
}

const fzMaxValues = 6

// fzChunks is how a stream reaches its reader.
type fzChunks struct {
	sizes       []byte
	buf         int
	eofWithData bool
}

func (ch fzChunks) reader(data []byte) io.Reader {
	return &fzChunkReader{data: bytes.Clone(data), sizes: ch.sizes, eofWithData: ch.eofWithData}
}

type fzStep struct {
	*fzOutcome
	sticky bool
}

// decodeAll drains the input as a sequence of values through one Decoder.
func (c *fzCase) decodeAll(goCore bool, ch fzChunks) (steps []fzStep) {
	d := NewDecoder(ch.reader(c.data), WithBufferSize(ch.buf))
	if c.o.useNumber {
		d.UseNumber()
	}
	for range fzMaxValues {
		out := fzDecode(goCore, fzNew(c.k.typ, nil), d.Decode)
		steps = append(steps, fzStep{out, d.Err() != nil})
		if out.err == io.EOF || out.panic != "" || d.Err() != nil {
			break
		}
	}
	// Later values must not disturb earlier ones.
	for i, st := range steps {
		if st.panic == "" {
			if now := fzDump(st.dst); now != st.dump {
				c.fail(fmt.Sprintf("Decoder goCore=%v: value %d changed under later decodes\n before: %s\n after:  %s", goCore, i, st.dump, now))
			}
		}
	}
	return steps
}

// stream decodes the input as a sequence of values through a Decoder on both
// engines under one chunking, against encoding/json's framing, and as one
// document through UnmarshalFeed against the contiguous decode.
func (c *fzCase) stream(ch fzChunks) {
	n, g := c.decodeAll(false, ch), c.decodeAll(true, ch)
	aligned := true
	for i := 0; aligned && i < len(n) && i < len(g); i++ {
		aligned = c.compare(fzStream, fzPositionOnly(n[i].fzOutcome), fzPositionOnly(g[i].fzOutcome))
		if aligned && n[i].sticky != g[i].sticky {
			aligned = false
			c.differ(fzStream, fzSticky, n[i].fzOutcome, g[i].fzOutcome,
				fmt.Sprintf(" value %d native=%v go=%v (native err %s)", i, n[i].sticky, g[i].sticky, n[i].desc))
		}
	}
	if aligned && len(n) != len(g) {
		c.fail(fmt.Sprintf("Decoder steps native=%d go=%d", len(n), len(g)))
	}

	// encoding/json frames each value, then decodes it.
	frames := json.NewDecoder(bytes.NewReader(fzEscapeCtl(c.data)))
	for _, st := range g {
		if st.panic != "" {
			break
		}
		var raw json.RawMessage
		var s *fzStdOutcome
		if err := frames.Decode(&raw); err != nil {
			s = &fzStdOutcome{err: err, offset: fzStdOffset(err, len(c.data))}
		} else {
			var ok bool
			if s, ok = fzStd(c.k, raw, fzOpts{useNumber: c.o.useNumber}, nil); !ok {
				break
			}
			s.adjacent = fzTouchesNext(raw, fzEscapeCtl(c.data)[frames.InputOffset():])
		}
		std := *c
		std.o = fzOpts{useNumber: c.o.useNumber}
		std.std(c.data, st.fzOutcome, s)
		c.fails, c.seen = std.fails, std.seen
		if st.sticky || st.err == io.EOF || s.err != nil && fzClass(s.err) != "type" {
			// Decoder.Decode documents which errors stick; encoding/json's
			// decoder may go on after them.
			break
		}
	}

	o := c.o
	o.zeroCopy = false // UnmarshalFeed rejects the demand by contract.
	if fzUnspecified(c.data, o) {
		return
	}
	var feeds [2]*fzOutcome
	for i, site := range []fzSite{fzFeedNative, fzFeedGo} {
		whole := fzDecode(i == 1, fzNew(c.k.typ, nil), func(dst any) error {
			return fzParser(c.k).Unmarshal(c.data, dst, append(o.list(), vopt.ZeroCopy(false))...)
		})
		feeds[i] = fzDecode(i == 1, fzNew(c.k.typ, nil), func(dst any) error {
			return fzParser(c.k).UnmarshalFeed(ch.reader(c.data), dst, o.list()...)
		})
		c.compare(site, fzPositionOnly(whole), fzPositionOnly(feeds[i]))
	}
	c.compare(fzFeed, fzPositionOnly(feeds[0]), fzPositionOnly(feeds[1]))
}

// reuse decodes the input, second, and the input again on one Parser, or
// through the package's Parser pool, and requires each result to equal a
// fresh Parser's and to survive the later decodes and garbage collection.
// Bit 0 of mode picks the engine and bit 1 the pool.
func (c *fzCase) reuse(second []byte, mode uint8) {
	p := fzParser(c.k)
	goCore, pooled := mode&1 != 0, mode&2 != 0
	var kept []*fzOutcome
	for _, doc := range [][]byte{c.data, second, c.data} {
		fresh := fzDecode(goCore, fzNew(c.k.typ, nil), func(dst any) error {
			return fzParser(c.k).Unmarshal(doc, dst, c.o.list()...)
		})
		used := fzDecode(goCore, fzNew(c.k.typ, nil), func(dst any) error {
			if pooled {
				return Unmarshal(doc, dst, c.o.list()...)
			}
			return p.Unmarshal(doc, dst, c.o.list()...)
		})
		kept = append(kept, used)
		if fresh.panic == "" && used.panic == "" && fzUnspecified(doc, c.o) {
			continue
		}
		cmp := *used
		if used.err != nil && c.k.deferred {
			// ilStrictFail in interleave_test.go: which deferred records ran
			// before a failure depends on allocator history.
			cmp.dump, cmp.calls = fresh.dump, fresh.calls
		}
		c.compare(fzReused, fresh, &cmp)
	}
	runtime.GC()
	runtime.GC()
	for i, r := range kept {
		if r.panic != "" {
			continue
		}
		if now := fzDump(r.dst); now != r.dump {
			c.fail(fmt.Sprintf("result %d changed after reuse and GC (err %s)\n before: %s\n after:  %s", i, r.desc, r.dump, now))
		}
	}
	runtime.KeepAlive(p)
}

var fzSeedDocs = []string{
	`null`, `true`, `-0`, `1.5e3`, `"s\n\u00e9\ud83d\ude00"`, `[]`, `{}`, `[1,"x",null,{"a":[true]}]`,
	`{"a":1,"a":2,"s":"x","b":true,"f":-1.25}`,
	`{"i":-5,"i8":127,"i16":1,"i32":2,"i64":9223372036854775807,"u":1,"u8":255,"u16":3,"u32":4,"u64":18446744073709551615,"f32":1.5,"f64":1e300,"s":"x","b":true,"n":12.50,"by":"aGk="}`,
	`{"i8":128,"u8":-1,"f32":1e39,"n":"1","by":[1,2],"i":1.0}`,
	`{"any":{"k":[1]},"l":[1,null],"x":[1,2,3],"y":[1,2,3],"yl":[{"a":1}],"ss":["a"],"sl":[{"a":1},{}],"sp":[null,{"s":"x"}],"xx":[[1],[]]}`,
	`{"m":{"a":1,"b":2},"ml":{"a":{"a":1}},"mp":{"a":{"s":"n"},"b":null},"mi":{"1":"x"},"mm":{"a":{"x":1}},"ma":{"a":{"z":null}},"ms":{"a":[1,2]}}`,
	`{"p":1,"pp":"x","l":{"a":1},"ll":{"b":true},"x":[1],"m":{"a":1,"b":null},"a":[1],"y":[1,null]}`,
	`{"p":null,"pp":null,"l":null,"ll":null,"x":null,"m":null,"a":null,"y":null}`,
	`{"val":1,"name":"n","l":{"val":2,"kids":[{"val":3},{}]},"map":{"a":{"val":4,"r":{}}}}`,
	`{"id":1,"name":"x","z":2,"zs":["a"],"h":3,"extra":{}}`,
	`{"h":1,"a":2}`,
	`{"i":"1","u8":"2","f":"1.5","f3":"2.5","b":"true","s":"\"q\"","p":"3","pf":"null"}`,
	`{"i":1,"b":"yes","s":"q"}`,
	`[{"a":1,"s":"x"},{"a":2},{"b":true}]`, `[null,{"a":1},null]`, `{"1":{"val":1},"x":null}`,
	`[1,2.5,-3e2,1e40]`, `[1,18446744073709551615,-1]`, `"aGVsbG8="`,
	`{"r":{"a": [1, 2]} ,"rp":1,"rs":[1,"x",null],"rm":{"k":[ ]},"a":1}`,
	`{"v":{"a":[1,2.5,"s\n",{"a":null}],"a":2},"vp":1,"vs":[1,null,"x"],"vm":{"k":{}},"a":1,"s":"t"}`,
	`{"h":{"x":1},"hp":1,"hs":[1,"x"],"hm":{"a":1},"hmp":{"a":null,"b":1},"t":"x","tp":"y","ts":["a","b"],"tm":{"a":"b"},"km":{"k":1},"a":1}`,
	`{"h":"fail","t":"bad","km":{"bad":1},"a":"x"}`, `{"u":{"a":1},"t":"x","e":{"a":1},"a":1}`, `{"u":null,"t":null,"e":null}`,
	`{"a":1`, `[1,]`, `{"a":tru}`, `{"a":"x"}x`, `"unterminated`, `{"A":1,"unknown":[1,{"x":null}]}`,
}

func fzSkipWithoutNative(f *testing.F) {
	if !ndec.Available {
		f.Skip("differential run needs the native binder")
	}
}

// check runs one input and fails the test on any difference. A replayed
// failure is shrunk first: go test minimizes the raw fuzz arguments, which for
// a generated document are entropy rather than JSON.
func (c *fzCase) check(t *testing.T, run func(c *fzCase)) {
	t.Helper()
	run(c)
	for _, id := range c.seen {
		t.Logf("pinned finding: %s", id)
	}
	if len(c.fails) == 0 {
		return
	}
	note := ""
	if !fzFuzzing() {
		if m := c.minimize(run); len(m.data) < len(c.data) {
			note = fmt.Sprintf("\nshrunk from: %q", c.data)
			c = m
		}
	}
	t.Fatalf("%s\ntype:  %s (%v) opts: %+v prefill: %v\ninput: %q%s", strings.Join(c.fails, "\n"), c.k.name, c.k.typ, c.o, c.prefill, c.data, note)
}

func (c *fzCase) failure() string {
	if len(c.fails) == 0 {
		return ""
	}
	first, _, _ := strings.Cut(c.fails[0], "\n")
	return first
}

// minimize removes bytes, options, and prefill choices while the first
// failure stays the same.
func (c *fzCase) minimize(run func(c *fzCase)) *fzCase {
	best, budget := c, 5000
	try := func(k *fzCase) bool {
		if budget--; budget < 0 {
			return false
		}
		k.k = c.k
		run(k)
		if k.failure() != c.failure() {
			return false
		}
		best = k
		return true
	}
	try(&fzCase{data: best.data, prefill: best.prefill})
	if len(best.prefill) > 0 {
		try(&fzCase{data: best.data, o: best.o, prefill: []byte{}})
	}
	for again := true; again; {
		again = false
		for size := max(1, len(best.data)/2); size > 0; size /= 2 {
			for at := 0; at+size <= len(best.data); {
				cut := append(bytes.Clone(best.data[:at]), best.data[at+size:]...)
				if try(&fzCase{data: cut, o: best.o, prefill: best.prefill}) {
					again = true
				} else {
					at++
				}
			}
		}
	}
	return best
}

// FuzzEngineDiff decodes arbitrary bytes into a zero destination.
func FuzzEngineDiff(f *testing.F) {
	fzSkipWithoutNative(f)
	for i, s := range fzSeedDocs {
		for k := range fzKinds {
			f.Add([]byte(s), uint8(k), uint8(i+k))
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, kind, opts uint8) {
		c := &fzCase{k: fzKindOf(kind), data: data, o: fzOptsOf(opts)}
		c.check(t, (*fzCase).contiguous)
	})
}

// FuzzEngineDiffPrefilled decodes into a destination that already holds maps,
// pointers, and slices with stale spare capacity.
func FuzzEngineDiffPrefilled(f *testing.F) {
	fzSkipWithoutNative(f)
	for i, s := range fzSeedDocs {
		for k := range fzKinds {
			f.Add([]byte(s), uint8(k), uint8(0), []byte{byte(i*37 + k), byte(k), 3, 1, 4, 1, 5, 9, 2, 6})
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, kind, opts uint8, prefill []byte) {
		if prefill == nil {
			prefill = []byte{}
		}
		c := &fzCase{k: fzKindOf(kind), data: data, o: fzOptsOf(opts), prefill: prefill}
		c.check(t, (*fzCase).contiguous)
	})
}

// FuzzEngineDiffGenerated spends the fuzz bytes on a document shaped after the
// destination type, which byte mutation rarely reaches, and runs it through
// the contiguous, prefilled, and streaming checks.
func FuzzEngineDiffGenerated(f *testing.F) {
	fzSkipWithoutNative(f)
	for k := range fzKinds {
		for i := range 6 {
			f.Add(fzEntropy(uint64(k*6+i), 160), uint8(k), uint8(i))
		}
	}
	f.Fuzz(func(t *testing.T, entropy []byte, kind, opts uint8) {
		r := &fzRand{b: entropy}
		c := &fzCase{k: fzKindOf(kind), o: fzOptsOf(opts)}
		c.data = fzGenerate(r, c.k.typ)
		tail := r.b[min(r.i, len(r.b)):]
		c.check(t, func(c *fzCase) {
			c.contiguous()
			c.stream(fzChunks{sizes: tail, buf: 16})
		})
		if len(tail) > 0 {
			c = &fzCase{k: c.k, data: c.data, o: c.o, prefill: tail}
			c.check(t, (*fzCase).contiguous)
		}
	})
}

// FuzzEngineDiffStream splits a stream of values at chunk boundaries the
// fuzzer chooses.
func FuzzEngineDiffStream(f *testing.F) {
	fzSkipWithoutNative(f)
	for i, s := range fzSeedDocs {
		for _, k := range []int{i % len(fzKinds), (i * 7) % len(fzKinds)} {
			f.Add([]byte(s), []byte{1}, uint8(k), uint8(0), uint8(1))
			f.Add([]byte(s+" "+s+"\n1"), []byte{3, 1, 7}, uint8(k), uint8(0), uint8(16))
		}
	}
	f.Fuzz(func(t *testing.T, data, sizes []byte, kind, opts, buf uint8) {
		c := &fzCase{k: fzKindOf(kind), data: data, o: fzOptsOf(opts)}
		c.check(t, func(c *fzCase) {
			c.stream(fzChunks{sizes: sizes, buf: 1 + int(buf&127), eofWithData: buf&128 != 0})
			if len(c.fails) > 0 {
				c.fail(fmt.Sprintf("chunks: %v buf: %d", sizes, buf))
			}
		})
	})
}

// FuzzEngineDiffReuse decodes two documents through one Parser and re-reads
// every result after garbage collection. GODEBUG=clobberfree=1 makes a
// prematurely freed backing visible.
func FuzzEngineDiffReuse(f *testing.F) {
	fzSkipWithoutNative(f)
	for i, s := range fzSeedDocs {
		for _, k := range []int{i % len(fzKinds), (i * 11) % len(fzKinds)} {
			f.Add([]byte(s), []byte(fzSeedDocs[(i+k)%len(fzSeedDocs)]), uint8(k), uint8(i&^8), uint8(i))
		}
	}
	f.Fuzz(func(t *testing.T, a, b []byte, kind, opts, mode uint8) {
		c := &fzCase{k: fzKindOf(kind), data: a, o: fzOptsOf(opts)}
		c.check(t, func(c *fzCase) {
			c.reuse(b, mode)
			if len(c.fails) > 0 {
				c.fail(fmt.Sprintf("second: %q mode: %02b", b, mode&3))
			}
		})
	})
}
