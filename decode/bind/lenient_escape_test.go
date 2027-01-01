package bind

import (
	"strings"
	"testing"
	"testing/iotest"

	"github.com/velox-io/json/vopt"
)

// A skipped token holding a backslash outside a string is one token to the
// scanner, an escaped quote included. The lenient skip does not validate it,
// so it passes however the input is split; the default skip rejects it.
func TestSkipLenient_EscapedQuoteInScalarSplit(t *testing.T) {
	type dst struct{ B int }
	for _, tt := range []struct {
		src     string
		lenient bool
	}{
		{`{"a":\"b}`, true},
		{`{"a":\"b,"B":2}`, true},
		{`{"a":x\"b}`, true},
		{`{"a":\\\"b}`, true},
		{`{"a":[1,\"b,2]}`, true},
		{`{"a":\\"b"}`, false},
	} {
		for _, lenient := range []bool{true, false} {
			want := tt.lenient && lenient
			opt := vopt.SkipLenient(lenient)
			if err := Unmarshal([]byte(tt.src), new(dst), opt); (err == nil) != want {
				t.Errorf("Unmarshal(%s, lenient=%v) error = %v, want accepted = %v", tt.src, lenient, err, want)
			}
			p, err := NewParser[dst]()
			if err != nil {
				t.Fatal(err)
			}
			r := iotest.OneByteReader(strings.NewReader(tt.src))
			if err := p.UnmarshalFeed(r, new(dst), opt); (err == nil) != want {
				t.Errorf("UnmarshalFeed(%s, lenient=%v) error = %v, want accepted = %v", tt.src, lenient, err, want)
			}
		}
	}
}
