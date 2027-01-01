//go:build vj_enginediff

package bind

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"

	"github.com/velox-io/json/internal/gdec"
)

// Defects the FuzzEngineDiff targets found and nothing has fixed yet. Each has
// a reproducer that is skipped, so the branch stays green, and a matcher the
// targets step over when asked to search past known findings. Run the
// reproducers with
//
//	VJ_FUZZ_FINDINGS=1 go test -tags vj_enginediff -run TestFuzzFinding ./decode/bind
//
// A fix deletes the matcher and the skip together.

// fzFinding is one pinned defect. match must accept its differences alone.
type fzFinding struct {
	id    string
	match func(d *fzDelta) bool
}

var fzFindings = []fzFinding{
	// The specific failure states come before the general one.
	{"FailedSliceLength", func(d *fzDelta) bool {
		return d.at(fzContiguous, fzStream, fzFeed, fzFeedNative) && d.aspect == fzState &&
			d.a.err != nil && d.b.err != nil && d.state() == fzDiffLen
	}},
	{"HooksRunBeforeFailure", func(d *fzDelta) bool {
		// The error agrees; the staged records and what they wrote differ.
		return d.at(fzContiguous, fzStream, fzFeed, fzFeedNative) && d.on(fzState, fzHooked, fzKeyed, fzOrder) &&
			d.a.err != nil && d.b.err != nil && d.state()&^(fzDiffDeferred|fzDiffLen) == 0
	}},
	{"MapKeyHookOrder", func(d *fzDelta) bool {
		// Hook calls and key calls each agree, or the aspect is not reached.
		return d.aspect == fzOrder && d.at(fzContiguous, fzStream, fzFeed)
	}},
	{"UnsettableEmbedPosition", func(d *fzDelta) bool {
		return d.aspect == fzError && d.at(fzContiguous, fzStream, fzFeed) &&
			errors.Is(d.a.err, errUnsettableEmbed) && errors.Is(d.b.err, errUnsettableEmbed)
	}},
	{"ScanFailureDestination", func(d *fzDelta) bool {
		return d.at(fzContiguous, fzFeedNative) && d.on(fzState, fzHooked, fzKeyed, fzOrder) &&
			d.a.err != nil && d.b.err != nil && !gdec.Check(d.data, strictMode(d.o))
	}},
	{"StreamUnclosedStringPosition", func(d *fzDelta) bool {
		return d.at(fzStream, fzFeed, fzFeedNative) && d.on(fzError, fzState, fzHooked, fzKeyed, fzOrder) &&
			d.a.err != nil && d.b.err != nil && (!gdec.Check(d.data, strictMode(d.o)) || fzStrayBackslash(d.data))
	}},
	{"OperatorControlByteOffset", func(d *fzDelta) bool {
		return d.aspect == fzError && d.at(fzContiguous, fzStream, fzFeed) && bytes.ContainsAny(d.data, "\x0c\x1a") &&
			fzErrOffset(d.a.err) >= 0 && fzErrOffset(d.b.err) >= 0 && fzIsType(d.a.err) == fzIsType(d.b.err) &&
			errors.Is(d.a.err, io.ErrUnexpectedEOF) == errors.Is(d.b.err, io.ErrUnexpectedEOF)
	}},
	{"Base64ErrorOffset", func(d *fzDelta) bool {
		return d.aspect == fzError && d.at(fzCopyNative, fzCopyGo) &&
			strings.Contains(d.a.desc, "illegal base64") && strings.Contains(d.b.desc, "illegal base64")
	}},
	{"AnyPointerReplaced", func(d *fzDelta) bool {
		// Prefills without the pointer bit keep this comparison live.
		return d.site == fzVsStd && fzAnyPointers(d.prefill)
	}},
	{"StreamErrorOffset", func(d *fzDelta) bool {
		return d.aspect == fzError && d.at(fzStream, fzFeed, fzFeedNative) && fzLateStreamOffset(d)
	}},
	{"QuotedPointerAllocated", func(d *fzDelta) bool {
		// A bad escape in the quoted text ends both decodes.
		n, ok := d.a.dst.(*fzQuoted)
		g, ok2 := d.b.dst.(*fzQuoted)
		if !ok || !ok2 || d.aspect != fzState || d.a.err == nil || d.a.desc != d.b.desc {
			return false
		}
		// With the new zeros taken back, nothing else may differ.
		x := *n
		if x.P != nil && *x.P == 0 && g.P == nil {
			x.P = nil
		}
		if x.PF != nil && *x.PF == 0 && g.PF == nil {
			x.PF = nil
		}
		return d.at(fzContiguous, fzStream, fzFeed) && fzDump(&x) == fzDump(g)
	}},
	{"IfaceErrorOffset", func(d *fzDelta) bool {
		return d.aspect == fzError && d.at(fzStream, fzFeed, fzFeedNative) && d.k.name == "ifaces" &&
			fzIsType(d.a.err) && fzIsType(d.b.err) && (fzErrOffset(d.a.err) == 0) != (fzErrOffset(d.b.err) == 0)
	}},
	{"DecoderRejectsAdjacentScalars", func(d *fzDelta) bool {
		var se *SyntaxError
		return d.site == fzVsStd && d.b.adjacent && errors.As(d.a.err, &se)
	}},
	{"MalformedTextValueClass", func(d *fzDelta) bool {
		return d.site == fzVsStd && fzMalformedAsType(d.a.err) && d.b.err != nil && fzClass(d.b.err) != "type"
	}},
	{"UnsignedNegativeZero", func(d *fzDelta) bool {
		return d.site == fzVsStd && d.a.err == nil && d.b.err != nil &&
			strings.Contains(d.b.desc, "cannot unmarshal number -0 into") && strings.Contains(d.b.desc, "of type uint")
	}},
	{"EmptyArrayKeepsStaleElements", func(d *fzDelta) bool {
		empty, _ := fzArrayRegrows(d.data)
		return d.site == fzVsStd && d.a.err == nil && d.b.err == nil && empty
	}},
	{"ShorterArrayClearsDroppedElements", func(d *fzDelta) bool {
		_, shorter := fzArrayRegrows(d.data)
		return d.site == fzVsStd && d.a.err == nil && d.b.err == nil && shorter
	}},
}

func (d *fzDelta) on(as ...fzAspect) bool {
	for _, a := range as {
		if d.aspect == a {
			return true
		}
	}
	return false
}

func (d *fzDelta) at(sites ...fzSite) bool {
	for _, s := range sites {
		if d.site == s {
			return true
		}
	}
	return false
}

func strictMode(o fzOpts) gdec.ScanMode {
	if o.strict {
		return gdec.ScanStrict
	}
	return gdec.ScanLax
}

func fzIsType(err error) bool {
	var ute *UnmarshalTypeError
	return errors.As(err, &ute)
}

// state classifies the destination difference, see fzStateDiff.
func (d *fzDelta) state() int {
	return fzStateDiff(reflect.ValueOf(d.a.dst).Elem(), reflect.ValueOf(d.b.dst).Elem())
}

func fzErrOffset(err error) int64 {
	var ute *UnmarshalTypeError
	var se *SyntaxError
	switch {
	case errors.As(err, &ute):
		return ute.Offset
	case errors.As(err, &se):
		return se.Offset
	}
	return -1
}

// fzLateStreamOffset reports two errors of one kind whose offsets differ the
// way a native stream moves them: a mismatch past the bytes that touch its
// token, a syntax error by at most one token.
func fzLateStreamOffset(d *fzDelta) bool {
	x, y := d.a.err, d.b.err
	if x == nil || y == nil || fzIsType(x) != fzIsType(y) ||
		errors.Is(x, io.ErrUnexpectedEOF) || errors.Is(y, io.ErrUnexpectedEOF) {
		return false
	}
	lo, hi := fzErrOffset(x), fzErrOffset(y)
	if lo > hi {
		lo, hi = hi, lo
	}
	if lo < 0 || lo == hi || hi > int64(len(d.data)) {
		return false
	}
	if fzIsType(x) {
		return !bytes.ContainsAny(d.data[lo:hi], " \t\r\n,:]}")
	}
	at := gdec.SkipWS(d.data, int(lo))
	end, ok := gdec.TokenEnd(d.data, at)
	return !ok || hi <= int64(gdec.SkipWS(d.data, end))
}

// fzStrayBackslash reports a backslash outside a string, which the engines'
// scanners pair with a following quote differently.
func fzStrayBackslash(data []byte) bool {
	inStr := false
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			inStr = !inStr
		case '\\':
			if !inStr {
				return true
			}
			i++
		}
	}
	return false
}

// fzArrayRegrows reports a path of data that holds an array twice, the later
// one longer than an earlier one, which was empty or merely shorter.
func fzArrayRegrows(data []byte) (empty, shorter bool) {
	dec := json.NewDecoder(bytes.NewReader(fzEscapeCtl(data)))
	dec.UseNumber()
	least := map[string]int{}
	var walk func(path string) bool
	walk = func(path string) bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		n := 0
		switch tok {
		case json.Delim('{'), json.Delim('['):
			for dec.More() {
				at := strconv.Itoa(n)
				if tok == json.Delim('{') {
					key, err := dec.Token()
					if err != nil {
						return false
					}
					at = strconv.Quote(key.(string))
				}
				if !walk(path + "/" + at) {
					return false
				}
				n++
			}
			_, _ = dec.Token()
		}
		if tok == json.Delim('[') {
			if m, ok := least[path]; ok && n > m {
				empty = empty || m == 0
				shorter = shorter || m > 0
			}
			if m, ok := least[path]; !ok || n < m {
				least[path] = n
			}
		}
		return true
	}
	walk("")
	return empty, shorter
}

func fzHasValue(k fzKind) bool { return k.std != k.typ }
