package tests

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/native/ndec"
)

// closedRootEntries are the entries that judge a complete document.
var closedRootEntries = []struct {
	name   string
	accept func([]byte) bool
}{
	{"Valid", vjson.Valid},
	{"dom.Parse", func(b []byte) bool { _, err := dom.Parse(b); return err == nil }},
	{"Unmarshal", func(b []byte) bool { var v any; return vjson.Unmarshal(b, &v) == nil }},
	{"Compact", func(b []byte) bool { return vjson.Compact(new(bytes.Buffer), b) == nil }},
	{"Indent", func(b []byte) bool { return vjson.Indent(new(bytes.Buffer), b, "", " ") == nil }},
}

// inSubprocess reruns the calling test in a child process and reports whether
// the caller is that child. A walker that writes out of bounds kills its
// process, which the parent then reports as a failure of this test alone.
func inSubprocess(t *testing.T) bool {
	t.Helper()
	const env = "VJSON_CLOSED_ROOT_CHILD"
	if os.Getenv(env) == t.Name() {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+t.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%.4000s", err, out)
	}
	return false
}

func checkClosedRoot(t *testing.T, in string) {
	t.Helper()
	want := json.Valid([]byte(in))
	for _, e := range closedRootEntries {
		if got := e.accept([]byte(in)); got != want {
			t.Errorf("%s(%.60q, len %d) accepts = %v, encoding/json %v", e.name, in, len(in), got, want)
		}
	}
}

// Every sequence of up to four tokens after a complete root gets the verdict
// of encoding/json.
func TestClosedRoot_Suffixes(t *testing.T) {
	if !inSubprocess(t) {
		return
	}
	tokens := []string{"]", "}", "[", "{", ",", ":", "1", `"a"`, "null"}
	var walk func(in string, left int)
	walk = func(in string, left int) {
		checkClosedRoot(t, in)
		if left == 0 {
			return
		}
		for _, tok := range tokens {
			walk(in+tok, left-1)
		}
	}
	for _, root := range []string{`[1]`, `{"a":1}`, `[]`, `{}`, `1`, `"s"`} {
		walk(root, 4)
	}
}

// Runs of closers past the root, then an open: each length moves the write a
// walker without the root check would make to another offset.
func TestClosedRoot_CloserRuns(t *testing.T) {
	if !inSubprocess(t) {
		return
	}
	for n := 1; n <= 600; n++ {
		for _, suffix := range []string{"", ",[1", `,{"a":1`, ",1", ",[1]"} {
			checkClosedRoot(t, "[1"+strings.Repeat("]", n)+suffix)
			checkClosedRoot(t, `{"a":1`+strings.Repeat("}", n)+suffix)
			checkClosedRoot(t, "[1"+strings.Repeat("]}", n)+suffix)
		}
	}
}

// Nesting limits are where the entries differ from encoding/json, which
// allows 10000. Valid and dom.Parse open 256 containers and never open an
// empty one; Unmarshal and the native formatter open 255.
func TestClosedRoot_DepthLimits(t *testing.T) {
	limits := map[string]int{"Valid": 256, "dom.Parse": 256, "Unmarshal": 255, "Compact": 255, "Indent": 255}
	if !ndec.Available {
		// The formatter falls back to encoding/json.
		limits["Compact"], limits["Indent"] = 10000, 10000
	}
	for _, d := range []int{254, 255, 256, 257} {
		for _, in := range []string{
			strings.Repeat("[", d) + "1" + strings.Repeat("]", d),
			strings.Repeat(`{"a":`, d) + "1" + strings.Repeat("}", d),
		} {
			for _, e := range closedRootEntries {
				if got, want := e.accept([]byte(in)), d <= limits[e.name]; got != want {
					t.Errorf("%s at depth %d (%.5q) accepts = %v, want %v", e.name, d, in, got, want)
				}
				if e.accept([]byte(in + in[len(in)-1:])) {
					t.Errorf("%s at depth %d accepts an extra closer", e.name, d)
				}
			}
		}
	}
}
