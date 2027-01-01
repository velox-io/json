package bind

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/velox-io/json/vopt"
)

// A hook may append to the bytes it receives. Spare capacity would let that
// append overwrite input the walk has not scanned yet, so every path that
// hands bytes to a hook must hand them over with cap equal to len.

func hookBytesExact(b []byte) error {
	if cap(b) != len(b) {
		return fmt.Errorf("hook got len=%d cap=%d for %.40q", len(b), cap(b), b)
	}
	return nil
}

type capJSONHook struct{ N int }

func (h *capJSONHook) UnmarshalJSON(b []byte) error { h.N = len(b); return hookBytesExact(b) }

type capTextHook struct{ N int }

func (h *capTextHook) UnmarshalText(b []byte) error { h.N = len(b); return hookBytesExact(b) }

type capKeyHook struct{ S string }

func (h *capKeyHook) UnmarshalText(b []byte) error { h.S = string(b); return hookBytesExact(b) }

type capIface interface{ UnmarshalJSON([]byte) error }

type hookCapDoc struct {
	J     capJSONHook            `json:"j"`
	JS    []capJSONHook          `json:"js"`
	PJ    *capJSONHook           `json:"pj"`
	T     capTextHook            `json:"t"`
	TEsc  capTextHook            `json:"tesc"`
	TS    []capTextHook          `json:"ts"`
	MV    map[string]capJSONHook `json:"mv"`
	MK    map[capKeyHook]int     `json:"mk"`
	MKEsc map[capKeyHook]int     `json:"mkesc"`
	I     capIface               `json:"i"`
	S     string                 `json:"s"`
}

func hookCapInput() []byte {
	ones := strings.TrimSuffix(strings.Repeat("1 ,", 40), ",")
	texts := strings.TrimSuffix(strings.Repeat(`"ab",`, 40), ",")
	return []byte(`{"j":{"a":[1,2]} ,"js":[` + ones + `],"pj":"x","t":"plain","tesc":"a\nb","ts":[` + texts +
		`],"mv":{"a":1,"b":[2]},"mk":{"k1":1,"k2":2},"mkesc":{"k\n1":1},"i":{"z":0},"s":"tail"}`)
}

// hookCapPaths is every entry point that binds JSON text.
var hookCapPaths = []struct {
	name string
	run  func(p *Parser, in []byte, dst any) error
}{
	{"Unmarshal", func(p *Parser, in []byte, dst any) error { return p.Unmarshal(in, dst) }},
	{"Unmarshal/copy", func(p *Parser, in []byte, dst any) error {
		return p.Unmarshal(in, dst, vopt.ZeroCopy(false))
	}},
	{"UnmarshalPadded", func(p *Parser, in []byte, dst any) error { return p.UnmarshalPadded(Pad(in), dst) }},
	{"UnmarshalPadded/copy", func(p *Parser, in []byte, dst any) error {
		return p.UnmarshalPadded(Pad(in), dst, vopt.ZeroCopy(false))
	}},
	{"Feed", func(p *Parser, in []byte, dst any) error { return p.UnmarshalFeed(bytes.NewReader(in), dst) }},
	// Small chunks cut hook values at window edges, which routes them through
	// the raw scratch.
	{"Feed/chunked", func(p *Parser, in []byte, dst any) error {
		return p.UnmarshalFeed(&chunkReader{data: in, chunk: 7}, dst)
	}},
	{"Decoder", func(_ *Parser, in []byte, dst any) error { return NewDecoder(bytes.NewReader(in)).Decode(dst) }},
	{"Decoder/chunked", func(_ *Parser, in []byte, dst any) error {
		return NewDecoder(&chunkReader{data: in, chunk: 7}).Decode(dst)
	}},
}

func TestHookBytesHaveNoSpareCapacity(t *testing.T) {
	for _, tc := range hookCapPaths {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewParser[hookCapDoc]()
			if err != nil {
				t.Fatal(err)
			}
			v := hookCapDoc{I: &capJSONHook{}}
			if err := tc.run(p, hookCapInput(), &v); err != nil {
				t.Fatal(err)
			}
			if v.J.N == 0 || len(v.JS) != 40 || v.PJ == nil || v.T.N != 5 || v.TEsc.N != 3 || len(v.TS) != 40 ||
				len(v.MV) != 2 || len(v.MK) != 2 || len(v.MKEsc) != 1 || v.I.(*capJSONHook).N == 0 || v.S != "tail" {
				t.Fatalf("a hook did not run: %+v", v)
			}
		})
	}
}

// clobberHook appends as far as the capacity it was given reaches.
type clobberHook struct{}

func (*clobberHook) UnmarshalJSON(b []byte) error {
	_ = append(b, bytes.Repeat([]byte{'a'}, cap(b)-len(b))...)
	return nil
}

type clobberDoc struct {
	H []clobberHook `json:"h"`
	S string        `json:"s"`
}

// The hooks run at a slice growth, while the rest of the document is still
// unscanned.
func TestHookAppendLeavesInputIntact(t *testing.T) {
	doc := []byte(`{"h":[` + strings.Repeat("1,", 200) + `1],"s":"hello","s":"world"}`)
	for _, tc := range hookCapPaths {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewParser[clobberDoc]()
			if err != nil {
				t.Fatal(err)
			}
			in := bytes.Clone(doc)
			var v clobberDoc
			if err := tc.run(p, in, &v); err != nil && !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if v.S != "world" {
				t.Errorf("s = %q, want %q", v.S, "world")
			}
			if !bytes.Equal(in, doc) {
				t.Error("a hook's append changed the caller's input")
			}
		})
	}
}
