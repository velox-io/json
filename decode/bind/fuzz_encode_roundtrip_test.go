//go:build vj_enginediff

package bind

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/velox-io/json/venc"
	"github.com/velox-io/json/vopt"
)

// fzStdEncode is the option set README gives for output close to
// encoding/json's.
var fzStdEncode = vopt.Join(vopt.EscapeHTML(true), vopt.EscapeLineTerms(true), vopt.AllowInvalidUTF8(false), vopt.FloatExpAuto(true))

// fzUnordered reports a type whose encoding may hold a Go map, whose member
// order Velox leaves unspecified (ROADMAP, item 1), or a MarshalJSON result,
// which it writes verbatim (README, Compatibility).
func fzUnordered(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Map, reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return t == fzRawType || fzUnordered(t.Elem(), seen)
	case reflect.Struct:
		if t == fzValueType {
			return true
		}
		for i := range t.NumField() {
			if fzUnordered(t.Field(i).Type, seen) {
				return true
			}
		}
	}
	return false
}

// fzExactJSON reads b for comparison, numbers by their text or, with canon, by
// the value a value.Value stores.
func fzExactJSON(b []byte, canon bool) any {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	_ = dec.Decode(&v)
	if canon {
		v = fzCanonNumbers(v)
	}
	return v
}

func fzCanonNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		return json.Number(fzCanonNumber(string(x)))
	case []any:
		for i := range x {
			x[i] = fzCanonNumbers(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = fzCanonNumbers(x[k])
		}
	}
	return v
}

// fzVerbatimRaw reports output that only a verbatim json.RawMessage makes
// invalid. README, Compatibility: MarshalJSON output is written without
// validation, and the lax scan admits raw control bytes into a RawMessage.
func fzVerbatimRaw(t reflect.Type, got []byte) bool {
	return fzHoldsRaw(t, map[reflect.Type]bool{}) && !json.Valid(got) && json.Valid(fzEscapeCtl(got))
}

func fzHoldsRaw(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] || t == fzValueType {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Interface:
		return t == reflect.TypeFor[json.Unmarshaler]() // prefilled with a fzHook, whose field is one
	case reflect.Map, reflect.Pointer, reflect.Slice, reflect.Array:
		return t == fzRawType || fzHoldsRaw(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if fzHoldsRaw(t.Field(i).Type, seen) {
				return true
			}
		}
	}
	return false
}

// encodeRoundtrip encodes dst with Velox and encoding/json, compares the
// documents, and decodes the Velox one through all three decoders.
func (c *fzCase) encodeRoundtrip(o *fzOutcome) {
	dst := o.dst
	differ := func(what string, got []byte, err error, std []byte, stdErr error) {
		c.differ(fzEncode, fzStdlib, o, &fzOutcome{err: stdErr, desc: fmt.Sprint(stdErr)},
			fmt.Sprintf("%s\n velox: %.300q %v\n std:   %.300q %v", what, got, err, std, stdErr))
	}
	std, stdErr := json.Marshal(dst)
	got, err := venc.Marshal(dst, fzStdEncode)
	if err == nil && fzVerbatimRaw(c.k.typ, got) {
		return
	}
	if (err == nil) != (stdErr == nil) {
		differ("accept/reject", got, err, std, stdErr)
		return
	}
	if err != nil {
		return
	}
	if !json.Valid(got) {
		differ("Marshal wrote invalid JSON", got, err, std, stdErr)
		return
	}
	if !fzUnordered(c.k.typ, map[reflect.Type]bool{}) {
		if !bytes.Equal(got, std) {
			differ("output", got, err, std, stdErr)
		}
	} else {
		d := fzDumper{std: true}
		d.value(reflect.ValueOf(dst).Elem())
		gv, sv := fzExactJSON(got, fzHasValue(c.k)), fzExactJSON(std, fzHasValue(c.k))
		// Keys that merge at U+FFFD make the last member win in map order.
		if !d.collision && !reflect.DeepEqual(gv, sv) {
			differ("output", got, err, std, stdErr)
		}
	}
	back := &fzCase{k: c.k, data: got}
	back.contiguous()
	for _, f := range back.fails {
		c.fail(fmt.Sprintf("decoding Marshal output %q: %s", got, f))
	}
	c.seen = append(c.seen, back.seen...)
}

// FuzzEncodeRoundtripDiff encodes typed values the decoder and the prefiller
// build. FuzzRoundtrip in the root package covers any alone.
func FuzzEncodeRoundtripDiff(f *testing.F) {
	fzSkipWithoutNative(f)
	for k := range fzKinds {
		for i := range 6 {
			f.Add(fzEntropy(uint64(1000+k*6+i), 120), uint8(k), i%2 == 1)
		}
	}
	f.Fuzz(func(t *testing.T, entropy []byte, kind uint8, filled bool) {
		r := &fzRand{b: entropy}
		k := fzKindOf(kind)
		var prefill []byte
		data := fzGenerate(r, k.typ)
		if filled {
			prefill = r.b[min(r.i, len(r.b)):]
		}
		c := &fzCase{k: k, data: data, prefill: prefill}
		c.check(t, fzRunEncode)
	})
}

// fzRunEncode decodes the input and takes the result through the encoder.
func fzRunEncode(c *fzCase) {
	o := fzDecode(true, fzNew(c.k.typ, c.prefill), func(dst any) error {
		return fzParser(c.k).Unmarshal(c.data, dst)
	})
	if o.err == nil && o.panic == "" {
		c.encodeRoundtrip(o)
	}
}
