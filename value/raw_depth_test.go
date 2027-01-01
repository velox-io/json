package value

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"runtime/debug"
	"testing"
)

// nestShape spells one way to nest containers: level i of a document uses the
// i'th opener, cyclically. Every object level holds its child under "a".
type nestShape struct {
	name    string
	openers []string
}

var nestShapes = []nestShape{
	{"array", []string{`[`}},
	{"object", []string{`{"a":`}},
	{"array_first_mix", []string{`[`, `{"a":`}},
	{"object_first_mix", []string{`{"a":`, `[`, `[`}},
}

// doc nests depth containers around the number 1. An unclosed document ends
// after the number, with every container still open.
func (s nestShape) doc(depth int, closed bool) Raw {
	var b bytes.Buffer
	for i := range depth {
		b.WriteString(s.openers[i%len(s.openers)])
	}
	b.WriteByte('1')
	if closed {
		for i := depth - 1; i >= 0; i-- {
			b.WriteByte(s.openers[i%len(s.openers)][0] + 2) // '}' and ']' follow their openers by two
		}
	}
	return b.Bytes()
}

// checkNestedReaders calls every accessor of doc, a container nested around
// one child. wellFormed says whether doc is within the depth limit and
// closed, in which case the child is reachable, and otherwise is not.
func checkNestedReaders(t *testing.T, doc Raw, wellFormed bool) {
	t.Helper()
	if got, want := doc.Valid(), json.Valid(doc); got != want || got != wellFormed {
		t.Errorf("Valid() = %v, json.Valid() = %v, want %v", got, want, wellFormed)
	}

	isArray := doc[0] == '['
	kind, elems, members := KindObject, 0, 0
	if isArray {
		kind = KindArray
	}
	if wellFormed {
		if isArray {
			elems = 1
		} else {
			members = 1
		}
	}
	if got := doc.Type(); got != kind {
		t.Errorf("Type() = %v, want %v", got, kind)
	}
	if !doc.Exists() {
		t.Error("Exists() = false")
	}
	if got := doc.Len(); got != elems+members {
		t.Errorf("Len() = %d, want %d", got, elems+members)
	}
	if got := doc.Index(0).Exists(); got != (elems == 1) {
		t.Errorf("Index(0).Exists() = %v", got)
	}
	if got := doc.Index(-1).Exists(); got != (elems == 1) {
		t.Errorf("Index(-1).Exists() = %v", got)
	}
	if got := doc.Get("a").Exists(); got != (members == 1) {
		t.Errorf(`Get("a").Exists() = %v`, got)
	}
	if doc.Get("missing").Exists() {
		t.Error(`Get("missing") exists`)
	}
	n := 0
	doc.ForEachElem(func(_ int, e Raw) bool {
		n++
		if !e.Valid() {
			t.Error("ForEachElem passed an invalid element")
		}
		return true
	})
	if n != elems {
		t.Errorf("ForEachElem ran %d times, want %d", n, elems)
	}
	n = 0
	doc.ForEachKey(func(k string, m Raw) bool {
		n++
		if k != "a" || !m.Valid() {
			t.Errorf("ForEachKey passed key %q, valid = %v", k, m.Valid())
		}
		return true
	})
	if n != members {
		t.Errorf("ForEachKey ran %d times, want %d", n, members)
	}

	// No scalar reader accepts a container, at the root or along a path.
	_, isStr := doc.Str()
	_, isInt := doc.Int()
	_, isFloat := doc.Float()
	_, isBool := doc.Bool()
	_, getStr := doc.GetString("a")
	_, getInt := doc.GetInt("a")
	_, getFloat := doc.GetFloat("a")
	_, getBool := doc.GetBool("a")
	if isStr || isInt || isFloat || isBool || getStr || getInt || getFloat || getBool || doc.IsNull() {
		t.Error("a scalar reader accepted a container")
	}

	if len(doc.Bytes()) != len(doc) || len(doc.String()) != len(doc) {
		t.Error("Bytes or String changed the length")
	}
	if b, err := doc.MarshalJSON(); err != nil || !bytes.Equal(b, doc) {
		t.Errorf("MarshalJSON() changed the text or failed: %v", err)
	}
	if _, err := json.Marshal(doc); (err == nil) != wellFormed {
		t.Errorf("json.Marshal error = %v, want success %v", err, wellFormed)
	}
	var back Raw
	if err := back.UnmarshalJSON(doc); err != nil || !bytes.Equal(back, doc) {
		t.Errorf("UnmarshalJSON() changed the text or failed: %v", err)
	}
	if err := json.Unmarshal(doc, &back); (err == nil) != wellFormed {
		t.Errorf("json.Unmarshal error = %v, want success %v", err, wellFormed)
	}
}

func TestRawDepthLimit(t *testing.T) {
	for _, shape := range nestShapes {
		t.Run(shape.name, func(t *testing.T) {
			for _, depth := range []int{9999, 10000, 10001} {
				checkNestedReaders(t, shape.doc(depth, true), depth <= 10000)
				checkNestedReaders(t, shape.doc(depth, false), false)
			}
		})
	}
}

// TestRawDepthLimitPassedOver puts the deep value ahead of the one asked for,
// so the accessors skip it. The containers around it count toward the limit.
func TestRawDepthLimitPassedOver(t *testing.T) {
	for _, shape := range nestShapes {
		t.Run(shape.name, func(t *testing.T) {
			for _, depth := range []int{9998, 9999, 10000} {
				deep := string(shape.doc(depth, true))
				want := depth+1 <= 10000

				obj := val(`{"deep":` + deep + `,"s":"x","i":7,"f":1.5,"b":true}`)
				if got := obj.Valid(); got != want || got != json.Valid(obj) {
					t.Errorf("depth %d: object Valid() = %v, want %v", depth, got, want)
				}
				if s, ok := obj.GetString("s"); ok != want || (ok && s != "x") {
					t.Errorf("depth %d: GetString = %q, %v, want %v", depth, s, ok, want)
				}
				if i, ok := obj.GetInt("i"); ok != want || (ok && i != 7) {
					t.Errorf("depth %d: GetInt = %d, %v, want %v", depth, i, ok, want)
				}
				if f, ok := obj.GetFloat("f"); ok != want || (ok && f != 1.5) {
					t.Errorf("depth %d: GetFloat = %v, %v, want %v", depth, f, ok, want)
				}
				if b, ok := obj.GetBool("b"); ok != want || (ok && !b) {
					t.Errorf("depth %d: GetBool = %v, %v, want %v", depth, b, ok, want)
				}

				arr := val(`[` + deep + `,7]`)
				for _, idx := range []int{1, -1} {
					if i, ok := arr.Index(idx).Int(); ok != want || (ok && i != 7) {
						t.Errorf("depth %d: Index(%d) = %d, %v, want %v", depth, idx, i, ok, want)
					}
				}
			}
		})
	}
}

// TestRawExtremeDepth runs in a child process: a scanner that recurses per
// level without a limit overflows the stack there, which kills the process.
func TestRawExtremeDepth(t *testing.T) {
	const env = "VJ_RAW_EXTREME_DEPTH"
	if os.Getenv(env) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.timeout=120s")
		cmd.Env = append(os.Environ(), env+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child: %v\n%s", err, out[:min(len(out), 2000)])
		}
		return
	}
	// The limit keeps the scanner far below this, and a regression crosses it
	// before the default 1 GB is committed.
	debug.SetMaxStack(64 << 20)

	const depth = 8_000_000
	if Raw(bytes.Repeat([]byte("["), depth)).Valid() {
		t.Error("Valid() = true for bare openers")
	}
	for _, shape := range nestShapes {
		checkNestedReaders(t, shape.doc(depth, true), false)
		checkNestedReaders(t, shape.doc(depth, false), false)
	}
}
