package bind

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vbind"
)

// Native bumps the string and tape arenas without a capacity check, so every
// place that hands it a view must have reserved for all it can still write.
// These tests hand the parser a view that is a prefix of a larger buffer. A
// missing reserve then writes into the rest of that buffer, where the canary
// shows it, rather than into another object of the heap.

const canaryWord = 0x5a5a5a5a5a5a5a5a

type arenaCanary struct {
	str     []byte
	tape    []uint64
	strCap  int
	tapeCap int
}

func setArenas(p *Parser, strCap, tapeCap, spare int) *arenaCanary {
	c := &arenaCanary{strCap: strCap, tapeCap: tapeCap,
		str: bytes.Repeat([]byte{0x5a}, strCap+spare), tape: make([]uint64, tapeCap+spare)}
	for i := range c.tape {
		c.tape[i] = canaryWord
	}
	p.alloc.StrArena = c.str[:strCap:strCap]
	p.alloc.TapeArena = c.tape[:tapeCap:tapeCap]
	return c
}

// check reports writes past either view. run is the parse itself: committing
// an overrun view panics in Go after the damage, which counts as an overrun.
func (c *arenaCanary) check(t *testing.T, p *Parser, run func() error) {
	t.Helper()
	func() {
		defer func() {
			if e := recover(); e != nil {
				t.Errorf("panic: %v", e)
			}
		}()
		if err := run(); err != nil {
			t.Errorf("parse: %v", err)
		}
	}()
	if n := len(bytes.TrimRight(c.str[c.strCap:], "\x5a")); n > 0 {
		t.Errorf("string arena: %d bytes written past a view of %d", n, c.strCap)
	}
	n := len(c.tape) - c.tapeCap
	for n > 0 && c.tape[c.tapeCap+n-1] == canaryWord {
		n--
	}
	if n > 0 {
		t.Errorf("tape arena: %d words written past a view of %d", n, c.tapeCap)
	}
}

// partsReader returns one part per Read, so parts are the feed's windows.
type partsReader struct{ parts []string }

func (r *partsReader) Read(b []byte) (int, error) {
	if len(r.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(b, r.parts[0])
	if r.parts[0] = r.parts[0][n:]; r.parts[0] == "" {
		r.parts = r.parts[1:]
	}
	return n, nil
}

func drainScope[T any](s stream.Scope[T]) error {
	for it := range s.Iter() {
		if err := it.Decode(); err != nil {
			return err
		}
	}
	return nil
}

type scopeExitElem struct {
	K string `json:"k"`
}

type scopeExitHost struct {
	Items stream.Stream[scopeExitElem] `json:"items"`
	Tail  string                       `json:"tail"`
	More  value.Value                  `json:"more"`
}

// The parent views a stream scope displaces were sized for the window at scope
// entry. Root content after the stream binds from a later, larger window.
func TestScopeExitReservesLiveWindow(t *testing.T) {
	needNativeBinder(t)
	const n = 60000
	tail := strings.Repeat("z", n)
	more := "[" + strings.Repeat("1,", n/2) + "1]"
	doc := `{"items":[` + strings.Repeat(`{"k":"a"},`, 100) + `{"k":"a"}],"tail":"` + tail + `","more":` + more + `}`

	bind := func(t *testing.T, decode func(p *Parser, r io.Reader, v *scopeExitHost) error) {
		p, err := NewParser[scopeExitHost]()
		if err != nil {
			t.Fatal(err)
		}
		c := setArenas(p, feedArenaFloor, feedArenaFloor, 4*n)
		var v scopeExitHost
		v.Items.OnRead(drainScope[scopeExitElem])
		c.check(t, p, func() error { return decode(p, &partsReader{parts: []string{doc[:100], doc[100:]}}, &v) })
		if v.Tail != tail || v.More.Len() != n/2+1 {
			t.Errorf("tail %d bytes, more %d elements", len(v.Tail), v.More.Len())
		}
	}
	t.Run("feed", func(t *testing.T) {
		bind(t, func(p *Parser, r io.Reader, v *scopeExitHost) error { return p.UnmarshalFeed(r, v) })
	})
	t.Run("decoder", func(t *testing.T) {
		bind(t, func(p *Parser, r io.Reader, v *scopeExitHost) error {
			d := NewDecoder(r)
			d.parser, d.lastType = p, reflect.TypeFor[scopeExitHost]()
			return d.Decode(v)
		})
	})
}

type scopeExitDiscHost struct {
	T     string             `json:"t"`
	Items stream.Stream[int] `json:"items"`
	V     any                `json:"v" vjson:"variant=t"`
	Tail  string             `json:"tail"`
}

type scopeExitCase struct {
	N int `json:"n"`
}

func init() {
	vbind.DefineVariantCases[scopeExitDiscHost, struct {
		_ scopeExitCase `case:"a"`
	}]()
}

// A discriminator bound before the stream must keep its provenance when the
// parent arena grows across the scope, whether or not elements write strings.
func TestScopeExitKeepsParentDiscriminator(t *testing.T) {
	needNativeBinder(t)
	tail := strings.Repeat("z", 60000)
	doc := `{"t":"a","items":[` + strings.Repeat("1,", 40) + `1],"v":{"n":7},"tail":"` + tail + `"}`
	for _, cut := range []int{20, 60, 90, 104, 110} {
		p, err := NewParser[scopeExitDiscHost]()
		if err != nil {
			t.Fatal(err)
		}
		c := setArenas(p, feedArenaFloor, feedArenaFloor, 1<<18)
		var v scopeExitDiscHost
		v.Items.OnRead(drainScope[int])
		c.check(t, p, func() error {
			return p.UnmarshalFeed(&partsReader{parts: []string{doc[:cut], doc[cut : cut+4], doc[cut+4:]}}, &v)
		})
		if v.V != any(scopeExitCase{N: 7}) || v.T != "a" || v.Tail != tail {
			t.Errorf("cut %d: t=%q v=%+v tail=%d bytes", cut, v.T, v.V, len(v.Tail))
		}
	}
}
