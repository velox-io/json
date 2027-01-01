//go:build vj_enginediff

package bind

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
)

// fzEntropy is a reproducible fuzz seed.
func fzEntropy(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

var fzNumbers = []string{
	"0", "1", "-1", "7", "-0", "127", "128", "-129", "255", "256", "65536", "2147483648", "4294967296",
	"9007199254740993", "9223372036854775807", "9223372036854775808", "-9223372036854775809",
	"18446744073709551615", "18446744073709551616", "1.0", "0.1", "1e2", "1E+2", "-1.5e-3", "3.4028236e38",
	"1e39", "1e308", "1.8e308", "5e-324", "1e-400", "9100000000000000.999", "100000000000000000000000000001",
	"01", "1.", ".5", "-", "1e", "+1",
}

var fzStrings = []string{
	``, `a`, `old`, `x`, `fail`, `bad`, `null`, `true`, `1`, `-7`, `1.5`, `aGk=`, `a\nb`, `\u0041`, `\ud83d\ude00`,
	`\ud800`, `é`, `\"q\"`, `\"a\\nb\"`, `\\`, "\x01", "\xff", `\/`, `\x`, `\u12`, `NaN`, `0x1p2`, `a longer string past one vector`,
	`1e400`, `300`, `\u006eull`, `A`,
}

func fzWriteString(b *strings.Builder, r *fzRand) {
	b.WriteString(`"` + fzStrings[r.n(len(fzStrings))] + `"`)
}

// fzWriteAny writes one JSON value of any kind.
func fzWriteAny(b *strings.Builder, r *fzRand, depth int) {
	c := r.n(8)
	if depth <= 0 && c >= 6 {
		c -= 6
	}
	switch c {
	case 0:
		b.WriteString("null")
	case 1, 2:
		b.WriteString(fzNumbers[r.n(len(fzNumbers))])
	case 3, 4:
		fzWriteString(b, r)
	case 5:
		b.WriteString([]string{"true", "false"}[r.n(2)])
	case 6:
		b.WriteByte('[')
		for i := range r.n(4) {
			if i > 0 {
				b.WriteByte(',')
			}
			fzWriteAny(b, r, depth-1)
		}
		b.WriteByte(']')
	case 7:
		b.WriteByte('{')
		for i := range r.n(4) {
			if i > 0 {
				b.WriteByte(',')
			}
			fzWriteString(b, r)
			b.WriteByte(':')
			fzWriteAny(b, r, depth-1)
		}
		b.WriteByte('}')
	}
}

type fzField struct {
	name   string
	typ    reflect.Type
	quoted bool
}

// fzFields lists the JSON fields of a struct type, embedded ones included.
func fzFields(t reflect.Type) (out []fzField) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && tag == "" {
			et := f.Type
			if et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			out = append(out, fzFields(et)...)
			continue
		}
		if tag == "" {
			tag = f.Name
		}
		out = append(out, fzField{tag, f.Type, opts == "string"})
	}
	return out
}

// fzAllNames collects every field name reachable from t.
func fzAllNames(t reflect.Type, names map[string]bool, seen map[reflect.Type]bool) {
	if seen[t] {
		return
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		fzAllNames(t.Elem(), names, seen)
	case reflect.Struct:
		for _, f := range fzFields(t) {
			names[f.name] = true
			fzAllNames(f.typ, names, seen)
		}
	}
}

// fzWriteTyped writes a value t mostly accepts, with nulls, wrong kinds, and
// malformed scalars mixed in.
func fzWriteTyped(b *strings.Builder, r *fzRand, t reflect.Type, depth int) {
	switch r.n(24) {
	case 1:
		b.WriteString("null")
		return
	case 2:
		fzWriteAny(b, r, min(depth, 2))
		return
	}
	switch t {
	case fzValueType, fzRawType, fzHookType:
		fzWriteAny(b, r, min(depth, 3))
		return
	case reflect.TypeFor[json.Number]():
		b.WriteString(fzNumbers[r.n(len(fzNumbers))])
		return
	case reflect.TypeFor[fzText](), reflect.TypeFor[[]byte]():
		fzWriteString(b, r)
		return
	}
	switch t.Kind() {
	case reflect.Bool:
		b.WriteString([]string{"true", "false"}[r.n(2)])
	case reflect.String:
		fzWriteString(b, r)
	case reflect.Pointer:
		fzWriteTyped(b, r, t.Elem(), depth)
	case reflect.Interface:
		fzWriteAny(b, r, min(depth, 3))
	case reflect.Slice, reflect.Array:
		b.WriteByte('[')
		n := r.n(6)
		if depth <= 0 {
			n = 0
		}
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fzWriteTyped(b, r, t.Elem(), depth-1)
		}
		b.WriteByte(']')
	case reflect.Map:
		b.WriteByte('{')
		n := r.n(5)
		if depth <= 0 {
			n = 0
		}
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			if t.Key().Kind() == reflect.String {
				fzWriteString(b, r)
			} else {
				b.WriteString(`"` + fzNumbers[r.n(len(fzNumbers))] + `"`)
			}
			b.WriteByte(':')
			fzWriteTyped(b, r, t.Elem(), depth-1)
		}
		b.WriteByte('}')
	case reflect.Struct:
		fields := fzFields(t)
		b.WriteByte('{')
		n := r.n(6)
		if depth <= 0 {
			n = 0
		}
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			f := fields[r.n(len(fields))]
			switch r.n(16) {
			case 1:
				fzWriteString(b, r)
				b.WriteByte(':')
				fzWriteAny(b, r, 2)
				continue
			case 2:
				b.WriteString(`"` + strings.ToUpper(f.name) + `":`)
			case 3:
				fmt.Fprintf(b, `"\u%04x%s":`, f.name[0], f.name[1:])
			default:
				b.WriteString(strconv.Quote(f.name) + ":")
			}
			if f.quoted && r.n(8) != 7 {
				b.WriteByte('"')
				if k := f.typ.Kind(); k == reflect.String {
					b.WriteString(`\"x\"`)
				} else if k == reflect.Bool {
					b.WriteString("true")
				} else {
					b.WriteString(fzNumbers[r.n(len(fzNumbers))])
				}
				b.WriteByte('"')
				continue
			}
			fzWriteTyped(b, r, f.typ, depth-1)
		}
		b.WriteByte('}')
	default:
		b.WriteString(fzNumbers[r.n(len(fzNumbers))])
	}
}

// fzGenerate writes a document for t and, for one input in four, breaks it
// with a few byte edits.
func fzGenerate(r *fzRand, t reflect.Type) []byte {
	edits := 0
	if c := r.byte(); c%4 == 3 {
		edits = 1 + int(c>>2)%3
	}
	var b strings.Builder
	fzWriteTyped(&b, r, t, 4)
	doc := []byte(b.String())
	const alphabet = "{}[]\",:\\ 01.e-tnx\x01\xff"
	for range edits {
		if len(doc) == 0 {
			break
		}
		p := (int(r.byte())<<8 | int(r.byte())) % len(doc)
		switch c := alphabet[r.n(len(alphabet))]; r.n(4) {
		case 0:
			doc[p] = c
		case 1:
			doc = append(doc[:p], append([]byte{c}, doc[p:]...)...)
		case 2:
			doc = append(doc[:p], doc[p+1:]...)
		case 3:
			doc = doc[:p]
		}
	}
	return doc
}
