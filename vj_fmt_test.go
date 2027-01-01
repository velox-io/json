package vjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

// Callers test errors.Is(err, io.ErrUnexpectedEOF) to tell a truncated document
// from a malformed one.
func TestReformatTruncated(t *testing.T) {
	const doc = `{"a":[1,-2.5e+3,true,false,null,"s\\\u00e9",[],{}],"b":{"c":0.5}}`
	both := func(in string) [2]error {
		var b bytes.Buffer
		return [2]error{Compact(&b, []byte(in)), Indent(&b, []byte(in), "", " ")}
	}
	for i := range len(doc) {
		if json.Valid([]byte(doc[:i])) {
			continue
		}
		for _, err := range both(doc[:i]) {
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%q: %v", doc[:i], err)
			}
		}
	}
	for _, in := range []string{`[tru]`, `{tru`, `[1 -`, `{"a":trx`, `[01`, `[}`, "[\"\x01", `1 2`} {
		for _, err := range both(in) {
			if err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("%q: %v", in, err)
			}
		}
	}
}
