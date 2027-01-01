//go:build vj_enginediff && go1.27 && goexperiment.jsonv2

package bind

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"reflect"
	"strings"
)

// The encoding/json leg needs go1.27: its v2 options switch off the case
// folding Velox documents as unsupported (README, Compatibility: field names
// are case-sensitive) while keeping every other v1 behavior, so the leg
// models that difference instead of skipping documents.

const fzStdLeg = true

// fzStd decodes data as encoding/json does. ok is false when the oracle has
// no equivalent of the options.
func fzStd(k fzKind, data []byte, o fzOpts, prefill []byte) (*fzStdOutcome, bool) {
	dst := fzNew(k.std, prefill)
	src := data
	if !o.strict {
		// tests/compat/compat_ndec_test.go, backendGotPassingWantFailing:
		// the default scan accepts raw control bytes in strings.
		src = fzEscapeCtl(data)
	}
	src = bytes.Clone(src)
	fzCalls = nil
	var err error
	if o.useNumber {
		// v2 exposes no UseNumber option, so this leg folds names.
		if fzHasFoldedKey(k.std, src) {
			return nil, false
		}
		dec := json.NewDecoder(bytes.NewReader(src))
		dec.UseNumber()
		if o.reject {
			dec.DisallowUnknownFields()
		}
		// Unmarshal validates the whole document before it decodes.
		if verr := json.Unmarshal(src, new(json.RawMessage)); verr != nil {
			err = verr
		} else {
			err = dec.Decode(dst)
		}
	} else {
		err = jsonv2.Unmarshal(src, dst, json.DefaultOptionsV1(),
			jsonv2.MatchCaseInsensitiveNames(false), jsonv2.RejectUnknownMembers(o.reject))
	}
	out := &fzStdOutcome{err: err, offset: fzStdOffset(err, len(data)), call: fzCallsString(fzCalls, true, false) + "|" + fzCallsString(fzCalls, true, true)}
	if err == nil {
		out.dump = fzDumpMirror(dst, k.typ)
	}
	return out, true
}

// fzHasFoldedKey reports an object key of data that matches a field name of t
// only under case folding.
func fzHasFoldedKey(t reflect.Type, data []byte) bool {
	names := map[string]bool{}
	fzAllNames(t, names, map[reflect.Type]bool{})
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // a number past the float64 range would end the walk
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		// String values are checked with the keys, which only widens the skip
		// to documents whose text spells a folded field name.
		if s, ok := tok.(string); ok && !names[s] {
			for n := range names {
				if strings.EqualFold(n, s) {
					return true
				}
			}
		}
	}
}
