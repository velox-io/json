package bind

import (
	"io"
	"math/rand"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/internal/valueabi"
	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vbind"
)

type abLeaf struct {
	X []int `json:"x"`
}

// abInline copies its discriminator once, from the merged tape.
type abInline struct {
	T string `json:"t"`
	D any    `json:",embed" vjson:"variant=t"`
}

// abQuoted re-parses it instead.
type abQuoted struct {
	T string `json:"t,string"`
	D any    `json:",embed" vjson:"variant=t"`
}

// abTwice hands the same key to a case with a discriminator of its own.
type abTwice struct {
	T string `json:"t"`
	D any    `json:",embed" vjson:"variant=t"`
}
type abTwiceCase struct {
	T string `json:"t"`
	V any    `json:"v" vjson:"variant=t"`
}

// abDeferred binds a `,string` field from the tape when v precedes t.
type abDeferred struct {
	T string `json:"t"`
	V any    `json:"v" vjson:"variant=t"`
}
type abDeferredCase struct {
	Q string `json:"q,string"`
}

// abSelf unfolds into itself, so native's descent limit ends the chain.
type abSelf struct {
	T string `json:"t"`
	D any    `json:",embed" vjson:"variant=t"`
}

// abRec nests a host per level.
type abRec struct {
	T string `json:"t"`
	D any    `json:",embed" vjson:"variant=t"`
}
type abRecCase struct {
	I *abRec `json:"i"`
	X []int  `json:"x"`
}

type abNested struct {
	In struct {
		H  abInline            `json:"h"`
		HS []abInline          `json:"hs"`
		M  map[string]abInline `json:"m"`
	} `json:"in"`
}

func init() {
	vbind.DefineVariantCases[abInline, struct {
		_ abLeaf `case:"authentication"`
		_ abLeaf
	}]()
	vbind.DefineVariantCases[abQuoted, struct {
		_ abLeaf
	}]()
	vbind.DefineVariantCases[abTwice, struct {
		_ abTwiceCase
	}]()
	vbind.DefineVariantCases[abTwiceCase, struct {
		_ abLeaf
	}]()
	vbind.DefineVariantCases[abDeferred, struct {
		_ abDeferredCase `case:"a"`
	}]()
	vbind.DefineVariantCases[abSelf, struct {
		_ abSelf
	}]()
	vbind.DefineVariantCases[abRec, struct {
		_ abRecCase `case:"a"`
	}]()
}

// strBoundLens are body lengths around the SIMD chunk, the arena tail, the
// case lookup limit, and the streaming arena floor.
var strBoundLens = []int{0, 1, 14, 31, 32, 33, 62, 63, 64, 65, 127, 128, 129, 1000, 4030, 4031, 4032, 4033, 4096, 5000}

// checkArenaCaps reports a bind that used more of an arena than it has.
func checkArenaCaps(t *testing.T, p *Parser) {
	t.Helper()
	m := machineOf(p)
	if m.Core.StrUsed > m.Alloc.StrArenaCap {
		t.Errorf("string arena: used %d of %d", m.Core.StrUsed, m.Alloc.StrArenaCap)
	}
	// The ABI view may report one level's share of the arena.
	if room := m.Alloc.TapeArenaCap * uint64(p.tt.TapeLevels); m.Alloc.TapeUsed > room {
		t.Errorf("tape arena: used %d of %d", m.Alloc.TapeUsed, room)
	}
}

// runStrBound binds doc through every input path of a Parser whose string
// arena holds exactly the source bound, the room a used Parser may have left.
func runStrBound[T any](t *testing.T, doc string) {
	t.Helper()
	p, err := NewParser[T]()
	if err != nil {
		t.Fatal(err)
	}
	exact := len(doc) + vbind.StrArenaTail
	paths := map[string]func(v *T) error{
		"contiguous": func(v *T) error { return p.Unmarshal([]byte(doc), v) },
		"padded":     func(v *T) error { return p.UnmarshalPadded(Pad([]byte(doc)), v) },
		"feed":       func(v *T) error { return p.UnmarshalFeed(strings.NewReader(doc), v) },
		"feed small": func(v *T) error {
			var parts []string
			for s := doc; s != ""; {
				k := min(len(s), max(7, len(doc)/9))
				parts, s = append(parts, s[:k]), s[k:]
			}
			return p.UnmarshalFeed(&partsReader{parts: parts}, v)
		},
	}
	for name, bind := range paths {
		for _, strCap := range []int{exact, max(exact, feedArenaFloor), exact + 1} {
			c := setArenas(p, strCap, 8*len(doc)+4096, 8*len(doc)+4096)
			var v T
			c.check(t, p, func() error { return bind(&v) })
			checkArenaCaps(t, p)
		}
		if t.Failed() {
			t.Fatalf("%s: doc of %d bytes: %.80s", name, len(doc), doc) // before the heap is at stake
		}
		// Repeated binds consume the headroom of whatever arena Go chose.
		for range 12 {
			var v T
			if err := bind(&v); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			checkArenaCaps(t, p)
		}
		if t.Failed() {
			t.Fatalf("%s: doc of %d bytes: %.80s", name, len(doc), doc)
		}
	}
}

func TestStrArenaBoundVariants(t *testing.T) {
	needNativeBinder(t)
	for _, n := range strBoundLens {
		s := strings.Repeat("b", n)
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			runStrBound[abInline](t, `{"t":"`+s+`"}`)
			runStrBound[abInline](t, `{"t":"`+s+`","t":"`+s+`"}`)
			runStrBound[abQuoted](t, `{"t":"\"`+s+`\""}`)
			runStrBound[abTwice](t, `{"t":"`+s+`"}`)
			runStrBound[abTwice](t, `{"t":"x","t":"`+s+`"}`)
			runStrBound[abDeferred](t, `{"v":{"q":"\"`+s+`\""},"t":"a"}`)
			runStrBound[abNested](t, `{"in":{"h":{"t":"`+s+`"},"hs":[{"t":"`+s+`"},{"t":"`+s+`"}],"m":{"k":{"t":"`+s+`"}}}}`)
			runStrBound[abRec](t, `{"t":"a","i":{"t":"a","i":{"t":"a"}}}`)
		})
	}
}

// Ordinary short discriminators overflow as well: every host copies one.
func TestStrArenaBoundHostSlices(t *testing.T) {
	needNativeBinder(t)
	for _, n := range []int{1, 2, 7, 8, 9, 100, 160, 1000} {
		doc := "[" + strings.Repeat(`{"type":"authentication"},`, n-1) + `{"type":"authentication"}]`
		runStrBound[[]abInlineType](t, doc)
		runStrBound[[]abInline](t, strings.ReplaceAll(doc, "type", "t"))
	}
}

type abInlineType struct {
	T string `json:"type"`
	D any    `json:",embed" vjson:"variant=type"`
}

func init() {
	vbind.DefineVariantCases[abInlineType, struct {
		_ abLeaf `case:"authentication"`
	}]()
}

// UnmarshalValue owns its arena, so only the used extent can show an overrun.
func TestStrArenaBoundValue(t *testing.T) {
	needNativeBinder(t)
	inSubprocess(t, func(t *testing.T) {
		for _, n := range strBoundLens {
			s := strings.Repeat("b", n)
			valueStrBound[abInline](t, `{"t":"`+s+`"}`)
			valueStrBound[abQuoted](t, `{"t":"\"`+s+`\""}`)
			valueStrBound[abTwice](t, `{"t":"`+s+`"}`)
			valueStrBound[[]abTwice](t, `[{"t":"`+s+`"},{"t":"`+s+`"}]`)
			valueStrBound[abNested](t, `{"in":{"hs":[{"t":"`+s+`"},{"t":"`+s+`"}]}}`)
		}
	})
}

func valueStrBound[T any](t *testing.T, doc string) {
	t.Helper()
	v, err := dom.Parse([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewParser[T]()
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		var out T
		if err := p.UnmarshalValue(v, &out); err != nil {
			t.Fatalf("%.60s: %v", doc, err)
		}
		checkArenaCaps(t, p)
	}
}

type abStream struct {
	Items stream.Stream[abInline] `json:"items"`
}

// A scope reserves in views of its own.
func TestStrArenaBoundStreamScope(t *testing.T) {
	needNativeBinder(t)
	inSubprocess(t, func(t *testing.T) {
		for _, n := range strBoundLens {
			for _, elems := range []int{1, 5, 40} {
				e := `{"t":"` + strings.Repeat("b", n) + `"}`
				doc := `{"items":[` + strings.Repeat(e+",", elems-1) + e + `]}`
				p, err := NewParser[abStream]()
				if err != nil {
					t.Fatal(err)
				}
				for _, feed := range []bool{false, true} {
					var h abStream
					got := 0
					h.Items.OnRead(func(s stream.Scope[abInline]) error {
						for it := range s.Iter() {
							if derr := it.Decode(); derr != nil {
								return derr
							}
							checkArenaCaps(t, p)
							got += len(it.Target().T)
						}
						return nil
					})
					if feed {
						err = p.UnmarshalFeed(&partsReader{parts: []string{doc[:12], doc[12:]}}, &h)
					} else {
						err = p.Unmarshal([]byte(doc), &h)
					}
					if err != nil || got != n*elems {
						t.Errorf("n=%d elems=%d feed=%v: %d bytes, err %v", n, elems, feed, got, err)
					}
				}
			}
		}
	})
}

// inSubprocess runs f in a child process: without the reserve under test it
// writes outside its arena.
func inSubprocess(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	const env = "VELOX_ARENA_BOUND_CHILD"
	if os.Getenv(env) == t.Name() {
		f(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+t.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%.2000s", err, out)
	}
}

// The reserves derive from the number of case descents native nests. The
// header and the blob must both agree with the Go constant.
func TestCaseDescentLimitMatchesNative(t *testing.T) {
	src, err := os.ReadFile("../../native/ndec/impl/ndec/machine.h")
	if err != nil {
		t.Fatal(err)
	}
	def := regexp.MustCompile(`#define BIND_REBIND_STACK_SIZE (\d+)`).FindSubmatch(src)
	if def == nil || string(def[1]) != strconv.Itoa(ndec.BindRebindStackSize) {
		t.Errorf("machine.h defines %q, Go has %d", def, ndec.BindRebindStackSize)
	}

	needNativeBinder(t)
	// abSelf descends once per level into the same object, until the native
	// limit: each walk copies the discriminator "a" and its sentinel.
	p, err := NewParser[abSelf]()
	if err != nil {
		t.Fatal(err)
	}
	c := setArenas(p, 1<<12, 1<<12, 1<<12)
	var v abSelf
	err = p.Unmarshal([]byte(`{"t":"a"}`), &v)
	if err == nil || !strings.Contains(err.Error(), "max depth exceeded") {
		t.Errorf("descent past the limit: %v", err)
	}
	const decoded, copied = 4, 2 // t and a with sentinels, then a alone
	if got, want := int(machineOf(p).Core.StrUsed), decoded+copied*(ndec.BindRebindStackSize+1); got != want {
		t.Errorf("string bytes = %d, want %d for %d descents", got, want, ndec.BindRebindStackSize)
	}
	c.check(t, p, func() error { return nil })

	// abRec nests a host per level: the last allowed binds, one more fails.
	for n := 1; n <= ndec.BindRebindStackSize+3; n++ {
		doc := strings.Repeat(`{"t":"a","i":`, n-1) + `{"t":"a","x":[1]}` + strings.Repeat("}", n-1)
		var r abRec
		err := Unmarshal([]byte(doc), &r)
		if ok := n <= ndec.BindRebindStackSize; ok != (err == nil) {
			t.Errorf("%d nested hosts: %v", n, err)
		}
	}
}

// The reserve follows the type: only what a tree can copy costs memory.
func TestStrCopiesPerType(t *testing.T) {
	limit := vbind.MaxCaseDescents + 1
	for _, c := range []struct {
		name        string
		parser      func() (*Parser, error)
		json, value int
	}{
		{"plain", NewParser[boundStringHost], 0, 0},
		{"quoted field", NewParser[abDeferredCase], 0, 1},
		{"inline", NewParser[abInline], 1, 1},
		{"slice of inline", NewParser[[]abInline], 1, 1},
		{"nested field", NewParser[abNested], 1, 1},
		{"deferred quoted case", NewParser[abDeferred], 1, 1},
		{"inline into variant host", NewParser[abTwice], 2, 2},
		{"unfolds into itself", NewParser[abSelf], limit, limit},
		{"recursive through a field", NewParser[abRec], 1, 1},
	} {
		p, err := c.parser()
		if err != nil {
			t.Fatal(c.name, err)
		}
		if p.tt.StrCopies != c.json || p.tt.TapeBindStrCopies != c.value {
			t.Errorf("%s: copies json=%d value=%d, want %d and %d", c.name, p.tt.StrCopies, p.tt.TapeBindStrCopies, c.json, c.value)
		}
	}
}

func TestStrOffsetLimit(t *testing.T) {
	needNativeBinder(t)
	defer func(old uint64) { maxStrOffset = old }(maxStrOffset)
	maxStrOffset = 1000
	doc := `{"t":"` + strings.Repeat("b", 600) + `"}`
	var v abInline
	if err := Unmarshal([]byte(doc), &v); !isTooLarge(err) {
		t.Errorf("Unmarshal: %v", err)
	}
	var plain boundInner
	if err := NewDecoder(strings.NewReader(`{"k":"` + strings.Repeat("b", 2000) + `"}`)).Decode(&plain); err != nil {
		t.Errorf("a tree without tape has no offsets to overflow: %v", err)
	}
	maxStrOffset = feedArenaFloor
	long := strings.Repeat("a", 6000)
	if err := NewDecoder(strings.NewReader(`{"k":"` + long + `"}`)).Decode(&plain); err != nil {
		t.Errorf("a tree that stores pointers has no offsets to overflow: %v", err)
	}
	// Staged records name their string by offset as well.
	var bytesHost struct{ K []byte }
	if err := NewDecoder(strings.NewReader(`{"K":"` + long + `"}`)).Decode(&bytesHost); !isTooLarge(err) {
		t.Errorf("Decoder into []byte: %v", err)
	}
	var textHost struct{ K feedTextTok }
	if err := NewDecoder(strings.NewReader(`{"K":"` + long + `"}`)).Decode(&textHost); !isTooLarge(err) {
		t.Errorf("Decoder into a TextUnmarshaler: %v", err)
	}
	if err := NewDecoder(strings.NewReader(`{"t":"` + strings.Repeat("b", 3000) + `"}`)).Decode(&v); !isTooLarge(err) {
		t.Errorf("Decoder: %v", err)
	}
}

// One long value over many small windows: open hosts may still copy strings of
// earlier windows, and the growths must fit the provenance table.
func TestStrArenaBoundManyWindows(t *testing.T) {
	needNativeBinder(t)
	inSubprocess(t, func(t *testing.T) {
		const n = 60000
		doc := "[" + strings.Repeat(`{"type":"authentication"},`, n-1) + `{"type":"authentication"}]`
		p, err := NewParser[[]abInlineType]()
		if err != nil {
			t.Fatal(err)
		}
		var parts []string
		for s := doc; s != ""; {
			k := min(len(s), 509)
			parts, s = append(parts, s[:k]), s[k:]
		}
		var v []abInlineType
		if err = p.UnmarshalFeed(&partsReader{parts: parts}, &v); err != nil || len(v) != n {
			t.Fatalf("%d hosts, err %v", len(v), err)
		}
		checkArenaCaps(t, p)
		if c, limit := int(machineOf(p).Alloc.StrArenaCap), 5*len(doc); c > limit {
			t.Errorf("arena of %d bytes for a document of %d", c, len(doc))
		}

		// The discriminator precedes the windows its host stays open for.
		long := `{"t":"` + strings.Repeat("b", 5000) + `","x":[` + strings.Repeat("1,", 9000) + `1]}`
		q, err := NewParser[abInline]()
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []int{100, 5010, 5100, 9000} {
			var h abInline
			if err := q.UnmarshalFeed(&partsReader{parts: []string{long[:k], long[k : k+50], long[k+50:]}}, &h); err != nil {
				t.Fatal(err)
			}
			checkArenaCaps(t, q)
		}
	})
}

type abSink struct {
	N    *abSink     `json:"n"`
	Rest value.Value `json:",embed"`
}

// nestedHosts nests n hosts of abRec around an array of k numbers.
func nestedHosts(n, k int) string {
	return strings.Repeat(`{"t":"a","i":`, n-1) + `{"t":"a","x":[` + strings.Repeat("1,", k) + `1]}` + strings.Repeat("}", n-1)
}

// tapeBind binds doc on a Parser whose tape arena holds words words.
func tapeBind[T any](t *testing.T, doc string, words int, bind func(p *Parser, v *T) error) {
	t.Helper()
	p, err := NewParser[T]()
	if err != nil {
		t.Fatal(err)
	}
	c := setArenas(p, 8*len(doc)+4096, words, 16*len(doc)+4096)
	var v T
	c.check(t, p, func() error { return bind(p, &v) })
	for range 12 {
		var v T
		c.check(t, p, func() error { return bind(p, &v) })
	}
	if t.Failed() {
		t.Fatalf("view of %d words, doc of %d bytes: %.60s", words, len(doc), doc)
	}
}

// A host inside a case collects its entries from the tape of the outer host,
// so the same source bytes land on one merged tape per level.
func TestTapeArenaBoundNestedHosts(t *testing.T) {
	needNativeBinder(t)
	for n := 1; n <= ndec.BindRebindStackSize; n++ {
		for _, k := range []int{0, 1, 10, 500, 5000} {
			doc := nestedHosts(n, k)
			// Views around one level's bound: what a used Parser may have left.
			for _, words := range []int{len(doc) - 1, len(doc) + 2, len(doc) + 3, len(doc) + 64, 2*len(doc) + 6} {
				tapeBind(t, doc, words, func(p *Parser, v *abRec) error { return p.Unmarshal([]byte(doc), v) })
				tapeBind(t, "["+doc+","+doc+"]", 2*words, func(p *Parser, v *[]abRec) error {
					return p.Unmarshal([]byte("["+doc+","+doc+"]"), v)
				})
				tapeBind(t, doc, words, func(p *Parser, v *abRec) error {
					return p.UnmarshalFeed(strings.NewReader(doc), v)
				})
				cut := len(doc) / 2
				tapeBind(t, doc, words, func(p *Parser, v *abRec) error {
					return p.UnmarshalFeed(&partsReader{parts: []string{doc[:cut], doc[cut : cut+1], doc[cut+1:]}}, v)
				})
			}
			v, err := dom.Parse([]byte(doc))
			if err != nil {
				t.Fatal(err)
			}
			src := valueabi.Load(unsafe.Pointer(&v)).Doc.Tape
			for _, words := range []int{(3*len(src) + 1) / 2, 2 * len(src)} {
				tapeBind(t, doc, words, func(p *Parser, r *abRec) error { return p.UnmarshalValue(v, r) })
			}
		}
	}
}

// A window of closing braces opens and closes a tape per byte, three words
// each. The openers arrive in small windows, whose own reserves would otherwise
// leave enough room, on an arena a used Parser has nearly filled.
func TestTapeArenaBoundCloserWindow(t *testing.T) {
	needNativeBinder(t)
	const depth = 250
	open := strings.Repeat(`{"n":`, depth) + "null"
	doc := open + strings.Repeat("}", depth)
	var parts []string
	for s := open; s != ""; {
		k := min(len(s), 50)
		parts, s = append(parts, s[:k]), s[k:]
	}
	parts = append(parts, doc[len(open):])
	for words := 2*depth + 64; words <= 3*depth; words += 31 {
		tapeBind(t, doc, words, func(p *Parser, v *abSink) error {
			return p.UnmarshalFeed(&partsReader{parts: slices.Clone(parts)}, v)
		})
	}
}

type abRecStream struct {
	Items stream.Stream[abRec] `json:"items"`
}

func TestTapeArenaBoundStreamScope(t *testing.T) {
	needNativeBinder(t)
	inSubprocess(t, func(t *testing.T) {
		for n := 1; n <= ndec.BindRebindStackSize; n++ {
			for _, elems := range []int{1, 3, 40} {
				e := nestedHosts(n, 500)
				doc := `{"items":[` + strings.Repeat(e+",", elems-1) + e + `]}`
				for _, feed := range []bool{false, true} {
					p, err := NewParser[abRecStream]()
					if err != nil {
						t.Fatal(err)
					}
					var h abRecStream
					h.Items.OnRead(func(s stream.Scope[abRec]) error {
						for it := range s.Iter() {
							if derr := it.Decode(); derr != nil {
								return derr
							}
							checkArenaCaps(t, p)
						}
						return nil
					})
					if feed {
						err = p.UnmarshalFeed(&partsReader{parts: []string{doc[:12], doc[12:]}}, &h)
					} else {
						err = p.Unmarshal([]byte(doc), &h)
					}
					if err != nil {
						t.Errorf("n=%d elems=%d feed=%v: %v", n, elems, feed, err)
					}
				}
			}
		}
	})
}

func TestTapeLevelsPerType(t *testing.T) {
	limit := vbind.MaxCaseDescents + 1
	for _, c := range []struct {
		name   string
		parser func() (*Parser, error)
		want   int
	}{
		{"plain", NewParser[boundStringHost], 1},
		{"value", NewParser[boundValueHost], 1},
		{"recursive sink", NewParser[abSink], 1},
		{"inline", NewParser[abInline], 1},
		{"slice of inline", NewParser[[]abInline], 1},
		{"inline into variant host", NewParser[abTwice], 2},
		{"recursive through a case", NewParser[abRec], limit},
		{"unfolds into itself", NewParser[abSelf], limit},
	} {
		p, err := c.parser()
		if err != nil {
			t.Fatal(c.name, err)
		}
		if p.tt.TapeLevels != c.want {
			t.Errorf("%s: %d levels, want %d", c.name, p.tt.TapeLevels, c.want)
		}
	}
}

// abMix reaches itself through every edge a walk can take: a field, a slice, a
// map, a sibling variant, and a kindof, with a sink beside the inline case.
type abMix struct {
	T    string      `json:"t"`
	D    any         `json:",embed" vjson:"variant=t"`
	Rest value.Value `json:",embed"`
}
type abMixCase struct {
	I *abMix           `json:"i"`
	L []abMix          `json:"l"`
	M map[string]abMix `json:"m"`
	S *abMixSib        `json:"s"`
	Q string           `json:"q,string"`
	V value.Value      `json:"v"`
}
type abMixSib struct {
	V any    `json:"v" vjson:"variant=t"`
	T string `json:"t"`
	K any    `json:"k" vjson:"kindof"`
}
type abMixSibCase struct {
	H *abMix `json:"i"`
	Q string `json:"q,string"`
}

func init() {
	vbind.DefineVariantCases[abMix, struct {
		_ abMixCase `case:"a"`
		_ abMixSib
	}]()
	vbind.DefineVariantCases[abMixSib, struct {
		_ abMixSibCase `case:"a"`
		_ abMixSibCase
	}]()
	vbind.DefineKindofCases[abMixSib, struct{ object abMixCase }]()
}

func randMix(r *rand.Rand, b *strings.Builder, depth int) {
	str := func() { b.WriteString(`"` + strings.Repeat("z", r.Intn(4)*r.Intn(12)) + `"`) }
	b.WriteByte('{')
	for i, n := 0, r.Intn(6); i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		obj := func(pre, post string) {
			b.WriteString(pre)
			if depth > 0 {
				randMix(r, b, depth-1)
			} else {
				b.WriteString("{}")
			}
			b.WriteString(post)
		}
		switch r.Intn(11) {
		case 0, 1:
			b.WriteString(`"t":"a"`)
		case 2:
			b.WriteString(`"t":`)
			str()
		case 3:
			obj(`"i":`, "")
		case 4:
			obj(`"l":[`, ",{},{}]")
		case 5:
			obj(`"m":{"":`, "}")
		case 6:
			obj(`"s":`, "")
		case 7:
			obj(`"v":`, "")
		case 8:
			obj(`"k":`, "")
		case 9:
			b.WriteString(`"q":"\"` + strings.Repeat("z", r.Intn(30)) + `\""`)
		default:
			b.WriteString(`"":[1,1.5,{},[]]`)
		}
	}
	b.WriteByte('}')
}

// markReader splits doc at random and records, at each refill, how much of the
// arenas was used and how many bytes were still unconsumed.
type markReader struct {
	r     *rand.Rand
	p     *Parser
	rest  string
	marks [][3]int
}

func (m *markReader) Read(b []byte) (int, error) {
	if m.rest == "" {
		return 0, io.EOF
	}
	if f := m.p.feed; f.base+uint64(f.n) > 0 {
		c := machineOf(m.p)
		m.marks = append(m.marks, [3]int{int(c.Core.StrUsed), int(c.Alloc.TapeUsed), f.n + len(m.rest)})
	}
	n := copy(b, m.rest[:1+m.r.Intn(len(m.rest))])
	m.rest = m.rest[n:]
	return n, nil
}

// The formulas themselves, over random documents: every arena is far larger
// than needed, so a wrong bound is reported and harms nothing.
func TestArenaBoundFormulas(t *testing.T) {
	needNativeBinder(t)
	// A tree of many levels has slack that would hide a loose single level, so
	// single level trees with a dual view, a sink, and a plain Value run too.
	t.Run("mixed", func(t *testing.T) { arenaBoundFormulas[abMix](t, 1000, "", "") })
	t.Run("dual", func(t *testing.T) { arenaBoundFormulas[abDual](t, 1000, "", "") })
	t.Run("dual slice", func(t *testing.T) { arenaBoundFormulas[[]abDual](t, 1000, "[{},", ",{}]") })
	t.Run("sink", func(t *testing.T) { arenaBoundFormulas[abSink](t, 1000, `{"n":`, "}") })
	t.Run("value", func(t *testing.T) { arenaBoundFormulas[value.Value](t, 1000, "[1,", ",1]") })
}

type abDual struct {
	T    string            `json:"t"`
	D    any               `json:",embed" vjson:"variant=t"`
	Rest value.Value       `json:",embed"`
	I    *abDual           `json:"i"`
	L    []abDual          `json:"l"`
	M    map[string]abDual `json:"m"`
}

func init() {
	vbind.DefineVariantCases[abDual, struct {
		_ abLeaf
	}]()
}

func arenaBoundFormulas[T any](t *testing.T, rounds int, pre, post string) {
	r := rand.New(rand.NewSource(1))
	p, err := NewParser[T]()
	if err != nil {
		t.Fatal(err)
	}
	bound, worst := 0, 0.0
	for range rounds {
		var b strings.Builder
		b.WriteString(pre)
		randMix(r, &b, 5)
		b.WriteString(post)
		doc := b.String()
		n := len(doc)
		big := 200*n + 1<<14
		check := func(what string, used, limit int) {
			if used > limit {
				t.Fatalf("%s: used %d, bound %d, doc %s", what, used, limit, doc)
			}
			worst = max(worst, float64(used)/float64(limit))
		}
		// Slack for constants would hide a bound that is loose on small documents.
		const slack = 64

		p.alloc.StrArena, p.alloc.TapeArena = make([]byte, big), make([]uint64, big)
		var v T
		if p.Unmarshal([]byte(doc), &v) == nil {
			bound++
		}
		m := machineOf(p)
		check("contiguous strings", int(m.Core.StrUsed), p.tt.StrArenaBound(n)-slack)
		check("contiguous tape", int(m.Alloc.TapeUsed), int(m.Alloc.TapeNeed)*p.tt.TapeLevels)
		check("scoped tape", int(m.Alloc.TapeUsed), scopeTapeBound(p, n))

		p.alloc.StrArena, p.alloc.TapeArena = make([]byte, big), make([]uint64, big)
		mr := &markReader{r: r, p: p, rest: doc}
		var fv T
		_ = p.UnmarshalFeed(mr, &fv)
		str, tape := int(m.Core.StrUsed), int(m.Alloc.TapeUsed)
		check("feed strings", str, p.tt.StrArenaBound(n)-slack)
		check("feed tape", tape, p.tt.TapeBound(n)-slack)
		for _, k := range mr.marks {
			check("feed strings from a refill", str, p.tt.StrArenaBound(k[0]+k[2])-slack)
			check("feed tape from a refill", tape, p.tt.TapeBoundFrom(k[1], k[2])-slack)
		}

		dv, derr := dom.Parse([]byte(doc))
		if derr != nil {
			t.Fatal(derr)
		}
		p.alloc.TapeArena = make([]uint64, big)
		var out T
		_ = p.UnmarshalValue(dv, &out)
		words := len(valueabi.Load(unsafe.Pointer(&dv)).Doc.Tape)
		perLevel := (3*words + 1) / 2
		check("value tape", int(m.Alloc.TapeUsed), p.tt.TapeLevels*perLevel)
		checkArenaCaps(t, p)
	}
	t.Logf("levels %d, string copies %d: %d of %d documents bound, tightest ratio %.2f",
		p.tt.TapeLevels, p.tt.StrCopies, bound, rounds, worst)
	if bound < rounds/10 {
		t.Errorf("only %d documents bound", bound)
	}
}

func TestScanBoundFits(t *testing.T) {
	if !scanBoundFits([]byte(`{"a":[1,2]}`)) {
		t.Error("a small source must be measured")
	}
}
