//go:build vj_enginediff

package bind

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/velox-io/json/value"
)

// fzDumper renders a destination as text that equates exactly the states the
// targets treat as equal: nil and empty containers differ, floats compare by
// bits, and interface contents carry their dynamic type.
type fzDumper struct {
	b strings.Builder
	// std renders for a comparison with encoding/json: malformed UTF-8 reads
	// as U+FFFD, a Value reads as the raw text it was parsed from, and raw
	// text spells raw control bytes as escapes.
	std bool
	// collision reports that U+FFFD replacement merged two map keys.
	collision bool
}

func fzDump(p any) string {
	var d fzDumper
	d.value(reflect.ValueOf(p).Elem())
	return d.b.String()
}

func (d *fzDumper) str(s string) string {
	if d.std {
		// encoding/json replaces each malformed byte, as []rune does.
		s = string([]rune(s))
	}
	return strconv.Quote(s)
}

func (d *fzDumper) value(v reflect.Value) {
	b := &d.b
	switch v.Type() {
	case fzValueType:
		x := v.Interface().(value.Value)
		d.canon(&x)
		return
	case fzRawType:
		switch raw := v.Bytes(); {
		case raw == nil:
			b.WriteString("rawnil")
		case d.std:
			b.WriteString("raw:" + strconv.Quote(string(fzEscapeCtl(raw))))
		default:
			b.WriteString("raw:" + strconv.Quote(string(raw)))
		}
		return
	}
	switch v.Kind() {
	case reflect.Bool:
		fmt.Fprint(b, v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString(strconv.FormatInt(v.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(v.Uint(), 10))
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if f != f {
			b.WriteString("NaN")
			return
		}
		fmt.Fprintf(b, "%v", f) // shortest text is injective, signed zero included
	case reflect.String:
		b.WriteString(d.str(v.String()))
	case reflect.Pointer:
		if v.IsNil() {
			b.WriteString("nil")
			return
		}
		b.WriteByte('&')
		d.value(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			b.WriteString("nil")
			return
		}
		fmt.Fprintf(b, "(%v)", v.Elem().Type())
		d.value(v.Elem())
	case reflect.Struct:
		b.WriteByte('{')
		for i := range v.NumField() {
			fmt.Fprintf(b, "%s:", v.Type().Field(i).Name)
			d.value(v.Field(i))
			b.WriteByte(' ')
		}
		b.WriteByte('}')
	case reflect.Slice:
		if v.IsNil() {
			b.WriteString("nil[]")
			return
		}
		fallthrough
	case reflect.Array:
		b.WriteByte('[')
		for i := range v.Len() {
			d.value(v.Index(i))
			b.WriteByte(' ')
		}
		b.WriteByte(']')
	case reflect.Map:
		if v.IsNil() {
			b.WriteString("nilmap")
			return
		}
		ents := make([]string, 0, v.Len())
		seen := make(map[string]bool, v.Len())
		for it := v.MapRange(); it.Next(); {
			sub := fzDumper{std: d.std}
			sub.value(it.Key())
			k := sub.b.String()
			d.collision = d.collision || seen[k]
			seen[k] = true
			sub.b.WriteByte(':')
			sub.value(it.Value())
			d.collision = d.collision || sub.collision
			ents = append(ents, sub.b.String())
		}
		sort.Strings(ents)
		b.WriteString("map[" + strings.Join(ents, " ") + "]")
	default:
		panic("fzDump: " + v.Type().String())
	}
}

// canon renders a Value through its public accessors, members in
// document order with duplicates kept.
func (d *fzDumper) canon(v *value.Value) {
	b := &d.b
	switch v.Type() {
	case value.KindInvalid:
		b.WriteString("invalid")
	case value.KindNull:
		b.WriteString("null")
	case value.KindBool:
		x, _ := v.Bool()
		fmt.Fprint(b, x)
	case value.KindNumber:
		b.WriteString(fzCanonNumber(v.String()))
	case value.KindString:
		s, _ := v.Str()
		b.WriteString(d.str(s))
	case value.KindArray:
		b.WriteByte('[')
		v.ForEachElem(func(_ int, e value.Value) bool {
			d.canon(&e)
			b.WriteByte(' ')
			return true
		})
		b.WriteByte(']')
	case value.KindObject:
		b.WriteByte('{')
		v.ForEachKey(func(k string, e value.Value) bool {
			b.WriteString(d.str(k) + ":")
			d.canon(&e)
			b.WriteByte(' ')
			return true
		})
		b.WriteByte('}')
	}
}

// fzCanonNumber keeps integers that fit 64 bits exact and reads everything
// else at float64 precision, the two forms a Value stores.
func fzCanonNumber(s string) string {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && s != "-0" {
		return strconv.FormatInt(n, 10)
	}
	if n, err := strconv.ParseUint(s, 10, 64); err == nil {
		return strconv.FormatUint(n, 10)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "range:" + s
	}
	if f == math.Trunc(f) && math.Abs(f) < 1<<53 && !(f == 0 && math.Signbit(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// fzEscapeCtl respells raw control bytes inside strings as \u00XX escapes,
// which is the document encoding/json reads as the lax default reads data.
func fzEscapeCtl(data []byte) []byte {
	if !bytes.ContainsFunc(data, func(r rune) bool { return r < 0x20 }) {
		return data
	}
	out := make([]byte, 0, len(data)+16)
	inStr := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case !inStr:
			inStr = c == '"'
		case c == '"':
			inStr = false
		case c == '\\' && i+1 < len(data):
			out = append(out, c)
			i++
			c = data[i]
		case c < 0x20:
			out = fmt.Appendf(out, `\u%04x`, c)
			continue
		}
		out = append(out, c)
	}
	return out
}

// fzDepth is the deepest container nesting of data.
func fzDepth(data []byte) int {
	depth, deepest, inStr := 0, 0, false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case inStr:
			if c == '\\' {
				i++
			} else if c == '"' {
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == '{' || c == '[':
			depth++
			deepest = max(deepest, depth)
		case c == '}' || c == ']':
			depth--
		}
	}
	return deepest
}

// fzStdAtofWrong reports a long number in data that this toolchain's strconv
// reads differently from its exact value, the defect stdAtofWrong in the root
// package's fuzz_test.go arbitrates.
func fzStdAtofWrong(data []byte) bool {
	isNum := func(c byte) bool {
		return c >= '0' && c <= '9' || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' || c == '_'
	}
	for i := 0; i < len(data); i++ {
		j := i
		for j < len(data) && isNum(data[j]) {
			j++
		}
		// Eisel-Lemire and the exact paths are sound to 19 digits.
		if j-i > 19 {
			s := string(data[i:j])
			if r, ok := new(big.Rat).SetString(s); ok {
				f64, _ := r.Float64()
				f32, _ := r.Float32()
				s64, _ := strconv.ParseFloat(s, 64)
				s32, _ := strconv.ParseFloat(s, 32)
				if s64 != f64 || float32(s32) != f32 {
					return true
				}
			}
		}
		i = j
	}
	return false
}

// fzClass is the encoding/json error family of err, as errClass in the tests
// package draws it.
func fzClass(err error) string {
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.As(err, &te):
		return "type"
	case errors.As(err, &se), errors.Is(err, io.ErrUnexpectedEOF):
		return "syntax"
	}
	return "other"
}

func fzCallsString(calls []fzCall, std, keys bool) string {
	var b strings.Builder
	for _, c := range calls {
		if (c.kind == "key") != keys {
			continue
		}
		s := c.data
		if std {
			if c.kind == "json" {
				s = string(fzEscapeCtl([]byte(s)))
			} else {
				s = string([]rune(s))
			}
		}
		fmt.Fprintf(&b, "%s(%q) ", c.kind, s)
	}
	return b.String()
}

// fzStdOutcome is encoding/json's reading of one document.
type fzStdOutcome struct {
	err    error
	offset int // of a syntax error
	dump   string
	call   string

	adjacent bool // see fzOutcome.adjacent
}

// fzTouchesNext reports a number or literal that rest continues without a
// delimiter.
func fzTouchesNext(raw, rest []byte) bool {
	return len(raw) > 0 && !bytes.ContainsRune([]byte(`"[{`), rune(raw[0])) &&
		len(rest) > 0 && !bytes.ContainsRune([]byte(" \t\r\n,[]{}"), rune(rest[0]))
}

// fzStdOffset is the document offset of a syntax error of encoding/json. A
// truncation carries none and lies at the end.
func fzStdOffset(err error, end int) int {
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return int(se.Offset)
	}
	return end
}

// fzAllowedClass reports two rejections whose error classes differ because
// the project documents another precedence.
func fzAllowedClass(k fzKind, v error, s *fzStdOutcome) bool {
	var ute *UnmarshalTypeError
	if errors.As(v, &ute) {
		switch {
		case fzMalformedAsType(v):
			return false // finding MalformedTextValueClass
		case ute.Value == "unknown_field" && strings.HasPrefix(s.err.Error(), "json: unknown field"):
			// decode/bind/variant_inline_test.go pins RejectUnknownMembers'
			// error as an UnmarshalTypeError named unknown_field.
			return true
		case fzClass(s.err) == "syntax" && int(ute.Offset) <= s.offset:
			// interleave_contract_test.go: a mismatch aborts the parse unread,
			// so what is malformed after it goes unseen; and binder.finish in
			// internal/gbind reports a recorded mismatch ahead of trailing
			// data. encoding/json validates the whole document first.
			return true
		}
	}
	// iface.go, deferredErrs: walk errors outrank hook failures, which outrank
	// map key failures. encoding/json reports whichever came first. The value of
	// a non-empty interface binds in such a record, unknown members included.
	if k.name == "ifaces" && strings.HasPrefix(s.err.Error(), "json: unknown field") {
		return true
	}
	return fzIsCallbackErr(v) || fzIsCallbackErr(s.err)
}

// fzMalformedAsType reports a type mismatch whose token may be no JSON value:
// it begins none, or belongs to the one destination that never checks.
func fzMalformedAsType(err error) bool {
	var ute *UnmarshalTypeError
	return errors.As(err, &ute) && !errors.Is(err, errUnsettableEmbed) &&
		(ute.Value == "json" || ute.Type == reflect.TypeFor[fzText]())
}

func fzIsCallbackErr(err error) bool {
	m := err.Error()
	return strings.Contains(m, "fzHook: fail") || strings.Contains(m, "fzText: bad") || strings.Contains(m, "fzKey: bad")
}

// fzCompareStd compares a Velox decode of data with encoding/json's. Every
// return of "" ahead of the last one is an allowed difference.
func fzCompareStd(k fzKind, data []byte, o fzOpts, v *fzOutcome, s *fzStdOutcome) string {
	if (v.err == nil) != (s.err == nil) {
		switch {
		case s.err == nil && o.strict && !utf8.Valid(data):
			// README, Options: AllowInvalidUTF8(false) makes decode fail on
			// invalid UTF-8, which encoding/json replaces.
			return ""
		case s.err == nil && fzDepth(data) > 255 && strings.Contains(v.err.Error(), "max depth exceeded"):
			// tests/compat/compat_ndec_test.go, backendGotFailingWantPassing:
			// nesting is capped at 255, encoding/json allows 10000.
			return ""
		case fzStdAtofWrong(data):
			// fuzz_test.go, stdAtofWrong: strconv misreads huge mantissas.
			return ""
		}
		return fmt.Sprintf("accept/reject differs from encoding/json\n velox: %v\n std:   %v", v.err, s.err)
	}
	if s.err != nil {
		if vc, sc := fzClass(v.err), fzClass(s.err); vc != sc && !fzAllowedClass(k, v.err, s) &&
			!(o.strict && !utf8.Valid(data)) { // as above
			return fmt.Sprintf("error class differs from encoding/json\n velox: %s (%v)\n std:   %s (%v)", vc, v.err, sc, s.err)
		}
		return ""
	}
	d := fzDumper{std: true}
	d.value(reflect.ValueOf(v.dst).Elem())
	if got := d.b.String(); got != s.dump {
		if d.collision && !utf8.Valid(data) {
			// README, Compatibility: invalid UTF-8 is preserved on decode, so
			// keys encoding/json merges at U+FFFD stay distinct.
			return ""
		}
		if fzStdAtofWrong(data) {
			return "" // as above
		}
		return fmt.Sprintf("value differs from encoding/json\n velox: %s\n std:   %s", got, s.dump)
	}
	// Hook and key calls compare apart; finding MapKeyHookOrder covers their
	// interleaving.
	if got := fzCallsString(v.calls, true, false) + "|" + fzCallsString(v.calls, true, true); got != s.call {
		return fmt.Sprintf("callbacks differ from encoding/json\n velox: %s\n std:   %s", got, s.call)
	}
	return ""
}

// fzDumpMirror renders an encoding/json mirror destination as fzDumper
// renders the Velox type it stands for: raw text at a Value position reads as
// the Value parsed from it.
func fzDumpMirror(p any, t reflect.Type) string {
	d := fzDumper{std: true}
	d.mirror(reflect.ValueOf(p).Elem(), t)
	return d.b.String()
}

func (d *fzDumper) mirror(v reflect.Value, t reflect.Type) {
	b := &d.b
	switch {
	case t == fzValueType:
		if v.Len() == 0 {
			b.WriteString("invalid")
			return
		}
		fzCanonRaw(b, v.Bytes())
	case v.Type() == t:
		d.value(v)
	case v.Kind() == reflect.Pointer:
		if v.IsNil() {
			b.WriteString("nil")
			return
		}
		b.WriteByte('&')
		d.mirror(v.Elem(), t.Elem())
	case v.Kind() == reflect.Struct:
		b.WriteByte('{')
		for i := range v.NumField() {
			fmt.Fprintf(b, "%s:", t.Field(i).Name)
			d.mirror(v.Field(i), t.Field(i).Type)
			b.WriteByte(' ')
		}
		b.WriteByte('}')
	case v.Kind() == reflect.Slice:
		if v.IsNil() {
			b.WriteString("nil[]")
			return
		}
		b.WriteByte('[')
		for i := range v.Len() {
			d.mirror(v.Index(i), t.Elem())
			b.WriteByte(' ')
		}
		b.WriteByte(']')
	case v.Kind() == reflect.Map:
		if v.IsNil() {
			b.WriteString("nilmap")
			return
		}
		var ents []string
		for it := v.MapRange(); it.Next(); {
			sub := fzDumper{std: true}
			sub.value(it.Key())
			sub.b.WriteByte(':')
			sub.mirror(it.Value(), t.Elem())
			ents = append(ents, sub.b.String())
		}
		sort.Strings(ents)
		b.WriteString("map[" + strings.Join(ents, " ") + "]")
	default:
		panic("fzDumpMirror: " + v.Type().String())
	}
}

// fzCanonRaw renders JSON text as fzDumper.canon renders the Value parsed from
// it. encoding/json's token reader keeps member order and duplicates.
func fzCanonRaw(b *strings.Builder, raw []byte) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var walk func()
	next := func() json.Token {
		tok, err := dec.Token()
		if err != nil {
			panic(fmt.Sprintf("fzCanonRaw(%q): %v", raw, err))
		}
		return tok
	}
	walk = func() {
		switch t := next().(type) {
		case nil:
			b.WriteString("null")
		case bool:
			fmt.Fprint(b, t)
		case json.Number:
			b.WriteString(fzCanonNumber(string(t)))
		case string:
			b.WriteString(strconv.Quote(t))
		case json.Delim:
			b.WriteString(t.String())
			for dec.More() {
				if t == '{' {
					b.WriteString(strconv.Quote(next().(string)) + ":")
				}
				walk()
				b.WriteByte(' ')
			}
			b.WriteString(next().(json.Delim).String())
		}
	}
	walk()
}

// Differences fzStateDiff distinguishes.
const (
	fzDiffLen      = 1 << iota // slices of different length with an equal common part
	fzDiffDeferred             // content a hook, raw, base64, or Value record writes
	fzDiffEntries              // map entries present on one side
	fzDiffOther
)

// fzStateDiff classifies every difference between two destinations of one
// type.
func fzStateDiff(a, b reflect.Value) int {
	if fzDumpValue(a) == fzDumpValue(b) {
		return 0
	}
	t := a.Type()
	if fzDeferredType(t) {
		return fzDiffDeferred
	}
	d := 0
	switch t.Kind() {
	case reflect.Struct:
		for i := range a.NumField() {
			d |= fzStateDiff(a.Field(i), b.Field(i))
		}
		return d
	case reflect.Pointer, reflect.Interface:
		if !a.IsNil() && !b.IsNil() && a.Elem().Type() == b.Elem().Type() {
			return fzStateDiff(a.Elem(), b.Elem())
		}
	case reflect.Array, reflect.Slice:
		if t.Kind() == reflect.Slice && a.IsNil() != b.IsNil() {
			break
		}
		if a.Len() != b.Len() {
			d = fzDiffLen
		}
		for i := range min(a.Len(), b.Len()) {
			d |= fzStateDiff(a.Index(i), b.Index(i))
		}
		return d
	case reflect.Map:
		if a.IsNil() != b.IsNil() {
			break
		}
		missing := fzDiffEntries
		if e := t.Elem(); fzDeferredType(e) || e.Kind() == reflect.Pointer && fzDeferredType(e.Elem()) {
			missing = fzDiffDeferred
		}
		for _, k := range a.MapKeys() {
			if v := b.MapIndex(k); v.IsValid() {
				d |= fzStateDiff(a.MapIndex(k), v)
			} else {
				d |= missing
			}
		}
		for _, k := range b.MapKeys() {
			if !a.MapIndex(k).IsValid() {
				d |= missing
			}
		}
		return d
	}
	return fzDiffOther
}

func fzDeferredType(t reflect.Type) bool {
	switch t {
	case fzValueType, fzRawType, fzHookType, reflect.TypeFor[fzText](), reflect.TypeFor[[]byte]():
		return true
	}
	return t.Kind() == reflect.Interface && t.NumMethod() > 0
}

func fzDumpValue(v reflect.Value) string {
	var d fzDumper
	d.value(v)
	return d.b.String()
}
