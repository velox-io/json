package venc

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"testing"
)

// collectHook collects while the encoder is inside the value that holds it.
type collectHook struct{}

func (collectHook) MarshalJSON() ([]byte, error) {
	runtime.GC()
	return []byte("1"), nil
}

type collectElem struct {
	G collectHook
	S *string
}

func collectElemOf(i int) collectElem {
	s := fmt.Sprintf("value-%032d", i)
	return collectElem{S: &s}
}

//go:noinline
func collectMap[K comparable](n int, key func(int) K) map[K]collectElem {
	m := make(map[K]collectElem)
	for i := range n {
		m[key(i)] = collectElemOf(i)
	}
	return m
}

//go:noinline
func collectSlice(n int) []collectElem {
	s := make([]collectElem, n)
	for i := range s {
		s[i] = collectElemOf(i)
	}
	return s
}

func intKey(i int) int       { return i }
func stringKey(i int) string { return fmt.Sprintf("key-%d", i) }

// The caller's argument is the last reference to each value, so once the
// encoder starts on it, only the encoder keeps it reachable. The sizes cover a
// map of one group and one with tables.
func TestMarshal_ValueOutlivesCallerDuringGC(t *testing.T) {
	for _, n := range []int{3, 40} {
		for name, run := range map[string]func() ([]byte, error){
			"intMap":       func() ([]byte, error) { return Marshal(collectMap(n, intKey)) },
			"stringMap":    func() ([]byte, error) { return Marshal(collectMap(n, stringKey)) },
			"anyIntMap":    func() ([]byte, error) { return Marshal[any](collectMap(n, intKey)) },
			"anyStringMap": func() ([]byte, error) { return Marshal[any](collectMap(n, stringKey)) },
			"nested": func() ([]byte, error) {
				return Marshal(map[int]map[string]collectElem{1: collectMap(n, stringKey)})
			},
			"field": func() ([]byte, error) {
				return Marshal(&struct{ M map[int]collectElem }{collectMap(n, intKey)})
			},
			"slice":    func() ([]byte, error) { return Marshal(collectSlice(n)) },
			"anySlice": func() ([]byte, error) { return Marshal[any](collectSlice(n)) },
			"indent":   func() ([]byte, error) { return MarshalIndent(collectMap(n, intKey), "", " ") },
			"append":   func() ([]byte, error) { return AppendMarshal(nil, collectMap(n, intKey)) },
			"encoder": func() ([]byte, error) {
				return []byte("{}"), EncodeValue(NewEncoder(io.Discard), collectMap(n, intKey))
			},
		} {
			t.Run(fmt.Sprintf("%s/%d", name, n), func(t *testing.T) {
				b, err := run()
				if err != nil {
					t.Fatal(err)
				}
				if name == "encoder" {
					return
				}
				var got any
				if err := json.Unmarshal(b, &got); err != nil {
					t.Fatalf("%v in %.300s", err, b)
				}
				seen := 0
				var walk func(v any)
				walk = func(v any) {
					switch v := v.(type) {
					case map[string]any:
						if s, ok := v["S"].(string); ok {
							var i int
							if _, err := fmt.Sscanf(s, "value-%d", &i); err != nil || i < 0 || i >= n {
								t.Errorf("element reads %q", s)
							}
							seen++
							return
						}
						for _, e := range v {
							walk(e)
						}
					case []any:
						for _, e := range v {
							walk(e)
						}
					}
				}
				walk(got)
				if seen != n {
					t.Errorf("%d elements, want %d", seen, n)
				}
			})
		}
	}
}
