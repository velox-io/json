package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/stream"
)

// The workloads here keep the shapes under load that once broke memory safety
// or returned wrong data: variants, content after a stream, destinations that
// already hold values, trailing tokens, embedded pointers, deep nesting.

type leafCase struct {
	User string  `json:"user"`
	Nums []int64 `json:"nums"`
}

type valueCase struct {
	V    vjson.Value    `json:"v"`
	Tags map[string]int `json:"tags"`
}

// inlineHost unfolds its case into its own members.
type inlineHost struct {
	Type string `json:"type"`
	Data any    `json:",embed" vjson:"variant=type"`
}

type nestedCase struct {
	Label string     `json:"label"`
	Host  inlineHost `json:"host"`
}

// siblingHost holds its case under a key of its own.
type siblingHost struct {
	Type string `json:"type"`
	Data any    `json:"data" vjson:"variant=type"`
}

func init() {
	vjson.DefineVariantCases[inlineHost, struct {
		_ leafCase   `case:"authentication"`
		_ valueCase  `case:"value"`
		_ nestedCase `case:"nested"`
	}]()
	vjson.DefineVariantCases[siblingHost, struct {
		_ leafCase  `case:"leaf"`
		_ valueCase `case:"value"`
	}]()
}

// object writes the members in random order: a variant binds in place when its
// discriminator comes first and through a merged tape when it does not.
func object(r *rand.Rand, members ...string) string {
	r.Shuffle(len(members), func(i, j int) { members[i], members[j] = members[j], members[i] })
	return "{" + strings.Join(members, ",") + "}"
}

func member(key string, v any) string { return fmt.Sprintf("%q:%s", key, encodeStd(v)) }

// newInlineHost returns a document and a check of the host decoded from it.
func newInlineHost(r *rand.Rand, depth int) (string, func(inlineHost) bool) {
	kind := r.IntN(3)
	if depth == 0 {
		kind = r.IntN(2)
	}
	switch kind {
	case 0:
		want := leafCase{User: escaped(r), Nums: []int64{r.Int64(), r.Int64()}}
		return object(r, member("type", "authentication"), member("user", want.User), member("nums", want.Nums)),
			func(h inlineHost) bool {
				return h.Type == "authentication" && reflect.DeepEqual(h.Data, any(want))
			}
	case 1:
		v, tags := newMap(r, 1), map[string]int{text(r): r.IntN(100)}
		return object(r, member("type", "value"), member("v", v), member("tags", tags)),
			func(h inlineHost) bool {
				c, ok := h.Data.(valueCase)
				return ok && reflect.DeepEqual(navigate(c.V), any(v)) && reflect.DeepEqual(c.Tags, tags)
			}
	default:
		label := escaped(r)
		doc, check := newInlineHost(r, depth-1)
		return object(r, member("type", "nested"), member("label", label), `"host":`+doc),
			func(h inlineHost) bool {
				c, ok := h.Data.(nestedCase)
				return ok && h.Type == "nested" && c.Label == label && check(c.Host)
			}
	}
}

func newSiblingHost(r *rand.Rand) (string, func(siblingHost) bool) {
	if r.IntN(2) == 0 {
		want := leafCase{User: escaped(r), Nums: []int64{r.Int64()}}
		return object(r, member("type", "leaf"), member("data", want)),
			func(h siblingHost) bool { return reflect.DeepEqual(h.Data, any(want)) }
	}
	v := newMap(r, 1)
	return object(r, member("type", "value"), `"data":`+object(r, member("v", v), member("tags", map[string]int{"k": 1}))),
		func(h siblingHost) bool {
			c, ok := h.Data.(valueCase)
			return ok && reflect.DeepEqual(navigate(c.V), any(v)) && c.Tags["k"] == 1
		}
}

type variants struct {
	Inline  []inlineHost
	Sibling []siblingHost
	Tail    string
}

func runVariant(r *rand.Rand) (verify, error) {
	var inline, sibling []string
	var checkInline []func(inlineHost) bool
	var checkSibling []func(siblingHost) bool
	for range 1 + r.IntN(40) {
		doc, check := newInlineHost(r, 2)
		inline, checkInline = append(inline, doc), append(checkInline, check)
	}
	for range 1 + r.IntN(10) {
		doc, check := newSiblingHost(r)
		sibling, checkSibling = append(sibling, doc), append(checkSibling, check)
	}
	tail := escaped(r)
	doc := []byte(`{"Inline":[` + strings.Join(inline, ",") + `],"Sibling":[` + strings.Join(sibling, ",") +
		`],"Tail":` + string(encodeStd(tail)) + `}`)

	got := new(variants)
	var err error
	if r.IntN(2) == 0 {
		// A type that holds a Value never aliases the input.
		err = vjson.Unmarshal(doc, got)
		scribble(doc)
	} else {
		err = vjson.NewDecoder(&chunkReader{r, doc}, vjson.WithBufferSize(512+r.IntN(2048))).Decode(got)
	}
	if err != nil {
		return nil, err
	}
	return func() bool {
		if len(got.Inline) != len(checkInline) || len(got.Sibling) != len(checkSibling) || got.Tail != tail {
			return false
		}
		for i, check := range checkInline {
			if !check(got.Inline[i]) {
				return false
			}
		}
		for i, check := range checkSibling {
			if !check(got.Sibling[i]) {
				return false
			}
		}
		return true
	}, nil
}

type element struct {
	ID   int
	Case siblingHost
	Sub  vjson.Stream[inner]
}

type tailed struct {
	Head  string
	Items vjson.Stream[element]
	Tail  string
	Value vjson.Value
	Rest  []inner
}

// runStreamTail reads root content behind a stream, through windows that grow
// after the stream began. The handler ignores some elements.
func runStreamTail(r *rand.Rand) (verify, error) {
	type wanted struct {
		check func(siblingHost) bool
		sub   []inner
	}
	want := make([]wanted, r.IntN(60))
	items := make([]string, len(want))
	for i := range want {
		doc, check := newSiblingHost(r)
		want[i].check = check
		for range r.IntN(4) {
			want[i].sub = append(want[i].sub, newInner(r))
		}
		sub := "[]"
		if want[i].sub != nil {
			sub = string(encodeStd(want[i].sub))
		}
		items[i] = fmt.Sprintf(`{"ID":%d,"Case":%s,"Sub":%s}`, i, doc, sub)
	}
	head, tail := text(r), strings.Repeat(escaped(r), 1+r.IntN(2000))
	val, rest := newMap(r, 2), []inner{newInner(r), newInner(r)}
	doc := []byte(`{"Head":` + string(encodeStd(head)) + `,"Items":[` + strings.Join(items, ",") + `],` +
		member("Tail", tail) + `,` + member("Value", val) + `,` + member("Rest", rest) + `}`)

	got := new(tailed)
	var held []siblingHost
	var heldCheck []func(siblingHost) bool
	seen, leaves, wantLeaves := 0, 0, 0
	got.Items.OnRead(func(s stream.Scope[element]) error {
		for item := range s.Iter() {
			i := seen
			seen++
			wantLeaves += len(want[i].sub)
			item.Target().Sub.OnRead(func(s stream.Scope[inner]) error {
				for sub := range s.Iter() {
					if err := sub.Decode(); err != nil {
						return err
					}
					leaves++
				}
				return nil
			})
			if i%5 == 4 {
				continue
			}
			if err := item.Decode(); err != nil {
				return err
			}
			if item.Target().ID != i {
				return fmt.Errorf("element %d has ID %d", i, item.Target().ID)
			}
			held, heldCheck = append(held, item.Target().Case), append(heldCheck, want[i].check)
		}
		return nil
	})
	var err error
	if r.IntN(3) == 0 {
		err = vjson.Unmarshal(doc, got)
	} else {
		// A short first read, as a connection gives, then larger ones.
		first := min(1+r.IntN(100), len(doc))
		src := io.MultiReader(bytes.NewReader(doc[:first]), bytes.NewReader(doc[first:]))
		err = vjson.NewDecoder(src).Decode(got)
	}
	if err != nil {
		return nil, err
	}
	if seen != len(want) || leaves != wantLeaves {
		return nil, fmt.Errorf("saw %d of %d elements and %d of %d leaves", seen, len(want), leaves, wantLeaves)
	}
	return func() bool {
		for i, check := range heldCheck {
			if !check(held[i]) {
				return false
			}
		}
		return got.Head == head && got.Tail == tail && reflect.DeepEqual(navigate(got.Value), any(val)) &&
			reflect.DeepEqual(got.Rest, rest)
	}, nil
}

// lazy is a hook without state of its own; its presence defers other fields.
type lazy struct{ N int }

func (l *lazy) UnmarshalJSON(data []byte) error {
	_ = append(data, "########"...) // a hook may append to its argument
	return json.Unmarshal(data, &l.N)
}

func (l lazy) MarshalJSON() ([]byte, error) { return json.Marshal(l.N) }

type target struct {
	H     []lazy
	Sub   *target
	Raw   json.RawMessage
	Kids  []target
	Name  string
	Attrs map[string]*inner
}

func newTarget(r *rand.Rand, depth int) *target {
	t := &target{Name: escaped(r), Raw: json.RawMessage(`[1,2]`), H: []lazy{{r.IntN(9)}, {r.IntN(9)}}}
	in := newInner(r)
	t.Attrs = map[string]*inner{"k": &in}
	if depth > 0 {
		t.Sub = newTarget(r, depth-1)
		for range 1 + r.IntN(3) {
			t.Kids = append(t.Kids, *newTarget(r, depth-1))
		}
	}
	return t
}

// runPopulated decodes over a destination that holds pointers of its own. The
// expected result is what encoding/json makes of an equal destination.
func runPopulated(r *rand.Rand) (verify, error) {
	seed := r.Uint64()
	old := func() *target { return newTarget(rand.New(rand.NewPCG(seed, 1)), 2) }
	next := newTarget(r, 2)
	doc := encodeStd(next)
	switch r.IntN(3) {
	case 0: // grow the slices the destination holds
		doc = []byte(`{"Kids":[{},{},{},{},{},{"Name":"new"}],"H":[1,2,3,4,5],"Name":"grown"}`)
	case 1: // drop a subtree that has pending raw and hook fields
		doc = []byte(`{"H":[1],"Sub":{"Raw":[1,2,3],"Name":"x"},"Sub":null,"Name":"after"}`)
	}
	got, want := old(), old()
	if err := json.Unmarshal(doc, want); err != nil {
		return nil, err
	}
	if err := decode(r, bytes.Clone(doc), got); err != nil {
		return nil, err
	}
	return equal(got, want), nil
}

var openers = []string{"[1]", `{"a":1}`, "[]", "{}", "1", `"s"`}

// runInvalid appends structural noise to a closed root.
func runInvalid(r *rand.Rand) (verify, error) {
	const noise = `]}[{,:1"`
	doc := []byte(openers[r.IntN(len(openers))])
	if r.IntN(4) == 0 {
		doc = append(doc, strings.Repeat("]", r.IntN(600))...)
	}
	for range r.IntN(8) {
		doc = append(doc, noise[r.IntN(len(noise))])
	}
	want := json.Valid(doc)
	if got := vjson.Valid(doc); got != want {
		return nil, fmt.Errorf("Valid(%.60q) = %v", doc, got)
	}
	var v any
	if err := vjson.Unmarshal(doc, &v); (err == nil) != want {
		return nil, fmt.Errorf("Unmarshal(%.60q): %v", doc, err)
	}
	if _, err := vjson.Parse(doc); (err == nil) != want {
		return nil, fmt.Errorf("Parse(%.60q): %v", doc, err)
	}
	var out bytes.Buffer
	if err := vjson.Compact(&out, doc); (err == nil) != want {
		return nil, fmt.Errorf("Compact(%.60q): %v", doc, err)
	}
	return nil, nil
}

type embLeaf struct {
	D int
	S string
}

type embMid struct {
	C int
	*embLeaf
}

type embInner struct {
	B int
	*embMid
	Y string
}

type embOuter struct {
	A int
	N embInner
	L []embInner
	M map[string]embInner
	I any
	W []byte
}

func newEmb(r *rand.Rand) embInner {
	e := embInner{B: r.IntN(1 << 40), Y: text(r)}
	if r.IntN(3) > 0 {
		e.embMid = &embMid{C: r.IntN(9)}
		if r.IntN(2) > 0 {
			e.embLeaf = &embLeaf{D: 1, S: escaped(r)}
		}
	}
	return e
}

func runPromoted(r *rand.Rand) (verify, error) {
	v := &embOuter{A: 1, N: newEmb(r), L: []embInner{newEmb(r), newEmb(r)}, M: map[string]embInner{"k": newEmb(r)},
		I: newEmb(r), W: []byte(text(r)[:r.IntN(17)])}
	got, err := vjson.Marshal(v)
	if err != nil {
		return nil, err
	}
	return sameJSON(got, encodeStd(v)), nil
}

// sameJSON compares documents by value; Velox escapes less than encoding/json.
func sameJSON(got, want []byte) verify {
	return func() bool {
		var g, w any
		return json.Unmarshal(got, &g) == nil && json.Unmarshal(want, &w) == nil && reflect.DeepEqual(g, w)
	}
}

// runDeep nests past the levels the native encoder writes itself.
func runDeep(r *rand.Rand) (verify, error) {
	depth := 1 + r.IntN(250)
	var v any = newInner(r)
	for i := range depth {
		if i%2 == 0 {
			v = []any{v}
		} else {
			v = map[string]any{"k": v}
		}
	}
	got, err := vjson.MarshalIndent(&v, "", " ")
	if err != nil {
		return nil, err
	}
	want, err := json.MarshalIndent(&v, "", " ")
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(got, want) {
		return nil, fmt.Errorf("indented output differs at depth %d", depth)
	}
	parsed, err := vjson.Parse(got)
	if err != nil {
		if depth >= 250 {
			return nil, nil
		}
		return nil, fmt.Errorf("depth %d: %w", depth, err)
	}
	out, err := vjson.Marshal(&parsed)
	if err != nil {
		return nil, err
	}
	return sameJSON(out, want), nil
}

func runDeepCopy(r *rand.Rand) (verify, error) {
	src := newTarget(r, 2)
	shared := newRecord(r, 2)
	type graph struct {
		T     *target
		Any   []any
		Nums  []int64
		Self  []any
		Value map[string]any
	}
	in := graph{T: src, Any: []any{&shared, &shared, shared}, Nums: []int64{r.Int64(), r.Int64(), r.Int64()}, Value: newMap(r, 2)}
	got, err := vjson.DeepCopy(in)
	if err != nil {
		return nil, err
	}
	if got.T == in.T || got.Any[0] != got.Any[1] || got.Any[0] == in.Any[0] {
		return nil, errors.New("copy shares or splits a pointer")
	}
	want := encodeStd(in)
	src.Name, src.H = "changed", nil
	shared.Name, shared.Tags[0] = "changed", "changed"
	in.Nums[0] = 0
	clear(in.Value)
	return func() bool { return bytes.Equal(encodeStd(got), want) }, nil
}

// cycleNode and cycleIn reach their own map through its value type, which also
// holds fields that are filled after the walk.
type cycleNode struct {
	B   []byte
	Raw json.RawMessage
	H   *lazy
	M   map[string]cycleNode
}

type cycleIn struct{ X cycleOut }

type cycleOut struct {
	M map[string]cycleIn
	B []byte
	H lazy
}

func newCycleNode(r *rand.Rand, depth int) cycleNode {
	n := cycleNode{B: []byte(text(r)), Raw: encodeStd(text(r)), H: &lazy{r.IntN(1000)}}
	if depth > 0 {
		n.M = map[string]cycleNode{}
		for range 1 + r.IntN(4) {
			n.M[text(r)] = newCycleNode(r, depth-1)
		}
	}
	return n
}

func newCycleOut(r *rand.Rand, depth int) cycleOut {
	o := cycleOut{B: []byte(text(r)), H: lazy{r.IntN(1000)}}
	if depth > 0 {
		o.M = map[string]cycleIn{}
		for range 1 + r.IntN(4) {
			o.M[text(r)] = cycleIn{newCycleOut(r, depth-1)}
		}
	}
	return o
}

func runMapCycle(r *rand.Rand) (verify, error) {
	if r.IntN(2) == 0 {
		want, got := newCycleNode(r, 3), new(cycleNode)
		if err := decode(r, encodeStd(want), got); err != nil {
			return nil, err
		}
		return equal(got, &want), nil
	}
	want, got := newCycleOut(r, 3), new(cycleOut)
	if err := decode(r, encodeStd(want), got); err != nil {
		return nil, err
	}
	return equal(got, &want), nil
}

type maybeValue struct {
	A int
	S string
	V *struct{ X vjson.Value }
}

// decodeValueType is decode for a type that holds a Value, which refuses
// ZeroCopy(true).
func decodeValueType(r *rand.Rand, doc []byte, dst any) error {
	switch r.IntN(3) {
	case 0:
		return vjson.Unmarshal(doc, dst)
	case 1:
		return vjson.NewDecoder(&chunkReader{r, doc}).Decode(dst)
	default:
		err := vjson.Unmarshal(doc, dst, vjson.ZeroCopy(false))
		scribble(doc)
		return err
	}
}

// runUnboundValue decodes documents that bind no Value into a type that has
// one, successfully and not, so nothing in the destination keeps the tape.
func runUnboundValue(r *rand.Rand) (verify, error) {
	want := maybeValue{A: r.IntN(1000), S: escaped(r)}
	doc := []byte(object(r, member("A", want.A), member("S", want.S)))
	for range 1 + r.IntN(20) {
		bad := []byte(`{"A":1,]`)
		if r.IntN(2) == 0 {
			bad = []byte(`{"A":"x"}`)
		}
		if err := decodeValueType(r, bad, new(maybeValue)); err == nil {
			return nil, fmt.Errorf("%s decoded", bad)
		}
	}
	got := new(maybeValue)
	if err := decodeValueType(r, doc, got); err != nil {
		return nil, err
	}
	return equal(got, &want), nil
}
