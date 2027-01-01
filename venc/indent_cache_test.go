package venc

import (
	"bytes"
	"encoding/json"
	"strconv"
	"testing"
)

func indentTplEntries() (n int) {
	indentTplCache.Range(func(any, any) bool { n++; return true })
	return n
}

func resetIndentTpls() {
	indentTplCache.Clear()
	indentTplCount.Store(0)
}

// A prefix can come from request data, so distinct pairs must not accumulate.
func TestIndentTplCacheIsBounded(t *testing.T) {
	resetIndentTpls()
	t.Cleanup(resetIndentTpls)
	type inner struct{ B []int }
	v := struct {
		A int
		I inner
	}{1, inner{[]int{1, 2}}}

	// Two rounds: a pattern past the bound must also work when it returns.
	for range 2 {
		for i := range 4 * maxIndentTpls {
			prefix := strconv.Itoa(i)
			got, err := MarshalIndent(&v, prefix, "  ")
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.MarshalIndent(&v, prefix, "  ")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("prefix %q:\n%s\nwant\n%s", prefix, got, want)
			}
		}
	}
	if n := indentTplEntries(); n > maxIndentTpls {
		t.Errorf("%d templates cached, want at most %d", n, maxIndentTpls)
	}
}

// Repeated use of one pattern builds nothing, cached or not.
func TestIndentTplReuseDoesNotAllocate(t *testing.T) {
	resetIndentTpls()
	t.Cleanup(resetIndentTpls)
	check := func(name, prefix string) {
		t.Helper()
		es := &encodeState{}
		es.buildIndentTpl(prefix, "  ")
		if n := testing.AllocsPerRun(100, func() { es.buildIndentTpl(prefix, "  ") }); n != 0 {
			t.Errorf("%s: %v allocs per build", name, n)
		}
	}
	check("cached", "")
	for i := range maxIndentTpls {
		(&encodeState{}).buildIndentTpl(strconv.Itoa(i), "  ")
	}
	check("past the bound", "x")
	if _, ok := indentTplCache.Load("x\x00  "); ok {
		t.Error("a pattern past the bound was cached")
	}
}
