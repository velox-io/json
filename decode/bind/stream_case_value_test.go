package bind

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/internal/valueabi"
	"github.com/velox-io/json/stream"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vbind"
)

type heldCase struct {
	V value.Value `json:"v"`
}

// heldSibling binds its case in place when t comes first, and from the merged
// tape when d does.
type heldSibling struct {
	T string `json:"t"`
	D any    `json:"d" vjson:"variant=t"`
}

type heldInline struct {
	T string `json:"t"`
	D any    `json:",embed" vjson:"variant=t"`
}

type heldStream[T any] struct {
	Items stream.Stream[T] `json:"items"`
}

func init() {
	vbind.DefineVariantCases[heldSibling, struct {
		_ heldCase `case:"a"`
	}]()
	vbind.DefineVariantCases[heldInline, struct {
		_ heldCase `case:"a"`
	}]()
}

func checkHeld[T any](t *testing.T, elem string, data func(*T) any) {
	const n = 3000
	var b strings.Builder
	for i := range n {
		b.WriteString("," + strings.ReplaceAll(elem, "#", fmt.Sprintf(`[%d,"s%d"]`, i, i)))
	}
	doc := `{"items":[` + b.String()[1:] + `]}`
	for name, decode := range map[string]func(v *heldStream[T]) error{
		"contiguous": func(v *heldStream[T]) error { return Unmarshal([]byte(doc), v) },
		"decoder": func(v *heldStream[T]) error {
			return NewDecoder(strings.NewReader(doc), WithBufferSize(700)).Decode(v)
		},
	} {
		var v heldStream[T]
		var held []T
		v.Items.OnRead(func(s stream.Scope[T]) error {
			for it := range s.Iter() {
				if err := it.Decode(); err != nil {
					return err
				}
				held = append(held, *it.Target())
			}
			return nil
		})
		if err := decode(&v); err != nil || len(held) != n {
			t.Errorf("%s: %d held, %v", name, len(held), err)
		}
		wrong := 0
		for i := range held {
			c, ok := data(&held[i]).(heldCase)
			if want := fmt.Sprintf(`[%d,"s%d"]`, i, i); !ok || c.V.String() != want {
				wrong++
			}
		}
		if wrong > 0 {
			t.Errorf("%s: %d of %d held elements changed after their batch", name, wrong, n)
		}
	}
}

// A handler may keep elements without AllowValueReuse, so a Value inside a
// variant case has to outlive its batch like any other.
func TestStreamHeldCaseValues(t *testing.T) {
	sibling := func(v *heldSibling) any { return v.D }
	t.Run("sibling in place", func(t *testing.T) { checkHeld(t, `{"t":"a","d":{"v":#}}`, sibling) })
	t.Run("sibling deferred", func(t *testing.T) { checkHeld(t, `{"d":{"v":#},"t":"a"}`, sibling) })
	t.Run("inline", func(t *testing.T) {
		checkHeld(t, `{"t":"a","v":#}`, func(v *heldInline) any { return v.D })
	})
}

// heldOuter nests a stream whose elements write the tape and one whose elements
// do not, around a case of its own.
type heldOuter struct {
	Taped stream.Stream[heldInline] `json:"taped"`
	Plain stream.Stream[int]        `json:"plain"`
	T     string                    `json:"t"`
	D     any                       `json:"d" vjson:"variant=t"`
}

func init() {
	vbind.DefineVariantCases[heldOuter, struct {
		_ heldCase `case:"a"`
	}]()
}

func TestStreamHeldCaseValuesNested(t *testing.T) {
	const outer, inner = 60, 50
	var b strings.Builder
	for i := range outer {
		fmt.Fprintf(&b, `,{"d":{"v":["o",%d]},"taped":[`, i)
		for j := range inner {
			fmt.Fprintf(&b, `{"v":["i",%d,%d],"t":"a"},`, i, j)
		}
		b.WriteString(`{"v":0,"t":"a"}],"plain":[1,2,3],"t":"a"}`)
	}
	doc := `{"items":[` + b.String()[1:] + `]}`
	p, err := NewParser[heldStream[heldOuter]]()
	if err != nil {
		t.Fatal(err)
	}
	for name, decode := range map[string]func(v *heldStream[heldOuter]) error{
		"contiguous": func(v *heldStream[heldOuter]) error { return p.Unmarshal([]byte(doc), v) },
		"feed": func(v *heldStream[heldOuter]) error {
			return p.UnmarshalFeed(&chunkReader{data: []byte(doc), chunk: 300}, v)
		},
	} {
		var v heldStream[heldOuter]
		var got []value.Value
		var want []string
		v.Items.OnRead(func(s stream.Scope[heldOuter]) error {
			for it := range s.Iter() {
				i, j := len(want)/(inner+2), 0
				it.Target().Taped.OnRead(func(s stream.Scope[heldInline]) error {
					for it := range s.Iter() {
						if err := it.Decode(); err != nil {
							return err
						}
						got = append(got, it.Target().D.(heldCase).V)
						if want = append(want, fmt.Sprintf(`["i",%d,%d]`, i, j)); j == inner {
							want[len(want)-1] = "0"
						}
						j++
					}
					return nil
				})
				it.Target().Plain.OnRead(drainScope[int])
				if err := it.Decode(); err != nil {
					return err
				}
				got = append(got, it.Target().D.(heldCase).V)
				want = append(want, fmt.Sprintf(`["o",%d]`, i))
			}
			return nil
		})
		if err := decode(&v); err != nil || len(got) != outer*(inner+2) {
			t.Fatalf("%s: %d values, %v", name, len(got), err)
		}
		for i := range got {
			if got[i].String() != want[i] {
				t.Fatalf("%s: value %d is %s, want %s", name, i, got[i].String(), want[i])
			}
		}
		if p.tapeScope != nil {
			t.Errorf("%s: a tape scope outlives its drive", name)
		}
	}
}

// However a drive ends, the scope chain unwinds, the cause surfaces, and what
// the handler kept stays as it was.
func TestStreamHeldCaseValuesAbort(t *testing.T) {
	needNativeBinder(t)
	elems := func(n int) string { return strings.Repeat(`{"v":[1,"x"],"t":"a"},`, n) }
	p, err := NewParser[heldStream[heldInline]]()
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("handler error")
	for name, c := range map[string]struct {
		doc  string
		at   func(i int) (leave bool, err error)
		want string // in the error or panic, empty for success
	}{
		"mismatch": {`{"items":[` + elems(100) + `{"v":1,"t":5}]}`, nil, "unmarshal"},
		"syntax":   {`{"items":[` + elems(100) + `?]}`, nil, "syntax"},
		"handler": {`{"items":[` + elems(100) + `{}]}`, func(i int) (bool, error) {
			return i == 70, stop
		}, "handler error"},
		"early leave": {`{"items":[` + elems(100) + `{}]}`, func(i int) (bool, error) { return i == 70, nil }, ""},
		"panic": {`{"items":[` + elems(100) + `{}]}`, func(i int) (bool, error) {
			if i == 70 {
				panic("hook panic")
			}
			return false, nil
		}, "hook panic"},
	} {
		for _, feed := range []bool{false, true} {
			var v heldStream[heldInline]
			var held []value.Value
			v.Items.OnRead(func(s stream.Scope[heldInline]) error {
				i := 0
				for it := range s.Iter() {
					if err := it.Decode(); err != nil {
						return err
					}
					if hc, ok := it.Target().D.(heldCase); ok {
						held = append(held, hc.V)
					}
					if c.at != nil {
						if leave, err := c.at(i); leave {
							return err
						}
					}
					i++
				}
				return nil
			})
			msg := func() (msg string) {
				defer func() {
					if e := recover(); e != nil {
						msg = fmt.Sprint(e)
					}
				}()
				var err error
				if feed {
					err = p.UnmarshalFeed(&chunkReader{data: []byte(c.doc), chunk: 200}, &v)
				} else {
					err = p.Unmarshal([]byte(c.doc), &v)
				}
				if err != nil {
					return err.Error()
				}
				return ""
			}()
			if !strings.Contains(msg, c.want) || (c.want == "") != (msg == "") {
				t.Errorf("%s feed=%v: got %q, want %q", name, feed, msg, c.want)
			}
			if p.tapeScope != nil || len(p.streamScopes) != 0 {
				t.Errorf("%s feed=%v: scope state survives the drive", name, feed)
			}
			// The Parser overwrites whatever it still considers free.
			for range 3 {
				var next heldStream[heldInline]
				next.Items.OnRead(drainScope[heldInline])
				if err := p.Unmarshal([]byte(`{"items":[`+strings.Repeat(`{"v":{"k":[9,9,9]},"t":"a"},`, 200)+`{}]}`), &next); err != nil {
					t.Fatal(err)
				}
			}
			if len(held) < 60 {
				t.Errorf("%s feed=%v: only %d held", name, feed, len(held))
			}
			for i := range held {
				if held[i].String() != `[1,"x"]` {
					t.Fatalf("%s feed=%v: value %d became %s", name, feed, i, held[i].String())
				}
				if src := valueabi.Load(unsafe.Pointer(&held[i])).Doc.Src; feed && src != nil {
					t.Fatalf("%s: a feed Value pins %d window bytes", name, cap(src))
				}
			}
		}
	}
}

func TestTapeAliasOutsideView(t *testing.T) {
	needNativeBinder(t)
	p, err := NewParser[heldInline]()
	if err != nil {
		t.Fatal(err)
	}
	m := machineOf(p)
	arena := []uint64{0, 1, 2, 3, 4, 5, 6, 7}
	m.Alloc.TapeArena, m.Alloc.TapeArenaCap, m.Alloc.TapeUsed = &arena[2], 4, 3
	p.alloc.TapeArena = arena[2:6:6]
	v := &scopeViews{hasTape: true}

	// Tapes before and behind the view are not scratch, so they stay.
	for _, i := range []int{0, 1, 6, 7} {
		v.noteTapeAlias(m, &valueabi.Doc{Tape: arena[i : i+1]}, &arena[i])
	}
	if len(v.tapeAliases) != 0 {
		t.Fatalf("%d foreign tapes registered", len(v.tapeAliases))
	}
	// One in the used extent moves to the snapshot, one past it is copied.
	in, past := &valueabi.Doc{Tape: arena[3:5]}, &valueabi.Doc{Tape: arena[4:6]}
	v.noteTapeAlias(m, in, &arena[3])
	v.noteTapeAlias(m, past, &arena[4])
	v.publish(p, m)
	clear(arena)
	if !slices.Equal(in.Tape, []uint64{3, 4}) || !slices.Equal(past.Tape, []uint64{4, 5}) {
		t.Errorf("tapes %v and %v follow the scratch", in.Tape, past.Tape)
	}
	if len(v.tapeAliases) != 0 {
		t.Error("published docs stay registered")
	}
	m.DropTapeViews(p.structural)
	m.Alloc.TapeArena = nil
}
