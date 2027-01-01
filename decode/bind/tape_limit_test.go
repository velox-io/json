package bind

import (
	"io"
	"math"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
)

// The seam distance limit rejects an input after its drive has borrowed the
// source and the destination. These tests lower the limit, so the rejection
// needs no gigabyte input.

const testSeamLimit = 256

func lowerSeamLimit(t *testing.T) {
	t.Helper()
	needNativeBinder(t)
	old := maxSeamDistance
	maxSeamDistance = testSeamLimit
	t.Cleanup(func() { maxSeamDistance = old })
}

type tapeLimitDoc struct {
	S string      `json:"s"`
	V value.Value `json:"v"`
}

type tapeLimitStream struct {
	Items stream.Stream[tapeLimitDoc] `json:"items"`
}

func intArrayJSON(n int) string { return "[" + strings.Repeat("1,", n-1) + "1]" }

// collectable reports whether every probe clears within a few collections.
func collectable(probes ...func() bool) bool {
	for range 10 {
		runtime.GC()
		live := false
		for _, gone := range probes {
			live = live || !gone()
		}
		if !live {
			return true
		}
	}
	return false
}

func weakGone[T any](p *T) func() bool {
	w := weak.Make(p)
	return func() bool { return w.Value() == nil }
}

func isTooLarge(err error) bool {
	return err != nil && strings.Contains(err.Error(), "input too large")
}

func TestTapeLimitRejectionReleasesBorrows(t *testing.T) {
	// The oversized source Value is built before the limit drops.
	var big value.Value
	if err := Unmarshal([]byte(`{"v":`+intArrayJSON(400)+`}`), &big); err != nil {
		t.Fatal(err)
	}
	lowerSeamLimit(t)
	doc := `{"s":"a\n","v":` + intArrayJSON(400) + `}`

	for _, tc := range []struct {
		name string
		run  func(p *Parser, in []byte, dst *tapeLimitDoc) error
	}{
		{"copied", func(p *Parser, in []byte, dst *tapeLimitDoc) error { return p.Unmarshal(in, dst) }},
		{"padded", func(p *Parser, in []byte, dst *tapeLimitDoc) error { return p.UnmarshalPadded(Pad(in), dst) }},
		{"feed", func(p *Parser, in []byte, dst *tapeLimitDoc) error {
			return p.UnmarshalFeed(strings.NewReader(string(in)), dst)
		}},
		{"value", func(p *Parser, _ []byte, dst *tapeLimitDoc) error { return p.UnmarshalValue(big, dst) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewParser[tapeLimitDoc]()
			if err != nil {
				t.Fatal(err)
			}
			m := machineOf(p)
			// Leaves string and tape extents behind for the rejected call to
			// mistake for its own.
			var first tapeLimitDoc
			if err := p.Unmarshal([]byte(`{"s":"first\n","v":["x\n"]}`), &first); err != nil {
				t.Fatal(err)
			}

			srcGone, dstGone := func() (func() bool, func() bool) {
				in, dst := []byte(doc), new(tapeLimitDoc)
				if err := tc.run(p, in, dst); !isTooLarge(err) {
					t.Fatalf("got %v, want the input too large error", err)
				}
				return weakGone(&in[0]), weakGone(dst)
			}()

			if p.src != nil || p.pathSrc != nil || p.aliasSrc != nil || p.feed != nil {
				t.Error("the Parser still holds the rejected call's input")
			}
			if m.Ctx.Src != nil || m.Ctx.RootDst != nil || m.Alloc.ValueDoc != nil {
				t.Error("the machine still holds the rejected call's borrows")
			}
			if n := p.alloc.RetainMark(); n != 0 {
				t.Errorf("%d backings stay staged after the rejection", n)
			}
			// A contiguous drive learns its need from the scan, so the initial
			// guess may have grown the arena, within the limit.
			if c := cap(p.alloc.TapeArena); c > testSeamLimit {
				t.Errorf("a rejected input left a %d-word tape arena", c)
			}
			if !collectable(srcGone, dstGone) {
				t.Error("the rejected call's input or destination stays reachable from the Parser")
			}

			var next tapeLimitDoc
			if err := p.Unmarshal([]byte(`{"s":"next\n","v":["y\n"]}`), &next); err != nil {
				t.Fatalf("small document after the rejection: %v", err)
			}
			elem := first.V.Index(0)
			if s, _ := elem.Str(); first.S != "first\n" || s != "x\n" {
				t.Errorf("earlier result changed: %q %q", first.S, s)
			}
			elem = next.V.Index(0)
			if s, _ := elem.Str(); next.S != "next\n" || s != "y\n" {
				t.Errorf("next result wrong: %q %q", next.S, s)
			}
		})
	}
}

// A rejected call must not seal the previous call's string extent.
func TestTapeLimitRejectionKeepsStringArena(t *testing.T) {
	lowerSeamLimit(t)
	p, err := NewParser[tapeLimitDoc]()
	if err != nil {
		t.Fatal(err)
	}
	var v tapeLimitDoc
	// The padding sizes the string arena past every later need.
	if err := p.Unmarshal([]byte(`{"s":"`+strings.Repeat(`\n`, 50)+`"}`+strings.Repeat(" ", 4000)), &v); err != nil {
		t.Fatal(err)
	}
	before := cap(p.alloc.StrArena)
	for range 5 {
		if err := p.Unmarshal([]byte(`{"v":`+intArrayJSON(400)+`}`), &v); !isTooLarge(err) {
			t.Fatalf("got %v, want the input too large error", err)
		}
	}
	if after := cap(p.alloc.StrArena); after != before {
		t.Errorf("rejected calls consumed %d string arena bytes", before-after)
	}
}

// An input whose own need fits is accepted though the amortized arena would
// pass the limit.
func TestTapeLimitIgnoresHeadroom(t *testing.T) {
	lowerSeamLimit(t)
	src := `{"v":` + intArrayJSON(40) + `}`
	for name, run := range map[string]func(p *Parser, dst *tapeLimitDoc) error{
		"contiguous": func(p *Parser, dst *tapeLimitDoc) error { return p.Unmarshal([]byte(src), dst) },
		"feed": func(p *Parser, dst *tapeLimitDoc) error {
			return p.UnmarshalFeed(strings.NewReader(src), dst)
		},
	} {
		p, err := NewParser[tapeLimitDoc]()
		if err != nil {
			t.Fatal(err)
		}
		var v tapeLimitDoc
		if err := run(p, &v); err != nil || v.V.Len() != 40 {
			t.Errorf("%s: err %v, len %d", name, err, v.V.Len())
		}
		if c := cap(p.alloc.TapeArena); c > testSeamLimit {
			t.Errorf("%s: %d-word arena exceeds the limit", name, c)
		}
	}
}

func TestTapeLimitDecoderAndStream(t *testing.T) {
	lowerSeamLimit(t)
	d := NewDecoder(strings.NewReader(`{"v":` + intArrayJSON(400) + "}\n"))
	dstGone := func() func() bool {
		dst := new(tapeLimitDoc)
		if err := d.Decode(dst); !isTooLarge(err) {
			t.Fatalf("Decoder: got %v, want the input too large error", err)
		}
		return weakGone(dst)
	}()
	if n := d.parser.alloc.RetainMark(); n != 0 {
		t.Errorf("Decoder: %d backings stay staged", n)
	}
	if !collectable(dstGone) {
		t.Error("Decoder: destination stays reachable")
	}
	runtime.KeepAlive(d)

	// The stream's own bound is rejected while the root arena fits.
	p, err := NewParser[tapeLimitStream]()
	if err != nil {
		t.Fatal(err)
	}
	var h tapeLimitStream
	h.Items.OnRead(func(stream.Scope[tapeLimitDoc]) error { return nil })
	if err := p.Unmarshal([]byte(`{"items":[{"s":"`+strings.Repeat("a", 600)+`"}]}`), &h); !isTooLarge(err) {
		t.Fatalf("stream: got %v, want the input too large error", err)
	}
	if n := p.alloc.RetainMark(); n != 0 || len(p.streamScopes) != 0 {
		t.Errorf("stream: %d backings staged, %d scopes open", n, len(p.streamScopes))
	}
	var eof tapeLimitDoc
	if err := NewDecoder(strings.NewReader(" ")).Decode(&eof); err != io.EOF {
		t.Errorf("empty input: %v", err)
	}
}

// The ABI carries the ceiling in 32 bits. A wrapped one would let native
// reserve less tape than the document writes.
func TestTapeCeilingSaturates(t *testing.T) {
	lowerSeamLimit(t)
	p, err := NewParser[tapeLimitDoc]()
	if err != nil {
		t.Fatal(err)
	}
	m := machineOf(p)
	if _, err := p.syncTapeDrive(m, 1<<32); err != nil {
		t.Fatal(err)
	}
	if m.Alloc.TapeNeed != math.MaxUint32 {
		t.Errorf("tape ceiling = %d, want saturation", m.Alloc.TapeNeed)
	}
}
